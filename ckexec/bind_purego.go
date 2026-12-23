//go:build purego

package ckexec

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/ecospec/go-ckom/expr"
)

// Binder maps typed query expressions or positional columns to &row.Field ONCE at Bind time.
// Pure Go implementation (-tags=purego): imports ZERO unsafe.
type Binder[R any] struct {
	rt         reflect.Type
	addrToDesc map[fieldKey]directFieldDesc
	seen       map[uintptr]struct{}
	fields     []boundField
	err        error
}

// Bind maps a typed expression or table column to &row.Field — Go 1.27 enforces T matches *T at compile time.
func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T) {
	if b.err != nil {
		return
	}
	desc, err := b.validatePtr(dst, reflect.TypeFor[T]())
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
	desc, err := b.validatePtr(dst, reflect.TypeFor[T]())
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
	desc, err := b.validatePtr(dst, reflect.TypeFor[T]())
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

func (b *Binder[R]) validatePtr(dst any, ft reflect.Type) (directFieldDesc, error) {
	rv := reflect.ValueOf(dst)
	if !rv.IsValid() || rv.IsNil() {
		return directFieldDesc{}, validationError("bind", "ckexec.Bind: nil destination field pointer", nil)
	}
	addr := rv.Pointer()
	desc, ok := b.addrToDesc[fieldKey{offset: addr, typ: ft}]
	if !ok {
		return directFieldDesc{}, validationError("bind", fmt.Sprintf("ckexec.Bind: destination pointer (%v) does not match any direct field of %v (embedded pointer fields or external pointers are not allowed)", ft, b.rt), nil)
	}
	if _, dup := b.seen[desc.offset]; dup {
		return directFieldDesc{}, validationError("bind", fmt.Sprintf("ckexec.Bind: duplicate binding for field %q on %v", desc.name, b.rt), nil)
	}
	b.seen[desc.offset] = struct{}{}
	return desc, nil
}

// Bind compiles a reusable *RowPlan[R] validated against reflect.TypeFor[R]() with zero unsafe.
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
	probeVal := reflect.ValueOf(&probe).Elem()
	addrMap := make(map[fieldKey]directFieldDesc, len(layout.fieldsByKey))
	for _, desc := range layout.fieldsByKey {
		fv := probeVal.FieldByIndex(desc.indexPath)
		addrMap[fieldKey{offset: fv.Addr().Pointer(), typ: desc.fieldType}] = desc
	}
	b := Binder[R]{
		rt:         rt,
		addrToDesc: addrMap,
		seen:       make(map[uintptr]struct{}, len(layout.ordered)),
	}
	fn(&b, &probe)
	if b.err == nil && len(b.fields) == 0 {
		b.err = validationError("bind", "ckexec.Bind: callback registered zero field bindings", nil)
	}
	return &RowPlan[R]{fields: b.fields, err: b.err}
}

type pureBinding struct {
	col       ColumnData
	colName   string
	indexPath []int
	fieldType reflect.Type
}

func resolvePureBindings(blk ColumnBlock, fields []boundField) ([]pureBinding, error) {
	cols := blk.Columns()
	var byName map[string]int
	if len(cols) > 16 {
		byName = make(map[string]int, len(cols))
		for i, c := range cols {
			byName[c.Name] = i
		}
	}
	res := make([]pureBinding, len(fields))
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
		colName := f.colName
		if colName == "" && idx >= 0 && idx < len(cols) {
			colName = cols[idx].Name
		}
		res[i] = pureBinding{col: cd, colName: colName, indexPath: f.indexPath, fieldType: f.fieldType}
	}
	return res, nil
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
	for i := range n {
		rv := reflect.ValueOf(&dst[start+i]).Elem()
		for _, b := range bindings {
			v, err := b.col.Cell(i)
			if err != nil {
				return nil, NewDecodeError("", b.colName, b.fieldType.String(), i, nil, err)
			}
			if err := assignCellValue(rv.FieldByIndex(b.indexPath), v, b.fieldType); err != nil {
				return nil, NewDecodeError("", b.colName, b.fieldType.String(), i, v, err)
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
	bindings, err := resolvePureBindings(blk, rp.fields)
	if err != nil {
		return false, err
	}
	var zero R
	var row R
	rv := reflect.ValueOf(&row).Elem()
	for i := range n {
		row = zero
		for _, b := range bindings {
			v, err := b.col.Cell(i)
			if err != nil {
				return false, NewDecodeError("", b.colName, b.fieldType.String(), i, nil, err)
			}
			if err := assignCellValue(rv.FieldByIndex(b.indexPath), v, b.fieldType); err != nil {
				return false, NewDecodeError("", b.colName, b.fieldType.String(), i, v, err)
			}
		}
		if !yield(row, nil) {
			return false, nil
		}
	}
	return true, nil
}
