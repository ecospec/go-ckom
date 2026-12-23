package ckexec

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func Run(ctx context.Context, drv Executor, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error) {
	if err := checkExec(drv, "run", plan.RequiredCaps); err != nil {
		return ExecSummary{}, err
	}
	return drv.ExecPlan(ctx, plan, opts...)
}

type colBuffer interface {
	rows() int
	bytes() int
	reset()
	release()
	flushTo(sink ColumnSliceSink, colIdx int) error
}

var colSlicePools sync.Map

func colSlicePoolFor(rt reflect.Type) *sync.Pool {
	if v, ok := colSlicePools.Load(rt); ok {
		return v.(*sync.Pool)
	}
	p, _ := colSlicePools.LoadOrStore(rt, &sync.Pool{})
	return p.(*sync.Pool)
}

type typedColBuffer[T any] struct {
	vals                  []T
	ticks                 []int64
	packed                []byte
	offsets               []uint32
	elemSize, byteTotals  int
	isString, hasPointers bool
	pool                  *sync.Pool
}

func typeHasPointers(t reflect.Type) bool {
	switch k := t.Kind(); {
	case k == reflect.Bool || (k >= reflect.Int && k <= reflect.Complex128):
		return false
	case k == reflect.Array:
		return typeHasPointers(t.Elem())
	case k == reflect.Struct:
		for i := range t.NumField() {
			if typeHasPointers(t.Field(i).Type) {
				return true
			}
		}
		return false
	}
	return true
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
	if b.hasPointers {
		clear(b.vals)
	}
	b.vals, b.ticks, b.packed, b.offsets, b.byteTotals = b.vals[:0], b.ticks[:0], b.packed[:0], b.offsets[:0], 0
}
func (b *typedColBuffer[T]) release() {
	b.reset()
	if b.pool != nil && cap(b.vals) > 0 && b.elemSize > 0 && cap(b.vals) <= (1<<20)/b.elemSize {
		s := b.vals
		b.vals = nil
		b.pool.Put(&s)
	} else {
		b.vals = nil
	}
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

type ColWriter[T any] struct{ buf *typedColBuffer[T] }

func (w *ColWriter[T]) Append(v T) {
	if w != nil && w.buf != nil {
		w.buf.vals = append(w.buf.vals, v)
		if w.buf.isString {
			w.buf.byteTotals += len(any(v).(string))
		}
	}
}
func (w *ColWriter[T]) AppendSlice(vals []T) {
	if w != nil && w.buf != nil && len(vals) > 0 {
		w.buf.vals = append(w.buf.vals, vals...)
		if w.buf.isString {
			for _, s := range any(vals).([]string) {
				w.buf.byteTotals += len(s)
			}
		}
	}
}
func (w *ColWriter[T]) Len() int {
	if w != nil && w.buf != nil {
		return w.buf.rows()
	}
	return 0
}
func checkColWriter[T any](w *ColWriter[T], fn string) error {
	if w == nil || w.buf == nil {
		return validationError("insert_block", "ckexec."+fn+": nil ColWriter", nil)
	}
	if len(w.buf.vals) > 0 {
		return validationError("insert_block", "ckexec."+fn+": cannot mix Append and "+fn+" in the same unflushed block", nil)
	}
	return nil
}
func AppendTicks[T time.Time | cktype.Ticks64 | cktype.DateTime64](w *ColWriter[T], ticks []int64) error {
	if err := checkColWriter(w, "AppendTicks"); err != nil {
		return err
	}
	w.buf.ticks = append(w.buf.ticks, ticks...)
	return nil
}
func growLen[T any](s []T, add int) []T {
	need := len(s) + add
	if cap(s) >= need {
		return s[:need]
	}
	grown := make([]T, need, max(need, cap(s)*2))
	copy(grown, s)
	return grown
}
func AppendBytes(w *ColWriter[string], rows [][]byte) error {
	if err := checkColWriter(w, "AppendBytes"); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	total := 0
	for _, r := range rows {
		total += len(r)
	}
	b := w.buf
	pos, offBase := len(b.packed), len(b.offsets)
	b.packed, b.offsets = growLen(b.packed, total), growLen(b.offsets, len(rows))
	packed, offs := b.packed, b.offsets[offBase:]
	_ = offs[len(rows)-1]
	if total > 0 {
		_ = packed[pos+total-1]
	}
	for i, r := range rows {
		n := len(r)
		if n > 0 {
			dst := packed[pos : pos+n]
			if n >= 8 && n <= 16 {
				copy(dst[:8], r[:8])
				copy(dst[n-8:], r[n-8:])
			} else if n < 8 {
				if n >= 4 {
					copy(dst[:4], r[:4])
					copy(dst[n-4:], r[n-4:])
				} else {
					for k := range n {
						dst[k] = r[k]
					}
				}
			} else {
				copy(dst, r)
			}
			pos += n
		}
		offs[i] = uint32(pos)
	}
	return nil
}

const (
	ibOpen, ibCommitted, ibAborted, ibClosed uint8 = 0, 1, 2, 3
)

type InsertBlock struct {
	spec    query.InsertSpec
	sink    ColumnSliceSink
	colIdx  map[string]int
	buffers []colBuffer
	state   uint8
}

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
	return &InsertBlock{spec: spec, sink: sink, colIdx: idx, buffers: make([]colBuffer, len(spec.Columns))}, nil
}
func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error) {
	if b == nil || b.state == ibClosed {
		return nil, validationError("insert_block", "ckexec.InsertBlock.Col: InsertBlock is closed", nil)
	}
	idx, ok := b.colIdx[col.ColumnName()]
	if !ok {
		return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock.Col: column %q not in InsertSpec", col.ColumnName()), nil)
	}
	if b.buffers[idx] == nil {
		rt := reflect.TypeFor[T]()
		p := colSlicePoolFor(rt)
		var vals []T
		if v := p.Get(); v != nil {
			vals = (*v.(*[]T))[:0]
		}
		b.buffers[idx] = &typedColBuffer[T]{vals: vals, elemSize: int(rt.Size()), isString: rt.Kind() == reflect.String, hasPointers: typeHasPointers(rt), pool: p}
	}
	if tb, ok := b.buffers[idx].(*typedColBuffer[T]); ok {
		return &ColWriter[T]{buf: tb}, nil
	}
	return nil, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock.Col: column %q already bound with different type", col.ColumnName()), nil)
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
func (b *InsertBlock) Bytes() (total int) {
	if b != nil {
		for _, buf := range b.buffers {
			if buf != nil {
				total += buf.bytes()
			}
		}
	}
	return total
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
			return 0, validationError("insert_block", fmt.Sprintf("ckexec.InsertBlock: column %q has %d rows, expected %d", b.spec.Columns[i].Name, n, expected), nil)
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
		return validationError("insert_block", "ckexec.InsertBlock: already closed or finished", nil)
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
		return validationError("insert_block", "ckexec.InsertBlock: already closed or aborted", nil)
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
	for i, buf := range b.buffers {
		if buf != nil {
			buf.release()
			b.buffers[i] = nil
		}
	}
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
			return validationError("insert_structs", fmt.Sprintf("ckexec.InsertStructs: no struct field on %v matches InsertSpec column %q", rt, colSpec.Name), nil)
		}
		fd := layout.ordered[idx]
		colSlice := reflect.MakeSlice(reflect.SliceOf(fd.fieldType), len(rows), len(rows))
		for i := range rows {
			colSlice.Index(i).Set(reflect.ValueOf(&rows[i]).Elem().FieldByIndex(fd.indexPath))
		}
		if err = blk.sink.AppendColumnSlice(colSpec.Index, colSlice.Interface()); err != nil {
			return err
		}
	}
	return blk.Commit(ctx)
}
