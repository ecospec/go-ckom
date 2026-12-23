package stdsql

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/query"
)

type DBTX interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}
type txBeginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}
type WrapOption func(*Wrapper)

func WithPositional() WrapOption { return func(w *Wrapper) { w.positional = true } }
func WithCapabilities(c ckexec.DriverCap) WrapOption {
	return func(w *Wrapper) { w.caps, w.capsSet = c, true }
}
func WithBlockSize(n int) WrapOption {
	return func(w *Wrapper) { w.blockSize = cmp.Or(max(n, 0), w.blockSize) }
}

type Wrapper struct {
	db                  DBTX
	positional, capsSet bool
	caps                ckexec.DriverCap
	blockSize           int
}

func Wrap(db DBTX, opts ...WrapOption) *Wrapper {
	w := &Wrapper{db: db, blockSize: 1024}
	applyOpts(w, opts)
	if !w.capsSet {
		w.caps = ckexec.CapTotals | ckexec.CapStreaming | ckexec.CapNativeParams | ckexec.CapHTTPParams
		if _, ok := db.(txBeginner); ok {
			w.caps |= ckexec.CapColumnarBatch
		}
	}
	return w
}
func (w *Wrapper) Capabilities() ckexec.DriverCap     { return w.caps }
func (w *Wrapper) CompileTarget() query.CompileTarget { return Target(w.positional) }
func clientValErr(msg string, err error) error {
	return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, msg, err)
}
func (w *Wrapper) prepareCall(ctx context.Context, plan query.CompiledPlan, opts []ckexec.ExecOption) (context.Context, context.CancelFunc, Call, ckexec.ExecConfig, error) {
	if ctx == nil || w == nil || w.db == nil {
		return nil, nil, Call{}, ckexec.ExecConfig{}, clientValErr("stdsql: missing context or DBTX", nil)
	}
	cfg := ckexec.ResolveExecOptions(opts...)
	call, err := Compile(plan, w.positional)
	if err != nil {
		return nil, nil, Call{}, cfg, clientValErr(err.Error(), err)
	}
	cancel := func() {}
	if cfg.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
	}
	return ctx, cancel, call, cfg, nil
}
func (w *Wrapper) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	ctx, cancel, call, _, err := w.prepareCall(ctx, plan, opts)
	if err != nil {
		return nil, err
	}
	rows, err := w.db.QueryContext(ctx, call.SQL, call.Args...)
	if err != nil {
		cancel()
		return nil, err
	}
	infos, err := extractSQLColumns(rows)
	if err != nil {
		defer func() { _ = rows.Close() }()
		cancel()
		return nil, err
	}
	return &wrappedBlockStream{rows: rows, colInfos: infos, blockSize: w.blockSize, cancel: cancel}, nil
}
func (w *Wrapper) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	ctx, cancel, call, cfg, err := w.prepareCall(ctx, plan, opts)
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
func (w *Wrapper) OpenInsert(ctx context.Context, spec query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if ctx == nil || w == nil || w.db == nil || len(spec.Columns) == 0 {
		return nil, clientValErr("stdsql: missing context, DBTX, or columns", nil)
	}
	beginner, ok := w.db.(txBeginner)
	if !ok {
		return nil, fmt.Errorf("%w: wrapped DBTX does not support BeginTx batch inserts", ckexec.ErrMissingCapability)
	}
	names := make([]string, len(spec.Columns))
	for i, c := range spec.Columns {
		names[i] = c.Name
	}
	hdr, err := insertHeader(spec.Database, spec.Table, names)
	if err != nil {
		return nil, clientValErr(err.Error(), err)
	}
	tx, err := beginner.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	stmt, err := tx.PrepareContext(ctx, hdr+" VALUES ("+strings.Repeat("?, ", len(spec.Columns)-1)+"?)")
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return &sqlBatchSink{tx: tx, stmt: stmt, spec: spec, colData: make([][]any, len(spec.Columns))}, nil
}
func extractSQLColumns(rows *sql.Rows) ([]ckexec.ColumnInfo, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	colTypes, _ := rows.ColumnTypes()
	out := make([]ckexec.ColumnInfo, len(names))
	for i, nm := range names {
		out[i].Name = nm
		if i < len(colTypes) && colTypes[i] != nil {
			out[i].Type = colTypes[i].DatabaseTypeName()
		}
	}
	return out, nil
}
func scanSQLBlock(rows *sql.Rows, colInfos []ckexec.ColumnInfo, limit int) (*ckexec.MemBlock, error) {
	if colInfos == nil {
		var err error
		if colInfos, err = extractSQLColumns(rows); err != nil {
			return nil, err
		}
	}
	n := len(colInfos)
	colVals, vals, scanDst, rowCount := make([][]any, n), make([]any, n), make([]any, n), 0
	for i := range vals {
		scanDst[i] = &vals[i]
	}
	for (limit <= 0 || rowCount < limit) && rows.Next() {
		clear(vals)
		if err := rows.Scan(scanDst...); err != nil {
			return nil, err
		}
		for i := range n {
			colVals[i] = append(colVals[i], vals[i])
		}
		rowCount++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	cols := make([]*ckexec.MemColumn, n)
	for i, ci := range colInfos {
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: colVals[i]}
	}
	return &ckexec.MemBlock{RowCount: rowCount, Cols: cols}, nil
}

type wrappedBlockStream struct {
	rows             *sql.Rows
	colInfos         []ckexec.ColumnInfo
	blockSize        int
	cancel           context.CancelFunc
	totals, extremes ckexec.ColumnBlock
	stats            ckexec.QueryStats
	eof, closed      bool
}

func (s *wrappedBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof || s.closed {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	blk, err := scanSQLBlock(s.rows, s.colInfos, s.blockSize)
	if err != nil {
		return nil, err
	}
	if blk.RowCount == 0 {
		s.eof = true
		for _, dst := range []*ckexec.ColumnBlock{&s.totals, &s.extremes} {
			if !s.rows.NextResultSet() {
				break
			}
			if aux, err := scanSQLBlock(s.rows, nil, 0); err != nil {
				return nil, err
			} else if aux.Rows() > 0 {
				*dst = aux
			}
		}
		return nil, cmp.Or(s.rows.Err(), io.EOF)
	}
	s.stats.Rows, s.stats.ReadRows, s.stats.BlocksRead = s.stats.Rows+uint64(blk.RowCount), s.stats.ReadRows+uint64(blk.RowCount), s.stats.BlocksRead+1
	return blk, nil
}
func (s *wrappedBlockStream) Totals() (ckexec.ColumnBlock, bool) { return s.totals, s.totals != nil }
func (s *wrappedBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	return s.extremes, s.extremes != nil
}
func (s *wrappedBlockStream) Stats() ckexec.QueryStats { return s.stats }
func (s *wrappedBlockStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	defer s.cancel()
	return s.rows.Close()
}

type sqlBatchSink struct {
	tx      *sql.Tx
	stmt    *sql.Stmt
	spec    query.InsertSpec
	colData [][]any
	done    bool
}

func (s *sqlBatchSink) colType(colIdx int) (chtype.TypeDesc, error) {
	if colIdx < 0 || colIdx >= len(s.colData) {
		return chtype.TypeDesc{}, fmt.Errorf("stdsql: column index %d out of range", colIdx)
	}
	c := s.spec.Columns[colIdx]
	if td := c.Type; td.Valid() {
		return td, nil
	}
	td, _ := chtype.Parse(c.TypeSQL)
	return td, nil
}
func (s *sqlBatchSink) AppendColumnSlice(colIdx int, slice any) error {
	colTD, err := s.colType(colIdx)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return fmt.Errorf("stdsql: expected slice for column %d, got %T", colIdx, slice)
	}
	for i := range rv.Len() {
		arg, err := toDriverArg(rv.Index(i).Interface(), colTD, "")
		if err != nil {
			return err
		}
		s.colData[colIdx] = append(s.colData[colIdx], arg)
	}
	return nil
}
func (s *sqlBatchSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	td, err := s.colType(colIdx)
	if err != nil {
		return err
	}
	prec, tz := uint8(3), td.Timezone()
	if td.Valid() {
		prec = td.Precision()
	}
	for _, tk := range ticks {
		tm, err := (cktype.Ticks64{Ticks: tk, Precision: prec, TZ: tz}).Time()
		if err != nil {
			return err
		}
		s.colData[colIdx] = append(s.colData[colIdx], tm)
	}
	return nil
}
func (s *sqlBatchSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	if _, err := s.colType(colIdx); err != nil {
		return err
	}
	var prev uint32
	for _, end := range offsets {
		if end < prev || int(end) > len(data) {
			return fmt.Errorf("stdsql: invalid byte offset %d", end)
		}
		s.colData[colIdx], prev = append(s.colData[colIdx], string(data[prev:end])), end
	}
	return nil
}
func (s *sqlBatchSink) Flush(ctx context.Context) error {
	if len(s.colData) == 0 || len(s.colData[0]) == 0 {
		return nil
	}
	nRows, args := len(s.colData[0]), make([]any, len(s.colData))
	for i, col := range s.colData {
		if len(col) != nRows {
			return fmt.Errorf("stdsql: column %d has %d rows, expected %d", i, len(col), nRows)
		}
	}
	for r := range nRows {
		for c := range s.colData {
			args[c] = s.colData[c][r]
		}
		if _, err := s.stmt.ExecContext(ctx, args...); err != nil {
			return err
		}
	}
	s.Reset()
	return nil
}
func (s *sqlBatchSink) Reset() {
	for i := range s.colData {
		clear(s.colData[i])
		s.colData[i] = s.colData[i][:0]
	}
}
func (s *sqlBatchSink) finish(commit bool) error {
	if s.done {
		return nil
	}
	s.done = true
	if commit {
		return errors.Join(s.stmt.Close(), s.tx.Commit())
	}
	s.Reset()
	return errors.Join(s.stmt.Close(), s.tx.Rollback())
}
func (s *sqlBatchSink) Commit(ctx context.Context) error {
	if !s.done {
		if err := s.Flush(ctx); err != nil {
			_ = s.finish(false)
			return err
		}
	}
	return s.finish(true)
}
func (s *sqlBatchSink) Abort(context.Context) error { return s.finish(false) }
func (s *sqlBatchSink) Close() error                { return s.finish(false) }
