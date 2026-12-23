package stdsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/sqlscan"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

// DriverOption configures OpenDB and NewConnector.
type DriverOption func(*driverOptions)

type driverOptions struct {
	execOpts     []ckexec.ExecOption
	closeExec    bool
	strictUInt64 bool
	sessionTx    bool
}

// WithExecOptions supplies default ckexec.ExecOptions applied to queries and commands.
func WithExecOptions(opts ...ckexec.ExecOption) DriverOption {
	cloned := slices.Clone(opts)
	return func(o *driverOptions) { o.execOpts = append(o.execOpts, cloned...) }
}

// WithCloseExecutor controls whether Connector.Close closes the underlying Executor (if io.Closer).
func WithCloseExecutor(closeExec bool) DriverOption {
	return func(o *driverOptions) { o.closeExec = closeExec }
}

// WithUInt64OverflowError makes UInt64 values > math.MaxInt64 fail instead of returning base-10 text.
func WithUInt64OverflowError(reject bool) DriverOption {
	return func(o *driverOptions) { o.strictUInt64 = reject }
}

// WithSessionTransactions opts in to ClickHouse explicit session transactions
// (BEGIN TRANSACTION / COMMIT / ROLLBACK over a pinned SessionHandle) for db.BeginTx,
// instead of the default ClickHouse Native insert-batch BeginTx contract.
func WithSessionTransactions() DriverOption {
	return func(o *driverOptions) { o.sessionTx = true }
}

// NewConnector adapts any ckexec.Executor to a database/sql/driver.Connector.
func NewConnector(drv ckexec.Executor, opts ...DriverOption) (driver.Connector, error) {
	if drv == nil {
		return nil, ErrNilExecutor
	}
	var o driverOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &connector{drv: drv, opts: o}, nil
}

// OpenDB wraps any ckexec.Executor in a standard *sql.DB connection pool.
func OpenDB(drv ckexec.Executor, opts ...DriverOption) (*sql.DB, error) {
	c, err := NewConnector(drv, opts...)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

type noopDriver struct{}

func (noopDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stdsql: use stdsql.OpenDB or stdsql.NewConnector with a ckexec.Executor")
}

type connector struct {
	drv  ckexec.Executor
	opts driverOptions

	mu     sync.Mutex
	active int
	closed bool
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx == nil {
		return nil, errors.New("stdsql: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	c.active++
	return &sqlConn{connector: c, closeResource: c.release}, nil
}

func (c *connector) Driver() driver.Driver { return noopDriver{} }

func (c *connector) Close() error {
	c.mu.Lock()
	c.closed = true
	shouldClose := c.opts.closeExec && c.active == 0
	c.mu.Unlock()
	if shouldClose {
		if cl, ok := c.drv.(io.Closer); ok {
			return cl.Close()
		}
	}
	return nil
}

func (c *connector) release() error {
	c.mu.Lock()
	c.active--
	shouldClose := c.opts.closeExec && c.closed && c.active == 0
	c.mu.Unlock()
	if shouldClose {
		if cl, ok := c.drv.(io.Closer); ok {
			return cl.Close()
		}
	}
	return nil
}

type sqlConn struct {
	connector     *connector
	closeResource func() error
	closed        atomic.Bool
	broken        atomic.Bool

	txMu      sync.Mutex
	batchTx   *driverBatchTx
	sessionTx *driverSessionTx
}

func (c *sqlConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.txMu.Lock()
	var err error
	if c.batchTx != nil {
		err = c.batchTx.finishLocked(false)
	}
	if c.sessionTx != nil {
		err = errors.Join(err, c.sessionTx.finishLocked(false))
	}
	c.txMu.Unlock()
	return errors.Join(err, c.closeResource())
}

func (c *sqlConn) IsValid() bool { return !c.closed.Load() && !c.broken.Load() }

func (c *sqlConn) ResetSession(ctx context.Context) error {
	if ctx == nil {
		return errors.New("stdsql: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return nil
}

func (c *sqlConn) CheckNamedValue(nv *driver.NamedValue) error { return checkNamedValue(nv) }

func (c *sqlConn) Ping(ctx context.Context) error {
	if err := c.ResetSession(ctx); err != nil {
		return err
	}
	if p, ok := c.connector.drv.(interface{ Ping(context.Context) error }); ok {
		return c.operationError(ctx, p.Ping(ctx))
	}
	_, err := c.connector.drv.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"}, c.connector.opts.execOpts...)
	return c.operationError(ctx, err)
}

func (c *sqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *sqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	if opts.ReadOnly || opts.Isolation != 0 || c.batchTx != nil || c.sessionTx != nil {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	if c.connector.opts.sessionTx {
		se, ok := c.connector.drv.(ckexec.SessionExecutor)
		if !ok || !c.connector.drv.Capabilities().Has(ckexec.CapSessions|ckexec.CapTransactions) {
			return nil, ckexec.ErrTransactionsUnsupported
		}
		handle, err := se.OpenSession(ctx, ckexec.SessionConfig{ID: ckexec.CreateSessionID()})
		if err != nil {
			return nil, c.operationError(ctx, err)
		}
		beginPlan, err := ckadmin.BeginTransaction().ToSQL(query.WithTarget(handle.CompileTarget()))
		if err != nil {
			_ = handle.Close()
			return nil, err
		}
		if _, err := handle.ExecPlan(ctx, beginPlan, c.connector.opts.execOpts...); err != nil {
			_ = handle.Retire()
			_ = handle.Close()
			return nil, c.operationError(ctx, err)
		}
		stx := &driverSessionTx{conn: c, ctx: ctx, handle: handle}
		c.sessionTx = stx
		return stx, nil
	}

	bx, ok := c.connector.drv.(ckexec.BatchExecutor)
	if !ok || !c.connector.drv.Capabilities().Has(ckexec.CapColumnarBatch) {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	btx := &driverBatchTx{conn: c, ctx: ctx, bx: bx}
	c.batchTx = btx
	return btx, nil
}

func (c *sqlConn) Prepare(sqlText string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), sqlText)
}

func (c *sqlConn) PrepareContext(ctx context.Context, sqlText string) (driver.Stmt, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	p, err := parseStatement(sqlText)
	if err != nil {
		return nil, err
	}
	return &sqlStmt{conn: c, parsed: p, insert: parseBatchInsert(p)}, nil
}

func (c *sqlConn) activeExecutor() (ckexec.Executor, error) {
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if c.batchTx != nil {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	if c.sessionTx != nil {
		return c.sessionTx.handle, nil
	}
	return c.connector.drv, nil
}

func (c *sqlConn) ExecContext(ctx context.Context, sqlText string, args []driver.NamedValue) (driver.Result, error) {
	p, err := parseStatement(sqlText)
	if err != nil {
		return nil, err
	}
	return c.execParsed(ctx, p, args)
}

func (c *sqlConn) QueryContext(ctx context.Context, sqlText string, args []driver.NamedValue) (driver.Rows, error) {
	p, err := parseStatement(sqlText)
	if err != nil {
		return nil, err
	}
	return c.queryParsed(ctx, p, args)
}

func (c *sqlConn) execParsed(ctx context.Context, p parsedStatement, args []driver.NamedValue) (driver.Result, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	drv, err := c.activeExecutor()
	if err != nil {
		return nil, err
	}
	plan, err := p.buildPlan(args)
	if err != nil {
		return nil, err
	}
	sum, err := drv.ExecPlan(ctx, plan, c.connector.opts.execOpts...)
	if err != nil {
		return nil, c.operationError(ctx, err)
	}
	return driverExecResult{summary: sum}, nil
}

func (c *sqlConn) queryParsed(ctx context.Context, p parsedStatement, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	drv, err := c.activeExecutor()
	if err != nil {
		return nil, err
	}
	plan, err := p.buildPlan(args)
	if err != nil {
		return nil, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, c.connector.opts.execOpts...)
	if err != nil {
		return nil, c.operationError(ctx, err)
	}
	return newDriverRows(ctx, c, stream)
}

func (c *sqlConn) operationError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := ckexec.AsClickHouseError(err); ok {
		if ctx != nil && ctx.Err() == nil && e.ExecutionState == ckexec.ExecutionStateNotSent && e.Kind != ckexec.ErrorKindClientValidation {
			c.broken.Store(true)
			return fmt.Errorf("%w: %w", driver.ErrBadConn, err)
		}
		if e.ExecutionState == ckexec.ExecutionStateUnknown || e.Kind == ckexec.ErrorKindTimeout ||
			e.Kind == ckexec.ErrorKindAborted || e.Kind == ckexec.ErrorKindDecode {
			c.broken.Store(true)
			c.retireSessionTxIfActive()
		}
	}
	return suppressBadConn(err)
}

func (c *sqlConn) streamError(err error) error {
	if err != nil {
		c.broken.Store(true)
		c.retireSessionTxIfActive()
	}
	return suppressBadConn(err)
}

func (c *sqlConn) retireSessionTxIfActive() {
	c.txMu.Lock()
	stx := c.sessionTx
	c.txMu.Unlock()
	if stx != nil {
		_ = stx.handle.Retire()
	}
}

type noRetryError struct{ err error }

func (e noRetryError) Error() string { return e.err.Error() }
func (e noRetryError) Is(target error) bool {
	return target != driver.ErrBadConn && errors.Is(e.err, target)
}
func (e noRetryError) As(target any) bool { return errors.As(e.err, target) }

func suppressBadConn(err error) error {
	if errors.Is(err, driver.ErrBadConn) {
		return noRetryError{err}
	}
	return err
}

type sqlStmt struct {
	conn   *sqlConn
	parsed parsedStatement
	insert *parsedInsert
	closed atomic.Bool
}

func (s *sqlStmt) Close() error                                { s.closed.Store(true); return nil }
func (s *sqlStmt) NumInput() int                               { return -1 }
func (s *sqlStmt) CheckNamedValue(nv *driver.NamedValue) error { return checkNamedValue(nv) }

func (s *sqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	nvs := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nvs[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
		if err := checkNamedValue(&nvs[i]); err != nil {
			return nil, err
		}
	}
	return s.ExecContext(context.Background(), nvs)
}

func (s *sqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	nvs := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nvs[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.QueryContext(context.Background(), nvs)
}

func (s *sqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if err := s.conn.ResetSession(ctx); err != nil {
		return nil, err
	}
	s.conn.txMu.Lock()
	if btx := s.conn.batchTx; btx != nil {
		defer s.conn.txMu.Unlock()
		return btx.appendRow(ctx, s, args)
	}
	s.conn.txMu.Unlock()
	return s.conn.execParsed(ctx, s.parsed, args)
}

func (s *sqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	return s.conn.queryParsed(ctx, s.parsed, args)
}

type driverExecResult struct {
	summary ckexec.ExecSummary
}

func (driverExecResult) LastInsertId() (int64, error) {
	return 0, fmt.Errorf("stdsql: LastInsertId: %w", errors.ErrUnsupported)
}

func (r driverExecResult) RowsAffected() (int64, error) {
	if r.summary.WrittenRows > 0 {
		if r.summary.WrittenRows > math.MaxInt64 {
			return 0, errors.New("stdsql: RowsAffected int64 overflow")
		}
		return int64(r.summary.WrittenRows), nil
	}
	if r.summary.Stats.Rows > 0 {
		if r.summary.Stats.Rows > math.MaxInt64 {
			return 0, errors.New("stdsql: RowsAffected int64 overflow")
		}
		return int64(r.summary.Stats.Rows), nil
	}
	return 0, fmt.Errorf("stdsql: RowsAffected: %w", errors.ErrUnsupported)
}

type driverSessionTx struct {
	conn   *sqlConn
	ctx    context.Context
	handle ckexec.SessionHandle
	done   bool
}

func (tx *driverSessionTx) Commit() error   { return tx.finish(true) }
func (tx *driverSessionTx) Rollback() error { return tx.finish(false) }

func (tx *driverSessionTx) finish(commit bool) error {
	tx.conn.txMu.Lock()
	defer tx.conn.txMu.Unlock()
	return tx.finishLocked(commit)
}

func (tx *driverSessionTx) finishLocked(commit bool) error {
	if tx.done {
		return ErrClosed
	}
	tx.done = true
	tx.conn.sessionTx = nil

	var stmtErr error
	if commit {
		plan, err := ckadmin.Commit().ToSQL(query.WithTarget(tx.handle.CompileTarget()))
		if err != nil {
			stmtErr = err
		} else {
			_, stmtErr = tx.handle.ExecPlan(tx.ctx, plan, tx.conn.connector.opts.execOpts...)
		}
	} else {
		plan, err := ckadmin.Rollback().ToSQL(query.WithTarget(tx.handle.CompileTarget()))
		if err != nil {
			stmtErr = err
		} else {
			_, stmtErr = tx.handle.ExecPlan(context.WithoutCancel(tx.ctx), plan, tx.conn.connector.opts.execOpts...)
		}
	}
	if stmtErr != nil {
		_ = tx.handle.Retire()
		stmtErr = suppressBadConn(tx.conn.operationError(tx.ctx, stmtErr))
	}
	closeErr := tx.handle.Close()
	return errors.Join(stmtErr, closeErr)
}

// driverBatchTx implements the ClickHouse Native insert-batch database/sql Tx convention:
// db.BeginTx -> tx.Prepare("INSERT INTO tbl (c1, c2) VALUES (?, ?)") -> stmt.Exec -> tx.Commit.
type driverBatchTx struct {
	conn     *sqlConn
	ctx      context.Context
	bx       ckexec.BatchExecutor
	sink     ckexec.ColumnSliceSink
	insert   *parsedInsert
	sqlText  string
	colBuf   [][]any
	colDescs []chtype.TypeDesc
	done     bool
}

func (tx *driverBatchTx) Commit() error   { return tx.finish(true) }
func (tx *driverBatchTx) Rollback() error { return tx.finish(false) }

func (tx *driverBatchTx) finish(commit bool) error {
	tx.conn.txMu.Lock()
	defer tx.conn.txMu.Unlock()
	return tx.finishLocked(commit)
}

func (tx *driverBatchTx) finishLocked(commit bool) error {
	if tx.done {
		return ErrClosed
	}
	tx.done = true
	tx.conn.batchTx = nil
	if !commit {
		if tx.sink != nil {
			err := tx.sink.Abort(context.WithoutCancel(tx.ctx))
			_ = tx.sink.Close()
			return err
		}
		clear(tx.colBuf)
		tx.colBuf = nil
		return nil
	}
	if tx.insert == nil || len(tx.colBuf) == 0 || len(tx.colBuf[0]) == 0 {
		return tx.ctx.Err()
	}
	if err := tx.ctx.Err(); err != nil {
		return err
	}
	spec, normalizedCols, err := tx.insert.toTypedInsertSpec(tx.colBuf, tx.colDescs)
	if err != nil {
		return err
	}
	sink, err := tx.bx.OpenInsert(tx.ctx, spec, tx.conn.connector.opts.execOpts...)
	if err != nil {
		return suppressBadConn(tx.conn.operationError(tx.ctx, err))
	}
	tx.sink = sink
	defer func() { _ = tx.sink.Close() }()
	for i, col := range normalizedCols {
		if len(col) == 0 {
			continue
		}
		if err := tx.sink.AppendColumnSlice(i, col); err != nil {
			_ = tx.sink.Abort(context.WithoutCancel(tx.ctx))
			return err
		}
	}
	err = tx.sink.Commit(tx.ctx)
	return suppressBadConn(tx.conn.operationError(tx.ctx, err))
}

func (tx *driverBatchTx) appendRow(ctx context.Context, s *sqlStmt, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.ctx.Err(); err != nil {
		return nil, err
	}
	if s.insert == nil || (tx.insert != nil && tx.sqlText != s.parsed.sql) {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	row, err := s.parsed.extractRowValues(args)
	if err != nil {
		return nil, err
	}
	if tx.insert == nil {
		tx.insert = s.insert
		tx.sqlText = s.parsed.sql
		tx.colBuf = make([][]any, len(row))
		tx.colDescs = make([]chtype.TypeDesc, len(row))
		for i, tok := range s.parsed.placeholders {
			if tok.name != "" {
				if td, ok := s.parsed.explicit[tok.name]; ok && td.Valid() {
					tx.colDescs[i] = td
				}
			}
		}
	}
	for i, val := range row {
		if tp, ok := val.(typedParamVal); ok {
			if !tx.colDescs[i].Valid() && tp.desc.Valid() {
				tx.colDescs[i] = tp.desc
			}
			val = tp.val
		}
		tx.colBuf[i] = append(tx.colBuf[i], val)
	}
	return batchRowResult{}, nil
}

type batchRowResult struct{}

func (batchRowResult) LastInsertId() (int64, error) {
	return 0, fmt.Errorf("stdsql: LastInsertId: %w", errors.ErrUnsupported)
}
func (batchRowResult) RowsAffected() (int64, error) { return 1, nil }

type parsedInsert struct {
	database string
	table    string
	columns  []string
}

func (pi *parsedInsert) toTypedInsertSpec(colBuf [][]any, explicitDescs []chtype.TypeDesc) (query.InsertSpec, [][]any, error) {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	if pi.database != "" {
		qdb, err := sqllex.QuoteBacktick(pi.database)
		if err != nil {
			return query.InsertSpec{}, nil, err
		}
		b.WriteString(qdb)
		b.WriteByte('.')
	}
	qtbl, err := sqllex.QuoteBacktick(pi.table)
	if err != nil {
		return query.InsertSpec{}, nil, err
	}
	b.WriteString(qtbl)
	nCols := len(colBuf)
	cols := make([]query.InsertColSpec, 0, max(len(pi.columns), nCols))
	if len(pi.columns) > 0 {
		b.WriteString(" (")
		for i, nm := range pi.columns {
			if i > 0 {
				b.WriteString(", ")
			}
			qn, err := sqllex.QuoteBacktick(nm)
			if err != nil {
				return query.InsertSpec{}, nil, err
			}
			b.WriteString(qn)
			cols = append(cols, query.InsertColSpec{Index: i, Name: nm})
		}
		b.WriteByte(')')
	} else {
		for i := range nCols {
			cols = append(cols, query.InsertColSpec{Index: i})
		}
	}
	normalized := make([][]any, nCols)
	for i := range nCols {
		var explicit chtype.TypeDesc
		if i < len(explicitDescs) {
			explicit = explicitDescs[i]
		}
		td, normCol, err := inferAndNormalizeBatchCol(colBuf[i], explicit)
		if err != nil {
			return query.InsertSpec{}, nil, err
		}
		normalized[i] = normCol
		if i < len(cols) && td.Valid() {
			cols[i].Type = td
			cols[i].TypeSQL = td.Format()
		}
	}
	b.WriteString(" FORMAT Native")
	return query.InsertSpec{
		Database:     pi.database,
		Table:        pi.table,
		Statement:    b.String(),
		Columns:      cols,
		RequiredCaps: query.CapBatch,
	}, normalized, nil
}

func inferAndNormalizeBatchCol(vals []any, explicit chtype.TypeDesc) (chtype.TypeDesc, []any, error) {
	td := explicit
	sawNil := false
	var firstNonNil any
	var maxDecScale int32 = -1
	for _, v := range vals {
		if v == nil {
			sawNil = true
			continue
		}
		if firstNonNil == nil {
			firstNonNil = v
		}
		if d, ok := v.(cktype.Decimal); ok && d.Scale() > maxDecScale {
			maxDecScale = d.Scale()
		}
	}
	if !td.Valid() {
		if firstNonNil == nil {
			td = chtype.MustParse("Nullable(String)")
		} else {
			var ok bool
			td, ok = inferParamTypeDesc(firstNonNil)
			if !ok {
				return chtype.TypeDesc{}, nil, fmt.Errorf("%w: batch insert value %T", ErrUnsupportedValue, firstNonNil)
			}
			if maxDecScale >= 0 && td.Kind() == chtype.Decimal {
				td = chtype.MustParse(fmt.Sprintf("Decimal(38, %d)", maxDecScale))
			}
		}
	}
	if sawNil && td.Valid() && !chtype.IsNullable(td) {
		switch td.Kind() {
		case chtype.Array, chtype.Map, chtype.Tuple, chtype.Nested, chtype.Variant, chtype.Dynamic:
		default:
			if wrapped, err := chtype.Parse("Nullable(" + td.Format() + ")"); err == nil {
				td = wrapped
			}
		}
	}
	norm := make([]any, len(vals))
	baseKind := chtype.UnwrapValueType(td).Kind()
	for i, v := range vals {
		norm[i] = coerceBatchCell(v, td, baseKind)
	}
	return td, norm, nil
}

func coerceBatchCell(v any, td chtype.TypeDesc, baseKind chtype.Kind) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case int:
		return int64(x)
	case uint:
		return uint64(x)
	case string:
		switch baseKind {
		case chtype.UUID:
			if u, err := cktype.ParseUUID(x); err == nil {
				return u
			}
		case chtype.Date:
			if d, err := cktype.ParseDate(x); err == nil {
				return d
			}
		case chtype.Date32:
			if d, err := cktype.ParseDate32(x); err == nil {
				return d
			}
		case chtype.DateTime64:
			if spec, err := td.DateTime64Spec(); err == nil {
				if dt, err := cktype.ParseDateTime64(x, spec.Precision, cktype.WithLocation(spec.Location), cktype.WithExactSubseconds(), cktype.WithWideRange()); err == nil {
					return dt
				}
			}
		case chtype.Time:
			if t, err := cktype.ParseTime(x); err == nil {
				return t
			}
		case chtype.Time64:
			if t, err := cktype.ParseTime64(x, td.Precision()); err == nil {
				return t
			}
		case chtype.Decimal:
			if d, err := cktype.ParseDecimal(x); err == nil {
				return d
			}
		}
	}
	return v
}

func parseBatchInsert(p parsedStatement) *parsedInsert {
	i := sqlscan.SkipTrivia(p.sql)
	word := func() string {
		i += sqlscan.SkipTrivia(p.sql[i:])
		start := i
		i = sqlscan.WordEnd(p.sql, i)
		return p.sql[start:i]
	}
	take := func(c byte) bool {
		i += sqlscan.SkipTrivia(p.sql[i:])
		if i == len(p.sql) || p.sql[i] != c {
			return false
		}
		i++
		return true
	}
	ident := func() string {
		i += sqlscan.SkipTrivia(p.sql[i:])
		if i < len(p.sql) && (p.sql[i] == '`' || p.sql[i] == '"') {
			start := i
			i += sqlscan.QuotedEnd(p.sql[i:])
			if i <= start+1 || p.sql[i-1] != p.sql[start] {
				return ""
			}
			return p.sql[start+1 : i-1]
		}
		return word()
	}
	if !strings.EqualFold(word(), "INSERT") || !strings.EqualFold(word(), "INTO") {
		return nil
	}
	first := ident()
	if sqllex.ValidateIdentifier(first) != nil {
		return nil
	}
	target := &parsedInsert{table: first}
	if take('.') {
		target.database, target.table = first, ident()
		if sqllex.ValidateIdentifier(target.table) != nil {
			return nil
		}
	}
	if take('(') {
		for {
			name := ident()
			for take('.') {
				name += "." + ident()
			}
			for part := range strings.SplitSeq(name, ".") {
				if sqllex.ValidateIdentifier(part) != nil {
					return nil
				}
			}
			target.columns = append(target.columns, name)
			if !take(',') {
				break
			}
		}
		if !take(')') {
			return nil
		}
	}
	if !strings.EqualFold(word(), "VALUES") || !take('(') || len(p.placeholders) == 0 ||
		(len(target.columns) != 0 && len(target.columns) != len(p.placeholders)) {
		return nil
	}
	for pos, tok := range p.placeholders {
		if pos != 0 && !take(',') {
			return nil
		}
		i += sqlscan.SkipTrivia(p.sql[i:])
		if i != tok.start {
			return nil
		}
		i = tok.end
	}
	if !take(')') || i+sqlscan.SkipTrivia(p.sql[i:]) != len(p.sql) {
		return nil
	}
	return target
}

var (
	_ driver.Connector          = (*connector)(nil)
	_ io.Closer                 = (*connector)(nil)
	_ driver.Conn               = (*sqlConn)(nil)
	_ driver.ConnBeginTx        = (*sqlConn)(nil)
	_ driver.ExecerContext      = (*sqlConn)(nil)
	_ driver.QueryerContext     = (*sqlConn)(nil)
	_ driver.ConnPrepareContext = (*sqlConn)(nil)
	_ driver.Pinger             = (*sqlConn)(nil)
	_ driver.Validator          = (*sqlConn)(nil)
	_ driver.SessionResetter    = (*sqlConn)(nil)
	_ driver.NamedValueChecker  = (*sqlConn)(nil)
	_ driver.Stmt               = (*sqlStmt)(nil)
	_ driver.StmtExecContext    = (*sqlStmt)(nil)
	_ driver.StmtQueryContext   = (*sqlStmt)(nil)
	_ driver.NamedValueChecker  = (*sqlStmt)(nil)
)
