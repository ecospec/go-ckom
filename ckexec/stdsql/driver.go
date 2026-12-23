package stdsql

import (
	"cmp"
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
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

type DriverOption func(*driverOptions)
type driverOptions struct {
	execOpts                        []ckexec.ExecOption
	closeExec, strictUInt64, sessTx bool
}

func WithExecOptions(opts ...ckexec.ExecOption) DriverOption {
	cloned := slices.Clone(opts)
	return func(o *driverOptions) { o.execOpts = append(o.execOpts, cloned...) }
}
func WithCloseExecutor(v bool) DriverOption { return func(o *driverOptions) { o.closeExec = v } }
func WithUInt64OverflowError(v bool) DriverOption {
	return func(o *driverOptions) { o.strictUInt64 = v }
}
func WithSessionTransactions() DriverOption { return func(o *driverOptions) { o.sessTx = true } }
func applyOpts[C any, O ~func(*C)](c *C, opts []O) {
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
}
func NewConnector(drv ckexec.Executor, opts ...DriverOption) (driver.Connector, error) {
	if drv == nil {
		return nil, ErrNilExecutor
	}
	var o driverOptions
	applyOpts(&o, opts)
	return &connector{drv: drv, opts: o}, nil
}
func OpenDB(drv ckexec.Executor, opts ...DriverOption) (*sql.DB, error) {
	c, err := NewConnector(drv, opts...)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(c), nil
}

type connector struct {
	drv    ckexec.Executor
	opts   driverOptions
	mu     sync.Mutex
	active int
	closed bool
}

func (c *connector) Driver() driver.Driver { return c }
func (c *connector) Open(string) (driver.Conn, error) {
	return nil, errors.New("stdsql: use OpenDB/NewConnector")
}
func (c *connector) Close() error { return c.closeIfIdle(true) }
func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, ErrClosed
	}
	c.active++
	return &sqlConn{connector: c}, nil
}
func (c *connector) closeIfIdle(markClosed bool) error {
	c.mu.Lock()
	if markClosed {
		c.closed = true
	} else {
		c.active--
	}
	closeDrv := c.opts.closeExec && c.closed && c.active == 0
	c.mu.Unlock()
	if cl, ok := c.drv.(io.Closer); closeDrv && ok {
		return cl.Close()
	}
	return nil
}
func checkCtx(ctx context.Context) error {
	if ctx == nil {
		return errors.New("stdsql: nil context")
	}
	return ctx.Err()
}

type finishableTx interface{ finishLocked(commit bool) error }
type txFunc func(commit bool) error

func (f txFunc) Commit() error   { return f(true) }
func (f txFunc) Rollback() error { return f(false) }

type sqlConn struct {
	connector      *connector
	closed, broken atomic.Bool
	txMu           sync.Mutex
	tx             finishableTx
}

func (c *sqlConn) IsValid() bool                               { return !c.closed.Load() && !c.broken.Load() }
func (c *sqlConn) CheckNamedValue(nv *driver.NamedValue) error { return checkNamedValue(nv) }
func (c *sqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *sqlConn) Prepare(s string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), s)
}
func (c *sqlConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.txMu.Lock()
	var err error
	if c.tx != nil {
		err = c.finishTxLocked(c.tx, false)
	}
	c.txMu.Unlock()
	return errors.Join(err, c.connector.closeIfIdle(false))
}
func (c *sqlConn) finishTxLocked(tx finishableTx, commit bool) error {
	if c.tx != tx {
		return ErrClosed
	}
	c.tx = nil
	return tx.finishLocked(commit)
}
func (c *sqlConn) ResetSession(ctx context.Context) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return nil
}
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
func (c *sqlConn) execTxStmt(ctx context.Context, h ckexec.SessionHandle, stmt ckadmin.Statement) error {
	plan, err := stmt.ToSQL(query.WithTarget(h.CompileTarget()))
	if err == nil {
		_, err = h.ExecPlan(ctx, plan, c.connector.opts.execOpts...)
	}
	return err
}
func (c *sqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := checkCtx(ctx); err != nil {
		return nil, err
	}
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	if opts.ReadOnly || opts.Isolation != 0 || c.tx != nil {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	drv := c.connector.drv
	if c.connector.opts.sessTx {
		se, ok := drv.(ckexec.SessionExecutor)
		if !ok || !drv.Capabilities().Has(ckexec.CapSessions|ckexec.CapTransactions) {
			return nil, ckexec.ErrTransactionsUnsupported
		}
		h, err := se.OpenSession(ctx, ckexec.SessionConfig{ID: ckexec.CreateSessionID()})
		if err == nil {
			if err = c.execTxStmt(ctx, h, ckadmin.BeginTransaction()); err != nil {
				_ = errors.Join(h.Retire(), h.Close())
			}
		}
		if err != nil {
			return nil, c.operationError(ctx, err)
		}
		c.tx = &driverSessionTx{conn: c, ctx: ctx, handle: h}
	} else if bx, ok := drv.(ckexec.BatchExecutor); !ok || !drv.Capabilities().Has(ckexec.CapColumnarBatch) {
		return nil, ckexec.ErrTransactionsUnsupported
	} else {
		c.tx = &driverBatchTx{conn: c, ctx: ctx, bx: bx}
	}
	tx := c.tx
	return txFunc(func(commit bool) error {
		c.txMu.Lock()
		defer c.txMu.Unlock()
		return c.finishTxLocked(tx, commit)
	}), nil
}
func (c *sqlConn) prepareExec(ctx context.Context, p *parsedStatement, sqlText string, args []driver.NamedValue) (ckexec.Executor, query.CompiledPlan, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, query.CompiledPlan{}, err
	}
	if p == nil {
		parsed, err := parseStatement(sqlText)
		if err != nil {
			return nil, query.CompiledPlan{}, err
		}
		p = &parsed
	}
	c.txMu.Lock()
	tx := c.tx
	c.txMu.Unlock()
	drv := c.connector.drv
	switch t := tx.(type) {
	case *driverBatchTx:
		return nil, query.CompiledPlan{}, ckexec.ErrTransactionsUnsupported
	case *driverSessionTx:
		drv = t.handle
	}
	plan, err := p.buildPlan(args)
	return drv, plan, err
}
func (c *sqlConn) exec(ctx context.Context, p *parsedStatement, sqlText string, args []driver.NamedValue) (driver.Result, error) {
	drv, plan, err := c.prepareExec(ctx, p, sqlText, args)
	if err != nil {
		return nil, err
	}
	sum, err := drv.ExecPlan(ctx, plan, c.connector.opts.execOpts...)
	return driverExecResult{summary: sum}, c.operationError(ctx, err)
}
func (c *sqlConn) query(ctx context.Context, p *parsedStatement, sqlText string, args []driver.NamedValue) (driver.Rows, error) {
	drv, plan, err := c.prepareExec(ctx, p, sqlText, args)
	if err != nil {
		return nil, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, c.connector.opts.execOpts...)
	if err != nil {
		return nil, c.operationError(ctx, err)
	}
	return newDriverRows(ctx, c, stream)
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
func (c *sqlConn) ExecContext(ctx context.Context, sqlText string, args []driver.NamedValue) (driver.Result, error) {
	return c.exec(ctx, nil, sqlText, args)
}
func (c *sqlConn) QueryContext(ctx context.Context, sqlText string, args []driver.NamedValue) (driver.Rows, error) {
	return c.query(ctx, nil, sqlText, args)
}
func (c *sqlConn) markBroken() {
	c.broken.Store(true)
	c.txMu.Lock()
	stx, _ := c.tx.(*driverSessionTx)
	c.txMu.Unlock()
	if stx != nil {
		_ = stx.handle.Retire()
	}
}
func (c *sqlConn) operationError(ctx context.Context, err error) error {
	if e, ok := ckexec.AsClickHouseError(err); ok {
		if ctx != nil && ctx.Err() == nil && e.ExecutionState == ckexec.ExecutionStateNotSent && e.Kind != ckexec.ErrorKindClientValidation {
			c.broken.Store(true)
			return fmt.Errorf("%w: %w", driver.ErrBadConn, err)
		}
		if e.ExecutionState == ckexec.ExecutionStateUnknown || e.Kind == ckexec.ErrorKindTimeout || e.Kind == ckexec.ErrorKindAborted || e.Kind == ckexec.ErrorKindDecode {
			c.markBroken()
		}
	}
	return suppressBadConn(err)
}
func (c *sqlConn) streamError(err error) error {
	if err != nil {
		c.markBroken()
	}
	return suppressBadConn(err)
}

type noRetryError struct{ err error }

func (e noRetryError) Error() string   { return e.err.Error() }
func (e noRetryError) Is(t error) bool { return t != driver.ErrBadConn && errors.Is(e.err, t) }
func (e noRetryError) As(t any) bool   { return errors.As(e.err, t) }
func suppressBadConn(err error) error {
	if errors.Is(err, driver.ErrBadConn) {
		return noRetryError{err}
	}
	return err
}
func toNamedVals(args []driver.Value) []driver.NamedValue {
	nvs := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nvs[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return nvs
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
func (s *sqlStmt) Exec(a []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), toNamedVals(a))
}
func (s *sqlStmt) Query(a []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), toNamedVals(a))
}
func (s *sqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if err := s.conn.ResetSession(ctx); err != nil {
		return nil, err
	}
	s.conn.txMu.Lock()
	if btx, ok := s.conn.tx.(*driverBatchTx); ok {
		defer s.conn.txMu.Unlock()
		return btx.appendRow(ctx, s, args)
	}
	s.conn.txMu.Unlock()
	return s.conn.exec(ctx, &s.parsed, "", args)
}
func (s *sqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	return s.conn.query(ctx, &s.parsed, "", args)
}

type driverExecResult struct{ summary ckexec.ExecSummary }

func (driverExecResult) LastInsertId() (int64, error) {
	return 0, fmt.Errorf("stdsql: LastInsertId: %w", errors.ErrUnsupported)
}
func (r driverExecResult) RowsAffected() (int64, error) {
	rows := cmp.Or(r.summary.WrittenRows, r.summary.Stats.Rows)
	if rows == 0 {
		return 0, fmt.Errorf("stdsql: RowsAffected: %w", errors.ErrUnsupported)
	}
	if rows > math.MaxInt64 {
		return 0, errors.New("stdsql: RowsAffected int64 overflow")
	}
	return int64(rows), nil
}

type driverSessionTx struct {
	conn   *sqlConn
	ctx    context.Context
	handle ckexec.SessionHandle
}

func (tx *driverSessionTx) finishLocked(commit bool) error {
	stmt, cCtx := ckadmin.Rollback(), context.WithoutCancel(tx.ctx)
	if commit {
		stmt, cCtx = ckadmin.Commit(), tx.ctx
	}
	err := tx.conn.execTxStmt(cCtx, tx.handle, stmt)
	if err != nil {
		_ = tx.handle.Retire()
		err = suppressBadConn(tx.conn.operationError(tx.ctx, err))
	}
	return errors.Join(err, tx.handle.Close())
}

type driverBatchTx struct {
	conn     *sqlConn
	ctx      context.Context
	bx       ckexec.BatchExecutor
	insert   *parsedInsert
	sqlText  string
	colBuf   [][]any
	colDescs []chtype.TypeDesc
}

func (tx *driverBatchTx) finishLocked(commit bool) error {
	if !commit || tx.insert == nil || tx.ctx.Err() != nil {
		tx.colBuf = nil
		if commit {
			return tx.ctx.Err()
		}
		return nil
	}
	hdr, err := insertHeader(tx.insert.database, tx.insert.table, tx.insert.columns)
	if err != nil {
		return err
	}
	cols := make([]query.InsertColSpec, len(tx.colBuf))
	for i := range cols {
		td, err := inferAndNormalizeBatchCol(tx.colBuf[i], tx.colDescs[i])
		if err != nil {
			return err
		}
		cols[i] = query.InsertColSpec{Index: i, Type: td, TypeSQL: td.Format()}
		if i < len(tx.insert.columns) {
			cols[i].Name = tx.insert.columns[i]
		}
	}
	spec := query.InsertSpec{Database: tx.insert.database, Table: tx.insert.table, Statement: hdr + " FORMAT Native", Columns: cols, RequiredCaps: query.CapBatch}
	sink, err := tx.bx.OpenInsert(tx.ctx, spec, tx.conn.connector.opts.execOpts...)
	if err != nil {
		return suppressBadConn(tx.conn.operationError(tx.ctx, err))
	}
	defer func() { _ = sink.Close() }()
	for i, col := range tx.colBuf {
		if err = sink.AppendColumnSlice(i, col); err != nil {
			_ = sink.Abort(context.WithoutCancel(tx.ctx))
			return err
		}
	}
	return suppressBadConn(tx.conn.operationError(tx.ctx, sink.Commit(tx.ctx)))
}
func (tx *driverBatchTx) appendRow(ctx context.Context, s *sqlStmt, rawArgs []driver.NamedValue) (driver.Result, error) {
	if err := cmp.Or(ctx.Err(), tx.ctx.Err()); err != nil {
		return nil, err
	}
	if s.insert == nil || (tx.insert != nil && tx.sqlText != s.parsed.sql) {
		return nil, ckexec.ErrTransactionsUnsupported
	}
	args, indices, err := s.parsed.resolvePlaceholders(rawArgs)
	if err != nil {
		return nil, err
	}
	if tx.insert == nil {
		tx.insert, tx.sqlText, tx.colBuf, tx.colDescs = s.insert, s.parsed.sql, make([][]any, len(indices)), make([]chtype.TypeDesc, len(indices))
		for i, tok := range s.parsed.placeholders {
			tx.colDescs[i] = s.parsed.explicit[tok.name]
		}
	}
	for i, idx := range indices {
		val := args[idx].Value
		if tp, ok := val.(typedParamVal); ok {
			if !tx.colDescs[i].Valid() {
				tx.colDescs[i] = tp.desc
			}
			val = tp.val
		}
		tx.colBuf[i] = append(tx.colBuf[i], val)
	}
	return driverExecResult{summary: ckexec.ExecSummary{WrittenRows: 1}}, nil
}

type parsedInsert struct {
	database, table string
	columns         []string
}

func quoteJoin(ss []string, sep string) (string, error) {
	qs := make([]string, len(ss))
	for i, s := range ss {
		var err error
		if qs[i], err = sqllex.QuoteBacktick(s); err != nil {
			return "", err
		}
	}
	return strings.Join(qs, sep), nil
}
func insertHeader(db, tbl string, cols []string) (string, error) {
	t, err := quoteJoin(slices.DeleteFunc([]string{db, tbl}, func(s string) bool { return s == "" }), ".")
	if err != nil || len(cols) == 0 {
		return "INSERT INTO " + t, err
	}
	c, err := quoteJoin(cols, ", ")
	return "INSERT INTO " + t + " (" + c + ")", err
}

var batchStrParsers = map[chtype.Kind]func(string) (any, error){
	chtype.UUID: func(s string) (any, error) { return cktype.ParseUUID(s) }, chtype.Date: func(s string) (any, error) { return cktype.ParseDate(s) },
	chtype.Date32: func(s string) (any, error) { return cktype.ParseDate32(s) }, chtype.Time: func(s string) (any, error) { return cktype.ParseTime(s) },
	chtype.Decimal: func(s string) (any, error) { return cktype.ParseDecimal(s) },
}

func inferAndNormalizeBatchCol(vals []any, td chtype.TypeDesc) (chtype.TypeDesc, error) {
	sawNil, maxScale := false, int32(-1)
	var first any
	for _, v := range vals {
		if v == nil {
			sawNil = true
		} else if first == nil {
			first = v
		}
		if d, ok := v.(cktype.Decimal); ok {
			maxScale = max(maxScale, d.Scale())
		}
	}
	if !td.Valid() {
		if first == nil {
			td = tdNullableString
		} else if inferred, ok := inferParamTypeDesc(first); !ok {
			return chtype.TypeDesc{}, fmt.Errorf("%w: batch insert value %T", ErrUnsupportedValue, first)
		} else if td = inferred; maxScale >= 0 && td.Kind() == chtype.Decimal {
			td = chtype.MustParse(fmt.Sprintf("Decimal(38, %d)", maxScale))
		}
	}
	if sawNil && !chtype.IsNullable(td) {
		if wrapped, ok := wrapType("Nullable", td); ok {
			td = wrapped
		}
	}
	baseKind := chtype.UnwrapValueType(td).Kind()
	for i, v := range vals {
		switch x := v.(type) {
		case int:
			vals[i] = int64(x)
		case uint:
			vals[i] = uint64(x)
		case string:
			var parsed any
			var err error
			if fn := batchStrParsers[baseKind]; fn != nil {
				parsed, err = fn(x)
			} else if baseKind == chtype.Time64 {
				parsed, err = cktype.ParseTime64(x, td.Precision())
			} else if spec, sErr := td.DateTime64Spec(); baseKind == chtype.DateTime64 && sErr == nil {
				parsed, err = cktype.ParseDateTime64(x, spec.Precision, cktype.WithLocation(spec.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
			}
			if err == nil && parsed != nil {
				vals[i] = parsed
			}
		}
	}
	return td, nil
}
func parseBatchInsert(p parsedStatement) *parsedInsert {
	s, i := p.sql, 0
	if len(p.placeholders) == 0 || !sqllex.HasLeadingWords(s, "INSERT", "INTO") {
		return nil
	}
	word := func() (w string, q bool) {
		if i += sqllex.SkipTrivia(s[i:]); i < len(s) && (s[i] == '`' || s[i] == '"') {
			if n := sqllex.QuotedEnd(s[i:]); n > 1 && s[i+n-1] == s[i] {
				w, i = s[i+1:i+n-1], i+n
			}
			return w, true
		}
		e := sqllex.WordEnd(s, i)
		w, i = s[i:e], e
		return
	}
	take := func(c byte) bool {
		if i += sqllex.SkipTrivia(s[i:]); i < len(s) && s[i] == c {
			i++
			return true
		}
		return false
	}
	qual := func(maxParts int) (parts []string) {
		for {
			if w, _ := word(); sqllex.ValidateIdentifier(w) != nil || (maxParts > 0 && len(parts) >= maxParts) {
				return nil
			} else if parts = append(parts, w); !take('.') {
				return parts
			}
		}
	}
	word()
	word()
	tbl := qual(2)
	if len(tbl) == 0 {
		return nil
	}
	t := &parsedInsert{table: tbl[len(tbl)-1]}
	if len(tbl) == 2 {
		t.database = tbl[0]
	}
	if take('(') {
		for {
			if parts := qual(0); len(parts) == 0 {
				return nil
			} else if t.columns = append(t.columns, strings.Join(parts, ".")); !take(',') {
				break
			}
		}
		if !take(')') || len(t.columns) != len(p.placeholders) {
			return nil
		}
	}
	if w, q := word(); q || !strings.EqualFold(w, "VALUES") || !take('(') {
		return nil
	}
	for pos, tok := range p.placeholders {
		if (pos != 0 && !take(',')) || i+sqllex.SkipTrivia(s[i:]) != tok.start {
			return nil
		}
		i = tok.end
	}
	if !take(')') || i+sqllex.SkipTrivia(s[i:]) != len(s) {
		return nil
	}
	return t
}
