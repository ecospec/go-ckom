package ckexec

import (
	"bytes"
	"cmp"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

type boundField struct {
	sourceName, colName string
	colIndex            int // >= 0 positional, -1 name lookup
	offset              uintptr
	indexPath           []int
	fieldType           reflect.Type
}
type fieldKey struct {
	offset uintptr
	typ    reflect.Type
}
type directFieldDesc struct {
	offset        uintptr
	indexPath     []int
	fieldType     reflect.Type
	name, tagName string
	depth         int
}
type structLayout struct {
	fieldsByKey     map[fieldKey]directFieldDesc
	ordered         []directFieldDesc
	embeddedPtr     string
	hasUnboundField bool
}
type cellScanner interface{ Scan(src any) error }

var (
	structLayoutCache sync.Map
	scanPlanCache     sync.Map
	timeType          = reflect.TypeFor[time.Time]()
	ticks64Type       = reflect.TypeFor[cktype.Ticks64]()
	addrType          = reflect.TypeFor[netip.Addr]()
	bytesType         = reflect.TypeFor[[]byte]()
	cktypePkgPath     = reflect.TypeFor[cktype.Decimal]().PkgPath()
	cellScannerType   = reflect.TypeFor[cellScanner]()
)

func (b *Binder[R]) failIf(cond bool, msg string) bool {
	if b.err == nil && cond {
		b.err = validationError("bind", msg, nil)
	}
	return b.err != nil
}
func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T) {
	if src, name := exprBindInfo(col); !b.failIf(name == "", "ckexec.Binder.Bind: expression has no column or alias name (call .As(\"alias\") or use BindAt/BindName)") {
		b.addField(dst, reflect.TypeFor[T](), src, name, -1)
	}
}
func (b *Binder[R]) BindAt[T any](colIdx int, dst *T) {
	if !b.failIf(colIdx < 0, fmt.Sprintf("ckexec.Binder.BindAt: negative column index %d", colIdx)) {
		b.addField(dst, reflect.TypeFor[T](), "", "", colIdx)
	}
}
func (b *Binder[R]) BindName[T any](colName string, dst *T) {
	if !b.failIf(colName == "", "ckexec.Binder.BindName: empty column name") {
		b.addField(dst, reflect.TypeFor[T](), "", colName, -1)
	}
}
func cachedStructLayout(rt reflect.Type) (structLayout, error) {
	if rt == nil || rt.Kind() != reflect.Struct {
		return structLayout{}, validationError("bind", fmt.Sprintf("ckexec: row type must be a struct, got %v", rt), nil)
	}
	if v, ok := structLayoutCache.Load(rt); ok {
		return v.(structLayout), nil
	}
	layout := structLayout{fieldsByKey: make(map[fieldKey]directFieldDesc)}
	var walk func(reflect.Type, uintptr, []int, int)
	walk = func(t reflect.Type, baseOff uintptr, basePath []int, depth int) {
		for i := range t.NumField() {
			f := t.Field(i)
			if f.Anonymous && f.Type.Kind() == reflect.Pointer {
				layout.embeddedPtr = cmp.Or(layout.embeddedPtr, f.Name)
				continue
			}
			chN, _, _ := strings.Cut(f.Tag.Get("ch"), ",")
			dbN, _, _ := strings.Cut(f.Tag.Get("db"), ",")
			tag, off, path := cmp.Or(chN, dbN), baseOff+f.Offset, append(slices.Clone(basePath), i)
			desc, key := directFieldDesc{offset: off, indexPath: path, fieldType: f.Type, name: f.Name, tagName: tag, depth: depth}, fieldKey{offset: off, typ: f.Type}
			if f.Anonymous && f.Type.Kind() == reflect.Struct && tag == "" {
				walk(f.Type, off, path, depth+1)
				if _, ok := layout.fieldsByKey[key]; !ok {
					layout.fieldsByKey[key] = desc
				}
				continue
			}
			if prev, ok := layout.fieldsByKey[key]; !ok || depth < prev.depth {
				layout.fieldsByKey[key] = desc
			}
			if !f.IsExported() || tag == "-" {
				layout.hasUnboundField = true
				continue
			}
			col := fieldColName(desc)
			if idx := slices.IndexFunc(layout.ordered, func(d directFieldDesc) bool { return fieldColName(d) == col }); idx < 0 {
				layout.ordered = append(layout.ordered, desc)
			} else if depth < layout.ordered[idx].depth {
				layout.ordered[idx] = desc
			}
		}
	}
	walk(rt, 0, nil, 0)
	structLayoutCache.Store(rt, layout)
	return layout, nil
}
func fieldColName(d directFieldDesc) string { return cmp.Or(d.tagName, toSnake(d.name)) }
func tupleLayout(ft reflect.Type) (structLayout, error) {
	layout, err := cachedStructLayout(ft)
	if err == nil && layout.embeddedPtr != "" {
		err = fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, ft, layout.embeddedPtr)
	}
	return layout, err
}

type RowPlan[R any] struct {
	fields    []boundField
	fullCover bool
	err       error
}

func (rp *RowPlan[R]) Err() error {
	if rp == nil {
		return validationError("bind", "ckexec: nil RowPlan", nil)
	}
	return rp.err
}
func growRows[R any](dst []R, n int, fullCover bool) ([]R, int) {
	start, need := len(dst), len(dst)+n
	if cap(dst) < need {
		grown := make([]R, need)
		copy(grown, dst)
		return grown, start
	}
	if dst = dst[:need]; !fullCover {
		clear(dst[start:need])
	}
	return dst, start
}
func ScanPlan[R any]() (*RowPlan[R], error) {
	rt := reflect.TypeFor[R]()
	if v, ok := scanPlanCache.Load(rt); ok {
		rp := v.(*RowPlan[R])
		return rp, rp.err
	}
	layout, err := tupleLayout(rt)
	rp := &RowPlan[R]{err: err}
	if err == nil {
		rp.fields, rp.fullCover = make([]boundField, len(layout.ordered)), !layout.hasUnboundField
		for i, d := range layout.ordered {
			rp.fields[i] = boundField{colName: fieldColName(d), colIndex: -1, offset: d.offset, indexPath: d.indexPath, fieldType: d.fieldType}
		}
	}
	if rt.Kind() == reflect.Struct {
		scanPlanCache.Store(rt, rp)
	}
	return rp, err
}
func exprBindInfo(col expr.AnyExpr) (string, string) {
	if col == nil {
		return "", ""
	}
	if a := col.AliasName(); a != "" {
		return "", a
	}
	var src, name string
	switch n := col.ExprAST().(type) {
	case ast.ColRef:
		src, name = n.Source, n.Name
	case ast.ScalarCTERef:
		name = n.Name
	case ast.AliasRef:
		name = n.Name
	}
	if name == "" {
		if rn, ok := col.(interface{ ResultName() string }); ok {
			name = rn.ResultName()
		}
		if cn, ok := col.(interface{ ColumnName() string }); name == "" && ok {
			name = cn.ColumnName()
		}
	}
	return src, name
}
func buildColumnIndexMap(cols []ColumnInfo) map[string]int {
	if len(cols) <= 16 {
		return nil
	}
	m := make(map[string]int, len(cols))
	for i, c := range cols {
		m[c.Name] = i + 1
	}
	return m
}
func resolveColumnIndex(cols []ColumnInfo, byName map[string]int, sourceName, colName string) int {
	find := func(name string) int {
		if byName != nil {
			return byName[name] - 1
		}
		return slices.IndexFunc(cols, func(c ColumnInfo) bool { return c.Name == name })
	}
	if sourceName != "" {
		if byName != nil {
			if idx := byName[sourceName+"."+colName] - 1; idx >= 0 {
				return idx
			}
		} else {
			sn, cn := len(sourceName), len(colName)
			for i, c := range cols {
				if len(c.Name) == sn+1+cn && c.Name[sn] == '.' && c.Name[:sn] == sourceName && c.Name[sn+1:] == colName {
					return i
				}
			}
		}
	}
	if idx := find(colName); idx >= 0 || sourceName != "" {
		return idx
	}
	found := -1
	for i, c := range cols {
		if strings.HasSuffix(c.Name, "."+colName) {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}
func resolveFieldCol(blk ColumnBlock, cols []ColumnInfo, byName map[string]int, f boundField) (ColumnData, string, error) {
	idx := f.colIndex
	if idx < 0 {
		if idx = resolveColumnIndex(cols, byName, f.sourceName, f.colName); idx < 0 {
			return nil, "", NewDecodeError("", f.colName, f.fieldType.String(), -1, nil, fmt.Errorf("ckexec: bound column %q not found in result block", f.colName))
		}
	}
	cd, err := blk.Column(idx)
	if err != nil {
		return nil, "", NewDecodeError("", f.colName, f.fieldType.String(), -1, nil, err)
	}
	if f.colName == "" && idx < len(cols) {
		return cd, cols[idx].Name, nil
	}
	return cd, f.colName, nil
}
func toSnake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 && (s[i-1] >= 'a' && s[i-1] <= 'z' || s[i-1] >= '0' && s[i-1] <= '9' || s[i-1] >= 'A' && s[i-1] <= 'Z' && i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z') {
				b.WriteByte('_')
			}
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}
func dateTime64ToTicks64(v cktype.DateTime64) cktype.Ticks64 {
	if loc := v.Location(); loc != nil && loc != time.UTC {
		return cktype.Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: loc.String()}
	}
	return cktype.Ticks64{Ticks: v.Ticks(), Precision: v.Precision()}
}
func isJSONUnmarshaler(ft reflect.Type) bool {
	p := reflect.PointerTo(ft)
	return p.Implements(reflect.TypeFor[stdjson.Unmarshaler]()) || p.Implements(reflect.TypeFor[jsonv2.UnmarshalerFrom]())
}
func mapEntryFields(t reflect.Type) (int, int, bool) {
	if t != nil && t.Kind() == reflect.Struct && t.NumField() == 2 && t.Field(0).IsExported() && t.Field(1).IsExported() {
		if n0, n1 := t.Field(0).Name, t.Field(1).Name; n0 == "Key" && n1 == "Value" {
			return 0, 1, true
		} else if n0 == "Value" && n1 == "Key" {
			return 1, 0, true
		}
	}
	return 0, 0, false
}
func isPlainTupleStruct(ft reflect.Type) bool {
	return ft.Kind() == reflect.Struct && ft != timeType && ft != addrType && ft.PkgPath() != cktypePkgPath && !reflect.PointerTo(ft).Implements(cellScannerType) && !isJSONUnmarshaler(ft)
}
func scanIntoValue(dv reflect.Value, val any, ft reflect.Type) (bool, error) {
	if !reflect.PointerTo(ft).Implements(cellScannerType) {
		return false, nil
	}
	if dv.CanAddr() {
		return true, dv.Addr().Interface().(cellScanner).Scan(val)
	}
	target := reflect.New(ft)
	err := target.Interface().(cellScanner).Scan(val)
	if err == nil {
		dv.Set(target.Elem())
	}
	return true, err
}
func extractPair(rv reflect.Value) (any, any, bool) {
	for rv.Kind() == reflect.Interface && !rv.IsNil() {
		rv = rv.Elem()
	}
	if sk, sv, ok := mapEntryFields(rv.Type()); ok {
		return rv.Field(sk).Interface(), rv.Field(sv).Interface(), true
	}
	if (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && rv.Len() == 2 {
		return rv.Index(0).Interface(), rv.Index(1).Interface(), true
	}
	return nil, nil, false
}
func assignPair(dv reflect.Value, dk, dvIdx int, k, v any) error {
	if err := assignCellValue(dv.Field(dk), k, dv.Type().Field(dk).Type); err != nil {
		return err
	}
	return assignCellValue(dv.Field(dvIdx), v, dv.Type().Field(dvIdx).Type)
}
func unmarshalJSON[T any](raw jsontext.Value, opts ...jsonv2.Options) (v T, err error) {
	return v, jsonv2.Unmarshal(raw, &v, opts...)
}
func unmarshalNext[T any](raw jsontext.Value, opts ...jsonv2.Options) (any, bool, error) {
	v, err := unmarshalJSON[T](raw, opts...)
	return v, false, err
}

func assignCellValue(dv reflect.Value, val any, ft reflect.Type) error {
	raw, isJSON := val.(jsontext.Value)
	if isJSON {
		if raw = jsontext.Value(bytes.TrimSpace(raw)); len(raw) == 0 || raw.Kind() == 'n' {
			val, isJSON = nil, false
		}
	}
	if val == nil {
		if handled, err := scanIntoValue(dv, nil, ft); handled {
			return err
		}
		dv.SetZero()
		return nil
	}
	if !isJSON {
		if rv := reflect.ValueOf(val); rv.Type().AssignableTo(ft) {
			dv.Set(rv)
			return nil
		}
	}
	if ft.Kind() == reflect.Pointer {
		elem := reflect.New(ft.Elem())
		if err := assignCellValue(elem.Elem(), val, ft.Elem()); err != nil {
			return err
		}
		dv.Set(elem)
		return nil
	}
	if ft.Kind() == reflect.Struct && ft.PkgPath() == cktypePkgPath && ft.NumField() == 2 {
		var elemType reflect.Type
		if n := ft.Name(); strings.HasPrefix(n, "Nullable[") && ft.Field(0).Name == "Val" && ft.Field(1).Name == "Valid" {
			elemType = ft.Field(0).Type
		} else if strings.HasPrefix(n, "Option[") && ft.Field(1).Name == "value" {
			elemType = ft.Field(1).Type
		}
		if elemType != nil {
			if !isJSON {
				if _, err := scanIntoValue(dv, val, ft); err == nil {
					return nil
				}
			}
			elem := reflect.New(elemType).Elem()
			if err := assignCellValue(elem, val, elemType); err != nil {
				return err
			}
			_, err := scanIntoValue(dv, elem.Interface(), ft)
			return err
		}
	}
	if isJSON {
		v, done, err := decodeJSONCell(dv, raw, ft)
		if done || err != nil {
			return err
		}
		val = v
	}
	if num, ok := val.(stdjson.Number); ok {
		val = num.String()
	} else if bf, ok := val.(cktype.BFloat16); ok && ft != reflect.TypeFor[cktype.BFloat16]() {
		val = bf.Float32()
	}
	rv := reflect.ValueOf(val)
	if rv.Type().AssignableTo(ft) {
		dv.Set(rv)
		return nil
	}
	if handled, err := assignSpecialType(dv, val, ft); handled {
		return err
	}
	if handled, err := scanIntoValue(dv, val, ft); handled {
		return err
	}
	rk, fk := rv.Kind(), ft.Kind()
	if dk, dvIdx, ok := mapEntryFields(ft); ok {
		if k, v, ok := extractPair(rv); ok {
			return assignPair(dv, dk, dvIdx, k, v)
		}
	}
	switch {
	case fk == reflect.Bool || (fk >= reflect.Int && fk <= reflect.Float64):
		if assignNumeric(dv, rv, ft) {
			return nil
		}
		return fmt.Errorf("ckexec: cannot convert value of type %T into %v without loss or overflow", val, ft)
	case fk == reflect.Map:
		return assignMapValue(dv, rv, ft)
	case (rk == reflect.Slice || rk == reflect.Array) && (fk == reflect.Slice || fk == reflect.Array):
		if fk == reflect.Slice && rk == reflect.Slice && rv.IsNil() {
			dv.SetZero()
			return nil
		}
		dst := dv
		if fk == reflect.Slice {
			dst = reflect.MakeSlice(ft, rv.Len(), rv.Len())
			dv.Set(dst)
		} else if rv.Len() != ft.Len() {
			return fmt.Errorf("ckexec: cannot assign %d-element %v into [%d]%v", rv.Len(), rv.Type(), ft.Len(), ft.Elem())
		}
		for i := range rv.Len() {
			if err := assignCellValue(dst.Index(i), rv.Index(i).Interface(), ft.Elem()); err != nil {
				return err
			}
		}
		return nil
	case rk == reflect.Map && fk == reflect.Slice:
		if kIdx, vIdx, ok := mapEntryFields(ft.Elem()); ok {
			if rv.IsNil() {
				dv.SetZero()
				return nil
			}
			out, i := reflect.MakeSlice(ft, rv.Len(), rv.Len()), 0
			dv.Set(out)
			for it := rv.MapRange(); it.Next(); i++ {
				if err := assignPair(out.Index(i), kIdx, vIdx, it.Key().Interface(), it.Value().Interface()); err != nil {
					return err
				}
			}
			return nil
		}
	case (rk == reflect.Slice || rk == reflect.Array || rk == reflect.Map) && isPlainTupleStruct(ft):
		return assignTupleStruct(dv, rv, ft)
	case (rk == fk || (fk == reflect.String && rv.Type() == bytesType) || (ft == bytesType && rv.Type() == reflect.TypeFor[string]())) && rv.Type().ConvertibleTo(ft):
		dv.Set(rv.Convert(ft))
		return nil
	}
	return fmt.Errorf("ckexec: cannot assign value of type %T into field of type %v", val, ft)
}
func assignSpecialType(dv reflect.Value, val any, ft reflect.Type) (bool, error) {
	if b, ok := val.([]byte); ok && (ft == timeType || ft == addrType) {
		val = string(b)
	}
	var out any
	var err error
	switch ft {
	case timeType:
		switch tv := val.(type) {
		case interface{ Time() time.Time }:
			out = tv.Time()
		case cktype.Ticks64:
			out, err = tv.Time()
		case string:
			for _, l := range [...]string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02"} {
				if out, err = time.Parse(l, tv); err == nil {
					break
				}
			}
		}
	case addrType:
		switch av := val.(type) {
		case [4]byte:
			out = netip.AddrFrom4(av)
		case [16]byte:
			out = netip.AddrFrom16(av)
		case string:
			out, err = netip.ParseAddr(av)
		}
	case reflect.TypeFor[cktype.UUID]():
		if raw, ok := val.([16]byte); ok {
			out = cktype.UUID(raw)
		}
	case reflect.TypeFor[cktype.DateTime64]():
		if tv, ok := val.(cktype.Ticks64); ok {
			var loc *time.Location
			if loc, err = time.LoadLocation(tv.TZ); err == nil {
				out, err = cktype.DateTime64FromTicks(tv.Ticks, tv.Precision, cktype.WithLocation(loc))
			}
		}
	case reflect.TypeFor[cktype.Point]():
		if arr, ok := val.([2]float64); ok {
			out, err = cktype.NewPoint(arr[0], arr[1])
		}
	}
	if err == nil && out != nil {
		dv.Set(reflect.ValueOf(out))
	}
	return err != nil || out != nil, err
}
func assignMapValue(dv, rv reflect.Value, ft reflect.Type) error {
	rk := rv.Kind()
	if rk != reflect.Map && rk != reflect.Slice && rk != reflect.Array {
		return fmt.Errorf("ckexec: cannot assign %v into map %v", rv.Type(), ft)
	}
	if (rk == reflect.Map || rk == reflect.Slice) && rv.IsNil() {
		dv.SetZero()
		return nil
	}
	kt, vt, out := ft.Key(), ft.Elem(), reflect.MakeMapWithSize(ft, rv.Len())
	put := func(kSrc, vSrc any) error {
		kVal, vVal := reflect.New(kt).Elem(), reflect.New(vt).Elem()
		if err := assignCellValue(kVal, kSrc, kt); err != nil {
			return err
		}
		if !kVal.Comparable() {
			return fmt.Errorf("ckexec: map key of type %v is not comparable", kVal.Type())
		}
		if err := assignCellValue(vVal, vSrc, vt); err != nil {
			return err
		}
		out.SetMapIndex(kVal, vVal)
		return nil
	}
	if rk == reflect.Map {
		for it := rv.MapRange(); it.Next(); {
			if err := put(it.Key().Interface(), it.Value().Interface()); err != nil {
				return err
			}
		}
	} else {
		for i := range rv.Len() {
			if kSrc, vSrc, ok := extractPair(rv.Index(i)); !ok {
				return fmt.Errorf("ckexec: cannot assign element at index %d into map %v", i, ft)
			} else if err := put(kSrc, vSrc); err != nil {
				return err
			}
		}
	}
	dv.Set(out)
	return nil
}
func assignTupleStruct(dv, rv reflect.Value, ft reflect.Type) error {
	layout, err := tupleLayout(ft)
	if err != nil {
		return err
	}
	if rv.Kind() == reflect.Map {
		if rv.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("ckexec: cannot assign map with key %v into struct %v", rv.Type().Key(), ft)
		}
		for it := rv.MapRange(); it.Next(); {
			k := it.Key().String()
			idx := slices.IndexFunc(layout.ordered, func(fd directFieldDesc) bool { return fieldColName(fd) == k })
			if idx < 0 {
				idx = slices.IndexFunc(layout.ordered, func(fd directFieldDesc) bool { return fd.name == k })
			}
			if idx >= 0 {
				fd := layout.ordered[idx]
				if err := assignCellValue(dv.FieldByIndex(fd.indexPath), it.Value().Interface(), fd.fieldType); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if rv.Len() != len(layout.ordered) {
		return fmt.Errorf("ckexec: tuple has %d fields, struct %v has %d mapped fields", rv.Len(), ft, len(layout.ordered))
	}
	for i, fd := range layout.ordered {
		if err := assignCellValue(dv.FieldByIndex(fd.indexPath), rv.Index(i).Interface(), fd.fieldType); err != nil {
			return err
		}
	}
	return nil
}
func decodeJSONCell(dv reflect.Value, raw jsontext.Value, ft reflect.Type) (any, bool, error) {
	switch ft {
	case reflect.TypeFor[jsontext.Value](), reflect.TypeFor[stdjson.RawMessage]():
		dv.Set(reflect.ValueOf(bytes.Clone(raw)).Convert(ft))
		return nil, true, nil
	case reflect.TypeFor[cktype.Dynamic]():
		d, err := decodeJSONDynamic(raw)
		if err == nil {
			dv.Set(reflect.ValueOf(d))
		}
		return nil, true, err
	case reflect.TypeFor[cktype.Variant]():
		var v cktype.Variant
		if raw.Kind() != '{' || v.UnmarshalJSON(raw) != nil {
			v = cktype.Variant{}
			d, err := decodeJSONDynamic(raw)
			if err == nil && !d.IsNull() {
				v, err = cktype.NewVariant(d.Type(), d.Value())
			}
			if err != nil {
				return nil, true, err
			}
		}
		dv.Set(reflect.ValueOf(v))
		return nil, true, nil
	case bytesType:
		if b, err := unmarshalJSON[[]byte](raw); raw.Kind() == '"' && err == nil {
			dv.SetBytes(b)
			return nil, true, nil
		}
	}
	var scalar any
	var err error
	switch raw.Kind() {
	case '"':
		if scalar, err = unmarshalJSON[string](raw); err != nil {
			return nil, true, err
		}
	case '0':
		scalar = string(raw)
	case 't', 'f':
		scalar = raw.Kind() == 't'
	case '{':
		if ft.Kind() == reflect.Map || isPlainTupleStruct(ft) || (ft.Kind() == reflect.Slice && func() bool { _, _, ok := mapEntryFields(ft.Elem()); return ok }()) {
			return unmarshalNext[map[string]jsontext.Value](raw, jsontext.AllowDuplicateNames(true))
		}
	case '[':
		if ft.Kind() == reflect.Map {
			return unmarshalNext[[][2]jsontext.Value](raw)
		}
		if ft.Kind() == reflect.Slice || (ft.Kind() == reflect.Array && !isJSONUnmarshaler(ft)) || isPlainTupleStruct(ft) {
			return unmarshalNext[[]jsontext.Value](raw)
		}
	}
	if scalar != nil {
		if k := ft.Kind(); k == reflect.Bool || (k >= reflect.Int && k <= reflect.Float64) || k == reflect.String || ft == timeType || ft == addrType || ft == bytesType {
			return scalar, false, nil
		}
		if handled, err := scanIntoValue(dv, scalar, ft); handled && (err == nil || !isJSONUnmarshaler(ft)) {
			return nil, true, err
		}
	}
	if ft.Kind() == reflect.Map || isPlainTupleStruct(ft) {
		return nil, true, fmt.Errorf("ckexec: cannot decode JSON %s into %v", raw.Kind(), ft)
	}
	if dv.CanAddr() && (jsonv2.Unmarshal(raw, dv.Addr().Interface()) == nil || jsonv2.Unmarshal(raw, dv.Addr().Interface(), jsonv2.StringifyNumbers(true)) == nil) {
		return nil, true, nil
	}
	if scalar != nil {
		return scalar, false, nil
	}
	return unmarshalNext[any](raw)
}
func dynOrErr[T any](typ string, v T, err error) (cktype.Dynamic, error) {
	if err != nil {
		return cktype.Dynamic{}, err
	}
	return cktype.NewDynamic(typ, v)
}
func decodeJSONDynamic(raw jsontext.Value) (cktype.Dynamic, error) {
	switch raw.Kind() {
	case 'n':
		return cktype.NullDynamic(), nil
	case 't', 'f':
		return cktype.NewDynamic("Bool", raw.Kind() == 't')
	case '"':
		s, err := unmarshalJSON[string](raw)
		return dynOrErr("String", s, err)
	case '0':
		if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
			return cktype.NewDynamic("Int64", n)
		} else if u, err := strconv.ParseUint(string(raw), 10, 64); err == nil {
			return cktype.NewDynamic("UInt64", u)
		}
		f, err := strconv.ParseFloat(string(raw), 64)
		return dynOrErr("Float64", f, err)
	case '[':
		items, err := unmarshalJSON[[]jsontext.Value](raw)
		arr := make([]cktype.Dynamic, len(items))
		for i := 0; err == nil && i < len(items); i++ {
			arr[i], err = decodeJSONDynamic(items[i])
		}
		return dynOrErr("Array(Dynamic)", arr, err)
	case '{':
		var d cktype.Dynamic
		if d.UnmarshalJSON(raw) == nil {
			return d, nil
		}
		doc, err := cktype.ParseJSONDoc(raw)
		return dynOrErr("JSON", doc, err)
	}
	return cktype.Dynamic{}, fmt.Errorf("ckexec: unsupported JSON token %s for Dynamic", raw.Kind())
}
func setNum(dv reflect.Value, ft reflect.Type, i int64, u uint64, f float64, okI, okU, okB, b bool) bool {
	switch {
	case dv.CanInt() && okI && !dv.OverflowInt(i):
		dv.SetInt(i)
	case dv.CanUint() && okU && !dv.OverflowUint(u):
		dv.SetUint(u)
	case dv.CanFloat() && (math.IsNaN(f) || math.IsInf(f, 0) || !dv.OverflowFloat(f)):
		dv.SetFloat(f)
	case ft.Kind() == reflect.Bool && okB:
		dv.SetBool(b)
	default:
		return false
	}
	return true
}
func assignNumeric(dv, rv reflect.Value, ft reflect.Type) bool {
	switch rv.Type() {
	case reflect.TypeFor[cktype.Date](), reflect.TypeFor[cktype.Date32](), reflect.TypeFor[cktype.Time]():
		return false
	}
	switch rk := rv.Kind(); {
	case rk == reflect.String:
		s, bits := strings.TrimSpace(rv.String()), ft.Bits()
		switch {
		case dv.CanInt():
			v, err := strconv.ParseInt(s, 10, bits)
			return err == nil && setNum(dv, ft, v, 0, 0, true, false, false, false)
		case dv.CanUint():
			u, err := strconv.ParseUint(s, 10, bits)
			return err == nil && setNum(dv, ft, 0, u, 0, false, true, false, false)
		case ft.Kind() == reflect.Bool:
			b, err := strconv.ParseBool(s)
			return err == nil && setNum(dv, ft, 0, 0, 0, false, false, true, b)
		case dv.CanFloat():
			if f, ok := chtype.ParseSpecialFloat(s); ok {
				return setNum(dv, ft, 0, 0, f, false, false, false, false)
			}
			f, err := strconv.ParseFloat(s, bits)
			return err == nil && setNum(dv, ft, 0, 0, f, false, false, false, false)
		}
	case rv.CanInt():
		v := rv.Int()
		return setNum(dv, ft, v, uint64(v), float64(v), true, v >= 0, v == 0 || v == 1, v == 1)
	case rv.CanUint():
		u := rv.Uint()
		return setNum(dv, ft, int64(u), u, float64(u), u <= math.MaxInt64, true, u <= 1, u == 1)
	case rv.CanFloat():
		f := rv.Float()
		ex := math.Trunc(f) == f
		return setNum(dv, ft, int64(f), uint64(f), f, ex && f >= -0x1p63 && f < 0x1p63, ex && f >= 0 && f < 0x1p64, f == 0 || f == 1, f == 1)
	case rk == reflect.Bool:
		return setNum(dv, ft, 0, 0, 0, false, false, true, rv.Bool())
	}
	return false
}
