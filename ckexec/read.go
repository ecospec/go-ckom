package ckexec

import (
	"context"
	"errors"
	"io"
	"iter"
	"reflect"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
)

type errorCloser interface {
	CloseWithError(error) error
}

func closeStream(stream BlockStream, err error) {
	if stream == nil {
		return
	}
	if err != nil {
		if ec, ok := stream.(errorCloser); ok {
			_ = ec.CloseWithError(err)
			return
		}
	}
	_ = stream.Close()
}

type sliceMaterializer interface {
	MaterializeSlice(reflect.Type) (any, bool)
}

func compileForDriver(drv Executor, q query.AnyQuery) (query.CompiledPlan, error) {
	if drv == nil {
		return query.CompiledPlan{}, validationError("query", "ckexec: nil Executor", nil)
	}
	if q == nil {
		return query.CompiledPlan{}, validationError("query", "ckexec: nil query", nil)
	}
	plan, err := q.ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return query.CompiledPlan{}, validationError("query", err.Error(), err)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return query.CompiledPlan{}, err
	}
	return plan, nil
}

// Tier 1: Scalar reads the first column of the first row cleanly.
// Returns ErrNoRows if the query produces 0 rows.
func Scalar[T any](ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (T, error) {
	var zero T
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return zero, err
	}
	return ScalarPlan[T](ctx, drv, plan, opts...)
}

// ScalarPlan executes a pre-compiled CompiledPlan and reads the first column of the first row.
func ScalarPlan[T any](ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (T, error) {
	var zero T
	if drv == nil {
		return zero, validationError("scalar", "ckexec: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return zero, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		return zero, err
	}
	var termErr error
	defer func() { closeStream(stream, termErr) }()

	for {
		blk, err := stream.NextBlock(ctx)
		if errors.Is(err, io.EOF) {
			return zero, ErrNoRows
		}
		if err != nil {
			termErr = err
			return zero, err
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		cd, err := blk.Column(0)
		if err != nil {
			termErr = NewDecodeError("", "", reflect.TypeFor[T]().String(), 0, nil, err)
			return zero, termErr
		}
		v, err := cd.Cell(0)
		if err != nil {
			termErr = NewDecodeError("", cd.Info().Name, reflect.TypeFor[T]().String(), 0, nil, err)
			return zero, termErr
		}
		var out T
		if err := assignCellValue(reflect.ValueOf(&out).Elem(), v, reflect.TypeFor[T]()); err != nil {
			termErr = NewDecodeError("", cd.Info().Name, reflect.TypeFor[T]().String(), 0, v, err)
			return zero, termErr
		}
		// Drain trailing empty blocks / EndOfStream so single-row scalar queries finish
		// cleanly on the wire without retiring pinned sessions or spawning HTTP recovery.
		for {
			nextBlk, nextErr := stream.NextBlock(ctx)
			if errors.Is(nextErr, io.EOF) || nextErr != nil {
				break
			}
			if nextBlk != nil && nextBlk.Rows() > 0 {
				break
			}
		}
		return out, nil
	}
}

// Tier 2: ScanStructs hydrates Result[R] (Rows, Totals, Extremes, Stats) using cached
// struct tag (`ch` / `db`) or snake_case field mapping.
func ScanStructs[R any](ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (Result[R], error) {
	rp, err := ScanPlan[R]()
	if err != nil {
		return Result[R]{}, err
	}
	return QueryMapped(ctx, drv, q, rp, opts...)
}

// ScanPlanStructs executes a pre-compiled CompiledPlan and scans rows into Result[R].
func ScanPlanStructs[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (Result[R], error) {
	rp, err := ScanPlan[R]()
	if err != nil {
		return Result[R]{}, err
	}
	return QueryPlanMapped(ctx, drv, plan, rp, opts...)
}

// Tier 3a: QueryMapped compiles q, executes via drv, and hydrates Result[R] (Rows, Totals, Extremes, Stats)
// using a pre-compiled *RowPlan[R].
func QueryMapped[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], opts ...ExecOption) (Result[R], error) {
	if err := rp.Err(); err != nil {
		return Result[R]{}, err
	}
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return Result[R]{}, err
	}
	return QueryPlanMapped(ctx, drv, plan, rp, opts...)
}

// QueryPlanMapped executes a pre-compiled CompiledPlan (e.g. from cksql) using *RowPlan[R].
func QueryPlanMapped[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], opts ...ExecOption) (Result[R], error) {
	if err := rp.Err(); err != nil {
		return Result[R]{}, err
	}
	if drv == nil {
		return Result[R]{}, validationError("query", "ckexec: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return Result[R]{}, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		return Result[R]{}, err
	}
	var termErr error
	defer func() { closeStream(stream, termErr) }()

	var rows []R
	for {
		blk, err := stream.NextBlock(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			termErr = err
			return Result[R]{}, err
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		rows, err = hydrateBlockSlice(blk, rp, rows)
		if err != nil {
			termErr = err
			return Result[R]{}, err
		}
	}
	res := Result[R]{Rows: rows, Stats: stream.Stats()}
	if tb, ok := stream.Totals(); ok && tb != nil && tb.Rows() > 0 {
		totals, err := hydrateBlockSlice(tb, rp, nil)
		if err != nil {
			termErr = err
			return Result[R]{}, err
		}
		res.Totals = totals
	}
	if eb, ok := stream.Extremes(); ok && eb != nil && eb.Rows() > 0 {
		extremes, err := hydrateBlockSlice(eb, rp, nil)
		if err != nil {
			termErr = err
			return Result[R]{}, err
		}
		res.Extremes = extremes
	}
	return res, nil
}

// Tier 3b: ReadInto decodes rows directly into (*dst)[:0] reusing backing slice capacity
// for 0 allocs/row on native columnar slices.
func ReadInto[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], dst *[]R, opts ...ExecOption) (QueryStats, error) {
	if err := rp.Err(); err != nil {
		return QueryStats{}, err
	}
	if dst == nil {
		return QueryStats{}, validationError("read_into", "ckexec.ReadInto: nil destination slice pointer", nil)
	}
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return QueryStats{}, err
	}
	return ReadPlanInto(ctx, drv, plan, rp, dst, opts...)
}

// ReadPlanInto decodes rows from a pre-compiled CompiledPlan into (*dst)[:0].
func ReadPlanInto[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], dst *[]R, opts ...ExecOption) (QueryStats, error) {
	if err := rp.Err(); err != nil {
		return QueryStats{}, err
	}
	if dst == nil {
		return QueryStats{}, validationError("read_into", "ckexec.ReadPlanInto: nil destination slice pointer", nil)
	}
	if drv == nil {
		return QueryStats{}, validationError("read_into", "ckexec: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return QueryStats{}, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		return QueryStats{}, err
	}
	var termErr error
	defer func() { closeStream(stream, termErr) }()

	rows := (*dst)[:0]
	for {
		blk, err := stream.NextBlock(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			termErr = err
			return QueryStats{}, err
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		rows, err = hydrateBlockSlice(blk, rp, rows)
		if err != nil {
			termErr = err
			return QueryStats{}, err
		}
	}
	*dst = rows
	return stream.Stats(), nil
}

// Tier 3c: StreamMapped lazily yields decoded rows via Go 1.27 iter.Seq2[R, error].
// Early termination (yield returning false) immediately cancels the stream context
// and closes the underlying BlockStream cleanly.
func StreamMapped[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], opts ...ExecOption) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		if err := rp.Err(); err != nil {
			yield(zero, err)
			return
		}
		plan, err := compileForDriver(drv, q)
		if err != nil {
			yield(zero, err)
			return
		}
		streamPlan(ctx, drv, plan, rp, opts, yield)
	}
}

// StreamPlanMapped lazily yields decoded rows from a pre-compiled CompiledPlan.
func StreamPlanMapped[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], opts ...ExecOption) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		if err := rp.Err(); err != nil {
			yield(zero, err)
			return
		}
		streamPlan(ctx, drv, plan, rp, opts, yield)
	}
}

func streamPlan[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], opts []ExecOption, yield func(R, error) bool) {
	var zero R
	if drv == nil {
		yield(zero, validationError("stream", "ckexec: nil Executor", nil))
		return
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		yield(zero, err)
		return
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := drv.QueryBlocks(streamCtx, plan, opts...)
	if err != nil {
		yield(zero, err)
		return
	}
	closed := false
	finishStream := func(termErr error) {
		if closed {
			return
		}
		closed = true
		closeStream(stream, termErr)
		cancel()
	}
	defer func() {
		finishStream(nil)
	}()

	for {
		blk, err := stream.NextBlock(streamCtx)
		if errors.Is(err, io.EOF) {
			finishStream(nil)
			return
		}
		if err != nil {
			finishStream(err)
			yield(zero, err)
			return
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		cont, decErr := streamBlockRows(blk, rp, yield)
		if !cont {
			finishStream(decErr)
			if decErr != nil {
				yield(zero, decErr)
			}
			return
		}
	}
}

// Tier 4: ReadBlocks delivers zero-copy columnar blocks directly (100% unsafe-free).
// Slices accessed inside fn are valid only for the duration of that callback invocation.
func ReadBlocks(ctx context.Context, drv Executor, q query.AnyQuery, fn func(ColumnBlock) error, opts ...ExecOption) (QueryStats, error) {
	if fn == nil {
		return QueryStats{}, validationError("read_blocks", "ckexec.ReadBlocks: nil callback", nil)
	}
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return QueryStats{}, err
	}
	return ReadPlanBlocks(ctx, drv, plan, fn, opts...)
}

// ReadPlanBlocks streams zero-copy ColumnBlocks from a pre-compiled CompiledPlan.
func ReadPlanBlocks(ctx context.Context, drv Executor, plan query.CompiledPlan, fn func(ColumnBlock) error, opts ...ExecOption) (QueryStats, error) {
	if fn == nil {
		return QueryStats{}, validationError("read_blocks", "ckexec.ReadPlanBlocks: nil callback", nil)
	}
	if drv == nil {
		return QueryStats{}, validationError("read_blocks", "ckexec: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return QueryStats{}, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := drv.QueryBlocks(streamCtx, plan, opts...)
	if err != nil {
		return QueryStats{}, err
	}
	var termErr error
	defer func() {
		closeStream(stream, termErr)
		cancel()
	}()

	for {
		blk, err := stream.NextBlock(streamCtx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			termErr = err
			return QueryStats{}, err
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		if err := fn(blk); err != nil {
			termErr = err
			return QueryStats{}, err
		}
	}
	return stream.Stats(), nil
}

func findBlockColumnExpr(blk ColumnBlock, col expr.AnyExpr) (ColumnData, bool) {
	if blk == nil || col == nil {
		return nil, false
	}
	sourceName, colName := exprBindInfo(col)
	if colName == "" {
		return nil, false
	}
	idx := resolveColumnIndex(blk.Columns(), nil, sourceName, colName)
	if idx < 0 {
		return nil, false
	}
	cd, err := blk.Column(idx)
	return cd, err == nil
}

func extractColSlice[T any](cd ColumnData) ([]T, bool) {
	if s, ok := cd.RawSlice().([]T); ok {
		return s, true
	}
	if sm, ok := cd.(sliceMaterializer); ok {
		if raw, ok := sm.MaterializeSlice(reflect.TypeFor[[]T]()); ok {
			if s, ok := raw.([]T); ok {
				return s, true
			}
		}
	}
	return nil, false
}

// ColSlice extracts a typed contiguous slice []T from blk bound to a schema.Col[T]
// or aliased expr.Expr[T] handle (0 allocs when native backing slice matches directly).
func ColSlice[T any](blk ColumnBlock, col expr.TypedExpr[T]) ([]T, bool) {
	cd, ok := findBlockColumnExpr(blk, col)
	if !ok {
		return nil, false
	}
	return extractColSlice[T](cd)
}

// ColSliceAt extracts a typed contiguous slice []T from blk by 0-based column index.
func ColSliceAt[T any](blk ColumnBlock, colIdx int) ([]T, bool) {
	if blk == nil {
		return nil, false
	}
	cd, err := blk.Column(colIdx)
	if err != nil {
		return nil, false
	}
	return extractColSlice[T](cd)
}

// ColTicks extracts zero-copy int64 DateTime64 ticks from blk bound to handle col.
func ColTicks(blk ColumnBlock, col expr.AnyExpr) ([]int64, bool) {
	cd, ok := findBlockColumnExpr(blk, col)
	if !ok {
		return nil, false
	}
	return cd.RawTicks()
}

// ColBytes extracts zero-copy packed string bytes + end-offsets from blk bound to handle col.
func ColBytes(blk ColumnBlock, col expr.AnyExpr) ([]byte, []uint32, bool) {
	cd, ok := findBlockColumnExpr(blk, col)
	if !ok {
		return nil, nil, false
	}
	return cd.RawBytes()
}

// Tier 5: DynamicCursor streams runtime-chosen column projections without compile-time structs.
type DynamicCursor struct {
	stream  BlockStream
	blk     ColumnBlock
	rowIdx  int
	cols    []ColumnInfo
	colByNm map[string]int
	err     error
}

// QueryDynamic executes q and returns a runtime-indexed DynamicCursor.
func QueryDynamic(ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (*DynamicCursor, error) {
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return nil, err
	}
	return QueryPlanDynamic(ctx, drv, plan, opts...)
}

// QueryPlanDynamic executes a pre-compiled CompiledPlan and returns a DynamicCursor.
func QueryPlanDynamic(ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (*DynamicCursor, error) {
	if drv == nil {
		return nil, validationError("query_dynamic", "ckexec: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return nil, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		return nil, err
	}
	cols := make([]ColumnInfo, len(plan.Projections))
	byNm := make(map[string]int, len(cols))
	for i, p := range plan.Projections {
		cols[i] = ColumnInfo{Name: p.Name, Type: p.TypeSQL}
		byNm[p.Name] = i
	}
	return &DynamicCursor{stream: stream, rowIdx: -1, cols: cols, colByNm: byNm}, nil
}

// Columns returns the current column schema (from the live block once available, or compiled projections).
func (c *DynamicCursor) Columns() []ColumnInfo {
	if c == nil {
		return nil
	}
	if c.blk != nil && len(c.blk.Columns()) > 0 {
		return c.blk.Columns()
	}
	return c.cols
}

// Next advances the cursor to the next row, pulling the next ColumnBlock lazily when needed.
func (c *DynamicCursor) Next(ctx context.Context) bool {
	if c == nil || c.err != nil {
		return false
	}
	for {
		if c.blk != nil && c.rowIdx+1 < c.blk.Rows() {
			c.rowIdx++
			return true
		}
		blk, err := c.stream.NextBlock(ctx)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			c.err = err
			return false
		}
		if blk == nil {
			continue
		}
		c.blk = blk
		c.rowIdx = -1
		if cols := blk.Columns(); len(cols) > 0 {
			c.cols = cols
			c.colByNm = make(map[string]int, len(cols))
			for i, col := range cols {
				c.colByNm[col.Name] = i
			}
		}
	}
}

// Row materializes all column cells for the current row.
func (c *DynamicCursor) Row() ([]any, error) {
	if c == nil || c.blk == nil || c.rowIdx < 0 {
		return nil, validationError("query_dynamic", "ckexec.DynamicCursor: not positioned on a row", nil)
	}
	cols := c.blk.Columns()
	out := make([]any, len(cols))
	for i := range cols {
		cd, err := c.blk.Column(i)
		if err != nil {
			return nil, err
		}
		v, err := cd.Cell(c.rowIdx)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// Get returns the current row's cell value for column name.
func (c *DynamicCursor) Get(name string) (any, bool) {
	if c == nil || c.blk == nil || c.rowIdx < 0 {
		return nil, false
	}
	idx, ok := c.colByNm[name]
	if !ok {
		return nil, false
	}
	cd, err := c.blk.Column(idx)
	if err != nil {
		return nil, false
	}
	v, err := cd.Cell(c.rowIdx)
	if err != nil {
		return nil, false
	}
	return v, true
}

// Totals returns the WITH TOTALS row values if the stream emitted a totals block.
func (c *DynamicCursor) Totals() ([]any, bool) {
	if c == nil || c.stream == nil {
		return nil, false
	}
	tb, ok := c.stream.Totals()
	if !ok || tb == nil || tb.Rows() == 0 {
		return nil, false
	}
	return blockRowCells(tb, 0), true
}

// Extremes returns the EXTREMES rows if the stream emitted an extremes block.
func (c *DynamicCursor) Extremes() ([][]any, bool) {
	if c == nil || c.stream == nil {
		return nil, false
	}
	eb, ok := c.stream.Extremes()
	if !ok || eb == nil || eb.Rows() == 0 {
		return nil, false
	}
	out := make([][]any, eb.Rows())
	for i := range out {
		out[i] = blockRowCells(eb, i)
	}
	return out, true
}

// Stats returns accumulated execution statistics from the underlying stream.
func (c *DynamicCursor) Stats() QueryStats {
	if c == nil || c.stream == nil {
		return QueryStats{}
	}
	return c.stream.Stats()
}

// Err returns any terminal error encountered during iteration.
func (c *DynamicCursor) Err() error {
	if c == nil {
		return nil
	}
	return c.err
}

// Close closes the underlying BlockStream cleanly.
func (c *DynamicCursor) Close() error {
	if c == nil || c.stream == nil {
		return nil
	}
	if c.err != nil {
		if ec, ok := c.stream.(errorCloser); ok {
			return ec.CloseWithError(c.err)
		}
	}
	return c.stream.Close()
}

func blockRowCells(blk ColumnBlock, rowIdx int) []any {
	cols := blk.Columns()
	out := make([]any, len(cols))
	for i := range cols {
		if cd, err := blk.Column(i); err == nil {
			out[i], _ = cd.Cell(rowIdx)
		}
	}
	return out
}
