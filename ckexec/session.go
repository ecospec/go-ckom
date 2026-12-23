package ckexec

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func CreateSessionID() string { return "ckom_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "_") }

type SessionConfig struct {
	ID             string
	Timeout        int
	Check          bool
	Settings       []query.SettingKV
	CleanupTimeout time.Duration
	OnCleanupError func([]error, string)
}
type SessionOption func(*SessionConfig)

func WithSessionID(id string) SessionOption     { return func(c *SessionConfig) { c.ID = id } }
func WithSessionTimeout(sec int) SessionOption  { return func(c *SessionConfig) { c.Timeout = sec } }
func WithSessionCheck(check bool) SessionOption { return func(c *SessionConfig) { c.Check = check } }
func WithSessionCleanupTimeout(d time.Duration) SessionOption {
	return func(c *SessionConfig) { c.CleanupTimeout = d }
}
func WithSessionOnCleanupError(fn func([]error, string)) SessionOption {
	return func(c *SessionConfig) { c.OnCleanupError = fn }
}
func WithSessionSettings(kvs ...query.SettingKV) SessionOption {
	cloned := slices.Clone(kvs)
	return func(c *SessionConfig) { c.Settings = append(c.Settings, cloned...) }
}

type cleanupContextKey struct{}
type Session struct {
	id              string
	parent          *Session
	root            SessionExecutor
	handle          SessionHandle
	cleanupTimeout  time.Duration
	mu              sync.Mutex
	closed, retired bool
	activeTx        *Tx
	tables          []string
}

func (s *Session) ID() string {
	if s != nil {
		return s.id
	}
	return ""
}
func (s *Session) Capabilities() DriverCap {
	if s != nil && s.handle != nil {
		return s.handle.Capabilities()
	}
	return 0
}
func (s *Session) CompileTarget() query.CompileTarget {
	if s != nil && s.handle != nil {
		return s.handle.CompileTarget()
	}
	return query.DefaultTarget()
}
func (s *Session) checkUsable(ctx context.Context) error {
	if s != nil && ctx != nil {
		s.mu.Lock()
		ok := !s.retired && (!s.closed || ctx.Value(cleanupContextKey{}) == s)
		s.mu.Unlock()
		if ok {
			return nil
		}
	}
	return sessionError("session is closed or retired", nil)
}
func (s *Session) retire() {
	s.mu.Lock()
	s.retired = true
	h := s.handle
	s.mu.Unlock()
	if h != nil {
		_ = h.Retire()
	}
}
func sessCall[T any](ctx context.Context, s *Session, fn func() (T, error)) (zero T, err error) {
	if err = s.checkUsable(ctx); err != nil {
		return zero, err
	}
	return fn()
}
func (s *Session) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error) {
	return sessCall(ctx, s, func() (BlockStream, error) { return s.handle.QueryBlocks(ctx, plan, opts...) })
}
func (s *Session) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	return sessCall(ctx, s, func() (ExecSummary, error) { return s.handle.ExecPlan(ctx, plan, opts...) })
}
func (s *Session) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error) {
	return sessCall(ctx, s, func() (ColumnSliceSink, error) {
		if bx, ok := s.handle.(BatchExecutor); ok {
			return bx.OpenInsert(ctx, spec, opts...)
		}
		return nil, fmt.Errorf("%w: session handle does not support columnar batch inserts", ErrMissingCapability)
	})
}
func (s *Session) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error {
	if err := s.checkUsable(ctx); err != nil {
		return err
	}
	if je, ok := s.handle.(JSONStreamExecutor); ok {
		return je.InsertJSONEachRowStream(ctx, spec, r, chunkRows, opts...)
	}
	return fmt.Errorf("%w: session handle does not support JSONEachRow streaming", ErrMissingCapability)
}
func (s *Session) OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error) {
	return sessCall(ctx, s, func() (SessionHandle, error) {
		if s.root == nil {
			return nil, sessionError("missing root session executor", nil)
		}
		return s.root.OpenSession(ctx, cfg)
	})
}
func (s *Session) RegisterTempTable(name string) error {
	if s == nil {
		return sessionError("missing session", nil)
	}
	if err := sqllex.ValidateIdentifier(name); err != nil {
		return sessionError("invalid temporary table name", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.retired {
		return sessionError("session is closed", nil)
	}
	if !slices.Contains(s.tables, name) {
		s.tables = append(s.tables, name)
	}
	return nil
}

type TempTableDDLSource interface {
	TableMetaInfo() schema.TableInfo
	CreateTemporaryDDL(ifNotExists ...bool) (string, error)
}

func (s *Session) CreateTemporaryTable(ctx context.Context, tbl TempTableDDLSource, opts ...ExecOption) error {
	if ctx == nil || tbl == nil {
		return validationError("create_temporary_table", "missing context or temporary table schema", nil)
	}
	if info := tbl.TableMetaInfo(); info.Err != nil {
		return validationError("create_temporary_table", info.Err.Error(), info.Err)
	} else if ddl, err := tbl.CreateTemporaryDDL(); err != nil {
		return validationError("create_temporary_table", err.Error(), err)
	} else {
		return s.CreateTemporaryTableRaw(ctx, info.Name, ddl, opts...)
	}
}
func (s *Session) CreateTemporaryTableRaw(ctx context.Context, name, ddl string, opts ...ExecOption) error {
	if ctx == nil {
		return validationError("create_temporary_table", "missing context", nil)
	}
	stmt, err := sqllex.ValidateSingleStatement(ddl)
	if err != nil {
		return validationError("create_temporary_table", err.Error(), err)
	}
	if err = s.RegisterTempTable(name); err != nil {
		return err
	}
	_, err = s.ExecPlan(ctx, query.CompiledPlan{Statement: stmt}, opts...)
	return err
}
func (s *Session) cleanup() (errs []error) {
	s.mu.Lock()
	tables, retired, tx := s.tables, s.retired, s.activeTx
	s.closed, s.tables = true, nil
	s.mu.Unlock()
	if tx != nil {
		tx.rollbackBg(cmp.Or(s.cleanupTimeout, 10*time.Second))
	}
	if len(tables) > 0 && !retired {
		cleanupCtx, cancel := context.WithTimeout(context.WithValue(context.Background(), cleanupContextKey{}, s), cmp.Or(s.cleanupTimeout, 30*time.Second))
		defer cancel()
		for i := len(tables) - 1; i >= 0; i-- {
			if q, err := sqllex.QuoteBacktick(tables[i]); err != nil {
				errs = append(errs, err)
			} else if _, err = s.handle.ExecPlan(cleanupCtx, query.CompiledPlan{Statement: "DROP TEMPORARY TABLE IF EXISTS " + q}); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if s.handle != nil {
		if err := s.handle.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}
func RunInSession[T any](ctx context.Context, drv Executor, fn func(ctx context.Context, s *Session) (T, error), opts ...SessionOption) (result T, err error) {
	if ctx == nil {
		return result, validationError("session", "missing context", nil)
	}
	if drv == nil || fn == nil {
		return result, sessionError("session requires a driver and callback", nil)
	}
	if ctx.Err() != nil {
		return result, ctxError(ctx, ExecutionStateNotSent, ctx.Err())
	}
	var parent *Session
	var root SessionExecutor
	if ps, ok := drv.(*Session); ok {
		if err = ps.checkUsable(ctx); err != nil {
			return result, err
		}
		parent, root = ps, ps.root
	} else if se, ok := drv.(SessionExecutor); ok && drv.Capabilities().Has(CapSessions) {
		root = se
	} else {
		return result, fmt.Errorf("%w: driver does not support pinned sessions", ErrMissingCapability)
	}
	var cfg SessionConfig
	applyOpts(&cfg, opts)
	if cfg.Timeout < 0 || cfg.CleanupTimeout < 0 || (cfg.Check && (cfg.ID == "" || parent != nil)) {
		return result, sessionError("invalid session check or timeout", nil)
	}
	if err = query.ValidateSettings(cfg.Settings); err != nil {
		return result, validationError("session", err.Error(), err)
	}
	if cfg.ID = cmp.Or(cfg.ID, CreateSessionID()); sqllex.ValidateSessionID(cfg.ID) != nil {
		return result, sessionError("invalid session ID", sqllex.ValidateSessionID(cfg.ID))
	}
	for p := parent; p != nil; p = p.parent {
		if cfg.ID == p.id {
			return result, sessionError("nested session reuses an ancestor session ID", nil)
		}
	}
	handle, err := root.OpenSession(ctx, cfg)
	if err != nil {
		return result, err
	}
	sess := &Session{id: cmp.Or(handle.SessionID(), cfg.ID), parent: parent, root: root, handle: handle, cleanupTimeout: cfg.CleanupTimeout}
	defer func() {
		if errs := sess.cleanup(); len(errs) > 0 && cfg.OnCleanupError != nil {
			func() { defer func() { _ = recover() }(); cfg.OnCleanupError(errs, sess.id) }()
		} else if len(errs) > 0 && err == nil {
			err = sessionError("temporary session cleanup failed", errors.Join(errs...))
		}
	}()
	return fn(ctx, sess)
}

type TxOption func(*txConfig)
type txConfig struct {
	snapshotCSN uint64
	settings    []query.SettingKV
}

func WithTxSnapshot(csn uint64) TxOption { return func(c *txConfig) { c.snapshotCSN = csn } }
func WithTxSettings(kvs ...query.SettingKV) TxOption {
	cloned := slices.Clone(kvs)
	return func(c *txConfig) { c.settings = append(c.settings, cloned...) }
}

type Tx struct {
	sess   *Session
	closed atomic.Bool
}

func (s *Session) execAdmin(ctx context.Context, op string, stmt ckadmin.Statement) error {
	plan, err := stmt.ToSQL(query.WithTarget(s.CompileTarget()))
	if err != nil {
		return validationError(op, err.Error(), err)
	}
	_, err = s.handle.ExecPlan(ctx, plan)
	return s.maybeRetireOnUncertainError(ctx, err)
}
func (s *Session) BeginTx(ctx context.Context, opts ...TxOption) (*Tx, error) {
	if ctx == nil {
		return nil, validationError("begin_tx", "missing context", nil)
	}
	if s == nil {
		return nil, sessionError("session is closed or retired", nil)
	}
	if !s.Capabilities().Has(CapTransactions) {
		return nil, fmt.Errorf("%w: driver does not advertise CapTransactions", ErrTransactionsUnsupported)
	}
	var cfg txConfig
	applyOpts(&cfg, opts)
	s.mu.Lock()
	if s.closed || s.retired || s.activeTx != nil {
		s.mu.Unlock()
		return nil, sessionError("session is closed, retired, or already has an active transaction", nil)
	}
	tx := &Tx{sess: s}
	s.activeTx = tx
	s.mu.Unlock()
	if err := s.execAdmin(ctx, "begin_tx", ckadmin.BeginTransaction().Settings(cfg.settings...)); err != nil {
		s.clearTx(tx)
		return nil, err
	}
	if cfg.snapshotCSN > 0 {
		if err := tx.SetSnapshot(ctx, cfg.snapshotCSN); err != nil {
			tx.rollbackBg(10 * time.Second)
			return nil, err
		}
	}
	return tx, nil
}
func (s *Session) RunInTx(ctx context.Context, fn func(ctx context.Context, tx *Tx) error, opts ...TxOption) error {
	if fn == nil {
		return validationError("run_in_tx", "missing transaction callback", nil)
	}
	tx, err := s.BeginTx(ctx, opts...)
	if err != nil {
		return err
	}
	defer tx.rollbackBg(10 * time.Second)
	if err = fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
func (s *Session) clearTx(tx *Tx) {
	s.mu.Lock()
	if s.activeTx == tx {
		s.activeTx = nil
	}
	s.mu.Unlock()
}
func (s *Session) maybeRetireOnUncertainError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := AsClickHouseError(err); ok {
		if e.ExecutionState != ExecutionStateRejected && e.ExecutionState != ExecutionStateNotSent {
			s.retire()
		}
		return err
	}
	s.retire()
	if ctx != nil && ctx.Err() != nil {
		return ctxError(ctx, ExecutionStateUnknown, err)
	}
	return NewError(ErrorKindRequestFailed, ExecutionStateUnknown, err.Error(), err)
}
func (tx *Tx) rollbackBg(timeout time.Duration) {
	if !tx.closed.Load() {
		rbCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}
}
func (tx *Tx) checkActive(ctx context.Context) error {
	if tx == nil || tx.sess == nil || tx.closed.Load() {
		return sessionError("transaction is missing or finished", nil)
	}
	return tx.sess.checkUsable(ctx)
}
func txCall[T any](ctx context.Context, tx *Tx, fn func() (T, error)) (zero T, err error) {
	if err = tx.checkActive(ctx); err != nil {
		return zero, err
	}
	v, err := fn()
	return v, tx.sess.maybeRetireOnUncertainError(ctx, err)
}
func txDo(ctx context.Context, tx *Tx, fn func() error) error {
	if err := tx.checkActive(ctx); err != nil {
		return err
	}
	return fn()
}
func (tx *Tx) Capabilities() DriverCap {
	if tx == nil {
		return 0
	}
	return tx.sess.Capabilities()
}
func (tx *Tx) CompileTarget() query.CompileTarget {
	if tx == nil {
		return query.DefaultTarget()
	}
	return tx.sess.CompileTarget()
}
func (tx *Tx) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error) {
	return txCall(ctx, tx, func() (BlockStream, error) { return tx.sess.handle.QueryBlocks(ctx, plan, opts...) })
}
func (tx *Tx) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	return txCall(ctx, tx, func() (ExecSummary, error) { return tx.sess.handle.ExecPlan(ctx, plan, opts...) })
}
func (tx *Tx) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error) {
	return txCall(ctx, tx, func() (ColumnSliceSink, error) { return tx.sess.OpenInsert(ctx, spec, opts...) })
}
func (tx *Tx) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error {
	return txDo(ctx, tx, func() error {
		return tx.sess.maybeRetireOnUncertainError(ctx, tx.sess.InsertJSONEachRowStream(ctx, spec, r, chunkRows, opts...))
	})
}
func (tx *Tx) CreateTemporaryTable(ctx context.Context, tbl TempTableDDLSource, opts ...ExecOption) error {
	return txDo(ctx, tx, func() error { return tx.sess.CreateTemporaryTable(ctx, tbl, opts...) })
}
func (tx *Tx) CreateTemporaryTableRaw(ctx context.Context, name, ddl string, opts ...ExecOption) error {
	return txDo(ctx, tx, func() error { return tx.sess.CreateTemporaryTableRaw(ctx, name, ddl, opts...) })
}
func (tx *Tx) SetSnapshot(ctx context.Context, csn uint64) error {
	return txDo(ctx, tx, func() error {
		return tx.sess.execAdmin(ctx, "set_transaction_snapshot", ckadmin.SetTransactionSnapshot(csn))
	})
}
func (tx *Tx) Commit(ctx context.Context) error   { return tx.finish(ctx, true) }
func (tx *Tx) Rollback(ctx context.Context) error { return tx.finish(ctx, false) }
func condErr(keep bool, err error) error {
	if keep {
		return err
	}
	return nil
}
func (tx *Tx) finish(ctx context.Context, commit bool) error {
	if commit && ctx == nil {
		return validationError("commit", "missing context", nil)
	}
	if tx == nil || tx.sess == nil || tx.closed.Swap(true) {
		return condErr(commit, sessionError("transaction is missing or already finished", nil))
	}
	defer tx.sess.clearTx(tx)
	if ctx = cmp.Or(ctx, context.Background()); tx.sess.checkUsable(ctx) != nil {
		return condErr(commit, NewError(ErrorKindSession, ExecutionStateUnknown, "session closed or retired before commit", nil))
	}
	if commit {
		return tx.sess.execAdmin(ctx, "commit", ckadmin.Commit())
	}
	return tx.sess.execAdmin(ctx, "rollback", ckadmin.Rollback())
}
func ctxError(ctx context.Context, state ExecutionState, cause error) *Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
		return NewError(ErrorKindTimeout, state, "request timed out", cmp.Or(context.Cause(ctx), cause))
	}
	return NewError(ErrorKindAborted, state, "request canceled", cmp.Or(context.Cause(ctx), cause))
}

type SessionQueue struct {
	mu      sync.Mutex
	entries map[string]*sessionSlot
}
type sessionSlot struct {
	active  int
	waiters []*sessionWaiter
}
type sessionWaiter struct {
	ready   chan struct{}
	ctx     context.Context
	granted bool
}

func (q *SessionQueue) release(id string, s *sessionSlot) {
	q.mu.Lock()
	defer q.mu.Unlock()
	s.active--
	for len(s.waiters) > 0 {
		w := s.waiters[0]
		s.waiters[0], s.waiters = nil, s.waiters[1:]
		if w.ctx.Err() == nil {
			s.active++
			w.granted = true
			close(w.ready)
			return
		}
	}
	if s.active == 0 {
		delete(q.entries, id)
	}
}
func (q *SessionQueue) Acquire(ctx context.Context, id string, capacity int) (func(), error) {
	if ctx == nil {
		return nil, validationError("session_queue", "missing context", nil)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if id == "" {
		return func() {}, nil
	}
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[string]*sessionSlot)
	}
	s := q.entries[id]
	if s == nil {
		s = &sessionSlot{}
		q.entries[id] = s
	}
	rel := sync.OnceFunc(func() { q.release(id, s) })
	if s.active < max(capacity, 1) && len(s.waiters) == 0 {
		s.active++
		q.mu.Unlock()
		return rel, nil
	}
	w := &sessionWaiter{ready: make(chan struct{}), ctx: ctx}
	s.waiters = append(s.waiters, w)
	q.mu.Unlock()
	select {
	case <-w.ready:
		if ctx.Err() == nil {
			return rel, nil
		}
	case <-ctx.Done():
		q.mu.Lock()
		if idx := slices.Index(s.waiters, w); idx >= 0 {
			s.waiters = slices.Delete(s.waiters, idx, idx+1)
		}
		if s.active == 0 && len(s.waiters) == 0 {
			delete(q.entries, id)
		}
		granted := w.granted
		q.mu.Unlock()
		if !granted {
			return nil, ctx.Err()
		}
	}
	rel()
	return nil, ctx.Err()
}
