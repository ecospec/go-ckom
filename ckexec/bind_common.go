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
	sourceName string
	colName    string
	colIndex   int // >= 0 for positional binding, -1 for name lookup
	offset     uintptr
	indexPath  []int
	fieldType  reflect.Type
}

type fieldKey struct {
	offset uintptr
	typ    reflect.Type
}

type directFieldDesc struct {
	offset    uintptr
	indexPath []int
	fieldType reflect.Type
	name      string
	tagName   string
	depth     int
}

type structLayout struct {
	fieldsByKey map[fieldKey]directFieldDesc
	ordered     []directFieldDesc
	embeddedPtr string
}

type cachedLayoutEntry struct {
	layout structLayout
	err    error
}

var (
	structLayoutCache sync.Map // map[reflect.Type]cachedLayoutEntry
	scanPlanCache     sync.Map // map[reflect.Type]any (*RowPlan[R])
)

func cachedStructLayout(rt reflect.Type) (structLayout, error) {
	if v, ok := structLayoutCache.Load(rt); ok {
		e := v.(cachedLayoutEntry)
		return e.layout, e.err
	}
	layout, err := inspectStructLayout(rt)
	structLayoutCache.Store(rt, cachedLayoutEntry{layout: layout, err: err})
	return layout, err
}

func parseStructTag(tag reflect.StructTag) (name string, skip bool) {
	rawCh := tag.Get("ch")
	rawDb := tag.Get("db")
	chName, _, _ := strings.Cut(rawCh, ",")
	dbName, _, _ := strings.Cut(rawDb, ",")
	if chName == "-" || (chName == "" && dbName == "-") {
		return "", true
	}
	return cmp.Or(chName, dbName), false
}

// inspectStructLayout validates reflect.TypeFor[R]() once at Bind / ScanPlan time,
// collecting all direct and value-embedded fields and deterministically flagging any
// embedded pointer struct field (which cannot be addressed by a static struct offset).
func inspectStructLayout(rt reflect.Type) (structLayout, error) {
	if rt == nil || rt.Kind() != reflect.Struct {
		return structLayout{}, validationError("bind", fmt.Sprintf("ckexec: row type must be a struct, got %v", rt), nil)
	}
	layout := structLayout{
		fieldsByKey: make(map[fieldKey]directFieldDesc),
	}
	byColName := make(map[string]int) // colName -> index in layout.ordered

	var walk func(t reflect.Type, baseOff uintptr, basePath []int, depth int)
	walk = func(t reflect.Type, baseOff uintptr, basePath []int, depth int) {
		for i := range t.NumField() {
			f := t.Field(i)
			off := baseOff + f.Offset
			path := make([]int, len(basePath)+1)
			copy(path, basePath)
			path[len(basePath)] = i

			if f.Anonymous {
				if f.Type.Kind() == reflect.Pointer {
					if layout.embeddedPtr == "" {
						layout.embeddedPtr = f.Name
					}
					continue
				}
				if f.Type.Kind() == reflect.Struct {
					tagName, skip := parseStructTag(f.Tag)
					if !skip && tagName == "" {
						walk(f.Type, off, path, depth+1)
						// Also allow binding the embedded value struct itself.
						key := fieldKey{offset: off, typ: f.Type}
						if _, exists := layout.fieldsByKey[key]; !exists {
							layout.fieldsByKey[key] = directFieldDesc{
								offset:    off,
								indexPath: path,
								fieldType: f.Type,
								name:      f.Name,
								depth:     depth,
							}
						}
						continue
					}
				}
			}

			tagName, skip := parseStructTag(f.Tag)
			desc := directFieldDesc{
				offset:    off,
				indexPath: path,
				fieldType: f.Type,
				name:      f.Name,
				tagName:   tagName,
				depth:     depth,
			}
			key := fieldKey{offset: off, typ: f.Type}
			if prev, exists := layout.fieldsByKey[key]; !exists || depth < prev.depth {
				layout.fieldsByKey[key] = desc
			}
			if !f.IsExported() || skip {
				continue
			}
			colName := tagName
			if colName == "" {
				colName = toSnake(f.Name)
			}
			if prevIdx, exists := byColName[colName]; exists {
				if depth < layout.ordered[prevIdx].depth {
					layout.ordered[prevIdx] = desc
				}
			} else {
				byColName[colName] = len(layout.ordered)
				layout.ordered = append(layout.ordered, desc)
			}
		}
	}
	walk(rt, 0, nil, 0)
	return layout, nil
}

// RowPlan holds pre-compiled, reflect.TypeFor[R]()-validated field bindings for struct R.
// Compiled ONCE; reused across millions of rows with zero per-row reflection or callbacks.
type RowPlan[R any] struct {
	fields []boundField
	err    error
}

// Err returns any validation error encountered when compiling this RowPlan.
func (rp *RowPlan[R]) Err() error {
	if rp == nil {
		return validationError("bind", "ckexec: nil RowPlan", nil)
	}
	return rp.err
}

// ScanPlan constructs (and caches) a *RowPlan[R] from struct `ch:"col"` / `db:"col"` tags
// or snake_case field names. Deterministically rejects non-structs and embedded pointer fields.
func ScanPlan[R any]() (*RowPlan[R], error) {
	rt := reflect.TypeFor[R]()
	if v, ok := scanPlanCache.Load(rt); ok {
		rp := v.(*RowPlan[R])
		return rp, rp.err
	}
	layout, err := cachedStructLayout(rt)
	if err != nil {
		rp := &RowPlan[R]{err: err}
		return rp, err
	}
	if layout.embeddedPtr != "" {
		err = fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, rt, layout.embeddedPtr)
		rp := &RowPlan[R]{err: err}
		scanPlanCache.Store(rt, rp)
		return rp, err
	}
	fields := make([]boundField, 0, len(layout.ordered))
	for _, d := range layout.ordered {
		colName := d.tagName
		if colName == "" {
			colName = toSnake(d.name)
		}
		fields = append(fields, boundField{
			colName:   colName,
			colIndex:  -1,
			offset:    d.offset,
			indexPath: d.indexPath,
			fieldType: d.fieldType,
		})
	}
	rp := &RowPlan[R]{fields: fields}
	scanPlanCache.Store(rt, rp)
	return rp, nil
}

func exprBindInfo(col expr.AnyExpr) (sourceName, colName string) {
	if col == nil {
		return "", ""
	}
	if a := col.AliasName(); a != "" {
		return "", a
	}
	switch n := col.ExprAST().(type) {
	case ast.ColRef:
		if n.Name != "" {
			return n.Source, n.Name
		}
	case ast.ScalarCTERef:
		if n.Name != "" {
			return "", n.Name
		}
	case ast.AliasRef:
		if n.Name != "" {
			return "", n.Name
		}
	}
	if rn, ok := col.(interface{ ResultName() string }); ok {
		if nm := rn.ResultName(); nm != "" {
			return "", nm
		}
	}
	if cn, ok := col.(interface{ ColumnName() string }); ok {
		if nm := cn.ColumnName(); nm != "" {
			return "", nm
		}
	}
	return "", ""
}

func resolveColumnIndex(cols []ColumnInfo, byName map[string]int, sourceName, colName string) int {
	findExact := func(name string) int {
		if byName != nil {
			if idx, ok := byName[name]; ok {
				return idx
			}
			return -1
		}
		for i, c := range cols {
			if c.Name == name {
				return i
			}
		}
		return -1
	}
	if sourceName != "" {
		if idx := findExact(sourceName + "." + colName); idx >= 0 {
			return idx
		}
	}
	if idx := findExact(colName); idx >= 0 {
		return idx
	}
	if sourceName == "" {
		suffix := "." + colName
		found := -1
		for i, c := range cols {
			if strings.HasSuffix(c.Name, suffix) {
				if found >= 0 {
					return -1
				}
				found = i
			}
		}
		return found
	}
	return -1
}

func toSnake(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				prev := s[i-1]
				nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || (prev >= 'A' && prev <= 'Z' && nextLower) {
					b.WriteByte('_')
				}
			}
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

type cellScanner interface {
	Scan(src any) error
}

var (
	timeType              = reflect.TypeFor[time.Time]()
	netipAddrType         = reflect.TypeFor[netip.Addr]()
	byteSliceType         = reflect.TypeFor[[]byte]()
	jsontextValueType     = reflect.TypeFor[jsontext.Value]()
	stdjsonRawMessageType = reflect.TypeFor[stdjson.RawMessage]()
	dt64Type              = reflect.TypeFor[cktype.DateTime64]()
	ticks64Type           = reflect.TypeFor[cktype.Ticks64]()
	uuidType              = reflect.TypeFor[cktype.UUID]()
	bfloat16Type          = reflect.TypeFor[cktype.BFloat16]()
	dynamicType           = reflect.TypeFor[cktype.Dynamic]()
	variantType           = reflect.TypeFor[cktype.Variant]()
	pointType             = reflect.TypeFor[cktype.Point]()
	cktypePkgPath         = reflect.TypeFor[cktype.Decimal]().PkgPath()

	cellScannerType        = reflect.TypeFor[cellScanner]()
	stdJSONUnmarshalerType = reflect.TypeFor[stdjson.Unmarshaler]()
	jsonV2UnmarshalerType  = reflect.TypeFor[jsonv2.UnmarshalerFrom]()
)

func dateTime64ToTicks64(v cktype.DateTime64) cktype.Ticks64 {
	tz := ""
	if loc := v.Location(); loc != nil && loc != time.UTC {
		tz = loc.String()
	}
	return cktype.Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: tz}
}

func isNumericOrBoolKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Bool:
		return true
	default:
		return false
	}
}

func isNullableWrapper(ft reflect.Type) (elemType reflect.Type, isNullable, isOption bool) {
	if ft.Kind() != reflect.Struct || ft.PkgPath() != cktypePkgPath {
		return nil, false, false
	}
	name := ft.Name()
	if strings.HasPrefix(name, "Nullable[") && ft.NumField() == 2 && ft.Field(0).Name == "Val" && ft.Field(1).Name == "Valid" {
		return ft.Field(0).Type, true, false
	}
	if strings.HasPrefix(name, "Option[") && ft.NumField() == 2 && ft.Field(1).Name == "value" {
		return ft.Field(1).Type, false, true
	}
	return nil, false, false
}

func mapEntryFields(t reflect.Type) (keyIdx, valIdx int, ok bool) {
	if t == nil || t.Kind() != reflect.Struct || t.NumField() != 2 {
		return 0, 0, false
	}
	kf, vf := -1, -1
	for i := range 2 {
		f := t.Field(i)
		if !f.IsExported() {
			return 0, 0, false
		}
		switch f.Name {
		case "Key":
			kf = i
		case "Value":
			vf = i
		}
	}
	if kf < 0 || vf < 0 {
		return 0, 0, false
	}
	return kf, vf, true
}

func isPlainTupleStruct(ft reflect.Type) bool {
	if ft.Kind() != reflect.Struct {
		return false
	}
	if ft == timeType || ft == netipAddrType || ft.PkgPath() == cktypePkgPath {
		return false
	}
	ptr := reflect.PointerTo(ft)
	return !ptr.Implements(cellScannerType) &&
		!ptr.Implements(stdJSONUnmarshalerType) &&
		!ptr.Implements(jsonV2UnmarshalerType)
}

func scanIntoValue(dv reflect.Value, val any, ft reflect.Type) (handled bool, err error) {
	if !reflect.PointerTo(ft).Implements(cellScannerType) {
		return false, nil
	}
	target := dv
	if !dv.CanAddr() {
		target = reflect.New(ft).Elem()
	}
	sc := target.Addr().Interface().(cellScanner)
	err = sc.Scan(val)
	if err == nil && !dv.CanAddr() {
		dv.Set(target)
	}
	return true, err
}

func isNonNumericNamedSource(val any) bool {
	switch val.(type) {
	case cktype.Date, cktype.Date32, cktype.Time:
		return true
	default:
		return false
	}
}

func assignCellValue(dv reflect.Value, val any, ft reflect.Type) error {
	if raw, ok := val.(jsontext.Value); ok {
		return assignJSONCellValue(dv, raw, ft)
	}
	if val == nil {
		if handled, err := scanIntoValue(dv, nil, ft); handled {
			return err
		}
		dv.Set(reflect.Zero(ft))
		return nil
	}
	if ft.Kind() == reflect.Pointer {
		if rv := reflect.ValueOf(val); rv.Type().AssignableTo(ft) {
			dv.Set(rv)
			return nil
		}
		elem := reflect.New(ft.Elem())
		if err := assignCellValue(elem.Elem(), val, ft.Elem()); err != nil {
			return err
		}
		dv.Set(elem)
		return nil
	}

	if ft == ticks64Type {
		if dt, ok := val.(cktype.DateTime64); ok {
			dv.Set(reflect.ValueOf(dateTime64ToTicks64(dt)))
			return nil
		}
	}
	if ft == timeType {
		switch tv := val.(type) {
		case time.Time:
			dv.Set(reflect.ValueOf(tv))
			return nil
		case cktype.DateTime64:
			dv.Set(reflect.ValueOf(tv.Time()))
			return nil
		case cktype.Ticks64:
			tm, err := tv.Time()
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(tm))
			return nil
		case cktype.Date:
			dv.Set(reflect.ValueOf(tv.Time()))
			return nil
		case cktype.Date32:
			dv.Set(reflect.ValueOf(tv.Time()))
			return nil
		case string:
			tm, err := parseClickHouseTimeString(tv)
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(tm))
			return nil
		case []byte:
			tm, err := parseClickHouseTimeString(string(tv))
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(tm))
			return nil
		}
	}
	if ft == netipAddrType {
		switch av := val.(type) {
		case netip.Addr:
			dv.Set(reflect.ValueOf(av))
			return nil
		case string:
			addr, err := netip.ParseAddr(av)
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(addr))
			return nil
		case []byte:
			addr, err := netip.ParseAddr(string(av))
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(addr))
			return nil
		case [4]byte:
			dv.Set(reflect.ValueOf(netip.AddrFrom4(av)))
			return nil
		case [16]byte:
			dv.Set(reflect.ValueOf(netip.AddrFrom16(av)))
			return nil
		}
	}
	if ft == uuidType {
		if raw, ok := val.([16]byte); ok {
			dv.Set(reflect.ValueOf(cktype.UUID(raw)))
			return nil
		}
	}
	if ft == dt64Type {
		if tv, ok := val.(cktype.Ticks64); ok {
			var opts []cktype.DateTime64Option
			if tv.TZ != "" {
				loc, err := time.LoadLocation(tv.TZ)
				if err != nil {
					return err
				}
				opts = append(opts, cktype.WithLocation(loc))
			}
			dt, err := cktype.DateTime64FromTicks(tv.Ticks, tv.Precision, opts...)
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(dt))
			return nil
		}
	}
	if ft == pointType {
		if arr, ok := val.([2]float64); ok {
			p, err := cktype.NewPoint(arr[0], arr[1])
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(p))
			return nil
		}
	}

	if num, ok := val.(stdjson.Number); ok {
		val = num.String()
	}
	if bf, ok := val.(cktype.BFloat16); ok && ft != bfloat16Type {
		val = bf.Float32()
	}

	rv := reflect.ValueOf(val)
	if rv.Type().AssignableTo(ft) {
		dv.Set(rv)
		return nil
	}

	if elemType, isNullable, isOption := isNullableWrapper(ft); isNullable || isOption {
		if _, err := scanIntoValue(dv, val, ft); err == nil {
			return nil
		}
		elem := reflect.New(elemType).Elem()
		if err := assignCellValue(elem, val, elemType); err != nil {
			return err
		}
		if isNullable {
			dv.Field(0).Set(elem)
			dv.Field(1).SetBool(true)
			return nil
		}
		_, err := scanIntoValue(dv, elem.Interface(), ft)
		return err
	}

	if handled, err := scanIntoValue(dv, val, ft); handled {
		return err
	}

	if isNumericOrBoolKind(ft.Kind()) {
		if !isNonNumericNamedSource(val) && assignNumeric(dv, rv, ft) {
			return nil
		}
		return fmt.Errorf("ckexec: cannot convert value of type %T into %v without loss or overflow", val, ft)
	}

	if b, ok := val.([]byte); ok && ft.Kind() == reflect.String {
		dv.SetString(string(b))
		return nil
	}
	if s, ok := val.(string); ok && ft == byteSliceType {
		dv.SetBytes([]byte(s))
		return nil
	}

	if ft.Kind() == reflect.Map {
		return assignMapValue(dv, rv, ft)
	}

	if dstKey, dstVal, ok := mapEntryFields(ft); ok {
		if srcKey, srcVal, srcOK := mapEntryFields(rv.Type()); srcOK {
			if err := assignCellValue(dv.Field(dstKey), rv.Field(srcKey).Interface(), ft.Field(dstKey).Type); err != nil {
				return err
			}
			return assignCellValue(dv.Field(dstVal), rv.Field(srcVal).Interface(), ft.Field(dstVal).Type)
		}
		if (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && rv.Len() == 2 {
			if err := assignCellValue(dv.Field(dstKey), rv.Index(0).Interface(), ft.Field(dstKey).Type); err != nil {
				return err
			}
			return assignCellValue(dv.Field(dstVal), rv.Index(1).Interface(), ft.Field(dstVal).Type)
		}
	}

	if rv.Kind() == reflect.Slice && ft.Kind() == reflect.Slice {
		if rv.IsNil() {
			dv.Set(reflect.Zero(ft))
			return nil
		}
		n := rv.Len()
		out := reflect.MakeSlice(ft, n, n)
		elemType := ft.Elem()
		for i := range n {
			if err := assignCellValue(out.Index(i), rv.Index(i).Interface(), elemType); err != nil {
				return err
			}
		}
		dv.Set(out)
		return nil
	}
	if rv.Kind() == reflect.Map && ft.Kind() == reflect.Slice {
		if _, _, ok := mapEntryFields(ft.Elem()); ok {
			return assignMapEntrySlice(dv, rv, ft)
		}
	}
	if (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && ft.Kind() == reflect.Array {
		return assignArrayValue(dv, rv, ft)
	}
	if (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && isPlainTupleStruct(ft) {
		return assignTupleStructFromSlice(dv, rv, ft)
	}
	if rv.Kind() == reflect.Map && isPlainTupleStruct(ft) {
		return assignTupleStructFromMap(dv, rv, ft)
	}

	if rv.Kind() == ft.Kind() && rv.Type().ConvertibleTo(ft) {
		dv.Set(rv.Convert(ft))
		return nil
	}
	return fmt.Errorf("ckexec: cannot assign value of type %T into field of type %v", val, ft)
}

func assignMapValue(dv, rv reflect.Value, ft reflect.Type) error {
	kt, vt := ft.Key(), ft.Elem()
	switch rv.Kind() {
	case reflect.Map:
		if rv.IsNil() {
			dv.Set(reflect.Zero(ft))
			return nil
		}
		out := reflect.MakeMapWithSize(ft, rv.Len())
		it := rv.MapRange()
		for it.Next() {
			kVal := reflect.New(kt).Elem()
			if err := assignCellValue(kVal, it.Key().Interface(), kt); err != nil {
				return err
			}
			if kVal.IsValid() && !kVal.Comparable() {
				return fmt.Errorf("ckexec: map key of type %v is not comparable", kVal.Type())
			}
			vVal := reflect.New(vt).Elem()
			if err := assignCellValue(vVal, it.Value().Interface(), vt); err != nil {
				return err
			}
			out.SetMapIndex(kVal, vVal)
		}
		dv.Set(out)
		return nil
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			dv.Set(reflect.Zero(ft))
			return nil
		}
		n := rv.Len()
		elem := rv.Type().Elem()
		kIdx, vIdx, isEntry := mapEntryFields(elem)
		out := reflect.MakeMapWithSize(ft, n)
		for i := range n {
			item := rv.Index(i)
			for item.Kind() == reflect.Interface && !item.IsNil() {
				item = item.Elem()
			}
			itemKey, itemVal, ok := mapEntryFields(item.Type())
			if !ok {
				if isEntry {
					itemKey, itemVal, ok = kIdx, vIdx, true
				}
			}
			if !ok {
				return fmt.Errorf("ckexec: cannot assign %s element at index %d into map %v", item.Type(), i, ft)
			}
			kVal := reflect.New(kt).Elem()
			if err := assignCellValue(kVal, item.Field(itemKey).Interface(), kt); err != nil {
				return err
			}
			if kVal.IsValid() && !kVal.Comparable() {
				return fmt.Errorf("ckexec: map key of type %v is not comparable", kVal.Type())
			}
			vVal := reflect.New(vt).Elem()
			if err := assignCellValue(vVal, item.Field(itemVal).Interface(), vt); err != nil {
				return err
			}
			out.SetMapIndex(kVal, vVal)
		}
		dv.Set(out)
		return nil
	default:
		return fmt.Errorf("ckexec: cannot assign %v into map %v", rv.Type(), ft)
	}
}

func assignMapEntrySlice(dv, rv reflect.Value, ft reflect.Type) error {
	if rv.IsNil() {
		dv.Set(reflect.Zero(ft))
		return nil
	}
	elemType := ft.Elem()
	kIdx, vIdx, _ := mapEntryFields(elemType)
	kType, vType := elemType.Field(kIdx).Type, elemType.Field(vIdx).Type
	out := reflect.MakeSlice(ft, 0, rv.Len())
	it := rv.MapRange()
	for it.Next() {
		entry := reflect.New(elemType).Elem()
		if err := assignCellValue(entry.Field(kIdx), it.Key().Interface(), kType); err != nil {
			return err
		}
		if err := assignCellValue(entry.Field(vIdx), it.Value().Interface(), vType); err != nil {
			return err
		}
		out = reflect.Append(out, entry)
	}
	dv.Set(out)
	return nil
}

func assignArrayValue(dv, rv reflect.Value, ft reflect.Type) error {
	if rv.Len() != ft.Len() {
		return fmt.Errorf("ckexec: cannot assign %d-element %v into [%d]%v", rv.Len(), rv.Type(), ft.Len(), ft.Elem())
	}
	elemType := ft.Elem()
	for i := range ft.Len() {
		if err := assignCellValue(dv.Index(i), rv.Index(i).Interface(), elemType); err != nil {
			return err
		}
	}
	return nil
}

func assignTupleStructFromSlice(dv, rv reflect.Value, ft reflect.Type) error {
	layout, err := cachedStructLayout(ft)
	if err != nil {
		return err
	}
	if layout.embeddedPtr != "" {
		return fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, ft, layout.embeddedPtr)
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

func tupleStructFieldLookup(layout structLayout) map[string]directFieldDesc {
	m := make(map[string]directFieldDesc, len(layout.ordered)*2)
	for _, fd := range layout.ordered {
		colName := fd.tagName
		if colName == "" {
			colName = toSnake(fd.name)
		}
		m[colName] = fd
		if _, exists := m[fd.name]; !exists {
			m[fd.name] = fd
		}
	}
	return m
}

func assignTupleStructFromMap(dv, rv reflect.Value, ft reflect.Type) error {
	if rv.Type().Key().Kind() != reflect.String {
		return fmt.Errorf("ckexec: cannot assign map with key %v into struct %v", rv.Type().Key(), ft)
	}
	layout, err := cachedStructLayout(ft)
	if err != nil {
		return err
	}
	if layout.embeddedPtr != "" {
		return fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, ft, layout.embeddedPtr)
	}
	lookup := tupleStructFieldLookup(layout)
	it := rv.MapRange()
	for it.Next() {
		key := it.Key().String()
		fd, ok := lookup[key]
		if !ok {
			continue
		}
		if err := assignCellValue(dv.FieldByIndex(fd.indexPath), it.Value().Interface(), fd.fieldType); err != nil {
			return err
		}
	}
	return nil
}

func assignJSONCellValue(dv reflect.Value, raw jsontext.Value, ft reflect.Type) error {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 || trimmed.Kind() == 'n' {
		return assignCellValue(dv, nil, ft)
	}
	raw = trimmed

	if ft.Kind() == reflect.Pointer {
		elem := reflect.New(ft.Elem())
		if err := assignJSONCellValue(elem.Elem(), raw, ft.Elem()); err != nil {
			return err
		}
		dv.Set(elem)
		return nil
	}

	if elemType, isNullable, isOption := isNullableWrapper(ft); isNullable || isOption {
		elem := reflect.New(elemType).Elem()
		if err := assignJSONCellValue(elem, raw, elemType); err != nil {
			return err
		}
		if isNullable {
			dv.Field(0).Set(elem)
			dv.Field(1).SetBool(true)
			return nil
		}
		_, err := scanIntoValue(dv, elem.Interface(), ft)
		return err
	}

	if ft == jsontextValueType {
		dv.Set(reflect.ValueOf(jsontext.Value(bytes.Clone(raw))))
		return nil
	}
	if ft == stdjsonRawMessageType {
		dv.Set(reflect.ValueOf(stdjson.RawMessage(bytes.Clone(raw))))
		return nil
	}
	if ft == timeType {
		if raw.Kind() == '"' {
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err != nil {
				return err
			}
			tm, err := parseClickHouseTimeString(s)
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(tm))
			return nil
		}
		var tm time.Time
		if err := jsonv2.Unmarshal(raw, &tm); err == nil {
			dv.Set(reflect.ValueOf(tm))
			return nil
		}
		return fmt.Errorf("ckexec: cannot decode JSON %s into time.Time", raw)
	}
	if ft == netipAddrType {
		if raw.Kind() == '"' {
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err != nil {
				return err
			}
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return err
			}
			dv.Set(reflect.ValueOf(addr))
			return nil
		}
	}
	if ft == dynamicType {
		if raw.Kind() == '{' {
			var d cktype.Dynamic
			if err := d.UnmarshalJSON(raw); err == nil {
				dv.Set(reflect.ValueOf(d))
				return nil
			}
		}
		d, err := decodeJSONDynamic(raw)
		if err != nil {
			return err
		}
		dv.Set(reflect.ValueOf(d))
		return nil
	}
	if ft == variantType {
		if raw.Kind() == '{' {
			var v cktype.Variant
			if err := v.UnmarshalJSON(raw); err == nil {
				dv.Set(reflect.ValueOf(v))
				return nil
			}
		}
		v, err := decodeJSONVariant(raw)
		if err != nil {
			return err
		}
		dv.Set(reflect.ValueOf(v))
		return nil
	}

	if isNumericOrBoolKind(ft.Kind()) {
		switch raw.Kind() {
		case '0':
			return assignCellValue(dv, string(raw), ft)
		case '"':
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err != nil {
				return err
			}
			return assignCellValue(dv, s, ft)
		case 't', 'f':
			return assignCellValue(dv, raw.Kind() == 't', ft)
		default:
			return fmt.Errorf("ckexec: cannot decode JSON %s into %v", raw.Kind(), ft)
		}
	}

	if ft.Kind() == reflect.String {
		switch raw.Kind() {
		case '"':
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err != nil {
				return err
			}
			dv.SetString(s)
			return nil
		case '0':
			dv.SetString(string(raw))
			return nil
		}
	}

	if reflect.PointerTo(ft).Implements(cellScannerType) {
		var scalar any
		switch raw.Kind() {
		case '"':
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err == nil {
				scalar = s
			}
		case '0':
			scalar = string(raw)
		case 't', 'f':
			scalar = raw.Kind() == 't'
		}
		if scalar != nil {
			if _, err := scanIntoValue(dv, scalar, ft); err == nil {
				return nil
			} else if !reflect.PointerTo(ft).Implements(stdJSONUnmarshalerType) && !reflect.PointerTo(ft).Implements(jsonV2UnmarshalerType) {
				return err
			}
		}
	}

	switch ft.Kind() {
	case reflect.Map:
		return assignJSONMapValue(dv, raw, ft)
	case reflect.Slice:
		if ft == byteSliceType && raw.Kind() == '"' {
			var b []byte
			if err := jsonv2.Unmarshal(raw, &b); err == nil {
				dv.SetBytes(b)
				return nil
			}
			var s string
			if err := jsonv2.Unmarshal(raw, &s); err != nil {
				return err
			}
			dv.SetBytes([]byte(s))
			return nil
		}
		return assignJSONSliceValue(dv, raw, ft)
	case reflect.Array:
		if !reflect.PointerTo(ft).Implements(stdJSONUnmarshalerType) && !reflect.PointerTo(ft).Implements(jsonV2UnmarshalerType) {
			return assignJSONArrayValue(dv, raw, ft)
		}
	case reflect.Struct:
		if isPlainTupleStruct(ft) {
			return assignJSONTupleStruct(dv, raw, ft)
		}
	}

	if dv.CanAddr() {
		dst := dv.Addr().Interface()
		if err := jsonv2.Unmarshal(raw, dst); err == nil {
			return nil
		}
		if err := jsonv2.Unmarshal(raw, dst, jsonv2.StringifyNumbers(true)); err == nil {
			return nil
		}
	}
	var generic any
	if raw.Kind() == '0' {
		generic = stdjson.Number(raw)
	} else if err := jsonv2.Unmarshal(raw, &generic); err != nil {
		return err
	}
	return assignCellValue(dv, generic, ft)
}

func decodeJSONDynamic(raw jsontext.Value) (cktype.Dynamic, error) {
	switch raw.Kind() {
	case 'n':
		return cktype.NullDynamic(), nil
	case 't', 'f':
		return cktype.NewDynamic("Bool", raw.Kind() == 't')
	case '"':
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err != nil {
			return cktype.Dynamic{}, err
		}
		return cktype.NewDynamic("String", s)
	case '0':
		s := string(raw)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return cktype.NewDynamic("Int64", n)
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return cktype.NewDynamic("UInt64", u)
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return cktype.Dynamic{}, err
		}
		return cktype.NewDynamic("Float64", f)
	case '[':
		var items []jsontext.Value
		if err := jsonv2.Unmarshal(raw, &items); err != nil {
			return cktype.Dynamic{}, err
		}
		arr := make([]cktype.Dynamic, len(items))
		for i, item := range items {
			d, err := decodeJSONDynamic(item)
			if err != nil {
				return cktype.Dynamic{}, err
			}
			arr[i] = d
		}
		return cktype.NewDynamic("Array(Dynamic)", arr)
	case '{':
		doc, err := cktype.ParseJSONDoc(raw)
		if err != nil {
			return cktype.Dynamic{}, err
		}
		return cktype.NewDynamic("JSON", doc)
	default:
		return cktype.Dynamic{}, fmt.Errorf("ckexec: unsupported JSON token %s for Dynamic", raw.Kind())
	}
}

func decodeJSONVariant(raw jsontext.Value) (cktype.Variant, error) {
	d, err := decodeJSONDynamic(raw)
	if err != nil {
		return cktype.Variant{}, err
	}
	if d.IsNull() {
		return cktype.NullVariant(), nil
	}
	return cktype.NewVariant(d.Type(), d.Value())
}

func assignJSONMapValue(dv reflect.Value, raw jsontext.Value, ft reflect.Type) error {
	kt, vt := ft.Key(), ft.Elem()
	switch raw.Kind() {
	case '{':
		dec := jsontext.NewDecoder(bytes.NewReader(raw))
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		out := reflect.MakeMap(ft)
		for dec.PeekKind() != '}' {
			kTok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			keyStr := kTok.String()
			vRaw, err := dec.ReadValue()
			if err != nil {
				return err
			}
			kVal := reflect.New(kt).Elem()
			if err := assignCellValue(kVal, keyStr, kt); err != nil {
				return err
			}
			if kVal.IsValid() && !kVal.Comparable() {
				return fmt.Errorf("ckexec: map key of type %v is not comparable", kVal.Type())
			}
			vVal := reflect.New(vt).Elem()
			if err := assignJSONCellValue(vVal, vRaw, vt); err != nil {
				return err
			}
			out.SetMapIndex(kVal, vVal)
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		dv.Set(out)
		return nil
	case '[':
		var pairs [][2]jsontext.Value
		if err := jsonv2.Unmarshal(raw, &pairs); err != nil {
			return err
		}
		out := reflect.MakeMapWithSize(ft, len(pairs))
		for _, pair := range pairs {
			kVal := reflect.New(kt).Elem()
			if err := assignJSONCellValue(kVal, pair[0], kt); err != nil {
				return err
			}
			if kVal.IsValid() && !kVal.Comparable() {
				return fmt.Errorf("ckexec: map key of type %v is not comparable", kVal.Type())
			}
			vVal := reflect.New(vt).Elem()
			if err := assignJSONCellValue(vVal, pair[1], vt); err != nil {
				return err
			}
			out.SetMapIndex(kVal, vVal)
		}
		dv.Set(out)
		return nil
	default:
		return fmt.Errorf("ckexec: cannot decode JSON %s into map %v", raw.Kind(), ft)
	}
}

func assignJSONSliceValue(dv reflect.Value, raw jsontext.Value, ft reflect.Type) error {
	elemType := ft.Elem()
	if kIdx, vIdx, ok := mapEntryFields(elemType); ok && raw.Kind() == '{' {
		dec := jsontext.NewDecoder(bytes.NewReader(raw))
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		kType, vType := elemType.Field(kIdx).Type, elemType.Field(vIdx).Type
		out := reflect.MakeSlice(ft, 0, 8)
		for dec.PeekKind() != '}' {
			kTok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			keyStr := kTok.String()
			vRaw, err := dec.ReadValue()
			if err != nil {
				return err
			}
			entry := reflect.New(elemType).Elem()
			if err := assignCellValue(entry.Field(kIdx), keyStr, kType); err != nil {
				return err
			}
			if err := assignJSONCellValue(entry.Field(vIdx), vRaw, vType); err != nil {
				return err
			}
			out = reflect.Append(out, entry)
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		dv.Set(out)
		return nil
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(raw, &items); err != nil {
		return err
	}
	out := reflect.MakeSlice(ft, len(items), len(items))
	for i, item := range items {
		if err := assignJSONCellValue(out.Index(i), item, elemType); err != nil {
			return err
		}
	}
	dv.Set(out)
	return nil
}

func assignJSONArrayValue(dv reflect.Value, raw jsontext.Value, ft reflect.Type) error {
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(raw, &items); err != nil {
		return err
	}
	if len(items) != ft.Len() {
		return fmt.Errorf("ckexec: JSON array has %d items, want %d for %v", len(items), ft.Len(), ft)
	}
	elemType := ft.Elem()
	for i, item := range items {
		if err := assignJSONCellValue(dv.Index(i), item, elemType); err != nil {
			return err
		}
	}
	return nil
}

func assignJSONTupleStruct(dv reflect.Value, raw jsontext.Value, ft reflect.Type) error {
	layout, err := cachedStructLayout(ft)
	if err != nil {
		return err
	}
	if layout.embeddedPtr != "" {
		return fmt.Errorf("%w: %v.%s", ErrEmbeddedPointerField, ft, layout.embeddedPtr)
	}
	switch raw.Kind() {
	case '[':
		var items []jsontext.Value
		if err := jsonv2.Unmarshal(raw, &items); err != nil {
			return err
		}
		if len(items) != len(layout.ordered) {
			return fmt.Errorf("ckexec: JSON tuple has %d items, struct %v has %d mapped fields", len(items), ft, len(layout.ordered))
		}
		for i, fd := range layout.ordered {
			if err := assignJSONCellValue(dv.FieldByIndex(fd.indexPath), items[i], fd.fieldType); err != nil {
				return err
			}
		}
		return nil
	case '{':
		lookup := tupleStructFieldLookup(layout)
		dec := jsontext.NewDecoder(bytes.NewReader(raw))
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		for dec.PeekKind() != '}' {
			kTok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			keyStr := kTok.String()
			vRaw, err := dec.ReadValue()
			if err != nil {
				return err
			}
			fd, ok := lookup[keyStr]
			if !ok {
				continue
			}
			if err := assignJSONCellValue(dv.FieldByIndex(fd.indexPath), vRaw, fd.fieldType); err != nil {
				return err
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("ckexec: cannot decode JSON %s into struct %v", raw.Kind(), ft)
	}
}

func assignNumeric(dv, rv reflect.Value, ft reflect.Type) bool {
	switch ft.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		var v int64
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			v = rv.Int()
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			u := rv.Uint()
			if u > math.MaxInt64 {
				return false
			}
			v = int64(u)
		case reflect.Float32, reflect.Float64:
			f := rv.Float()
			const (
				minInt64Float = -0x1p63
				maxInt64Float = 0x1p63
			)
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < minInt64Float || f >= maxInt64Float {
				return false
			}
			v = int64(f)
		case reflect.String:
			parsed, err := strconv.ParseInt(strings.TrimSpace(rv.String()), 10, ft.Bits())
			if err != nil {
				return false
			}
			v = parsed
		default:
			return false
		}
		if dv.OverflowInt(v) {
			return false
		}
		dv.SetInt(v)
		return true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		var u uint64
		switch rv.Kind() {
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			u = rv.Uint()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			n := rv.Int()
			if n < 0 {
				return false
			}
			u = uint64(n)
		case reflect.Float32, reflect.Float64:
			f := rv.Float()
			const maxUint64Float = 0x1p64
			if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < 0 || f >= maxUint64Float {
				return false
			}
			u = uint64(f)
		case reflect.String:
			parsed, err := strconv.ParseUint(strings.TrimSpace(rv.String()), 10, ft.Bits())
			if err != nil {
				return false
			}
			u = parsed
		default:
			return false
		}
		if dv.OverflowUint(u) {
			return false
		}
		dv.SetUint(u)
		return true
	case reflect.Float32, reflect.Float64:
		var f float64
		switch rv.Kind() {
		case reflect.Float32, reflect.Float64:
			f = rv.Float()
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			f = float64(rv.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			f = float64(rv.Uint())
		case reflect.String:
			s := strings.TrimSpace(rv.String())
			if sp, ok := chtype.ParseSpecialFloat(s); ok {
				f = sp
			} else {
				parsed, err := strconv.ParseFloat(s, ft.Bits())
				if err != nil {
					return false
				}
				f = parsed
			}
		default:
			return false
		}
		if !math.IsNaN(f) && !math.IsInf(f, 0) && dv.OverflowFloat(f) {
			return false
		}
		dv.SetFloat(f)
		return true
	case reflect.Bool:
		switch rv.Kind() {
		case reflect.Bool:
			dv.SetBool(rv.Bool())
			return true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			if u := rv.Uint(); u <= 1 {
				dv.SetBool(u == 1)
				return true
			}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if n := rv.Int(); n == 0 || n == 1 {
				dv.SetBool(n == 1)
				return true
			}
		case reflect.Float32, reflect.Float64:
			f := rv.Float()
			if !math.IsNaN(f) && (f == 0 || f == 1) {
				dv.SetBool(f == 1)
				return true
			}
		case reflect.String:
			b, err := strconv.ParseBool(strings.TrimSpace(rv.String()))
			if err == nil {
				dv.SetBool(b)
				return true
			}
		}
	}
	return false
}

func parseClickHouseTimeString(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05.999999999", s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}
