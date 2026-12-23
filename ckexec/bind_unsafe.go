//go:build !purego

package ckexec

import (
	"errors"
	"fmt"
	"reflect"
	"time"
	"unsafe"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
)

// Binder maps typed query expressions or positional columns to &row.Field ONCE at Bind time.
// Every offset is validated against reflect.TypeFor[R]() (embedded pointer fields rejected).
type Binder[R any] struct {
	rt     reflect.Type
	base   uintptr
	size   uintptr
	layout structLayout
	seen   map[uintptr]struct{}
	fields []boundField
	err    error
}

// Bind maps a typed expression or table column to &row.Field — Go 1.27 enforces T matches *T at compile time.
func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T) {
	if b.err != nil {
		return
	}
	desc, err := b.validatePtr(unsafe.Pointer(dst), reflect.TypeFor[T]())
	if err != nil {
		b.err = err
		return
	}
	sourceName, name := exprBindInfo(col)
	if name == "" {
		b.err = validationError("bind", "ckexec.Binder.Bind: expression has no column or alias name (call .As(\"alias\") or use BindAt/BindName)", nil)
		return
	}
	b.fields = append(b.fields, boundField{
		sourceName: sourceName,
		colName:    name,
		colIndex:   -1,
		offset:     desc.offset,
		indexPath:  desc.indexPath,
		fieldType:  desc.fieldType,
	})
}

// BindAt maps a 0-based projection position directly to &row.Field.
func (b *Binder[R]) BindAt[T any](colIdx int, dst *T) {
	if b.err != nil {
		return
	}
	if colIdx < 0 {
		b.err = validationError("bind", fmt.Sprintf("ckexec.Binder.BindAt: negative column index %d", colIdx), nil)
		return
	}
	desc, err := b.validatePtr(unsafe.Pointer(dst), reflect.TypeFor[T]())
	if err != nil {
		b.err = err
		return
	}
	b.fields = append(b.fields, boundField{
		colIndex:  colIdx,
		offset:    desc.offset,
		indexPath: desc.indexPath,
		fieldType: desc.fieldType,
	})
}

// BindName maps an explicit result column name to &row.Field.
func (b *Binder[R]) BindName[T any](colName string, dst *T) {
	if b.err != nil {
		return
	}
	if colName == "" {
		b.err = validationError("bind", "ckexec.Binder.BindName: empty column name", nil)
		return
	}
	desc, err := b.validatePtr(unsafe.Pointer(dst), reflect.TypeFor[T]())
	if err != nil {
		b.err = err
		return
	}
	b.fields = append(b.fields, boundField{
		colName:   colName,
		colIndex:  -1,
		offset:    desc.offset,
		indexPath: desc.indexPath,
		fieldType: desc.fieldType,
	})
}

func (b *Binder[R]) validatePtr(ptr unsafe.Pointer, ft reflect.Type) (directFieldDesc, error) {
	if ptr == nil {
		return directFieldDesc{}, validationError("bind", "ckexec.Bind: nil destination field pointer", nil)
	}
	addr := uintptr(ptr)
	if b.size == 0 || addr < b.base || addr >= b.base+b.size {
		return directFieldDesc{}, validationError("bind", fmt.Sprintf("ckexec.Bind: destination pointer is outside struct %v (embedded pointer fields or external pointers are not allowed)", b.rt), nil)
	}
	off := addr - b.base
	desc, ok := b.layout.fieldsByKey[fieldKey{offset: off, typ: ft}]
	if !ok {
		return directFieldDesc{}, validationError("bind", fmt.Sprintf("ckexec.Bind: offset %d with type %v does not match any direct field of %v", off, ft, b.rt), nil)
	}
	if _, dup := b.seen[off]; dup {
		return directFieldDesc{}, validationError("bind", fmt.Sprintf("ckexec.Bind: duplicate binding for field %q on %v", desc.name, b.rt), nil)
	}
	b.seen[off] = struct{}{}
	return desc, nil
}

// Bind compiles a reusable, zero-alloc *RowPlan[R] validated against reflect.TypeFor[R]().
// Deterministically rejects non-struct R and structs containing embedded pointer fields.
func Bind[R any](fn func(b *Binder[R], row *R)) *RowPlan[R] {
	if fn == nil {
		return &RowPlan[R]{err: validationError("bind", "ckexec.Bind: nil bind callback", nil)}
	}
	rt := reflect.TypeFor[R]()
	layout, err := cachedStructLayout(rt)
	if err != nil {
		return &RowPlan[R]{err: err}
	}
	if layout.embeddedPtr != "" {
		return &RowPlan[R]{err: fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, rt, layout.embeddedPtr)}
	}
	var probe R
	b := Binder[R]{
		rt:     rt,
		base:   uintptr(unsafe.Pointer(&probe)),
		size:   unsafe.Sizeof(probe),
		layout: layout,
		seen:   make(map[uintptr]struct{}, len(layout.ordered)),
	}
	fn(&b, &probe)
	if b.err == nil && len(b.fields) == 0 {
		b.err = validationError("bind", "ckexec.Bind: callback registered zero field bindings", nil)
	}
	return &RowPlan[R]{fields: b.fields, err: b.err}
}

type copyKind uint8

const (
	copyFallback copyKind = iota
	copyString
	copyInt8
	copyInt16
	copyInt32
	copyInt64
	copyUint8
	copyUint16
	copyUint32
	copyUint64
	copyFloat32
	copyFloat64
	copyBool
	copyTime
	copyDateTime64ToTime
	copyDateTime64ToTicks64
	copyDateTime64
	copyDecimal
	copyTicks64
	copyDate
	copyDate32
	copyUUID
	copyInt128
	copyUint128
	copyInt256
	copyUint256
	copyBFloat16
)

type resolvedBinding struct {
	kind      copyKind
	offset    uintptr
	col       ColumnData
	colName   string
	raw       any
	fieldType reflect.Type
}

var (
	stringType     = reflect.TypeFor[string]()
	int8Type       = reflect.TypeFor[int8]()
	int16Type      = reflect.TypeFor[int16]()
	int32Type      = reflect.TypeFor[int32]()
	int64Type      = reflect.TypeFor[int64]()
	uint8Type      = reflect.TypeFor[uint8]()
	uint16Type     = reflect.TypeFor[uint16]()
	uint32Type     = reflect.TypeFor[uint32]()
	uint64Type     = reflect.TypeFor[uint64]()
	float32Type    = reflect.TypeFor[float32]()
	float64Type    = reflect.TypeFor[float64]()
	boolType    = reflect.TypeFor[bool]()
	decimalType = reflect.TypeFor[cktype.Decimal]()
	dateType    = reflect.TypeFor[cktype.Date]()
	date32Type  = reflect.TypeFor[cktype.Date32]()
	int128Type  = reflect.TypeFor[cktype.Int128]()
	uint128Type = reflect.TypeFor[cktype.UInt128]()
	int256Type  = reflect.TypeFor[cktype.Int256]()
	uint256Type = reflect.TypeFor[cktype.UInt256]()
)

func classifyCopy(raw any, ft reflect.Type) copyKind {
	switch raw.(type) {
	case []string:
		if ft == stringType {
			return copyString
		}
	case []int8:
		if ft == int8Type {
			return copyInt8
		}
	case []int16:
		if ft == int16Type {
			return copyInt16
		}
	case []int32:
		if ft == int32Type {
			return copyInt32
		}
	case []int64:
		if ft == int64Type {
			return copyInt64
		}
	case []uint8:
		if ft == uint8Type {
			return copyUint8
		}
	case []uint16:
		if ft == uint16Type {
			return copyUint16
		}
	case []uint32:
		if ft == uint32Type {
			return copyUint32
		}
	case []uint64:
		if ft == uint64Type {
			return copyUint64
		}
	case []float32:
		if ft == float32Type {
			return copyFloat32
		}
	case []float64:
		if ft == float64Type {
			return copyFloat64
		}
	case []bool:
		if ft == boolType {
			return copyBool
		}
	case []time.Time:
		if ft == timeType {
			return copyTime
		}
	case []cktype.DateTime64:
		if ft == dt64Type {
			return copyDateTime64
		}
		if ft == timeType {
			return copyDateTime64ToTime
		}
		if ft == ticks64Type {
			return copyDateTime64ToTicks64
		}
	case []cktype.Decimal:
		if ft == decimalType {
			return copyDecimal
		}
	case []cktype.Ticks64:
		if ft == ticks64Type {
			return copyTicks64
		}
	case []cktype.Date:
		if ft == dateType {
			return copyDate
		}
	case []cktype.Date32:
		if ft == date32Type {
			return copyDate32
		}
	case []cktype.UUID:
		if ft == uuidType {
			return copyUUID
		}
	case []cktype.Int128:
		if ft == int128Type {
			return copyInt128
		}
	case []cktype.UInt128:
		if ft == uint128Type {
			return copyUint128
		}
	case []cktype.Int256:
		if ft == int256Type {
			return copyInt256
		}
	case []cktype.UInt256:
		if ft == uint256Type {
			return copyUint256
		}
	case []cktype.BFloat16:
		if ft == bfloat16Type {
			return copyBFloat16
		}
	}
	return copyFallback
}

func resolveBindings(blk ColumnBlock, fields []boundField, buf []resolvedBinding) ([]resolvedBinding, error) {
	cols := blk.Columns()
	var byName map[string]int
	if len(cols) > 16 {
		byName = make(map[string]int, len(cols))
		for i, c := range cols {
			byName[c.Name] = i
		}
	}
	var res []resolvedBinding
	if len(fields) <= len(buf) {
		res = buf[:len(fields)]
	} else {
		res = make([]resolvedBinding, len(fields))
	}
	for i, f := range fields {
		idx := f.colIndex
		if idx < 0 {
			idx = resolveColumnIndex(cols, byName, f.sourceName, f.colName)
			if idx < 0 {
				return nil, NewDecodeError("", f.colName, f.fieldType.String(), -1, nil, fmt.Errorf("ckexec: bound column %q not found in result block", f.colName))
			}
		}
		cd, err := blk.Column(idx)
		if err != nil {
			return nil, NewDecodeError("", f.colName, f.fieldType.String(), -1, nil, err)
		}
		raw := cd.RawSlice()
		colName := f.colName
		if colName == "" && idx >= 0 && idx < len(cols) {
			colName = cols[idx].Name
		}
		res[i] = resolvedBinding{
			kind:      classifyCopy(raw, f.fieldType),
			offset:    f.offset,
			col:       cd,
			colName:   colName,
			raw:       raw,
			fieldType: f.fieldType,
		}
	}
	return res, nil
}

func (b *resolvedBinding) copyBlock(basePtr unsafe.Pointer, elemSz uintptr, n int) error {
	off := b.offset
	switch b.kind {
	case copyString:
		s := b.raw.([]string)
		for i := range n {
			*(*string)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt8:
		s := b.raw.([]int8)
		for i := range n {
			*(*int8)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt16:
		s := b.raw.([]int16)
		for i := range n {
			*(*int16)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt32:
		s := b.raw.([]int32)
		for i := range n {
			*(*int32)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt64:
		s := b.raw.([]int64)
		for i := range n {
			*(*int64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint8:
		s := b.raw.([]uint8)
		for i := range n {
			*(*uint8)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint16:
		s := b.raw.([]uint16)
		for i := range n {
			*(*uint16)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint32:
		s := b.raw.([]uint32)
		for i := range n {
			*(*uint32)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint64:
		s := b.raw.([]uint64)
		for i := range n {
			*(*uint64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyFloat32:
		s := b.raw.([]float32)
		for i := range n {
			*(*float32)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyFloat64:
		s := b.raw.([]float64)
		for i := range n {
			*(*float64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyBool:
		s := b.raw.([]bool)
		for i := range n {
			*(*bool)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyTime:
		s := b.raw.([]time.Time)
		for i := range n {
			*(*time.Time)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyDateTime64ToTime:
		s := b.raw.([]cktype.DateTime64)
		for i := range n {
			*(*time.Time)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i].Time()
		}
	case copyDateTime64ToTicks64:
		s := b.raw.([]cktype.DateTime64)
		for i := range n {
			*(*cktype.Ticks64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = dateTime64ToTicks64(s[i])
		}
	case copyDateTime64:
		s := b.raw.([]cktype.DateTime64)
		for i := range n {
			*(*cktype.DateTime64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyDecimal:
		s := b.raw.([]cktype.Decimal)
		for i := range n {
			*(*cktype.Decimal)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyTicks64:
		s := b.raw.([]cktype.Ticks64)
		for i := range n {
			*(*cktype.Ticks64)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyDate:
		s := b.raw.([]cktype.Date)
		for i := range n {
			*(*cktype.Date)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyDate32:
		s := b.raw.([]cktype.Date32)
		for i := range n {
			*(*cktype.Date32)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUUID:
		s := b.raw.([]cktype.UUID)
		for i := range n {
			*(*cktype.UUID)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt128:
		s := b.raw.([]cktype.Int128)
		for i := range n {
			*(*cktype.Int128)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint128:
		s := b.raw.([]cktype.UInt128)
		for i := range n {
			*(*cktype.UInt128)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyInt256:
		s := b.raw.([]cktype.Int256)
		for i := range n {
			*(*cktype.Int256)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyUint256:
		s := b.raw.([]cktype.UInt256)
		for i := range n {
			*(*cktype.UInt256)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	case copyBFloat16:
		s := b.raw.([]cktype.BFloat16)
		for i := range n {
			*(*cktype.BFloat16)(unsafe.Add(basePtr, uintptr(i)*elemSz+off)) = s[i]
		}
	default:
		for i := range n {
			if err := b.copyRow(unsafe.Add(basePtr, uintptr(i)*elemSz+off), i); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *resolvedBinding) copyRow(dst unsafe.Pointer, rowIdx int) error {
	switch b.kind {
	case copyString:
		*(*string)(dst) = b.raw.([]string)[rowIdx]
	case copyInt8:
		*(*int8)(dst) = b.raw.([]int8)[rowIdx]
	case copyInt16:
		*(*int16)(dst) = b.raw.([]int16)[rowIdx]
	case copyInt32:
		*(*int32)(dst) = b.raw.([]int32)[rowIdx]
	case copyInt64:
		*(*int64)(dst) = b.raw.([]int64)[rowIdx]
	case copyUint8:
		*(*uint8)(dst) = b.raw.([]uint8)[rowIdx]
	case copyUint16:
		*(*uint16)(dst) = b.raw.([]uint16)[rowIdx]
	case copyUint32:
		*(*uint32)(dst) = b.raw.([]uint32)[rowIdx]
	case copyUint64:
		*(*uint64)(dst) = b.raw.([]uint64)[rowIdx]
	case copyFloat32:
		*(*float32)(dst) = b.raw.([]float32)[rowIdx]
	case copyFloat64:
		*(*float64)(dst) = b.raw.([]float64)[rowIdx]
	case copyBool:
		*(*bool)(dst) = b.raw.([]bool)[rowIdx]
	case copyTime:
		*(*time.Time)(dst) = b.raw.([]time.Time)[rowIdx]
	case copyDateTime64ToTime:
		*(*time.Time)(dst) = b.raw.([]cktype.DateTime64)[rowIdx].Time()
	case copyDateTime64ToTicks64:
		*(*cktype.Ticks64)(dst) = dateTime64ToTicks64(b.raw.([]cktype.DateTime64)[rowIdx])
	case copyDateTime64:
		*(*cktype.DateTime64)(dst) = b.raw.([]cktype.DateTime64)[rowIdx]
	case copyDecimal:
		*(*cktype.Decimal)(dst) = b.raw.([]cktype.Decimal)[rowIdx]
	case copyTicks64:
		*(*cktype.Ticks64)(dst) = b.raw.([]cktype.Ticks64)[rowIdx]
	case copyDate:
		*(*cktype.Date)(dst) = b.raw.([]cktype.Date)[rowIdx]
	case copyDate32:
		*(*cktype.Date32)(dst) = b.raw.([]cktype.Date32)[rowIdx]
	case copyUUID:
		*(*cktype.UUID)(dst) = b.raw.([]cktype.UUID)[rowIdx]
	case copyInt128:
		*(*cktype.Int128)(dst) = b.raw.([]cktype.Int128)[rowIdx]
	case copyUint128:
		*(*cktype.UInt128)(dst) = b.raw.([]cktype.UInt128)[rowIdx]
	case copyInt256:
		*(*cktype.Int256)(dst) = b.raw.([]cktype.Int256)[rowIdx]
	case copyUint256:
		*(*cktype.UInt256)(dst) = b.raw.([]cktype.UInt256)[rowIdx]
	case copyBFloat16:
		*(*cktype.BFloat16)(dst) = b.raw.([]cktype.BFloat16)[rowIdx]
	default:
		v, err := b.col.Cell(rowIdx)
		if err != nil {
			return NewDecodeError("", b.colName, b.fieldType.String(), rowIdx, nil, err)
		}
		dv := reflect.NewAt(b.fieldType, dst).Elem()
		if err := assignCellValue(dv, v, b.fieldType); err != nil {
			return NewDecodeError("", b.colName, b.fieldType.String(), rowIdx, v, err)
		}
	}
	return nil
}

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
	start := len(dst)
	need := start + n
	if cap(dst) < need {
		grown := make([]R, need)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:need]
		clear(dst[start:need])
	}
	basePtr := unsafe.Pointer(&dst[start])
	elemSz := unsafe.Sizeof(dst[0])
	for i := range bindings {
		if err := bindings[i].copyBlock(basePtr, elemSz, n); err != nil {
			return nil, err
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
	var zero R
	var row R
	rowPtr := unsafe.Pointer(&row)
	for i := range n {
		row = zero
		for j := range bindings {
			if err := bindings[j].copyRow(unsafe.Add(rowPtr, bindings[j].offset), i); err != nil {
				return false, err
			}
		}
		if !yield(row, nil) {
			return false, nil
		}
	}
	return true, nil
}
