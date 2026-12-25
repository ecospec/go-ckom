//go:build purego

package ckexec

import (
	"errors"
	"fmt"
	"reflect"
)

type (
	fieldFastPath struct{}
	Binder[R any] struct {
		rt         reflect.Type
		addrToDesc map[fieldKey]directFieldDesc
		seen       map[uintptr]struct{}
		fields     []boundField
		err        error
	}
	pureBinding struct {
		col     ColumnData
		colName string
		boundField
	}
)

func newBoundField(sourceName, colName string, colIdx int, d directFieldDesc) boundField {
	return boundField{sourceName: sourceName, colName: colName, colIndex: colIdx, offset: d.offset, indexPath: d.indexPath, fieldType: d.fieldType}
}
func (b *Binder[R]) addField(dst any, ft reflect.Type, sourceName, colName string, colIdx int) {
	rv := reflect.ValueOf(dst)
	if b.failIf(!rv.IsValid() || rv.IsNil(), "ckexec.Bind: nil destination field pointer") {
		return
	}
	desc, ok := b.addrToDesc[fieldKey{rv.Pointer(), ft}]
	if b.failIf(!ok, fmt.Sprintf("ckexec.Bind: pointer (%v) not a direct field of %v", ft, b.rt)) {
		return
	}
	if _, dup := b.seen[desc.offset]; b.failIf(dup, fmt.Sprintf("ckexec.Bind: duplicate field %q", desc.name)) {
		return
	}
	b.seen[desc.offset] = struct{}{}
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
	pv, addrMap := reflect.ValueOf(&probe).Elem(), make(map[fieldKey]directFieldDesc, len(layout.fieldsByKey))
	for _, d := range layout.fieldsByKey {
		addrMap[fieldKey{pv.FieldByIndex(d.indexPath).Addr().Pointer(), d.fieldType}] = d
	}
	b := Binder[R]{rt: rt, addrToDesc: addrMap, seen: make(map[uintptr]struct{}, len(layout.ordered))}
	fn(&b, &probe)
	b.failIf(len(b.fields) == 0, "ckexec.Bind: zero field bindings")
	return &RowPlan[R]{fields: b.fields, err: b.err}
}
func resolvePureBindings(blk ColumnBlock, fields []boundField) ([]pureBinding, error) {
	cols, res := blk.Columns(), make([]pureBinding, len(fields))
	byName := buildColumnIndexMap(cols)
	for i, f := range fields {
		cd, colName, err := resolveFieldCol(blk, cols, byName, f)
		if err != nil {
			return nil, err
		}
		res[i] = pureBinding{cd, colName, f}
	}
	return res, nil
}
func hydrateRowPure(rv reflect.Value, bindings []pureBinding, rowIdx int) error {
	for _, b := range bindings {
		v, err := b.col.Cell(rowIdx)
		if err == nil {
			err = assignColCellValue(rv.FieldByIndex(b.indexPath), v, b.fieldType, b.col.Info().Type)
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
func extractStructColumn[R any](rows []R, fd directFieldDesc) any {
	colSlice := reflect.MakeSlice(reflect.SliceOf(fd.fieldType), len(rows), len(rows))
	for i := range rows {
		colSlice.Index(i).Set(reflect.ValueOf(&rows[i]).Elem().FieldByIndex(fd.indexPath))
	}
	return colSlice.Interface()
}
