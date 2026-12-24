package ckexec

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func Run(ctx context.Context, drv Executor, q query.Executable, opts ...ExecOption) (ExecSummary, error) {
	plan, err := compileForDriver(drv, "run", q)
	if err != nil {
		return ExecSummary{}, err
	}
	return drv.ExecPlan(ctx, plan, opts...)
}

type (
	colBuffer interface {
		rows() int
		reset()
		flushTo(sink ColumnSliceSink, colIdx int) error
	}
	typedColBuffer[T any] struct {
		vals, borrowed     []T
		boxed              any
		boxedLen, boxedCap int
	}
	ColWriter[T any] struct{ buf *typedColBuffer[T] }
	InsertBlock      struct {
		spec    query.InsertSpec
		sink    ColumnSliceSink
		colIdx  map[string]int
		buffers []colBuffer
		state   uint8
	}
)

func (b *typedColBuffer[T]) materialize() {
	if len(b.borrowed) > 0 {
		b.vals = append(b.vals, b.borrowed...)
		b.borrowed = nil
	}
}
func (b *typedColBuffer[T]) rows() int {
	if len(b.borrowed) > 0 {
		return len(b.borrowed)
	}
	return len(b.vals)
}
func (b *typedColBuffer[T]) reset() {
	clear(b.vals)
	b.vals, b.borrowed = b.vals[:0], nil
}
func (b *typedColBuffer[T]) flushTo(sink ColumnSliceSink, colIdx int) error {
	if len(b.borrowed) > 0 {
		return sink.AppendColumnSlice(colIdx, b.borrowed)
	}
	if len(b.vals) == 0 {
		return nil
	}
	if b.boxed == nil || b.boxedLen != len(b.vals) || b.boxedCap != cap(b.vals) {
		b.boxed, b.boxedLen, b.boxedCap = b.vals, len(b.vals), cap(b.vals)
	}
	return sink.AppendColumnSlice(colIdx, b.boxed)
}

func (w *ColWriter[T]) Append(v T) {
	if w != nil && w.buf != nil {
		w.buf.materialize()
		w.buf.vals = append(w.buf.vals, v)
	}
}
func (w *ColWriter[T]) AppendSlice(vals []T) {
	if w == nil || w.buf == nil || len(vals) == 0 {
		return
	}
	if len(w.buf.vals) == 0 && len(w.buf.borrowed) == 0 {
		w.buf.borrowed = vals
		return
	}
	w.buf.materialize()
	w.buf.vals = append(w.buf.vals, vals...)
}
func (w *ColWriter[T]) Len() int {
	if w != nil && w.buf != nil {
		return w.buf.rows()
	}
	return 0
}

const ibOpen, ibCommitted, ibAborted, ibClosed uint8 = 0, 1, 2, 3

func NewInsertBlock(ctx context.Context, bx BatchExecutor, spec query.InsertSpec, opts ...ExecOption) (*InsertBlock, error) {
	if err := checkExec(bx, "insert_block", spec.RequiredCaps); err != nil {
		return nil, err
	}
	sink, err := bx.OpenInsert(ctx, spec, opts...)
	if err != nil {
		return nil, err
	}
	idx := make(map[string]int, len(spec.Columns))
	for _, c := range spec.Columns {
		idx[c.Name] = c.Index
	}
	return &InsertBlock{spec, sink, idx, make([]colBuffer, len(spec.Columns)), ibOpen}, nil
}
func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error) {
	if b == nil || b.state == ibClosed {
		return nil, validationError("insert_block", "ckexec.InsertBlock: closed", nil)
	}
	idx, ok := b.colIdx[col.ColumnName()]
	if !ok {
		return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q not in InsertSpec", col.ColumnName()), nil)
	}
	if b.buffers[idx] == nil {
		b.buffers[idx] = &typedColBuffer[T]{}
	}
	if tb, ok := b.buffers[idx].(*typedColBuffer[T]); ok {
		return &ColWriter[T]{tb}, nil
	}
	return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q type mismatch", col.ColumnName()), nil)
}
func (b *InsertBlock) Rows() int {
	if b != nil {
		for _, buf := range b.buffers {
			if buf != nil && buf.rows() > 0 {
				return buf.rows()
			}
		}
	}
	return 0
}
func (b *InsertBlock) pushBuffered() (int, error) {
	expected := -1
	for i, buf := range b.buffers {
		if buf == nil {
			continue
		}
		if n := buf.rows(); expected < 0 {
			expected = n
		} else if n != expected {
			return 0, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q has %d rows, want %d", b.spec.Columns[i].Name, n, expected), nil)
		}
	}
	for i, buf := range b.buffers {
		if expected > 0 && buf != nil {
			if err := buf.flushTo(b.sink, i); err != nil {
				return 0, err
			}
		}
	}
	return max(expected, 0), nil
}
func (b *InsertBlock) resetBuffers() {
	for _, buf := range b.buffers {
		if buf != nil {
			buf.reset()
		}
	}
}
func (b *InsertBlock) Flush(ctx context.Context) error {
	if b == nil || b.state != ibOpen {
		return validationError("insert_block", "ckexec.InsertBlock: closed or finished", nil)
	}
	if n, err := b.pushBuffered(); err != nil || n == 0 {
		return err
	}
	if err := b.sink.Flush(ctx); err != nil {
		return err
	}
	b.resetBuffers()
	return nil
}
func (b *InsertBlock) Reset() {
	if b != nil {
		b.resetBuffers()
		if b.sink != nil {
			b.sink.Reset()
		}
	}
}
func (b *InsertBlock) Commit(ctx context.Context) error {
	if b == nil || b.state > ibCommitted {
		return validationError("insert_block", "ckexec.InsertBlock: closed or aborted", nil)
	}
	if b.state == ibCommitted {
		return nil
	}
	if _, err := b.pushBuffered(); err != nil {
		return err
	}
	err := b.sink.Commit(ctx)
	b.resetBuffers()
	b.state = ibCommitted
	return err
}
func (b *InsertBlock) Abort(ctx context.Context) error {
	if b == nil || b.state != ibOpen {
		return nil
	}
	b.state = ibAborted
	b.resetBuffers()
	if b.sink != nil {
		return b.sink.Abort(ctx)
	}
	return nil
}
func (b *InsertBlock) Close() error {
	if b == nil || b.state == ibClosed {
		return nil
	}
	err := b.Abort(context.Background())
	if b.state = ibClosed; b.sink != nil {
		err = errors.Join(err, b.sink.Close())
	}
	clear(b.buffers)
	return err
}
func InsertStructs[R any](ctx context.Context, bx BatchExecutor, spec query.InsertSpec, rows []R, opts ...ExecOption) (err error) {
	if len(rows) == 0 {
		return nil
	}
	rt := reflect.TypeFor[R]()
	layout, err := tupleLayout(rt)
	if err != nil {
		return err
	}
	blk, err := NewInsertBlock(ctx, bx, spec, opts...)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = blk.Abort(ctx)
		}
		_ = blk.Close()
	}()
	for _, colSpec := range spec.Columns {
		idx := slices.IndexFunc(layout.ordered, func(d directFieldDesc) bool { return fieldColName(d) == colSpec.Name })
		if idx < 0 {
			return validationError("insert_structs", fmt.Sprintf("ckexec.InsertStructs: no field on %v matches %q", rt, colSpec.Name), nil)
		}
		if err = blk.sink.AppendColumnSlice(colSpec.Index, extractStructColumn(rows, layout.ordered[idx])); err != nil {
			return err
		}
	}
	return blk.Commit(ctx)
}
