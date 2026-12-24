// Package stdsql adapts an existing database/sql DBTX (such as *sql.DB from
// clickhouse-go/v2 clickhouse.OpenDB) to go-ckom's Layer 4 ckexec.Executor contract.
package stdsql

import (
	"cmp"
	"context"
	"database/sql"
	"io"
	"reflect"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

type (
	DBTX interface {
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
		ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	}
	Call struct {
		SQL  string
		Args []any
	}
	WrapOption func(*Wrapper)
	Wrapper    struct {
		db         DBTX
		positional bool
		blockSize  int
	}
	wrappedBlockStream struct {
		rows      *sql.Rows
		colInfos  []ckexec.ColumnInfo
		scanTypes []reflect.Type
		blockSize int
		cancel    context.CancelFunc
		totals    ckexec.ColumnBlock
		stats     ckexec.QueryStats
		eof       bool
	}
	sqlColBuf interface {
		dest() any
		push()
		slice() any
	}
	typedSQLBuf[T any] struct {
		cur T
		buf []T
	}
)

const wrapperCaps = ckexec.CapTotals | ckexec.CapStreaming | ckexec.CapNativeParams | ckexec.CapHTTPParams

func Target(positional bool) query.CompileTarget { return query.StdSQLTarget(positional) }
func WithPositional() WrapOption                 { return func(w *Wrapper) { w.positional = true } }
func WithBlockSize(n int) WrapOption {
	return func(w *Wrapper) { w.blockSize = cmp.Or(max(n, 0), w.blockSize) }
}
func (*Wrapper) Capabilities() ckexec.DriverCap       { return wrapperCaps }
func (w *Wrapper) CompileTarget() query.CompileTarget { return Target(w.positional) }
func valErr(msg string, err error) error {
	return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, msg, err)
}

func Compile(plan query.CompiledPlan, positional bool) (Call, error) {
	if _, err := sqllex.ValidateSingleStatement(plan.Statement); err != nil {
		return Call{}, err
	}
	args := make([]any, 0, len(plan.OrderedParams))
	for _, p := range plan.OrderedParams {
		v := p.Value
		if av, ok := v.(interface{ AnyValue() (any, bool) }); ok {
			if inner, valid := av.AnyValue(); !valid {
				v = nil
			} else {
				v = inner
			}
		}
		if sv, ok := v.(interface{ SQLValue() (any, error) }); ok {
			var err error
			if v, err = sv.SQLValue(); err != nil {
				return Call{}, err
			}
		}
		if positional {
			args = append(args, v)
		} else {
			args = append(args, sql.Named(p.Name, v))
		}
	}
	return Call{plan.Statement, args}, nil
}

func Wrap(db DBTX, opts ...WrapOption) *Wrapper {
	w := &Wrapper{db: db, blockSize: 65536}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

func (w *Wrapper) prepare(ctx context.Context, plan query.CompiledPlan, opts []ckexec.ExecOption) (context.Context, context.CancelFunc, Call, ckexec.ExecConfig, error) {
	if ctx == nil || w == nil || w.db == nil {
		return nil, nil, Call{}, ckexec.ExecConfig{}, valErr("stdsql: missing context or DBTX", nil)
	}
	cfg := ckexec.ResolveExecOptions(opts...)
	call, err := Compile(plan, w.positional)
	if err != nil {
		return nil, nil, Call{}, cfg, valErr(err.Error(), err)
	}
	cancel := func() {}
	if cfg.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
	}
	return ctx, cancel, call, cfg, nil
}

func (w *Wrapper) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	ctx, cancel, call, _, err := w.prepare(ctx, plan, opts)
	if err != nil {
		return nil, err
	}
	rows, err := w.db.QueryContext(ctx, call.SQL, call.Args...)
	if err != nil {
		cancel()
		return nil, err
	}
	keepOpen := false
	defer func() {
		if !keepOpen {
			_ = rows.Close()
			cancel()
		}
	}()
	infos, scanTypes, err := extractSQLColumns(rows)
	if err != nil {
		return nil, err
	}
	keepOpen = true
	return &wrappedBlockStream{rows: rows, colInfos: infos, scanTypes: scanTypes, blockSize: w.blockSize, cancel: cancel}, nil
}

func (w *Wrapper) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	ctx, cancel, call, cfg, err := w.prepare(ctx, plan, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer cancel()
	res, err := w.db.ExecContext(ctx, call.SQL, call.Args...)
	sum := ckexec.ExecSummary{QueryID: cfg.QueryID}
	if err == nil && res != nil {
		if n, rErr := res.RowsAffected(); rErr == nil && n > 0 {
			sum.WrittenRows = uint64(n)
		}
	}
	return sum, err
}

func extractSQLColumns(rows *sql.Rows) ([]ckexec.ColumnInfo, []reflect.Type, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	types, _ := rows.ColumnTypes()
	out, scanTypes := make([]ckexec.ColumnInfo, len(names)), make([]reflect.Type, len(names))
	for i, nm := range names {
		out[i].Name = nm
		if i < len(types) && types[i] != nil {
			out[i].Type, scanTypes[i] = types[i].DatabaseTypeName(), types[i].ScanType()
		}
	}
	return out, scanTypes, nil
}

func (b *typedSQLBuf[T]) dest() any  { return &b.cur }
func (b *typedSQLBuf[T]) push()      { b.buf = append(b.buf, b.cur) }
func (b *typedSQLBuf[T]) slice() any { return b.buf }

func newSQLColBuf(st reflect.Type, capHint int) sqlColBuf {
	switch st {
	case reflect.TypeFor[uint64]():
		return &typedSQLBuf[uint64]{buf: make([]uint64, 0, capHint)}
	case reflect.TypeFor[int64]():
		return &typedSQLBuf[int64]{buf: make([]int64, 0, capHint)}
	case reflect.TypeFor[float64]():
		return &typedSQLBuf[float64]{buf: make([]float64, 0, capHint)}
	case reflect.TypeFor[string]():
		return &typedSQLBuf[string]{buf: make([]string, 0, capHint)}
	case reflect.TypeFor[time.Time]():
		return &typedSQLBuf[time.Time]{buf: make([]time.Time, 0, capHint)}
	}
	return &typedSQLBuf[any]{buf: make([]any, 0, capHint)}
}

func scanSQLBlock(rows *sql.Rows, infos []ckexec.ColumnInfo, scanTypes []reflect.Type, limit int) (*ckexec.MemBlock, error) {
	if infos == nil {
		var err error
		if infos, scanTypes, err = extractSQLColumns(rows); err != nil {
			return nil, err
		}
	}
	n, capHint := len(infos), min(max(limit, 0), 1024)
	bufs, dst, count := make([]sqlColBuf, n), make([]any, n), 0
	for i := range n {
		var st reflect.Type
		if i < len(scanTypes) {
			st = scanTypes[i]
		}
		bufs[i] = newSQLColBuf(st, capHint)
		dst[i] = bufs[i].dest()
	}
	for (limit <= 0 || count < limit) && rows.Next() {
		if err := rows.Scan(dst...); err != nil {
			return nil, err
		}
		for _, b := range bufs {
			b.push()
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	cols := make([]*ckexec.MemColumn, n)
	for i, ci := range infos {
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: bufs[i].slice()}
	}
	return &ckexec.MemBlock{RowCount: count, Cols: cols}, nil
}

func (s *wrappedBlockStream) Totals() (ckexec.ColumnBlock, bool) { return s.totals, s.totals != nil }
func (s *wrappedBlockStream) Stats() ckexec.QueryStats           { return s.stats }
func (s *wrappedBlockStream) Close() error                       { defer s.cancel(); return s.rows.Close() }
func (s *wrappedBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	blk, err := scanSQLBlock(s.rows, s.colInfos, s.scanTypes, s.blockSize)
	if err != nil {
		return nil, err
	}
	if blk.RowCount == 0 {
		s.eof = true
		if s.rows.NextResultSet() {
			if aux, err := scanSQLBlock(s.rows, nil, nil, 0); err != nil {
				return nil, err
			} else if aux.Rows() > 0 {
				s.totals = aux
			}
		}
		return nil, cmp.Or(s.rows.Err(), io.EOF)
	}
	s.stats.Rows += uint64(blk.RowCount)
	s.stats.ReadRows += uint64(blk.RowCount)
	s.stats.BlocksRead++
	return blk, nil
}
