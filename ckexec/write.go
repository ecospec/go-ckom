package ckexec

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

// Run validates capabilities and executes a compiled DDL, DML, ckadmin, or cksql plan.
func Run(ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	if drv == nil {
		return ExecSummary{}, validationError("run", "ckexec.Run: nil Executor", nil)
	}
	if err := CheckCapabilities(plan.RequiredCaps, drv.Capabilities()); err != nil {
		return ExecSummary{}, err
	}
	return drv.ExecPlan(ctx, plan, opts...)
}

type colBuffer interface {
	rows() int
	bytes() int
	reset()
	flushTo(sink ColumnSliceSink, colIdx int) error
}

type typedColBuffer[T any] struct {
	vals       []T
	ticks      []int64  // fast path for AppendTicks on ColWriter[time.Time]
	packed     []byte   // fast path for AppendBytes on ColWriter[string]
	offsets    []uint32 // cumulative end-offsets for packed
	elemSize   int
	isString   bool
	byteTotals int
}

func newTypedColBuffer[T any]() *typedColBuffer[T] {
	rt := reflect.TypeFor[T]()
	sz := int(rt.Size())
	return &typedColBuffer[T]{
		elemSize: sz,
		isString: rt.Kind() == reflect.String,
	}
}

func (b *typedColBuffer[T]) rows() int {
	if len(b.ticks) > 0 {
		return len(b.ticks)
	}
	if len(b.offsets) > 0 {
		return len(b.offsets)
	}
	return len(b.vals)
}

func (b *typedColBuffer[T]) bytes() int {
	if len(b.ticks) > 0 {
		return len(b.ticks) * 8
	}
	if len(b.offsets) > 0 {
		return len(b.packed) + len(b.offsets)*4
	}
	if b.isString {
		return b.byteTotals
	}
	return len(b.vals) * b.elemSize
}

func (b *typedColBuffer[T]) reset() {
	clear(b.vals)
	b.vals = b.vals[:0]
	b.ticks = b.ticks[:0]
	b.packed = b.packed[:0]
	b.offsets = b.offsets[:0]
	b.byteTotals = 0
}

func (b *typedColBuffer[T]) flushTo(sink ColumnSliceSink, colIdx int) error {
	if len(b.ticks) > 0 {
		return sink.AppendColumnTicks(colIdx, b.ticks)
	}
	if len(b.offsets) > 0 {
		return sink.AppendColumnBytes(colIdx, b.packed, b.offsets)
	}
	if len(b.vals) == 0 {
		return nil
	}
	return sink.AppendColumnSlice(colIdx, b.vals)
}

// ColWriter appends typed values or contiguous slices into a reusable InsertBlock column buffer
// with zero per-row boxing or re-allocation across Flush/Reset cycles.
type ColWriter[T any] struct {
	buf *typedColBuffer[T]
}

// Append adds a single typed value T to the column buffer.
func (w *ColWriter[T]) Append(v T) {
	if w == nil || w.buf == nil {
		return
	}
	w.buf.vals = append(w.buf.vals, v)
	if w.buf.isString {
		if s, ok := any(v).(string); ok {
			w.buf.byteTotals += len(s)
		}
	}
}

// AppendSlice appends a contiguous []T slice into the column buffer.
func (w *ColWriter[T]) AppendSlice(vals []T) {
	if w == nil || w.buf == nil || len(vals) == 0 {
		return
	}
	w.buf.vals = append(w.buf.vals, vals...)
	if w.buf.isString {
		if ss, ok := any(vals).([]string); ok {
			for _, s := range ss {
				w.buf.byteTotals += len(s)
			}
		}
	}
}

// Len returns the number of buffered rows currently held in this column writer.
func (w *ColWriter[T]) Len() int {
	if w == nil || w.buf == nil {
		return 0
	}
	return w.buf.rows()
}

// AppendTicks appends raw int64 DateTime64 ticks directly into a time.Time, Ticks64,
// or DateTime64 ColWriter, retaining backing buffer capacity across Flush/Reset cycles.
func AppendTicks[T time.Time | cktype.Ticks64 | cktype.DateTime64](w *ColWriter[T], ticks []int64) error {
	if w == nil || w.buf == nil {
		return validationError("insert_block", "ckexec.AppendTicks: nil ColWriter", nil)
	}
	if len(w.buf.vals) > 0 {
		return validationError("insert_block", "ckexec.AppendTicks: cannot mix Append and AppendTicks in the same unflushed block", nil)
	}
	w.buf.ticks = append(w.buf.ticks, ticks...)
	return nil
}

// AppendBytes appends raw [][]byte rows directly into a string ColWriter's packed byte
// arena retaining backing buffer capacity across Flush/Reset cycles.
func AppendBytes(w *ColWriter[string], rows [][]byte) error {
	if w == nil || w.buf == nil {
		return validationError("insert_block", "ckexec.AppendBytes: nil ColWriter", nil)
	}
	if len(w.buf.vals) > 0 {
		return validationError("insert_block", "ckexec.AppendBytes: cannot mix Append(string) and AppendBytes in the same unflushed block", nil)
	}
	for _, r := range rows {
		w.buf.packed = append(w.buf.packed, r...)
		w.buf.offsets = append(w.buf.offsets, uint32(len(w.buf.packed)))
	}
	return nil
}

// InsertBlock is a reusable streaming columnar batch writer driven by a decoupled query.InsertSpec.
// Flush pushes the current block to the underlying ColumnSliceSink and resets all column
// buffers while retaining their backing slice capacity for zero-alloc reuse.
type InsertBlock struct {
	spec      query.InsertSpec
	sink      ColumnSliceSink
	colIdx    map[string]int
	buffers   []colBuffer
	committed bool
	aborted   bool
	closed    bool
}

// NewInsertBlock opens a reusable columnar InsertBlock on bx from spec.
func NewInsertBlock(ctx context.Context, bx BatchExecutor, spec query.InsertSpec, opts ...ExecOption) (*InsertBlock, error) {
	if bx == nil {
		return nil, validationError("insert_block", "ckexec.NewInsertBlock: nil BatchExecutor", nil)
	}
	if err := CheckCapabilities(spec.RequiredCaps, bx.Capabilities()); err != nil {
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
	return &InsertBlock{
		spec:    spec,
		sink:    sink,
		colIdx:  idx,
		buffers: make([]colBuffer, len(spec.Columns)),
	}, nil
}

// Col binds a writable schema.Col[T] or schema.EphemeralCol[T] (via schema.InsertCol[T])
// to a typed *ColWriter[T]. Passing a schema.ComputedCol[T] fails at compile time.
func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error) {
	if b == nil || b.closed {
		return nil, validationError("insert_block", "ckexec.InsertBlock.Col: InsertBlock is closed", nil)
	}
	idx, ok := b.colIdx[col.ColumnName()]
	if !ok {
		return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock.Col: column %q not in InsertSpec", col.ColumnName()), nil)
	}
	if existing := b.buffers[idx]; existing != nil {
		if tb, ok := existing.(*typedColBuffer[T]); ok {
			return &ColWriter[T]{buf: tb}, nil
		}
		return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock.Col: column %q already bound with different type", col.ColumnName()), nil)
	}
	tb := newTypedColBuffer[T]()
	b.buffers[idx] = tb
	return &ColWriter[T]{buf: tb}, nil
}

// Rows returns the number of rows currently buffered in the InsertBlock.
func (b *InsertBlock) Rows() int {
	if b == nil {
		return 0
	}
	for _, buf := range b.buffers {
		if buf != nil {
			if n := buf.rows(); n > 0 {
				return n
			}
		}
	}
	return 0
}

// Bytes returns the approximate buffered payload size in bytes across all bound columns.
func (b *InsertBlock) Bytes() int {
	if b == nil {
		return 0
	}
	total := 0
	for _, buf := range b.buffers {
		if buf != nil {
			total += buf.bytes()
		}
	}
	return total
}

func (b *InsertBlock) validateRowAlignment() (int, error) {
	expected := -1
	for i, buf := range b.buffers {
		if buf == nil {
			continue
		}
		n := buf.rows()
		if expected < 0 {
			expected = n
			continue
		}
		if n != expected {
			return 0, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q has %d rows, expected %d", b.spec.Columns[i].Name, n, expected), nil)
		}
	}
	if expected < 0 {
		return 0, nil
	}
	return expected, nil
}

// Flush pushes all currently buffered column slices into the underlying sink, flushes a
// streaming block, and resets all buffers while retaining backing slice capacity.
func (b *InsertBlock) Flush(ctx context.Context) error {
	if b == nil || b.closed {
		return validationError("insert_block", "ckexec.InsertBlock: already closed", nil)
	}
	if b.committed || b.aborted {
		return validationError("insert_block", "ckexec.InsertBlock: already finished", nil)
	}
	rowCount, err := b.validateRowAlignment()
	if err != nil {
		return err
	}
	if rowCount == 0 {
		return nil
	}
	for i, buf := range b.buffers {
		if buf == nil {
			continue
		}
		if err := buf.flushTo(b.sink, i); err != nil {
			return err
		}
	}
	if err := b.sink.Flush(ctx); err != nil {
		return err
	}
	b.resetBuffersOnly()
	return nil
}

func (b *InsertBlock) resetBuffersOnly() {
	for _, buf := range b.buffers {
		if buf != nil {
			buf.reset()
		}
	}
}

// Reset clears all buffered columns retaining backing capacity and resets the sink's staging buffers.
func (b *InsertBlock) Reset() {
	if b == nil {
		return
	}
	b.resetBuffersOnly()
	if b.sink != nil {
		b.sink.Reset()
	}
}

// Commit flushes any remaining buffered rows and commits the batch stream.
func (b *InsertBlock) Commit(ctx context.Context) error {
	if b == nil || b.closed {
		return validationError("insert_block", "ckexec.InsertBlock: already closed", nil)
	}
	if b.committed {
		return nil
	}
	if b.aborted {
		return validationError("insert_block", "ckexec.InsertBlock: already aborted", nil)
	}
	rowCount, err := b.validateRowAlignment()
	if err != nil {
		return err
	}
	if rowCount > 0 {
		for i, buf := range b.buffers {
			if buf != nil && buf.rows() > 0 {
				if err := buf.flushTo(b.sink, i); err != nil {
					return err
				}
			}
		}
	}
	err = b.sink.Commit(ctx)
	b.resetBuffersOnly()
	b.committed = true
	return err
}

// Abort cancels the batch stream without committing.
func (b *InsertBlock) Abort(ctx context.Context) error {
	if b == nil || b.aborted || b.committed {
		return nil
	}
	b.aborted = true
	b.resetBuffersOnly()
	if b.sink != nil {
		return b.sink.Abort(ctx)
	}
	return nil
}

// Close idempotently releases the underlying sink. If the InsertBlock has neither
// been committed nor aborted, Close safely aborts it before closing.
func (b *InsertBlock) Close() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	var abortErr error
	if !b.committed && !b.aborted && b.sink != nil {
		b.aborted = true
		abortErr = b.sink.Abort(context.Background())
	}
	var closeErr error
	if b.sink != nil {
		closeErr = b.sink.Close()
	}
	return errors.Join(abortErr, closeErr)
}

// InsertStructs performs ergonomic struct-slice columnar insertion matching `ch:"col"` / `db:"col"`
// tags or snake_case field names against spec.Columns, pushing typed slices and committing.
func InsertStructs[R any](ctx context.Context, bx BatchExecutor, spec query.InsertSpec, rows []R, opts ...ExecOption) error {
	if len(rows) == 0 {
		return nil
	}
	rt := reflect.TypeFor[R]()
	layout, err := cachedStructLayout(rt)
	if err != nil {
		return err
	}
	if layout.embeddedPtr != "" {
		return fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, rt, layout.embeddedPtr)
	}
	fieldByName := make(map[string]directFieldDesc, len(layout.ordered))
	for _, d := range layout.ordered {
		nm := d.tagName
		if nm == "" {
			nm = toSnake(d.name)
		}
		fieldByName[nm] = d
	}
	blk, err := NewInsertBlock(ctx, bx, spec, opts...)
	if err != nil {
		return err
	}
	defer func() { _ = blk.Close() }()

	n := len(rows)
	for _, colSpec := range spec.Columns {
		fd, ok := fieldByName[colSpec.Name]
		if !ok {
			_ = blk.Abort(ctx)
			return validationError("insert_structs", fmt.Sprintf("ckexec.InsertStructs: no struct field on %v matches InsertSpec column %q", rt, colSpec.Name), nil)
		}
		colSlice := reflect.MakeSlice(reflect.SliceOf(fd.fieldType), n, n)
		for i := range n {
			rv := reflect.ValueOf(&rows[i]).Elem()
			colSlice.Index(i).Set(rv.FieldByIndex(fd.indexPath))
		}
		if err := blk.sink.AppendColumnSlice(colSpec.Index, colSlice.Interface()); err != nil {
			_ = blk.Abort(ctx)
			return err
		}
	}
	return blk.Commit(ctx)
}
