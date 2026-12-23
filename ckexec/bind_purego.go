//go:build purego

package ckexec

import (
	"errors"
	"fmt"
	"reflect"
)

type Binder[R any] struct {
	rt         reflect.Type
	addrToDesc map[fieldKey]directFieldDesc
	seen       map[uintptr]struct{}
	fields     []boundField
	err        error
}

func (b *Binder[R]) addField(dst any, ft reflect.Type, sourceName, colName string, colIdx int) {
	rv := reflect.ValueOf(dst)
	if b.failIf(!rv.IsValid() || rv.IsNil(), "ckexec.Bind: nil destination field pointer") {
		return
	}
	desc, ok := b.addrToDesc[fieldKey{offset: rv.Pointer(), typ: ft}]
	if b.failIf(!ok, fmt.Sprintf("ckexec.Bind: destination pointer (%v) does not match any direct field of %v", ft, b.rt)) {
		return
	}
	if _, dup := b.seen[desc.offset]; b.failIf(dup, fmt.Sprintf("ckexec.Bind: duplicate binding for field %q on %v", desc.name, b.rt)) {
		return
	}
	b.seen[desc.offset] = struct{}{}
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
	pv, addrMap := reflect.ValueOf(&probe).Elem(), make(map[fieldKey]directFieldDesc, len(layout.fieldsByKey))
	for _, d := range layout.fieldsByKey {
		addrMap[fieldKey{offset: pv.FieldByIndex(d.indexPath).Addr().Pointer(), typ: d.fieldType}] = d
	}
	b := Binder[R]{rt: rt, addrToDesc: addrMap, seen: make(map[uintptr]struct{}, len(layout.ordered))}
	fn(&b, &probe)
	b.failIf(len(b.fields) == 0, "ckexec.Bind: callback registered zero field bindings")
	return &RowPlan[R]{fields: b.fields, err: b.err}
}

type pureBinding struct {
	col     ColumnData
	colName string
	boundField
}

func resolvePureBindings(blk ColumnBlock, fields []boundField) ([]pureBinding, error) {
	cols := blk.Columns()
	byName, res := buildColumnIndexMap(cols), make([]pureBinding, len(fields))
	for i, f := range fields {
		cd, colName, err := resolveFieldCol(blk, cols, byName, f)
		if err != nil {
			return nil, err
		}
		res[i] = pureBinding{col: cd, colName: colName, boundField: f}
	}
	return res, nil
}
func hydrateRowPure(rv reflect.Value, bindings []pureBinding, rowIdx int) error {
	for _, b := range bindings {
		v, err := b.col.Cell(rowIdx)
		if err == nil {
			err = assignCellValue(rv.FieldByIndex(b.indexPath), v, b.fieldType)
		}
		if err != nil {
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
	bindings, err := resolvePureBindings(blk, rp.fields)
	if err != nil {
		return nil, err
	}
	var start int
	dst, start = growRows(dst, n, false)
	for i := range n {
		if err := hydrateRowPure(reflect.ValueOf(&dst[start+i]).Elem(), bindings, i); err != nil {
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
	bindings, err := resolvePureBindings(blk, rp.fields)
	if err != nil {
		return false, err
	}
	var zero, row R
	rv := reflect.ValueOf(&row).Elem()
	for i := range n {
		row = zero
		if err := hydrateRowPure(rv, bindings, i); err != nil {
			return false, err
		}
		if !yield(row, nil) {
			return false, nil
		}
	}
	return true, nil
}
