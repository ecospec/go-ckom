//go:build !purego

package ckexec

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"runtime"
	"time"
	"unsafe"

	"github.com/ecospec/go-ckom/cktype"
)

type (
	tileCopyFn    func(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) bool
	colExtractFn  func(base unsafe.Pointer, elemSz uintptr, n int) any
	fieldFastPath struct{ copyFn tileCopyFn }
	Binder[R any] struct {
		rt         reflect.Type
		base, size uintptr
		layout     structLayout
		seen       map[uintptr]struct{}
		fields     []boundField
		err        error
	}
	directOps struct {
		copy    tileCopyFn
		extract colExtractFn
	}
	resolvedBinding struct {
		copyFn    tileCopyFn
		offset    uintptr
		col       ColumnData
		colName   string
		raw       any
		fieldType reflect.Type
	}
)

func newBoundField(sourceName, colName string, colIdx int, d directFieldDesc) boundField {
	return boundField{
		sourceName: sourceName, colName: colName, colIndex: colIdx,
		offset: d.offset, indexPath: d.indexPath, fieldType: d.fieldType,
		fieldFastPath: fieldFastPath{copyFn: directTypeOps[d.fieldType].copy},
	}
}

func (b *Binder[R]) addField(dst any, ft reflect.Type, sourceName, colName string, colIdx int) {
	rv := reflect.ValueOf(dst)
	if b.failIf(!rv.IsValid() || rv.IsNil(), "ckexec.Bind: nil destination field pointer") {
		return
	}
	addr := rv.Pointer()
	if b.failIf(b.size == 0 || addr < b.base || addr >= b.base+b.size, fmt.Sprintf("ckexec.Bind: destination pointer outside %v", b.rt)) {
		return
	}
	off := addr - b.base
	desc, ok := b.layout.fieldsByKey[fieldKey{off, ft}]
	if b.failIf(!ok, fmt.Sprintf("ckexec.Bind: offset %d (%v) not a direct field of %v", off, ft, b.rt)) {
		return
	}
	if _, dup := b.seen[off]; b.failIf(dup, fmt.Sprintf("ckexec.Bind: duplicate field %q", desc.name)) {
		return
	}
	b.seen[off] = struct{}{}
	b.fields = append(b.fields, newBoundField(sourceName, colName, colIdx, desc))
}
func Bind[R any](fn func(b *Binder[R], row *R)) *RowPlan[R] {
	if fn == nil {
		return &RowPlan[R]{err: validationError("bind", "ckexec.Bind: nil callback", nil)}
	}
	rt := reflect.TypeFor[R]()
	layout, err := tupleLayout(rt)
	if err != nil {
		return &RowPlan[R]{err: err}
	}
	var probe R
	b := Binder[R]{rt: rt, base: uintptr(unsafe.Pointer(&probe)), size: unsafe.Sizeof(probe), layout: layout, seen: make(map[uintptr]struct{}, len(layout.ordered))}
	fn(&b, &probe)
	runtime.KeepAlive(&probe)
	b.failIf(len(b.fields) == 0, "ckexec.Bind: zero field bindings")
	return &RowPlan[R]{fields: b.fields, fullCover: b.err == nil && !layout.hasUnboundField && len(b.fields) == len(layout.ordered), err: b.err}
}

func copyTile[T any](dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) bool {
	sl, ok := raw.([]T)
	if !ok {
		return false
	}
	for i, v := range sl[s:e] {
		*(*T)(unsafe.Add(dst, uintptr(i)*elemSz)) = v
	}
	return true
}
func copyTimeTile(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) bool {
	if sl, ok := raw.([]time.Time); ok {
		for i, v := range sl[s:e] {
			*(*time.Time)(unsafe.Add(dst, uintptr(i)*elemSz)) = v
		}
		return true
	}
	if sl, ok := raw.([]cktype.DateTime64); ok {
		for i, v := range sl[s:e] {
			*(*time.Time)(unsafe.Add(dst, uintptr(i)*elemSz)) = v.Time()
		}
		return true
	}
	return false
}
func copyTicks64Tile(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) bool {
	if sl, ok := raw.([]cktype.Ticks64); ok {
		for i, v := range sl[s:e] {
			*(*cktype.Ticks64)(unsafe.Add(dst, uintptr(i)*elemSz)) = v
		}
		return true
	}
	if sl, ok := raw.([]cktype.DateTime64); ok {
		for i, v := range sl[s:e] {
			*(*cktype.Ticks64)(unsafe.Add(dst, uintptr(i)*elemSz)) = dateTime64ToTicks64(v)
		}
		return true
	}
	return false
}
func extractFieldSlice[T any](base unsafe.Pointer, elemSz uintptr, n int) any {
	out := make([]T, n)
	for i := range n {
		out[i] = *(*T)(unsafe.Add(base, uintptr(i)*elemSz))
	}
	return out
}
func ops[T any]() directOps { return directOps{copyTile[T], extractFieldSlice[T]} }

var directTypeOps = map[reflect.Type]directOps{
	reflect.TypeFor[string](): ops[string](), reflect.TypeFor[[]byte](): ops[[]byte](),
	reflect.TypeFor[[]string](): ops[[]string](), reflect.TypeFor[[]cktype.UUID](): ops[[]cktype.UUID](),
	reflect.TypeFor[int8](): ops[int8](), reflect.TypeFor[int16](): ops[int16](),
	reflect.TypeFor[int32](): ops[int32](), reflect.TypeFor[int64](): ops[int64](),
	reflect.TypeFor[uint8](): ops[uint8](), reflect.TypeFor[uint16](): ops[uint16](),
	reflect.TypeFor[uint32](): ops[uint32](), reflect.TypeFor[uint64](): ops[uint64](),
	reflect.TypeFor[float32](): ops[float32](), reflect.TypeFor[float64](): ops[float64](),
	reflect.TypeFor[bool]():              ops[bool](),
	reflect.TypeFor[time.Time]():         {copyTimeTile, extractFieldSlice[time.Time]},
	reflect.TypeFor[cktype.Ticks64]():    {copyTicks64Tile, extractFieldSlice[cktype.Ticks64]},
	reflect.TypeFor[cktype.DateTime64](): ops[cktype.DateTime64](), reflect.TypeFor[cktype.Decimal](): ops[cktype.Decimal](),
	reflect.TypeFor[cktype.Date](): ops[cktype.Date](), reflect.TypeFor[cktype.Date32](): ops[cktype.Date32](),
	reflect.TypeFor[cktype.UUID](): ops[cktype.UUID](), reflect.TypeFor[netip.Addr](): ops[netip.Addr](),
	reflect.TypeFor[cktype.BFloat16](): ops[cktype.BFloat16](),
	reflect.TypeFor[cktype.Int128]():   ops[cktype.Int128](), reflect.TypeFor[cktype.UInt128](): ops[cktype.UInt128](),
	reflect.TypeFor[cktype.Int256](): ops[cktype.Int256](), reflect.TypeFor[cktype.UInt256](): ops[cktype.UInt256](),
	reflect.TypeFor[cktype.Nullable[string]](): ops[cktype.Nullable[string]](), reflect.TypeFor[cktype.Nullable[int64]](): ops[cktype.Nullable[int64]](),
	reflect.TypeFor[cktype.Nullable[uint64]](): ops[cktype.Nullable[uint64]](), reflect.TypeFor[cktype.Nullable[int32]](): ops[cktype.Nullable[int32]](),
	reflect.TypeFor[cktype.Nullable[float64]](): ops[cktype.Nullable[float64]](), reflect.TypeFor[cktype.Nullable[time.Time]](): ops[cktype.Nullable[time.Time]](),
	reflect.TypeFor[cktype.Nullable[cktype.Decimal]](): ops[cktype.Nullable[cktype.Decimal]](),
	reflect.TypeFor[cktype.Nullable[cktype.UUID]]():    ops[cktype.Nullable[cktype.UUID]](),
	reflect.TypeFor[cktype.Nullable[netip.Addr]]():     ops[cktype.Nullable[netip.Addr]](),
}

func extractStructColumn[R any](rows []R, fd directFieldDesc) any {
	if op := directTypeOps[fd.fieldType]; op.extract != nil {
		return op.extract(unsafe.Add(unsafe.Pointer(&rows[0]), fd.offset), unsafe.Sizeof(rows[0]), len(rows))
	}
	colSlice := reflect.MakeSlice(reflect.SliceOf(fd.fieldType), len(rows), len(rows))
	for i := range rows {
		colSlice.Index(i).Set(reflect.ValueOf(&rows[i]).Elem().FieldByIndex(fd.indexPath))
	}
	return colSlice.Interface()
}
func fillBindings(blk ColumnBlock, fields []boundField, dst []resolvedBinding) error {
	cols := blk.Columns()
	byName := buildColumnIndexMap(cols)
	for i, f := range fields {
		cd, colName, err := resolveFieldCol(blk, cols, byName, f)
		if err != nil {
			return err
		}
		raw := cd.RawSlice()
		if f.fieldType == ticks64Type {
			if _, isTime := raw.([]time.Time); isTime {
				if sm, ok := cd.(sliceMaterializer); ok {
					if mat, ok := sm.MaterializeSlice(ticks64SliceType); ok {
						raw = mat
					}
				}
			}
		}
		dst[i] = resolvedBinding{f.copyFn, f.offset, cd, colName, raw, f.fieldType}
	}
	return nil
}
func (b *resolvedBinding) copyRange(tileBase unsafe.Pointer, elemSz uintptr, s, e int) error {
	dst := unsafe.Add(tileBase, b.offset)
	if b.copyFn != nil && b.raw != nil && b.copyFn(dst, elemSz, b.raw, s, e) {
		return nil
	}
	colType := b.col.Info().Type
	for i := s; i < e; i++ {
		v, err := b.col.Cell(i)
		if err == nil {
			err = assignColCellValue(reflect.NewAt(b.fieldType, unsafe.Add(dst, uintptr(i-s)*elemSz)).Elem(), v, b.fieldType, colType)
		}
		if err != nil {
			return NewDecodeError("", b.colName, b.fieldType.String(), i, v, err)
		}
	}
	return nil
}

const hydrateTileRows = 256

func hydrateBlockSlice[R any](blk ColumnBlock, rp *RowPlan[R], dst []R) ([]R, error) {
	if rp == nil {
		return nil, errors.New("ckexec: nil RowPlan")
	}
	n := blk.Rows()
	if n == 0 {
		return dst, nil
	}
	var (
		stackBuf [16]resolvedBinding
		bindings []resolvedBinding
	)
	if len(rp.fields) <= len(stackBuf) {
		bindings = stackBuf[:len(rp.fields)]
	} else {
		bindings = make([]resolvedBinding, len(rp.fields))
	}
	if err := fillBindings(blk, rp.fields, bindings); err != nil {
		return nil, err
	}
	var start int
	dst, start = growRows(dst, n, rp.fullCover)
	basePtr, elemSz := unsafe.Pointer(&dst[start]), unsafe.Sizeof(dst[0])
	for s := 0; s < n; s += hydrateTileRows {
		e := min(s+hydrateTileRows, n)
		tileBase := unsafe.Add(basePtr, uintptr(s)*elemSz)
		for i := range bindings {
			if err := bindings[i].copyRange(tileBase, elemSz, s, e); err != nil {
				return nil, err
			}
		}
	}
	return dst, nil
}
func streamBlockRows[R any](blk ColumnBlock, rp *RowPlan[R], yield func(R, error) bool) (bool, error) {
	n := blk.Rows()
	if n == 0 {
		return true, nil
	}
	var (
		stackBuf [16]resolvedBinding
		bindings []resolvedBinding
	)
	if len(rp.fields) <= len(stackBuf) {
		bindings = stackBuf[:len(rp.fields)]
	} else {
		bindings = make([]resolvedBinding, len(rp.fields))
	}
	if err := fillBindings(blk, rp.fields, bindings); err != nil {
		return false, err
	}
	var zero, row R
	rowPtr := unsafe.Pointer(&row)
	for i := range n {
		if !rp.fullCover {
			row = zero
		}
		for j := range bindings {
			if err := bindings[j].copyRange(rowPtr, 0, i, i+1); err != nil {
				return false, err
			}
		}
		if !yield(row, nil) {
			return false, nil
		}
	}
	return true, nil
}
