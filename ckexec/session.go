package ckexec

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func CreateSessionID() string { return "ckom_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "_") }

type (
	SessionConfig struct {
		ID       string
		Settings []query.SettingKV
	}
	SessionOption      func(*SessionConfig)
	cleanupContextKey  struct{}
	TempTableDDLSource interface {
		TableMetaInfo() schema.TableInfo
		CreateTemporaryDDL(ifNotExists ...bool) (string, error)
	}
	tempTableEntry struct {
		name     string
		dropPlan query.CompiledPlan
	}
	Session struct {
		id              string
		parent          *Session
		root            SessionExecutor
		handle          SessionHandle
		mu              sync.Mutex
		closed, retired bool
		activeTx        *Tx
		tables          []tempTableEntry
	}
	Tx struct {
		sess   *Session
		closed atomic.Bool
	}
)

func WithSessionID(id string) SessionOption { return func(c *SessionConfig) { c.ID = id } }
func (s *Session) ID() string               { return s.id }
func (s *Session) Capabilities() DriverCap  { return s.handle.Capabilities() }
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
		return nil, fmt.Errorf("%w: session handle lacks batch inserts", ErrMissingCapability)
	})
}
func (s *Session) OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error) {
	return sessCall(ctx, s, func() (SessionHandle, error) { return s.root.OpenSession(ctx, cfg) })
}
func (s *Session) CreateTemporaryTable(ctx context.Context, tbl TempTableDDLSource, opts ...ExecOption) error {
	if ctx == nil || tbl == nil {
		return validationError("create_temporary_table", "missing context or table", nil)
	}
	createPlan, dropPlan, err := ckadmin.CompileTempTablePlans(tbl)
	if err != nil {
		return validationError("create_temporary_table", err.Error(), err)
	}
	name := tbl.TableMetaInfo().Name
	s.mu.Lock()
	closed := s.closed || s.retired
	if !closed && !slices.ContainsFunc(s.tables, func(e tempTableEntry) bool { return e.name == name }) {
		s.tables = append(s.tables, tempTableEntry{name: name, dropPlan: dropPlan})
	}
	s.mu.Unlock()
	if closed {
		return sessionError("session is closed", nil)
	}
	_, err = s.ExecPlan(ctx, createPlan, opts...)
	return err
}
func (s *Session) cleanup() (errs []error) {
	s.mu.Lock()
	tables, retired, tx := s.tables, s.retired, s.activeTx
	s.closed, s.tables = true, nil
	s.mu.Unlock()
	if tx != nil {
		tx.rollbackBg()
	}
	if len(tables) > 0 && !retired {
		cleanupCtx, cancel := context.WithTimeout(context.WithValue(context.Background(), cleanupContextKey{}, s), 30*time.Second)
		defer cancel()
		for i := len(tables) - 1; i >= 0; i-- {
			if _, err := s.handle.ExecPlan(cleanupCtx, tables[i].dropPlan); err != nil {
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

// RunInSession pins a dedicated session/connection on a SessionExecutor
// (ckexec/chgo or ckexec/clickhousev2), executes fn, and drops any temporary
// tables created via Session.CreateTemporaryTable in LIFO order on exit.
func RunInSession[T any](ctx context.Context, drv Executor, fn func(ctx context.Context, s *Session) (T, error), opts ...SessionOption) (result T, err error) {
	if ctx == nil || drv == nil || fn == nil {
		return result, validationError("session", "missing context, driver, or callback", nil)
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
		return result, fmt.Errorf("%w: driver does not support sessions", ErrMissingCapability)
	}
	var cfg SessionConfig
	applyOpts(&cfg, opts)
	cfg.ID = cmp.Or(cfg.ID, CreateSessionID())
	if err := query.ValidateName("session_id", cfg.ID); err != nil {
		return result, sessionError("invalid session ID", err)
	}
	for p := parent; p != nil; p = p.parent {
		if cfg.ID == p.id {
			return result, sessionError("nested session reuses ancestor ID", nil)
		}
	}
	handle, err := root.OpenSession(ctx, cfg)
	if err != nil {
		return result, err
	}
	sess := &Session{id: cmp.Or(handle.SessionID(), cfg.ID), parent: parent, root: root, handle: handle}
	defer func() {
		if errs := sess.cleanup(); len(errs) > 0 && err == nil {
			err = sessionError("temporary session cleanup failed", errors.Join(errs...))
		}
	}()
	return fn(ctx, sess)
}

func (s *Session) execAdmin(ctx context.Context, op string, stmt ckadmin.Statement) error {
	plan, err := stmt.ToSQL(query.WithTarget(s.CompileTarget()))
	if err != nil {
		return validationError(op, err.Error(), err)
	}
	_, err = s.handle.ExecPlan(ctx, plan)
	return s.maybeRetireOnUncertainError(ctx, err)
}
func (s *Session) BeginTx(ctx context.Context) (*Tx, error) {
	if ctx == nil || s == nil {
		return nil, validationError("begin_tx", "missing context or session", nil)
	}
	if !s.Capabilities().Has(CapTransactions) {
		return nil, fmt.Errorf("%w: driver lacks CapTransactions", ErrTransactionsUnsupported)
	}
	s.mu.Lock()
	if s.closed || s.retired || s.activeTx != nil {
		s.mu.Unlock()
		return nil, sessionError("session unavailable or transaction already active", nil)
	}
	tx := &Tx{sess: s}
	s.activeTx = tx
	s.mu.Unlock()
	if err := s.execAdmin(ctx, "begin_tx", ckadmin.BeginTransaction()); err != nil {
		s.clearTx(tx)
		return nil, err
	}
	return tx, nil
}
func (s *Session) RunInTx(ctx context.Context, fn func(ctx context.Context, tx *Tx) error) error {
	if fn == nil {
		return validationError("run_in_tx", "missing callback", nil)
	}
	tx, err := s.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer tx.rollbackBg()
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
func (tx *Tx) rollbackBg() {
	if !tx.closed.Load() {
		rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = tx.Rollback(rbCtx)
	}
}
func txCall[T any](ctx context.Context, tx *Tx, fn func() (T, error)) (zero T, err error) {
	if tx == nil || tx.sess == nil || tx.closed.Load() {
		return zero, sessionError("transaction is missing or finished", nil)
	}
	if err = tx.sess.checkUsable(ctx); err != nil {
		return zero, err
	}
	v, err := fn()
	return v, tx.sess.maybeRetireOnUncertainError(ctx, err)
}

// txWriteOpts disables ClickHouse 26+ server-default async_insert on transactional
// writes so statements neither fail with NOT_IMPLEMENTED (Code 48) nor escape
// ROLLBACK via background AsyncInsertFlush queues.
func txWriteOpts(opts []ExecOption) []ExecOption {
	out := make([]ExecOption, 0, 1+len(opts))
	out = append(out, WithSettings(query.Setting("async_insert", 0)))
	return append(out, opts...)
}
func (tx *Tx) Capabilities() DriverCap            { return tx.sess.Capabilities() }
func (tx *Tx) CompileTarget() query.CompileTarget { return tx.sess.CompileTarget() }
func (tx *Tx) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error) {
	return txCall(ctx, tx, func() (BlockStream, error) { return tx.sess.handle.QueryBlocks(ctx, plan, opts...) })
}
func (tx *Tx) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	return txCall(ctx, tx, func() (ExecSummary, error) { return tx.sess.handle.ExecPlan(ctx, plan, txWriteOpts(opts)...) })
}
func (tx *Tx) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error) {
	return txCall(ctx, tx, func() (ColumnSliceSink, error) { return tx.sess.OpenInsert(ctx, spec, txWriteOpts(opts)...) })
}
func (tx *Tx) Commit(ctx context.Context) error   { return tx.finish(ctx, true) }
func (tx *Tx) Rollback(ctx context.Context) error { return tx.finish(ctx, false) }
func (tx *Tx) finish(ctx context.Context, commit bool) error {
	if tx == nil || tx.sess == nil || tx.closed.Swap(true) {
		if commit {
			return sessionError("transaction already finished", nil)
		}
		return nil
	}
	defer tx.sess.clearTx(tx)
	if ctx = cmp.Or(ctx, context.Background()); tx.sess.checkUsable(ctx) != nil {
		if commit {
			return NewError(ErrorKindSession, ExecutionStateUnknown, "session unavailable before commit", nil)
		}
		return nil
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
