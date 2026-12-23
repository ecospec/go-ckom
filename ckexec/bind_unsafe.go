//go:build !purego

package ckexec

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"time"
	"unsafe"

	"github.com/ecospec/go-ckom/cktype"
)

type Binder[R any] struct {
	rt         reflect.Type
	base, size uintptr
	layout     structLayout
	seen       map[uintptr]struct{}
	fields     []boundField
	err        error
}

func (b *Binder[R]) addField(dst any, ft reflect.Type, sourceName, colName string, colIdx int) {
	rv := reflect.ValueOf(dst)
	if b.failIf(!rv.IsValid() || rv.IsNil(), "ckexec.Bind: nil destination field pointer") {
		return
	}
	addr := rv.Pointer()
	if b.failIf(b.size == 0 || addr < b.base || addr >= b.base+b.size, fmt.Sprintf("ckexec.Bind: destination pointer is outside struct %v (embedded pointer fields or external pointers are not allowed)", b.rt)) {
		return
	}
	off := addr - b.base
	desc, ok := b.layout.fieldsByKey[fieldKey{offset: off, typ: ft}]
	if b.failIf(!ok, fmt.Sprintf("ckexec.Bind: offset %d with type %v does not match any direct field of %v", off, ft, b.rt)) {
		return
	}
	if _, dup := b.seen[off]; b.failIf(dup, fmt.Sprintf("ckexec.Bind: duplicate binding for field %q on %v", desc.name, b.rt)) {
		return
	}
	b.seen[off] = struct{}{}
	b.fields = append(b.fields, boundField{sourceName: sourceName, colName: colName, colIndex: colIdx, offset: desc.offset, indexPath: desc.indexPath, fieldType: desc.fieldType})
}
func Bind[R any](fn func(b *Binder[R], row *R)) *RowPlan[R] {
	if fn == nil {
		return &RowPlan[R]{err: validationError("bind", "ckexec.Bind: nil bind callback", nil)}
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
	b.failIf(len(b.fields) == 0, "ckexec.Bind: callback registered zero field bindings")
	return &RowPlan[R]{fields: b.fields, fullCover: b.err == nil && !layout.hasUnboundField && len(b.fields) == len(layout.ordered), err: b.err}
}

type tileCopyFn func(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int)

func copySliceTile[T any](dst unsafe.Pointer, elemSz uintptr, src []T, s, e int) {
	for i, v := range src[s:e] {
		*(*T)(unsafe.Add(dst, uintptr(i)*elemSz)) = v
	}
}
func copyTile[T any](dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) {
	copySliceTile(dst, elemSz, raw.([]T), s, e)
}
func copyDT64ToTime(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) {
	for i, v := range raw.([]cktype.DateTime64)[s:e] {
		*(*time.Time)(unsafe.Add(dst, uintptr(i)*elemSz)) = v.Time()
	}
}
func copyDT64ToTicks64(dst unsafe.Pointer, elemSz uintptr, raw any, s, e int) {
	for i, v := range raw.([]cktype.DateTime64)[s:e] {
		*(*cktype.Ticks64)(unsafe.Add(dst, uintptr(i)*elemSz)) = dateTime64ToTicks64(v)
	}
}

var directCopyFns = map[reflect.Type]tileCopyFn{
	reflect.TypeFor[string](): copyTile[string], reflect.TypeFor[[]byte](): copyTile[[]byte],
	reflect.TypeFor[int8](): copyTile[int8], reflect.TypeFor[int16](): copyTile[int16],
	reflect.TypeFor[int32](): copyTile[int32], reflect.TypeFor[int64](): copyTile[int64],
	reflect.TypeFor[uint8](): copyTile[uint8], reflect.TypeFor[uint16](): copyTile[uint16],
	reflect.TypeFor[uint32](): copyTile[uint32], reflect.TypeFor[uint64](): copyTile[uint64],
	reflect.TypeFor[float32](): copyTile[float32], reflect.TypeFor[float64](): copyTile[float64],
	reflect.TypeFor[bool](): copyTile[bool], reflect.TypeFor[time.Time](): copyTile[time.Time],
	reflect.TypeFor[cktype.DateTime64](): copyTile[cktype.DateTime64], reflect.TypeFor[cktype.Decimal](): copyTile[cktype.Decimal],
	reflect.TypeFor[cktype.Ticks64](): copyTile[cktype.Ticks64], reflect.TypeFor[cktype.Date](): copyTile[cktype.Date],
	reflect.TypeFor[cktype.Date32](): copyTile[cktype.Date32], reflect.TypeFor[cktype.UUID](): copyTile[cktype.UUID],
	reflect.TypeFor[cktype.Int128](): copyTile[cktype.Int128], reflect.TypeFor[cktype.UInt128](): copyTile[cktype.UInt128],
	reflect.TypeFor[cktype.Int256](): copyTile[cktype.Int256], reflect.TypeFor[cktype.UInt256](): copyTile[cktype.UInt256],
	reflect.TypeFor[cktype.BFloat16](): copyTile[cktype.BFloat16],
}

func selectCopyFn(raw any, ft reflect.Type) tileCopyFn {
	if raw == nil {
		return nil
	}
	if _, ok := raw.([]cktype.DateTime64); ok {
		if ft == timeType {
			return copyDT64ToTime
		}
		if ft == ticks64Type {
			return copyDT64ToTicks64
		}
	}
	if rt := reflect.TypeOf(raw); rt.Kind() == reflect.Slice && rt.Elem() == ft {
		return directCopyFns[ft]
	}
	return nil
}

type resolvedBinding struct {
	copyFn    tileCopyFn
	offset    uintptr
	col       ColumnData
	colName   string
	raw       any
	fieldType reflect.Type
}

func resolveBindings(blk ColumnBlock, fields []boundField, buf []resolvedBinding) ([]resolvedBinding, error) {
	cols := blk.Columns()
	byName := buildColumnIndexMap(cols)
	var res []resolvedBinding
	if len(fields) > len(buf) {
		res = make([]resolvedBinding, len(fields))
	} else {
		res = buf[:len(fields)]
	}
	for i, f := range fields {
		cd, colName, err := resolveFieldCol(blk, cols, byName, f)
		if err != nil {
			return nil, err
		}
		raw := cd.RawSlice()
		res[i] = resolvedBinding{copyFn: selectCopyFn(raw, f.fieldType), offset: f.offset, col: cd, colName: colName, raw: raw, fieldType: f.fieldType}
	}
	return res, nil
}
func (b *resolvedBinding) copyRange(tileBase unsafe.Pointer, elemSz uintptr, s, e int) error {
	dst := unsafe.Add(tileBase, b.offset)
	if b.copyFn != nil {
		b.copyFn(dst, elemSz, b.raw, s, e)
		return nil
	}
	for i := s; i < e; i++ {
		v, err := b.col.Cell(i)
		if err == nil {
			err = assignCellValue(reflect.NewAt(b.fieldType, unsafe.Add(dst, uintptr(i-s)*elemSz)).Elem(), v, b.fieldType)
		}
		if err != nil {
			return NewDecodeError("", b.colName, b.fieldType.String(), i, v, err)
		}
	}
	return nil
}

const hydrateTileRows = 512

func hydrateBlockSlice[R any](blk ColumnBlock, rp *RowPlan[R], dst []R) ([]R, error) {
	if rp == nil {
		return nil, errors.New("ckexec: nil RowPlan")
	}
	n := blk.Rows()
	if n == 0 {
		return dst, nil
	}
	var stackBuf [16]resolvedBinding
	bindings, err := resolveBindings(blk, rp.fields, stackBuf[:])
	if err != nil {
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
	var stackBuf [16]resolvedBinding
	bindings, err := resolveBindings(blk, rp.fields, stackBuf[:])
	if err != nil {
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
