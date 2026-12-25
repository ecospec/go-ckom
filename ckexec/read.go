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

type (
	sliceMaterializer interface {
		MaterializeSlice(reflect.Type) (any, bool)
	}
	DynamicCursor struct {
		stream BlockStream
		blk    ColumnBlock
		rowIdx int
		cols   []ColumnInfo
		err    error
	}
)

func joinCloseErr(dst *error, stream BlockStream) {
	if stream == nil {
		return
	}
	if cErr := stream.Close(); cErr != nil {
		if *dst == nil {
			*dst = cErr
		} else {
			*dst = errors.Join(*dst, cErr)
		}
	}
}
func compileForDriver(drv Executor, op string, q query.Executable) (query.CompiledPlan, error) {
	if drv == nil || q == nil {
		return query.CompiledPlan{}, validationError(op, "ckexec: nil Executor or query", nil)
	}
	plan, err := query.CompileForTarget(q, drv.CompileTarget())
	if err != nil {
		return query.CompiledPlan{}, validationError(op, err.Error(), err)
	}
	return plan, CheckCapabilities(plan.RequiredCaps, drv.Capabilities())
}
func openStream(ctx context.Context, drv Executor, op string, q query.Executable, opts []ExecOption) (BlockStream, query.CompiledPlan, error) {
	plan, err := compileForDriver(drv, op, q)
	if err != nil {
		return nil, query.CompiledPlan{}, err
	}
	stream, err := drv.QueryBlocks(ctx, plan, opts...)
	return stream, plan, err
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

func Scalar[T any](ctx context.Context, drv Executor, q query.Executable, opts ...ExecOption) (out T, err error) {
	stream, _, err := openStream(ctx, drv, "scalar", q, opts)
	if err != nil {
		return out, err
	}
	defer joinCloseErr(&err, stream)
	for {
		blk, nErr := stream.NextBlock(ctx)
		if errors.Is(nErr, io.EOF) {
			return out, ErrNoRows
		}
		if nErr != nil {
			err = nErr
			return out, err
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		ft, colName := reflect.TypeFor[T](), ""
		var v any
		cd, cErr := blk.Column(0)
		if cErr == nil {
			info := cd.Info()
			colName = info.Name
			if v, cErr = cd.Cell(0); cErr == nil {
				cErr = assignColCellValue(reflect.ValueOf(&out).Elem(), v, ft, info.Type)
			}
		}
		if cErr != nil {
			err = NewDecodeError("", colName, ft.String(), 0, v, cErr)
			return out, err
		}
		for nb, ne := stream.NextBlock(ctx); ne == nil && (nb == nil || nb.Rows() == 0); nb, ne = stream.NextBlock(ctx) {
		}
		return out, nil
	}
}

// ScanStructs executes q against drv and maps all result blocks (and any Native
// TCP WITH TOTALS block) into structs of type R using `ch` or `db` struct tags
// (defaulting to snake_case field names).
func ScanStructs[R any](ctx context.Context, drv Executor, q query.Executable, opts ...ExecOption) (Result[R], error) {
	rp, _ := ScanPlan[R]()
	return QueryMapped(ctx, drv, q, rp, opts...)
}
func QueryMapped[R any](ctx context.Context, drv Executor, q query.Executable, rp *RowPlan[R], opts ...ExecOption) (res Result[R], err error) {
	if err = rp.Err(); err != nil {
		return Result[R]{}, err
	}
	stream, _, err := openStream(ctx, drv, "query", q, opts)
	if err != nil {
		return Result[R]{}, err
	}
	defer joinCloseErr(&err, stream)
	if res.Rows, err = hydrateStream(ctx, stream, rp, nil); err != nil {
		return Result[R]{}, err
	}
	res.Stats = stream.Stats()
	if tb, ok := stream.Totals(); ok && tb != nil && tb.Rows() > 0 {
		if res.Totals, err = hydrateBlockSlice(tb, rp, nil); err != nil {
			return Result[R]{}, err
		}
	}
	return res, nil
}
func ReadInto[R any](ctx context.Context, drv Executor, q query.Executable, rp *RowPlan[R], dst *[]R, opts ...ExecOption) (stats QueryStats, err error) {
	if err = rp.Err(); err != nil {
		return QueryStats{}, err
	}
	if dst == nil {
		return QueryStats{}, validationError("read_into", "ckexec.ReadInto: nil destination slice", nil)
	}
	stream, _, err := openStream(ctx, drv, "read_into", q, opts)
	if err != nil {
		return QueryStats{}, err
	}
	defer joinCloseErr(&err, stream)
	rows, err := hydrateStream(ctx, stream, rp, (*dst)[:0])
	if err != nil {
		return QueryStats{}, err
	}
	*dst = rows
	return stream.Stats(), nil
}
func StreamMapped[R any](ctx context.Context, drv Executor, q query.Executable, rp *RowPlan[R], opts ...ExecOption) iter.Seq2[R, error] {
	return func(yield func(R, error) bool) {
		var zero R
		if ctx == nil {
			yield(zero, validationError("stream", "ckexec.StreamMapped: nil context", nil))
			return
		}
		if err := rp.Err(); err != nil {
			yield(zero, err)
			return
		}
		streamCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, _, err := openStream(streamCtx, drv, "stream", q, opts)
		if err != nil {
			yield(zero, err)
			return
		}
		finish := func() error {
			if stream == nil {
				return nil
			}
			cErr := stream.Close()
			stream = nil
			cancel()
			return cErr
		}
		defer func() { _ = finish() }()
		for {
			blk, err := stream.NextBlock(streamCtx)
			if err != nil {
				if errors.Is(err, io.EOF) {
					if cErr := finish(); cErr != nil {
						yield(zero, cErr)
					}
					return
				}
				if cErr := finish(); cErr != nil {
					err = errors.Join(err, cErr)
				}
				yield(zero, err)
				return
			}
			if blk != nil && blk.Rows() > 0 {
				if cont, decErr := streamBlockRows(blk, rp, yield); !cont {
					cErr := finish()
					if decErr != nil {
						if cErr != nil {
							decErr = errors.Join(decErr, cErr)
						}
						yield(zero, decErr)
					}
					return
				}
			}
		}
	}
}
func ReadBlocks(ctx context.Context, drv Executor, q query.Executable, fn func(ColumnBlock) error, opts ...ExecOption) (stats QueryStats, err error) {
	if fn == nil {
		return QueryStats{}, validationError("read_blocks", "ckexec.ReadBlocks: nil callback", nil)
	}
	stream, _, err := openStream(ctx, drv, "read_blocks", q, opts)
	if err != nil {
		return QueryStats{}, err
	}
	defer joinCloseErr(&err, stream)
	for {
		blk, nErr := stream.NextBlock(ctx)
		if errors.Is(nErr, io.EOF) {
			return stream.Stats(), nil
		}
		if nErr != nil {
			err = nErr
			return QueryStats{}, err
		}
		if blk != nil && blk.Rows() > 0 {
			if err = fn(blk); err != nil {
				return QueryStats{}, err
			}
		}
	}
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
	if blk != nil && col != nil {
		if src, name := exprBindInfo(col); name != "" {
			if idx := resolveColumnIndex(blk.Columns(), nil, src, name); idx >= 0 {
				cd, _ := blk.Column(idx)
				return extractColSlice[T](cd)
			}
		}
	}
	return nil, false
}

func QueryDynamic(ctx context.Context, drv Executor, q query.Executable, opts ...ExecOption) (*DynamicCursor, error) {
	stream, plan, err := openStream(ctx, drv, "query_dynamic", q, opts)
	if err != nil {
		return nil, err
	}
	cols := make([]ColumnInfo, len(plan.Projections))
	for i, p := range plan.Projections {
		cols[i] = ColumnInfo{p.Name, p.TypeSQL}
	}
	return &DynamicCursor{stream: stream, rowIdx: -1, cols: cols}, nil
}
func (c *DynamicCursor) Columns() []ColumnInfo {
	if c != nil {
		return c.cols
	}
	return nil
}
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
	if c != nil && c.stream != nil {
		return c.stream.Close()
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
func (c *DynamicCursor) Totals() ([]any, bool) {
	if c == nil || c.stream == nil {
		return nil, false
	}
	if blk, ok := c.stream.Totals(); ok && blk != nil && blk.Rows() > 0 {
		r, err := blockRowCells(blk, 0)
		return r, err == nil
	}
	return nil, false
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
