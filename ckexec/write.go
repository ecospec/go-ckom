package ckexec

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"

	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

// Run compiles and executes a non-row-returning statement (such as DDL,
// query.InsertInto(...).Row(...), or ckadmin statements) on drv.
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
		bx      BatchExecutor
		opts    []ExecOption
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

// NewInsertBlock creates a reusable columnar batch writer for spec.
// Intermediate chunks may be streamed via Flush; after Commit, calling Reset
// preserves allocated column buffers for subsequent committed batches until Close.
func NewInsertBlock(ctx context.Context, bx BatchExecutor, spec query.InsertSpec, opts ...ExecOption) (*InsertBlock, error) {
	if ctx == nil {
		return nil, validationError("insert_block", "ckexec.NewInsertBlock: nil context", nil)
	}
	if err := checkExec(bx, "insert_block", spec.RequiredCaps); err != nil {
		return nil, err
	}
	idx := make(map[string]int, len(spec.Columns))
	for _, c := range spec.Columns {
		idx[c.Name] = c.Index
	}
	return &InsertBlock{bx, slices.Clone(opts), spec, nil, idx, make([]colBuffer, len(spec.Columns)), ibOpen}, nil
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
func (b *InsertBlock) validateBufferedRows() (int, error) {
	maxRows := 0
	for _, buf := range b.buffers {
		if buf != nil {
			if n := buf.rows(); n > maxRows {
				maxRows = n
			}
		}
	}
	if maxRows == 0 {
		return 0, nil
	}
	for i, buf := range b.buffers {
		n := 0
		if buf != nil {
			n = buf.rows()
		}
		if n != maxRows {
			colName := strconv.Itoa(i)
			if i < len(b.spec.Columns) && b.spec.Columns[i].Name != "" {
				colName = b.spec.Columns[i].Name
			}
			return 0, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q has %d rows, want %d", colName, n, maxRows), nil)
		}
	}
	return maxRows, nil
}
func (b *InsertBlock) ensureSink(ctx context.Context) error {
	if b.sink != nil {
		return nil
	}
	sink, err := b.bx.OpenInsert(ctx, b.spec, b.opts...)
	if err != nil {
		return err
	}
	b.sink = sink
	b.state = ibOpen
	return nil
}
func (b *InsertBlock) pushBuffered(ctx context.Context) (int, error) {
	expected, err := b.validateBufferedRows()
	if err != nil || expected == 0 {
		return 0, err
	}
	if err := b.ensureSink(ctx); err != nil {
		return 0, err
	}
	for i, buf := range b.buffers {
		if err := buf.flushTo(b.sink, i); err != nil {
			return 0, err
		}
	}
	return expected, nil
}
func (b *InsertBlock) resetBuffers() {
	for _, buf := range b.buffers {
		if buf != nil {
			buf.reset()
		}
	}
}
func (b *InsertBlock) detachFinishedSink() error {
	if b.sink == nil {
		return nil
	}
	err := b.sink.Close()
	b.sink = nil
	return err
}
func (b *InsertBlock) Flush(ctx context.Context) error {
	if b == nil || b.state == ibClosed || b.state == ibAborted {
		return validationError("insert_block", "ckexec.InsertBlock: closed or aborted", nil)
	}
	if b.state == ibCommitted && b.Rows() == 0 {
		return validationError("insert_block", "ckexec.InsertBlock: already committed; call Reset or append new rows before Flush", nil)
	}
	if b.state == ibCommitted {
		_ = b.detachFinishedSink()
		b.state = ibOpen
	}
	if n, err := b.pushBuffered(ctx); err != nil || n == 0 {
		return err
	}
	if err := b.sink.Flush(ctx); err != nil {
		return err
	}
	b.resetBuffers()
	return nil
}
func (b *InsertBlock) Reset() {
	if b == nil || b.state == ibClosed {
		return
	}
	b.resetBuffers()
	if b.state == ibCommitted || b.state == ibAborted {
		_ = b.detachFinishedSink()
		b.state = ibOpen
		return
	}
	if b.sink != nil {
		b.sink.Reset()
	}
}
func (b *InsertBlock) Commit(ctx context.Context) error {
	if b == nil || b.state == ibClosed || b.state == ibAborted {
		return validationError("insert_block", "ckexec.InsertBlock: closed or aborted", nil)
	}
	if b.state == ibCommitted && b.Rows() == 0 {
		return nil
	}
	if b.state == ibCommitted {
		_ = b.detachFinishedSink()
		b.state = ibOpen
	}
	n, err := b.pushBuffered(ctx)
	if err != nil {
		return err
	}
	if n == 0 && b.sink == nil {
		if err := b.ensureSink(ctx); err != nil {
			return err
		}
	}
	err = b.sink.Commit(ctx)
	b.resetBuffers()
	closeErr := b.detachFinishedSink()
	b.state = ibCommitted
	return cmp.Or(err, closeErr)
}
func (b *InsertBlock) Abort(ctx context.Context) error {
	if b == nil || b.state != ibOpen {
		return nil
	}
	b.state = ibAborted
	b.resetBuffers()
	var err error
	if b.sink != nil {
		err = b.sink.Abort(ctx)
	}
	return errors.Join(err, b.detachFinishedSink())
}
func (b *InsertBlock) Close() error {
	if b == nil || b.state == ibClosed {
		return nil
	}
	err := b.Abort(context.Background())
	if b.state = ibClosed; b.sink != nil {
		err = errors.Join(err, b.detachFinishedSink())
	}
	clear(b.buffers)
	return err
}

// InsertStructs extracts exported struct fields matching spec.Columns (`ch`/`db`
// tags or snake_case names) into columnar slices and commits a single batch.
// Requires a BatchExecutor (ckexec/chgo or ckexec/clickhousev2); for stdsql use
// ckexec.Run with query.InsertInto(tbl).Row(...).
func InsertStructs[R any](ctx context.Context, bx BatchExecutor, spec query.InsertSpec, rows []R, opts ...ExecOption) (err error) {
	if len(rows) == 0 {
		return nil
	}
	rt := reflect.TypeFor[R]()
	layout, err := tupleLayout(rt)
	if err != nil {
		return err
	}
	slicesToSend := make([]any, len(spec.Columns))
	for _, colSpec := range spec.Columns {
		idx := slices.IndexFunc(layout.ordered, func(d directFieldDesc) bool { return fieldColName(d) == colSpec.Name })
		if idx < 0 {
			return validationError("insert_structs", fmt.Sprintf("ckexec.InsertStructs: no field on %v matches %q", rt, colSpec.Name), nil)
		}
		slicesToSend[colSpec.Index] = extractStructColumn(rows, layout.ordered[idx])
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
	if err = blk.ensureSink(ctx); err != nil {
		return err
	}
	for i, sl := range slicesToSend {
		if err = blk.sink.AppendColumnSlice(i, sl); err != nil {
			return err
		}
	}
	err = blk.sink.Commit(ctx)
	closeErr := blk.detachFinishedSink()
	blk.state = ibCommitted
	return cmp.Or(err, closeErr)
}
