package ckexec

import (
	"context"
	"errors"
	"io"
	"iter"
	"reflect"
	"slices"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
)

type errorCloser interface{ CloseWithError(error) error }
type sliceMaterializer interface {
	MaterializeSlice(reflect.Type) (any, bool)
}

func closeStreamErr(stream BlockStream, err error) error {
	if stream == nil {
		return nil
	}
	if err != nil {
		if ec, ok := stream.(errorCloser); ok {
			return ec.CloseWithError(err)
		}
	}
	return stream.Close()
}
func compileForDriver(drv Executor, q query.AnyQuery) (query.CompiledPlan, error) {
	if drv == nil || q == nil {
		return query.CompiledPlan{}, validationError("query", "ckexec: nil Executor or query", nil)
	}
	plan, err := q.ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return query.CompiledPlan{}, validationError("query", err.Error(), err)
	}
	return plan, CheckCapabilities(plan.RequiredCaps, drv.Capabilities())
}
func compileAndRun[T any](drv Executor, q query.AnyQuery, run func(query.CompiledPlan) (T, error)) (zero T, err error) {
	plan, err := compileForDriver(drv, q)
	if err != nil {
		return zero, err
	}
	return run(plan)
}
func openPlanStream(ctx context.Context, drv Executor, op string, plan query.CompiledPlan, opts []ExecOption) (BlockStream, error) {
	if err := checkExec(drv, op, plan.RequiredCaps); err != nil {
		return nil, err
	}
	return drv.QueryBlocks(ctx, plan, opts...)
}
func hydrateStream[R any](ctx context.Context, stream BlockStream, rp *RowPlan[R], rows []R) ([]R, error) {
	for {
		blk, err := stream.NextBlock(ctx)
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, err
		}
		if blk != nil && blk.Rows() > 0 {
			if rows, err = hydrateBlockSlice(blk, rp, rows); err != nil {
				return nil, err
			}
		}
	}
}
func Scalar[T any](ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (T, error) {
	return compileAndRun(drv, q, func(p query.CompiledPlan) (T, error) { return ScalarPlan[T](ctx, drv, p, opts...) })
}
func ScalarPlan[T any](ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (out T, err error) {
	stream, err := openPlanStream(ctx, drv, "scalar", plan, opts)
	if err != nil {
		return out, err
	}
	var termErr error
	defer func() { _ = closeStreamErr(stream, termErr) }()
	for {
		blk, nErr := stream.NextBlock(ctx)
		if nErr != nil {
			if errors.Is(nErr, io.EOF) {
				return out, ErrNoRows
			}
			termErr = nErr
			return out, nErr
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		ft, colName := reflect.TypeFor[T](), ""
		var v any
		cd, cErr := blk.Column(0)
		if cErr == nil {
			colName = cd.Info().Name
			if v, cErr = cd.Cell(0); cErr == nil {
				cErr = assignCellValue(reflect.ValueOf(&out).Elem(), v, ft)
			}
		}
		if cErr != nil {
			termErr = NewDecodeError("", colName, ft.String(), 0, v, cErr)
			return out, termErr
		}
		for nb, ne := stream.NextBlock(ctx); ne == nil && (nb == nil || nb.Rows() == 0); nb, ne = stream.NextBlock(ctx) {
		}
		return out, nil
	}
}
func ScanStructs[R any](ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (Result[R], error) {
	rp, _ := ScanPlan[R]()
	return QueryMapped(ctx, drv, q, rp, opts...)
}
func ScanPlanStructs[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (Result[R], error) {
	rp, _ := ScanPlan[R]()
	return QueryPlanMapped(ctx, drv, plan, rp, opts...)
}
func QueryMapped[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], opts ...ExecOption) (Result[R], error) {
	return compileAndRun(drv, q, func(p query.CompiledPlan) (Result[R], error) { return QueryPlanMapped(ctx, drv, p, rp, opts...) })
}
func QueryPlanMapped[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], opts ...ExecOption) (res Result[R], err error) {
	if err = rp.Err(); err != nil {
		return Result[R]{}, err
	}
	stream, err := openPlanStream(ctx, drv, "query", plan, opts)
	if err != nil {
		return Result[R]{}, err
	}
	defer func() { _ = closeStreamErr(stream, err) }()
	if res.Rows, err = hydrateStream(ctx, stream, rp, nil); err != nil {
		return Result[R]{}, err
	}
	res.Stats = stream.Stats()
	if tb, ok := stream.Totals(); ok && tb != nil && tb.Rows() > 0 {
		res.Totals, err = hydrateBlockSlice(tb, rp, nil)
	}
	if eb, ok := stream.Extremes(); err == nil && ok && eb != nil && eb.Rows() > 0 {
		res.Extremes, err = hydrateBlockSlice(eb, rp, nil)
	}
	if err != nil {
		return Result[R]{}, err
	}
	return res, nil
}
func ReadInto[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], dst *[]R, opts ...ExecOption) (QueryStats, error) {
	return compileAndRun(drv, q, func(p query.CompiledPlan) (QueryStats, error) { return ReadPlanInto(ctx, drv, p, rp, dst, opts...) })
}
func ReadPlanInto[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], dst *[]R, opts ...ExecOption) (stats QueryStats, err error) {
	if err = rp.Err(); err != nil {
		return QueryStats{}, err
	}
	if dst == nil {
		return QueryStats{}, validationError("read_into", "ckexec.ReadPlanInto: nil destination slice pointer", nil)
	}
	stream, err := openPlanStream(ctx, drv, "read_into", plan, opts)
	if err != nil {
		return QueryStats{}, err
	}
	defer func() { _ = closeStreamErr(stream, err) }()
	rows, err := hydrateStream(ctx, stream, rp, (*dst)[:0])
	if err != nil {
		return QueryStats{}, err
	}
	*dst = rows
	return stream.Stats(), nil
}
func StreamMapped[R any](ctx context.Context, drv Executor, q query.AnyQuery, rp *RowPlan[R], opts ...ExecOption) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		if err := rp.Err(); err != nil {
			yield(zero, err)
		} else if plan, err := compileForDriver(drv, q); err != nil {
			yield(zero, err)
		} else {
			StreamPlanMapped(ctx, drv, plan, rp, opts...)(yield)
		}
	}
}
func StreamPlanMapped[R any](ctx context.Context, drv Executor, plan query.CompiledPlan, rp *RowPlan[R], opts ...ExecOption) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		if err := rp.Err(); err != nil {
			yield(zero, err)
			return
		}
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := openPlanStream(streamCtx, drv, "stream", plan, opts)
		if err != nil {
			yield(zero, err)
			return
		}
		finish := func(termErr error) {
			if stream != nil {
				_ = closeStreamErr(stream, termErr)
				stream = nil
				cancel()
			}
		}
		defer finish(nil)
		for {
			blk, err := stream.NextBlock(streamCtx)
			if err != nil {
				if !errors.Is(err, io.EOF) {
					finish(err)
					yield(zero, err)
				}
				return
			}
			if blk != nil && blk.Rows() > 0 {
				if cont, decErr := streamBlockRows(blk, rp, yield); !cont {
					finish(decErr)
					if decErr != nil {
						yield(zero, decErr)
					}
					return
				}
			}
		}
	}
}
func ReadBlocks(ctx context.Context, drv Executor, q query.AnyQuery, fn func(ColumnBlock) error, opts ...ExecOption) (QueryStats, error) {
	return compileAndRun(drv, q, func(p query.CompiledPlan) (QueryStats, error) { return ReadPlanBlocks(ctx, drv, p, fn, opts...) })
}
func ReadPlanBlocks(ctx context.Context, drv Executor, plan query.CompiledPlan, fn func(ColumnBlock) error, opts ...ExecOption) (stats QueryStats, err error) {
	if fn == nil {
		return QueryStats{}, validationError("read_blocks", "ckexec.ReadPlanBlocks: nil callback", nil)
	}
	stream, err := openPlanStream(ctx, drv, "read_blocks", plan, opts)
	if err != nil {
		return QueryStats{}, err
	}
	defer func() { _ = closeStreamErr(stream, err) }()
	for {
		blk, nErr := stream.NextBlock(ctx)
		if errors.Is(nErr, io.EOF) {
			return stream.Stats(), nil
		}
		if nErr != nil {
			return QueryStats{}, nErr
		}
		if blk != nil && blk.Rows() > 0 {
			if err = fn(blk); err != nil {
				return QueryStats{}, err
			}
		}
	}
}
func findBlockColumnExpr(blk ColumnBlock, col expr.AnyExpr) ColumnData {
	if blk != nil && col != nil {
		if src, name := exprBindInfo(col); name != "" {
			if idx := resolveColumnIndex(blk.Columns(), nil, src, name); idx >= 0 {
				cd, _ := blk.Column(idx)
				return cd
			}
		}
	}
	return nil
}
func extractColSlice[T any](cd ColumnData) ([]T, bool) {
	if cd == nil {
		return nil, false
	}
	if s, ok := cd.RawSlice().([]T); ok {
		return s, true
	}
	if sm, ok := cd.(sliceMaterializer); ok {
		if raw, ok := sm.MaterializeSlice(reflect.TypeFor[[]T]()); ok {
			s, ok := raw.([]T)
			return s, ok
		}
	}
	return nil, false
}
func ColSlice[T any](blk ColumnBlock, col expr.TypedExpr[T]) ([]T, bool) {
	return extractColSlice[T](findBlockColumnExpr(blk, col))
}
func ColSliceAt[T any](blk ColumnBlock, colIdx int) ([]T, bool) {
	var cd ColumnData
	if blk != nil {
		cd, _ = blk.Column(colIdx)
	}
	return extractColSlice[T](cd)
}
func ColTicks(blk ColumnBlock, col expr.AnyExpr) ([]int64, bool) {
	if cd := findBlockColumnExpr(blk, col); cd != nil {
		return cd.RawTicks()
	}
	return nil, false
}
func ColBytes(blk ColumnBlock, col expr.AnyExpr) ([]byte, []uint32, bool) {
	if cd := findBlockColumnExpr(blk, col); cd != nil {
		return cd.RawBytes()
	}
	return nil, nil, false
}

type DynamicCursor struct {
	stream BlockStream
	blk    ColumnBlock
	rowIdx int
	cols   []ColumnInfo
	err    error
}

func QueryDynamic(ctx context.Context, drv Executor, q query.AnyQuery, opts ...ExecOption) (*DynamicCursor, error) {
	return compileAndRun(drv, q, func(p query.CompiledPlan) (*DynamicCursor, error) { return QueryPlanDynamic(ctx, drv, p, opts...) })
}
func QueryPlanDynamic(ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (*DynamicCursor, error) {
	stream, err := openPlanStream(ctx, drv, "query_dynamic", plan, opts)
	if err != nil {
		return nil, err
	}
	cols := make([]ColumnInfo, len(plan.Projections))
	for i, p := range plan.Projections {
		cols[i] = ColumnInfo{Name: p.Name, Type: p.TypeSQL}
	}
	return &DynamicCursor{stream: stream, rowIdx: -1, cols: cols}, nil
}
func (c *DynamicCursor) Columns() []ColumnInfo {
	if c != nil {
		return c.cols
	}
	return nil
}
func (c *DynamicCursor) Next(ctx context.Context) bool {
	for c != nil && c.err == nil {
		if c.blk != nil && c.rowIdx+1 < c.blk.Rows() {
			c.rowIdx++
			return true
		}
		blk, err := c.stream.NextBlock(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.err = err
			}
			return false
		}
		if blk != nil {
			c.blk, c.rowIdx = blk, -1
			if cols := blk.Columns(); len(cols) > 0 {
				c.cols = cols
			}
		}
	}
	return false
}
func (c *DynamicCursor) Row() ([]any, error) {
	if c == nil || c.blk == nil || c.rowIdx < 0 {
		return nil, validationError("query_dynamic", "ckexec.DynamicCursor: not positioned on a row", nil)
	}
	return blockRowCells(c.blk, c.rowIdx)
}
func (c *DynamicCursor) Get(name string) (any, bool) {
	if c != nil && c.blk != nil && c.rowIdx >= 0 {
		if idx := slices.IndexFunc(c.cols, func(col ColumnInfo) bool { return col.Name == name }); idx >= 0 {
			if cd, err := c.blk.Column(idx); err == nil {
				v, err := cd.Cell(c.rowIdx)
				return v, err == nil
			}
		}
	}
	return nil, false
}
func (c *DynamicCursor) auxRows(ext bool) ([][]any, bool) {
	if c == nil || c.stream == nil {
		return nil, false
	}
	var blk ColumnBlock
	var ok bool
	if ext {
		blk, ok = c.stream.Extremes()
	} else {
		blk, ok = c.stream.Totals()
	}
	if !ok || blk == nil || blk.Rows() == 0 {
		return nil, false
	}
	out := make([][]any, blk.Rows())
	for i := range out {
		out[i], _ = blockRowCells(blk, i)
	}
	return out, true
}
func (c *DynamicCursor) Totals() ([]any, bool) {
	if rows, ok := c.auxRows(false); ok {
		return rows[0], true
	}
	return nil, false
}
func (c *DynamicCursor) Extremes() ([][]any, bool) { return c.auxRows(true) }
func (c *DynamicCursor) Stats() QueryStats {
	if c != nil && c.stream != nil {
		return c.stream.Stats()
	}
	return QueryStats{}
}
func (c *DynamicCursor) Err() error {
	if c != nil {
		return c.err
	}
	return nil
}
func (c *DynamicCursor) Close() error {
	if c != nil {
		return closeStreamErr(c.stream, c.err)
	}
	return nil
}
func blockRowCells(blk ColumnBlock, rowIdx int) ([]any, error) {
	cols := blk.Columns()
	out := make([]any, len(cols))
	for i := range cols {
		cd, err := blk.Column(i)
		if err == nil {
			out[i], err = cd.Cell(rowIdx)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
