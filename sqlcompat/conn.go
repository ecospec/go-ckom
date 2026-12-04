package sqlcompat

import (
	"context"
	"database/sql/driver"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	ckom "github.com/MunMunMiao/go-ckom"
)

type conn struct {
	connector     *connector
	closeResource func() error
	closed        atomic.Bool
	broken        atomic.Bool
	txMu          sync.Mutex
	tx            *batchTx
}

func (c *conn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.txMu.Lock()
	var err error
	if c.tx != nil {
		err = c.tx.finishLocked(false)
	}
	c.txMu.Unlock()
	return errors.Join(err, c.closeResource())
}

func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	if opts.ReadOnly || opts.Isolation != 0 || c.tx != nil || !c.connector.client.SupportsNativeBatch() {
		return nil, ErrTransactionsUnsupported
	}
	c.tx = &batchTx{conn: c, ctx: ctx}
	return c.tx, nil
}

func (c *conn) IsValid() bool { return !c.closed.Load() && !c.broken.Load() }

func (c *conn) ResetSession(ctx context.Context) error {
	if ctx == nil {
		return errNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsValid() {
		return driver.ErrBadConn
	}
	return nil
}

func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	p, err := parseStatement(query)
	if err != nil {
		return nil, err
	}
	return &stmt{conn: c, statement: p, insert: batchInsert(p)}, nil
}

func (c *conn) CheckNamedValue(v *driver.NamedValue) error { return checkNamedValue(v) }

func (c *conn) Ping(ctx context.Context) error {
	if err := c.ResetSession(ctx); err != nil {
		return err
	}
	return c.operationError(ctx, c.connector.client.Ping(ctx))
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	p, err := parseStatement(query)
	if err != nil {
		return nil, err
	}
	return c.exec(ctx, p, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	p, err := parseStatement(query)
	if err != nil {
		return nil, err
	}
	return c.query(ctx, p, args)
}

func (c *conn) exec(ctx context.Context, p statement, args []driver.NamedValue) (driver.Result, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	c.txMu.Lock()
	inBatch := c.tx != nil
	c.txMu.Unlock()
	if inBatch {
		return nil, ErrTransactionsUnsupported
	}
	query, opts, err := p.bind(args, c.connector.options.execOpts)
	if err != nil {
		return nil, err
	}
	res, err := c.connector.client.ExecRaw(ctx, query, opts...)
	if err != nil {
		return nil, c.operationError(ctx, err)
	}
	return execResult{res}, nil
}

func (c *conn) query(ctx context.Context, p statement, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.ResetSession(ctx); err != nil {
		return nil, err
	}
	c.txMu.Lock()
	inBatch := c.tx != nil
	c.txMu.Unlock()
	if inBatch {
		return nil, ErrTransactionsUnsupported
	}
	query, opts, err := p.bind(args, c.connector.options.execOpts)
	if err != nil {
		return nil, err
	}
	raw, err := c.connector.client.QueryRaw(ctx, query, opts...)
	if err != nil {
		return nil, c.operationError(ctx, err)
	}
	cols := raw.Columns()
	if err := raw.Err(); err != nil {
		_ = raw.Close()
		return nil, c.streamError(err)
	}
	return &rows{conn: c, raw: raw, cols: cols}, nil
}

func (c *conn) operationError(ctx context.Context, err error) error {
	if e, ok := ckom.AsClickHouseError(err); ok {
		if ctx.Err() == nil && e.ExecutionState == ckom.ExecutionStateNotSent && e.Kind != ckom.ErrorKindClientValidation {
			c.broken.Store(true)
			return fmt.Errorf("%w: %w", driver.ErrBadConn, err)
		}
		if e.ExecutionState == ckom.ExecutionStateUnknown || e.Kind == ckom.ErrorKindTimeout ||
			e.Kind == ckom.ErrorKindAborted || e.Kind == ckom.ErrorKindDecode {
			c.broken.Store(true)
		}
	}
	return suppressBadConn(err)
}

func (c *conn) streamError(err error) error {
	if err != nil {
		c.broken.Store(true)
	}
	return suppressBadConn(err)
}

// A custom transport or Valuer may wrap ErrBadConn even when retry is unsafe.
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

type stmt struct {
	conn      *conn
	statement statement
	insert    *insertBatch
	closed    atomic.Bool
}

func (s *stmt) Close() error {
	s.closed.Store(true)
	return nil
}

func (s *stmt) NumInput() int { return -1 }

func (s *stmt) CheckNamedValue(v *driver.NamedValue) error { return checkNamedValue(v) }

func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	values := legacyArgs(args)
	for i := range values {
		if err := checkNamedValue(&values[i]); err != nil {
			return nil, err
		}
	}
	return s.ExecContext(context.Background(), values)
}

func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), legacyArgs(args))
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if err := s.conn.ResetSession(ctx); err != nil {
		return nil, err
	}
	s.conn.txMu.Lock()
	if tx := s.conn.tx; tx != nil {
		defer s.conn.txMu.Unlock()
		return tx.append(ctx, s, args)
	}
	s.conn.txMu.Unlock()
	return s.conn.exec(ctx, s.statement, args)
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	return s.conn.query(ctx, s.statement, args)
}

func legacyArgs(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, value := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return out
}

type execResult struct{ result ckom.ExecResult }

func (execResult) LastInsertId() (int64, error) {
	return 0, fmt.Errorf("sqlcompat: LastInsertId: %w", errors.ErrUnsupported)
}

func (r execResult) RowsAffected() (int64, error) {
	n := r.result.Statistics.Rows
	const header = "X-ClickHouse-Summary"
	summary := r.result.Headers.Get(header)
	if summary == "" {
		// Custom transports may construct http.Header without canonicalizing keys.
		for key, values := range r.result.Headers {
			if strings.EqualFold(key, header) && len(values) != 0 {
				summary = values[0]
				break
			}
		}
	}
	if summary != "" {
		var data struct {
			WrittenRows *stdjson.Number `json:"written_rows"`
		}
		if err := json.Unmarshal([]byte(summary), &data); err != nil {
			return 0, fmt.Errorf("sqlcompat: RowsAffected: invalid ClickHouse summary: %w", err)
		}
		if data.WrittenRows != nil {
			written, err := strconv.ParseUint(data.WrittenRows.String(), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("sqlcompat: RowsAffected: invalid written_rows: %w", err)
			}
			return affectedRows(written)
		}
	}
	if n > 0 {
		return affectedRows(n)
	}
	return 0, fmt.Errorf("sqlcompat: RowsAffected: %w", errors.ErrUnsupported)
}

func affectedRows(n uint64) (int64, error) {
	if n > math.MaxInt64 {
		return 0, errors.New("sqlcompat: RowsAffected: int64 overflow")
	}
	return int64(n), nil
}

var (
	_ driver.Conn               = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.Pinger             = (*conn)(nil)
	_ driver.Validator          = (*conn)(nil)
	_ driver.SessionResetter    = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)

	_ driver.Stmt              = (*stmt)(nil)
	_ driver.StmtExecContext   = (*stmt)(nil)
	_ driver.StmtQueryContext  = (*stmt)(nil)
	_ driver.NamedValueChecker = (*stmt)(nil)
	_ driver.Result            = execResult{}
)
