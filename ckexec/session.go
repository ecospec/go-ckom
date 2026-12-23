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
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

// CreateSessionID generates a valid, unique ClickHouse session identifier.
func CreateSessionID() string {
	return "ckom_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "_")
}

// SessionConfig holds resolved configuration passed to SessionExecutor.OpenSession.
type SessionConfig struct {
	ID             string
	Timeout        int // ClickHouse session_timeout in seconds
	Check          bool
	Settings       []query.SettingKV
	CleanupTimeout time.Duration
	OnCleanupError func([]error, string)
}

// SessionOption configures RunInSession.
type SessionOption func(*SessionConfig)

// WithSessionID sets an explicit ClickHouse session_id.
func WithSessionID(id string) SessionOption {
	return func(c *SessionConfig) { c.ID = id }
}

// WithSessionTimeout sets the ClickHouse session_timeout in seconds.
func WithSessionTimeout(seconds int) SessionOption {
	return func(c *SessionConfig) { c.Timeout = seconds }
}

// WithSessionCheck enables ClickHouse session_check=1 (requires explicit WithSessionID).
func WithSessionCheck(check bool) SessionOption {
	return func(c *SessionConfig) { c.Check = check }
}

// WithSessionSettings attaches default ClickHouse settings to all operations in the session.
func WithSessionSettings(kvs ...query.SettingKV) SessionOption {
	cloned := slices.Clone(kvs)
	return func(c *SessionConfig) { c.Settings = append(c.Settings, cloned...) }
}

// WithSessionCleanupTimeout sets the independent deadline for LIFO temp-table cleanup on exit.
func WithSessionCleanupTimeout(d time.Duration) SessionOption {
	return func(c *SessionConfig) { c.CleanupTimeout = d }
}

// WithSessionOnCleanupError registers a hook invoked if LIFO temp-table cleanup encounters errors.
func WithSessionOnCleanupError(fn func(errs []error, sessionID string)) SessionOption {
	return func(c *SessionConfig) { c.OnCleanupError = fn }
}

type cleanupContextKey struct{}

// Session represents a pinned ClickHouse session scope (physical TCP lease or pinned HTTP
// endpoint + session_id + FIFO queue) supporting LIFO temporary table cleanup and
// ClickHouse explicit transactions (BeginTx / RunInTx).
type Session struct {
	id             string
	parent         *Session
	root           SessionExecutor
	handle         SessionHandle
	cleanupTimeout time.Duration

	mu         sync.Mutex
	closed     bool
	retired    bool
	activeTx   *Tx
	tables     []string
	registered map[string]struct{}
}

var (
	_ Executor           = (*Session)(nil)
	_ BatchExecutor      = (*Session)(nil)
	_ JSONStreamExecutor = (*Session)(nil)
	_ SessionExecutor    = (*Session)(nil)
)

// ID returns the session's ClickHouse session_id.
func (s *Session) ID() string {
	if s == nil {
		return ""
	}
	return s.id
}

func (s *Session) usable(ctx context.Context) bool {
	if s == nil || ctx == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return false
	}
	return !s.closed || ctx.Value(cleanupContextKey{}) == s
}

func (s *Session) retireLocked() error {
	s.retired = true
	if s.handle != nil {
		return s.handle.Retire()
	}
	return nil
}

// Capabilities forwards the underlying pinned SessionHandle's capabilities.
func (s *Session) Capabilities() DriverCap {
	if s == nil || s.handle == nil {
		return 0
	}
	return s.handle.Capabilities()
}

// CompileTarget forwards the underlying pinned SessionHandle's CompileTarget.
func (s *Session) CompileTarget() query.CompileTarget {
	if s == nil || s.handle == nil {
		return query.DefaultTarget()
	}
	return s.handle.CompileTarget()
}

// QueryBlocks executes plan on this pinned session.
func (s *Session) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error) {
	if !s.usable(ctx) {
		return nil, sessionError("session is closed or retired", nil)
	}
	return s.handle.QueryBlocks(ctx, plan, opts...)
}

// ExecPlan executes a command/DDL/admin plan on this pinned session.
func (s *Session) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	if !s.usable(ctx) {
		return ExecSummary{}, sessionError("session is closed or retired", nil)
	}
	return s.handle.ExecPlan(ctx, plan, opts...)
}

// OpenInsert opens a columnar batch sink on this pinned session when supported by the driver.
func (s *Session) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error) {
	if !s.usable(ctx) {
		return nil, sessionError("session is closed or retired", nil)
	}
	bx, ok := s.handle.(BatchExecutor)
	if !ok {
		return nil, fmt.Errorf("%w: session handle does not support columnar batch inserts", ErrMissingCapability)
	}
	return bx.OpenInsert(ctx, spec, opts...)
}

// InsertJSONEachRowStream streams newline-delimited JSONEachRow records into this pinned session.
func (s *Session) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error {
	if !s.usable(ctx) {
		return sessionError("session is closed or retired", nil)
	}
	je, ok := s.handle.(JSONStreamExecutor)
	if !ok {
		return fmt.Errorf("%w: session handle does not support JSONEachRow streaming", ErrMissingCapability)
	}
	return je.InsertJSONEachRowStream(ctx, spec, r, chunkRows, opts...)
}

// OpenSession allows opening a nested child session on the root SessionExecutor.
func (s *Session) OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error) {
	if !s.usable(ctx) {
		return nil, sessionError("session is closed or retired", nil)
	}
	if s.root == nil {
		return nil, sessionError("missing root session executor", nil)
	}
	return s.root.OpenSession(ctx, cfg)
}

// RegisterTempTable registers an already-created temporary table name for LIFO cleanup on session exit.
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
	if s.registered == nil {
		s.registered = make(map[string]struct{})
	}
	if _, exists := s.registered[name]; !exists {
		s.registered[name] = struct{}{}
		s.tables = append(s.tables, name)
	}
	return nil
}

// TempTableDDLSource is satisfied by any schema.Table[Self, C] struct.
type TempTableDDLSource interface {
	TableMetaInfo() schema.TableInfo
	CreateTemporaryDDL(ifNotExists ...bool) (string, error)
}

// CreateTemporaryTable compiles CREATE TEMPORARY TABLE DDL from tbl, registers it for
// LIFO cleanup, and executes it on this pinned session.
func (s *Session) CreateTemporaryTable(ctx context.Context, tbl TempTableDDLSource, opts ...ExecOption) error {
	if ctx == nil {
		return validationError("create_temporary_table", "missing context", nil)
	}
	if s == nil {
		return sessionError("missing session", nil)
	}
	if tbl == nil {
		return validationError("create_temporary_table", "nil temporary table schema", nil)
	}
	info := tbl.TableMetaInfo()
	if info.Err != nil {
		return validationError("create_temporary_table", info.Err.Error(), info.Err)
	}
	ddl, err := tbl.CreateTemporaryDDL()
	if err != nil {
		return validationError("create_temporary_table", err.Error(), err)
	}
	return s.CreateTemporaryTableRaw(ctx, info.Name, ddl, opts...)
}

// CreateTemporaryTableRaw registers name for LIFO cleanup before executing ddl on this session.
func (s *Session) CreateTemporaryTableRaw(ctx context.Context, name, ddl string, opts ...ExecOption) error {
	if ctx == nil {
		return validationError("create_temporary_table", "missing context", nil)
	}
	if s == nil {
		return sessionError("missing session", nil)
	}
	stmt, err := sqllex.ValidateSingleStatement(ddl)
	if err != nil {
		return validationError("create_temporary_table", err.Error(), err)
	}
	if err := s.RegisterTempTable(name); err != nil {
		return err
	}
	_, err = s.ExecPlan(ctx, query.CompiledPlan{Statement: stmt}, opts...)
	return err
}

func (s *Session) cleanup() []error {
	s.mu.Lock()
	s.closed = true
	tables := s.tables
	s.tables, s.registered = nil, nil
	retired := s.retired
	s.mu.Unlock()

	var errs []error
	if len(tables) > 0 && !retired {
		timeout := cmp.Or(s.cleanupTimeout, 30*time.Second)
		cleanupCtx, cancel := context.WithTimeout(context.WithValue(context.Background(), cleanupContextKey{}, s), timeout)
		defer cancel()

		for i := len(tables) - 1; i >= 0; i-- {
			quoted, err := sqllex.QuoteBacktick(tables[i])
			if err != nil {
				errs = append(errs, err)
				continue
			}
			stmt := "DROP TEMPORARY TABLE IF EXISTS " + quoted
			if _, err := s.handle.ExecPlan(cleanupCtx, query.CompiledPlan{Statement: stmt}); err != nil {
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

// RunInSession pins a ClickHouse session on drv, invokes fn, and guarantees LIFO cleanup of
// all registered temporary tables under an independent deadline while preserving the primary error.
func RunInSession[T any](ctx context.Context, drv Executor, fn func(ctx context.Context, s *Session) (T, error), opts ...SessionOption) (result T, err error) {
	if ctx == nil {
		return result, validationError("session", "missing context", nil)
	}
	if drv == nil || fn == nil {
		return result, sessionError("session requires a driver and callback", nil)
	}
	if err := ctx.Err(); err != nil {
		return result, ctxError(ctx, ExecutionStateNotSent, err)
	}

	var parent *Session
	var root SessionExecutor
	if ps, ok := drv.(*Session); ok {
		if !ps.usable(ctx) {
			return result, sessionError("parent session is closed", nil)
		}
		parent = ps
		root = ps.root
	} else {
		se, ok := drv.(SessionExecutor)
		if !ok || !drv.Capabilities().Has(CapSessions) {
			return result, fmt.Errorf("%w: driver does not support pinned sessions", ErrMissingCapability)
		}
		root = se
	}

	var cfg SessionConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.Timeout < 0 || cfg.CleanupTimeout < 0 || (cfg.Check && (cfg.ID == "" || parent != nil)) {
		return result, sessionError("invalid session check or timeout", nil)
	}
	if err := query.ValidateSettings(cfg.Settings); err != nil {
		return result, validationError("session", err.Error(), err)
	}
	id := cmp.Or(cfg.ID, CreateSessionID())
	if err := sqllex.ValidateSessionID(id); err != nil {
		return result, sessionError("invalid session ID", err)
	}
	for p := parent; p != nil; p = p.parent {
		if id == p.id {
			return result, sessionError("nested session reuses an ancestor session ID", nil)
		}
	}
	cfg.ID = id

	handle, err := root.OpenSession(ctx, cfg)
	if err != nil {
		return result, err
	}
	sess := &Session{
		id:             cmp.Or(handle.SessionID(), id),
		parent:         parent,
		root:           root,
		handle:         handle,
		cleanupTimeout: cfg.CleanupTimeout,
	}

	defer func() {
		// If a transaction was left dangling on return/panic, roll back & retire if needed.
		sess.mu.Lock()
		danglingTx := sess.activeTx
		sess.mu.Unlock()
		if danglingTx != nil {
			rbCtx, rbCancel := context.WithTimeout(context.Background(), cmp.Or(cfg.CleanupTimeout, 10*time.Second))
			_ = danglingTx.Rollback(rbCtx)
			rbCancel()
		}

		errs := sess.cleanup()
		if len(errs) == 0 {
			return
		}
		if cfg.OnCleanupError != nil {
			func() {
				defer func() { _ = recover() }()
				cfg.OnCleanupError(errs, sess.id)
			}()
		} else if err == nil {
			err = sessionError("temporary session cleanup failed", errors.Join(errs...))
		}
	}()

	return fn(ctx, sess)
}

// TxOption configures BeginTx / RunInTx.
type TxOption func(*txConfig)

type txConfig struct {
	snapshotCSN uint64
	settings    []query.SettingKV
}

// WithTxSnapshot runs `SET TRANSACTION SNAPSHOT <csn>` right after `BEGIN TRANSACTION`.
func WithTxSnapshot(csn uint64) TxOption {
	return func(c *txConfig) { c.snapshotCSN = csn }
}

// WithTxSettings attaches settings to the `BEGIN TRANSACTION` statement.
func WithTxSettings(kvs ...query.SettingKV) TxOption {
	cloned := slices.Clone(kvs)
	return func(c *txConfig) { c.settings = append(c.settings, cloned...) }
}

// Tx represents an explicit ClickHouse transaction strictly scoped to a pinned *Session.
// ClickHouse transactions are experimental and engine-constrained; Tx faithfully propagates
// ClickHouse server errors and retires the physical lease on mid-flight cancel/disconnect.
type Tx struct {
	sess *Session

	mu     sync.Mutex
	closed bool
}

var (
	_ Executor           = (*Tx)(nil)
	_ BatchExecutor      = (*Tx)(nil)
	_ JSONStreamExecutor = (*Tx)(nil)
)

// BeginTx begins an explicit ClickHouse transaction on this pinned Session.
func (s *Session) BeginTx(ctx context.Context, opts ...TxOption) (*Tx, error) {
	if ctx == nil {
		return nil, validationError("begin_tx", "missing context", nil)
	}
	if !s.usable(ctx) {
		return nil, sessionError("session is closed or retired", nil)
	}
	if !s.Capabilities().Has(CapTransactions) {
		return nil, fmt.Errorf("%w: driver does not advertise CapTransactions", ErrTransactionsUnsupported)
	}
	var cfg txConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	s.mu.Lock()
	if s.closed || s.retired {
		s.mu.Unlock()
		return nil, sessionError("session is closed or retired", nil)
	}
	if s.activeTx != nil {
		s.mu.Unlock()
		return nil, sessionError("session already has an active transaction", nil)
	}
	tx := &Tx{sess: s}
	s.activeTx = tx
	s.mu.Unlock()

	beginStmt := ckadmin.BeginTransaction()
	if len(cfg.settings) > 0 {
		beginStmt = beginStmt.Settings(cfg.settings...)
	}
	plan, err := beginStmt.ToSQL(query.WithTarget(s.CompileTarget()))
	if err != nil {
		s.clearTx(tx)
		return nil, validationError("begin_tx", err.Error(), err)
	}
	if _, err := s.handle.ExecPlan(ctx, plan); err != nil {
		s.clearTx(tx)
		return nil, s.maybeRetireOnUncertainError(ctx, err)
	}
	if cfg.snapshotCSN > 0 {
		if err := tx.SetSnapshot(ctx, cfg.snapshotCSN); err != nil {
			rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = tx.Rollback(rbCtx)
			cancel()
			return nil, err
		}
	}
	return tx, nil
}

// RunInTx runs fn inside an explicit ClickHouse transaction scoped to this pinned Session.
// It automatically rolls back on error or panic, and commits when fn returns nil.
func (s *Session) RunInTx(ctx context.Context, fn func(ctx context.Context, tx *Tx) error, opts ...TxOption) (err error) {
	if fn == nil {
		return validationError("run_in_tx", "missing transaction callback", nil)
	}
	tx, err := s.BeginTx(ctx, opts...)
	if err != nil {
		return err
	}
	panicked := true
	defer func() {
		if panicked {
			rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = tx.Rollback(rbCtx)
			cancel()
			return
		}
		if err != nil {
			rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = tx.Rollback(rbCtx)
			cancel()
		}
	}()
	err = fn(ctx, tx)
	panicked = false
	if err != nil {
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
		if e.ExecutionState == ExecutionStateRejected || e.ExecutionState == ExecutionStateNotSent {
			return err
		}
		// ExecutionStateUnknown, timeout, abort, or disconnect mid-transaction: retire physical lease.
		s.mu.Lock()
		_ = s.retireLocked()
		s.mu.Unlock()
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		s.mu.Lock()
		_ = s.retireLocked()
		s.mu.Unlock()
		return ctxError(ctx, ExecutionStateUnknown, err)
	}
	// Unknown non-ckexec error mid-flight (e.g. broken pipe / EOF): mark unknown and retire.
	s.mu.Lock()
	_ = s.retireLocked()
	s.mu.Unlock()
	return NewError(ErrorKindRequestFailed, ExecutionStateUnknown, err.Error(), err)
}

func (tx *Tx) checkActive(ctx context.Context) error {
	if tx == nil || tx.sess == nil {
		return sessionError("missing transaction", nil)
	}
	tx.mu.Lock()
	closed := tx.closed
	tx.mu.Unlock()
	if closed {
		return sessionError("transaction is already finished", nil)
	}
	if !tx.sess.usable(ctx) {
		return sessionError("transaction session is closed or retired", nil)
	}
	return nil
}

// Capabilities forwards the parent Session's capabilities.
func (tx *Tx) Capabilities() DriverCap {
	if tx == nil || tx.sess == nil {
		return 0
	}
	return tx.sess.Capabilities()
}

// CompileTarget forwards the parent Session's CompileTarget.
func (tx *Tx) CompileTarget() query.CompileTarget {
	if tx == nil || tx.sess == nil {
		return query.DefaultTarget()
	}
	return tx.sess.CompileTarget()
}

// QueryBlocks executes a read query inside the transaction on the pinned session.
func (tx *Tx) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error) {
	if err := tx.checkActive(ctx); err != nil {
		return nil, err
	}
	stream, err := tx.sess.handle.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		return nil, tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return stream, nil
}

// ExecPlan executes a statement inside the transaction on the pinned session.
func (tx *Tx) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	if err := tx.checkActive(ctx); err != nil {
		return ExecSummary{}, err
	}
	sum, err := tx.sess.handle.ExecPlan(ctx, plan, opts...)
	if err != nil {
		return ExecSummary{}, tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return sum, nil
}

// OpenInsert opens a columnar InsertBlock sink inside the transaction on the pinned session.
func (tx *Tx) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error) {
	if err := tx.checkActive(ctx); err != nil {
		return nil, err
	}
	sink, err := tx.sess.OpenInsert(ctx, spec, opts...)
	if err != nil {
		return nil, tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return sink, nil
}

// InsertJSONEachRowStream streams newline-delimited JSONEachRow records inside the transaction on the pinned session.
func (tx *Tx) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error {
	if err := tx.checkActive(ctx); err != nil {
		return err
	}
	if err := tx.sess.InsertJSONEachRowStream(ctx, spec, r, chunkRows, opts...); err != nil {
		return tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return nil
}

// CreateTemporaryTable creates and registers a temporary table on the owning pinned Session.
func (tx *Tx) CreateTemporaryTable(ctx context.Context, tbl TempTableDDLSource, opts ...ExecOption) error {
	if err := tx.checkActive(ctx); err != nil {
		return err
	}
	return tx.sess.CreateTemporaryTable(ctx, tbl, opts...)
}

// CreateTemporaryTableRaw creates and registers a raw temporary table on the owning pinned Session.
func (tx *Tx) CreateTemporaryTableRaw(ctx context.Context, name, ddl string, opts ...ExecOption) error {
	if err := tx.checkActive(ctx); err != nil {
		return err
	}
	return tx.sess.CreateTemporaryTableRaw(ctx, name, ddl, opts...)
}

// SetSnapshot executes `SET TRANSACTION SNAPSHOT <csn>` inside the active transaction.
func (tx *Tx) SetSnapshot(ctx context.Context, csn uint64) error {
	if err := tx.checkActive(ctx); err != nil {
		return err
	}
	plan, err := ckadmin.SetTransactionSnapshot(csn).ToSQL(query.WithTarget(tx.sess.CompileTarget()))
	if err != nil {
		return validationError("set_transaction_snapshot", err.Error(), err)
	}
	_, err = tx.sess.handle.ExecPlan(ctx, plan)
	if err != nil {
		return tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return nil
}

// Commit commits the ClickHouse transaction. If ctx cancels or connection drops mid-commit,
// the error carries ExecutionStateUnknown and the physical lease is retired.
func (tx *Tx) Commit(ctx context.Context) error {
	if ctx == nil {
		return validationError("commit", "missing context", nil)
	}
	if tx == nil || tx.sess == nil {
		return sessionError("missing transaction", nil)
	}
	tx.mu.Lock()
	if tx.closed {
		tx.mu.Unlock()
		return sessionError("transaction is already finished", nil)
	}
	tx.closed = true
	tx.mu.Unlock()
	defer tx.sess.clearTx(tx)

	if !tx.sess.usable(ctx) {
		return NewError(ErrorKindSession, ExecutionStateUnknown, "session closed or retired before commit", nil)
	}
	plan, err := ckadmin.Commit().ToSQL(query.WithTarget(tx.sess.CompileTarget()))
	if err != nil {
		return validationError("commit", err.Error(), err)
	}
	if _, err := tx.sess.handle.ExecPlan(ctx, plan); err != nil {
		return tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return nil
}

// Rollback rolls back the ClickHouse transaction. Idempotent after Commit/Rollback.
func (tx *Tx) Rollback(ctx context.Context) error {
	if tx == nil || tx.sess == nil {
		return nil
	}
	tx.mu.Lock()
	if tx.closed {
		tx.mu.Unlock()
		return nil
	}
	tx.closed = true
	tx.mu.Unlock()
	defer tx.sess.clearTx(tx)

	if ctx == nil {
		ctx = context.Background()
	}
	if !tx.sess.usable(ctx) {
		return nil
	}
	plan, err := ckadmin.Rollback().ToSQL(query.WithTarget(tx.sess.CompileTarget()))
	if err != nil {
		return validationError("rollback", err.Error(), err)
	}
	if _, err := tx.sess.handle.ExecPlan(ctx, plan); err != nil {
		return tx.sess.maybeRetireOnUncertainError(ctx, err)
	}
	return nil
}

func ctxError(ctx context.Context, state ExecutionState, cause error) *Error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
		return NewError(ErrorKindTimeout, state, "request timed out", cmp.Or(context.Cause(ctx), cause))
	}
	return NewError(ErrorKindAborted, state, "request canceled", cmp.Or(context.Cause(ctx), cause))
}

// SessionQueue enforces FIFO per-session concurrency limits with O(1) doubly-linked-list
// waiter cancellation. Shared cleanly by HTTP and Native session drivers.
type SessionQueue struct {
	mu      sync.Mutex
	entries map[string]*sessionSlot
}

type sessionSlot struct {
	active     int
	head, tail *sessionWaiter
}

type sessionWaiter struct {
	prev, next *sessionWaiter
	ready      chan struct{}
	ctx        context.Context
}

func (s *sessionSlot) unlink(w *sessionWaiter) {
	if w.prev == nil {
		s.head = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		s.tail = w.prev
	} else {
		w.next.prev = w.prev
	}
	w.prev, w.next, w.ctx = nil, nil, nil
}

// Acquire acquires one concurrency slot for session id (up to capacity), blocking in strict
// FIFO order and unlinking in O(1) if ctx cancels while queued.
func (q *SessionQueue) Acquire(ctx context.Context, id string, capacity int) (func(), error) {
	if ctx == nil {
		return nil, validationError("session_queue", "missing context", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == "" {
		return func() {}, nil
	}
	if capacity <= 0 {
		capacity = 1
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
	release := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		s.active--
		for w := s.head; w != nil; w = s.head {
			cancelled := w.ctx.Err() != nil
			s.unlink(w)
			if !cancelled {
				s.active++
				close(w.ready)
				break
			}
		}
		if s.active == 0 && s.head == nil {
			delete(q.entries, id)
		}
	}
	if s.active < capacity && s.head == nil {
		s.active++
		q.mu.Unlock()
		return sync.OnceFunc(release), nil
	}
	w := &sessionWaiter{ready: make(chan struct{}), ctx: ctx, prev: s.tail}
	if s.tail == nil {
		s.head = w
	} else {
		s.tail.next = w
	}
	s.tail = w
	q.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return sync.OnceFunc(release), nil
	case <-ctx.Done():
		q.mu.Lock()
		if w.ctx != nil {
			s.unlink(w)
		}
		if s.active == 0 && s.head == nil {
			delete(q.entries, id)
		}
		q.mu.Unlock()
		select {
		case <-w.ready:
			release()
		default:
		}
		return nil, ctx.Err()
	}
}
