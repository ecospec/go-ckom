package ckexec

import (
	"cmp"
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
)

type (
	boundField struct {
		sourceName, colName string
		colIndex            int
		offset              uintptr
		indexPath           []int
		fieldType           reflect.Type
		fieldFastPath
	}
	fieldKey struct {
		offset uintptr
		typ    reflect.Type
	}
	directFieldDesc struct {
		offset        uintptr
		indexPath     []int
		fieldType     reflect.Type
		name, tagName string
		depth         int
	}
	structLayout struct {
		fieldsByKey     map[fieldKey]directFieldDesc
		ordered         []directFieldDesc
		embeddedPtr     string
		hasUnboundField bool
	}
	RowPlan[R any] struct {
		fields    []boundField
		fullCover bool
		err       error
	}
	cellScanner interface{ Scan(src any) error }
)

var (
	structLayoutCache sync.Map
	scanPlanCache     sync.Map
	timeType          = reflect.TypeFor[time.Time]()
	ticks64Type       = reflect.TypeFor[cktype.Ticks64]()
	ticks64SliceType  = reflect.TypeFor[[]cktype.Ticks64]()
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
	if src, name := exprBindInfo(col); !b.failIf(name == "", "ckexec.Binder.Bind: expression has no column or alias name") {
		b.addField(dst, reflect.TypeFor[T](), src, name, -1)
	}
}
func cachedStructLayout(rt reflect.Type) (structLayout, error) {
	if rt == nil || rt.Kind() != reflect.Struct {
		return structLayout{}, validationError("bind", fmt.Sprintf("ckexec: row type must be struct, got %v", rt), nil)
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
			desc, key := directFieldDesc{off, path, f.Type, f.Name, tag, depth}, fieldKey{off, f.Type}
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
func (rp *RowPlan[R]) Err() error {
	if rp == nil {
		return validationError("bind", "ckexec: nil RowPlan", nil)
	}
	return rp.err
}
func growRows[R any](dst []R, n int, fullCover bool) ([]R, int) {
	start, need := len(dst), len(dst)+n
	if cap(dst) < need {
		grown := make([]R, need, max(need, cap(dst)*2))
		copy(grown, dst)
		return grown, start
	}
	if dst = dst[:need]; !fullCover {
		clear(dst[start:need])
	}
	return dst, start
}

// ScanPlan builds and caches a reusable RowPlan[R] mapping columns by `ch` tag,
// `db` tag, or snake_case exported struct field name (`ch:"-"` skips a field).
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
			rp.fields[i] = newBoundField("", fieldColName(d), -1, d)
		}
	}
	if rt.Kind() == reflect.Struct {
		scanPlanCache.Store(rt, rp)
	}
	return rp, err
}
func exprBindInfo(col expr.AnyExpr) (string, string) { return expr.BindInfo(col) }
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
	if byName != nil {
		if sourceName != "" {
			if idx := byName[sourceName+"."+colName] - 1; idx >= 0 {
				return idx
			}
		}
		if idx := byName[colName] - 1; idx >= 0 || sourceName != "" {
			return idx
		}
	} else {
		plain, sn, cn := -1, len(sourceName), len(colName)
		for i, c := range cols {
			if sn > 0 && len(c.Name) == sn+1+cn && c.Name[sn] == '.' && c.Name[:sn] == sourceName && c.Name[sn+1:] == colName {
				return i
			}
			if plain < 0 && c.Name == colName {
				plain = i
			}
		}
		if plain >= 0 || sn > 0 {
			return plain
		}
	}
	found, cn := -1, len(colName)
	for i, c := range cols {
		if n := len(c.Name); n > cn && c.Name[n-cn-1] == '.' && c.Name[n-cn:] == colName {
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
			return nil, "", NewDecodeError("", f.colName, f.fieldType.String(), -1, nil, fmt.Errorf("ckexec: column %q not found", f.colName))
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
			if i > 0 && (s[i-1] >= 'a' && s[i-1] <= 'z' || s[i-1] >= '0' && s[i-1] <= '9' || s[i-1] <= 'Z' && s[i-1] >= 'A' && i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z') {
				b.WriteByte('_')
			}
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}
func dateTime64ToTicks64(v cktype.DateTime64) cktype.Ticks64 {
	tz := ""
	if loc := v.Location(); loc != nil {
		tz = loc.String()
	}
	return cktype.Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: tz}
}
func parseColDateTime64Meta(colType string) (uint8, string, bool) {
	s := strings.TrimSpace(colType)
	for {
		if inner, ok := strings.CutPrefix(s, "LowCardinality("); ok && strings.HasSuffix(inner, ")") {
			s = strings.TrimSpace(inner[:len(inner)-1])
			continue
		}
		if inner, ok := strings.CutPrefix(s, "Nullable("); ok && strings.HasSuffix(inner, ")") {
			s = strings.TrimSpace(inner[:len(inner)-1])
			continue
		}
		break
	}
	body, ok := strings.CutPrefix(s, "DateTime64(")
	if !ok || !strings.HasSuffix(body, ")") {
		return 0, "", false
	}
	body = body[:len(body)-1]
	precPart, tzPart, hasTZ := strings.Cut(body, ",")
	p, err := strconv.ParseUint(strings.TrimSpace(precPart), 10, 8)
	if err != nil || p > 9 {
		return 0, "", false
	}
	var tz string
	if hasTZ {
		tz = strings.Trim(strings.TrimSpace(tzPart), "'")
	}
	return uint8(p), tz, true
}
func parseSpecialFloat(text string) (float64, bool) {
	switch strings.ToLower(text) {
	case "-nan":
		return math.Copysign(math.NaN(), -1), true
	case "+nan", "nan":
		return math.NaN(), true
	case "inf", "+inf", "infinity", "+infinity":
		return math.Inf(1), true
	case "-inf", "-infinity":
		return math.Inf(-1), true
	}
	return 0, false
}
func ticks64FromTimeMeta(tm time.Time, prec uint8, tz string) (cktype.Ticks64, error) {
	if tz == "" && tm.Location() != nil {
		tz = tm.Location().String()
	}
	return cktype.Ticks64FromTime(tm, prec, tz)
}
func assignColCellValue(dv reflect.Value, val any, ft reflect.Type, colType string) error {
	if colType != "" && val != nil {
		if tm, ok := val.(time.Time); ok && (ft == ticks64Type || (ft.Kind() == reflect.Pointer && ft.Elem() == ticks64Type) ||
			(ft.Kind() == reflect.Struct && ft.PkgPath() == cktypePkgPath && ft.NumField() == 2 && ft.Field(0).Type == ticks64Type)) {
			if prec, tz, ok := parseColDateTime64Meta(colType); ok {
				tk, err := ticks64FromTimeMeta(tm, prec, tz)
				if err != nil {
					return err
				}
				val = tk
			}
		}
	}
	return assignCellValue(dv, val, ft)
}
func scanIntoValue(dv reflect.Value, val any, ft reflect.Type) (bool, error) {
	if !reflect.PointerTo(ft).Implements(cellScannerType) {
		return false, nil
	}
	if dv.CanAddr() {
		return true, dv.Addr().Interface().(cellScanner).Scan(val)
	}
	t := reflect.New(ft)
	err := t.Interface().(cellScanner).Scan(val)
	if err == nil {
		dv.Set(t.Elem())
	}
	return true, err
}

func assignCellValue(dv reflect.Value, val any, ft reflect.Type) error {
	if val != nil {
		if rv := reflect.ValueOf(val); rv.Kind() == reflect.Pointer && rv.IsNil() {
			val = nil
		}
	}
	if val == nil {
		switch ft.Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map:
			dv.SetZero()
			return nil
		}
		if ok, err := scanIntoValue(dv, nil, ft); ok {
			return err
		}
		return fmt.Errorf("ckexec: cannot scan NULL into non-nullable %v (use cktype.Nullable[%v], *%v, expr.IfNull, or .JoinUseDefaults())", ft, ft, ft)
	}
	if rv := reflect.ValueOf(val); rv.Type().AssignableTo(ft) {
		dv.Set(rv)
		return nil
	}
	if ft.Kind() == reflect.Pointer {
		elem := reflect.New(ft.Elem())
		if err := assignCellValue(elem.Elem(), val, ft.Elem()); err != nil {
			return err
		}
		dv.Set(elem)
		return nil
	}
	if ft.Kind() == reflect.Struct && ft.PkgPath() == cktypePkgPath && ft.NumField() == 2 && strings.HasPrefix(ft.Name(), "Nullable[") {
		if _, err := scanIntoValue(dv, val, ft); err == nil {
			return nil
		}
		et := ft.Field(0).Type
		elem := reflect.New(et).Elem()
		if err := assignCellValue(elem, val, et); err != nil {
			return err
		}
		_, err := scanIntoValue(dv, elem.Interface(), ft)
		return err
	}
	if bf, ok := val.(cktype.BFloat16); ok && ft != reflect.TypeFor[cktype.BFloat16]() {
		val = bf.Float32()
	}
	rv := reflect.ValueOf(val)
	if rv.Type().AssignableTo(ft) {
		dv.Set(rv)
		return nil
	}
	if ok, err := assignSpecialType(dv, val, ft); ok {
		return err
	}
	if ok, err := scanIntoValue(dv, val, ft); ok {
		if err == nil {
			return nil
		}
		if rv.Kind() == reflect.Pointer && !rv.IsNil() {
			if err2 := assignCellValue(dv, rv.Elem().Interface(), ft); err2 == nil {
				return nil
			}
		}
		return err
	}
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return assignCellValue(dv, nil, ft)
		}
		return assignCellValue(dv, rv.Elem().Interface(), ft)
	}
	rk, fk := rv.Kind(), ft.Kind()
	switch {
	case fk == reflect.Bool || (fk >= reflect.Int && fk <= reflect.Float64):
		if assignNumeric(dv, rv, ft) {
			return nil
		}
	case fk == reflect.Map && rk == reflect.Map:
		if rv.IsNil() {
			dv.SetZero()
			return nil
		}
		kt, vt, out := ft.Key(), ft.Elem(), reflect.MakeMapWithSize(ft, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			kv, vv := reflect.New(kt).Elem(), reflect.New(vt).Elem()
			if err := cmp.Or(assignCellValue(kv, it.Key().Interface(), kt), assignCellValue(vv, it.Value().Interface(), vt)); err != nil {
				return err
			}
			out.SetMapIndex(kv, vv)
		}
		dv.Set(out)
		return nil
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
			return fmt.Errorf("ckexec: length %d != [%d]%v", rv.Len(), ft.Len(), ft.Elem())
		}
		for i := range rv.Len() {
			if err := assignCellValue(dst.Index(i), rv.Index(i).Interface(), ft.Elem()); err != nil {
				return err
			}
		}
		return nil
	case fk == reflect.Struct && (val != nil):
		if m, ok := val.(map[string]any); ok {
			layout, err := tupleLayout(ft)
			if err != nil {
				return err
			}
			dv.SetZero()
			for _, d := range layout.ordered {
				mv, exists := m[fieldColName(d)]
				if !exists {
					mv, exists = m[d.name]
				}
				if !exists {
					continue
				}
				if err := assignCellValue(dv.FieldByIndex(d.indexPath), mv, d.fieldType); err != nil {
					return err
				}
			}
			return nil
		}
		if s, ok := val.([]any); ok {
			layout, err := tupleLayout(ft)
			if err != nil {
				return err
			}
			if len(s) != len(layout.ordered) {
				return fmt.Errorf("ckexec: tuple length %d != struct %v field count %d", len(s), ft, len(layout.ordered))
			}
			dv.SetZero()
			for i, d := range layout.ordered {
				if err := assignCellValue(dv.FieldByIndex(d.indexPath), s[i], d.fieldType); err != nil {
					return err
				}
			}
			return nil
		}
	case (rk == fk || (fk == reflect.String && rv.Type() == bytesType) || (ft == bytesType && rv.Type() == reflect.TypeFor[string]())) && rv.Type().ConvertibleTo(ft):
		dv.Set(rv.Convert(ft))
		return nil
	}
	return fmt.Errorf("ckexec: cannot assign %T into %v", val, ft)
}
func assignSpecialType(dv reflect.Value, val any, ft reflect.Type) (bool, error) {
	if b, ok := val.([]byte); ok && ft == timeType {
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
		case []byte:
			if a, pErr := netip.ParseAddr(string(av)); pErr == nil {
				out = a
			} else if a, ok := netip.AddrFromSlice(av); ok {
				out = a.Unmap()
			} else {
				err = pErr
			}
		default:
			if rv := reflect.ValueOf(val); rv.IsValid() && rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
				if a, ok := netip.AddrFromSlice(rv.Bytes()); ok {
					out = a.Unmap()
				}
			}
		}
	case reflect.TypeFor[cktype.UUID]():
		if raw, ok := val.([16]byte); ok {
			out = cktype.UUID(raw)
		}
	case reflect.TypeFor[cktype.DateTime64]():
		if tv, ok := val.(cktype.Ticks64); ok {
			if loc, lErr := time.LoadLocation(tv.TZ); lErr == nil {
				out, err = cktype.DateTime64FromTicks(tv.Ticks, tv.Precision, cktype.WithLocation(loc))
			} else {
				err = lErr
			}
		}
	}
	if err == nil && out != nil {
		dv.Set(reflect.ValueOf(out))
	}
	return err != nil || out != nil, err
}
func assignNumeric(dv, rv reflect.Value, ft reflect.Type) bool {
	if rv.Type() == reflect.TypeFor[cktype.Date]() || rv.Type() == reflect.TypeFor[cktype.Date32]() {
		return false
	}
	set := func(i int64, u uint64, f float64, okI, okU, okB, b bool) bool {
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
	switch {
	case rv.Kind() == reflect.String:
		s, bits := strings.TrimSpace(rv.String()), ft.Bits()
		switch {
		case dv.CanInt():
			v, e := strconv.ParseInt(s, 10, bits)
			return e == nil && set(v, 0, 0, true, false, false, false)
		case dv.CanUint():
			u, e := strconv.ParseUint(s, 10, bits)
			return e == nil && set(0, u, 0, false, true, false, false)
		case ft.Kind() == reflect.Bool:
			b, e := strconv.ParseBool(s)
			return e == nil && set(0, 0, 0, false, false, true, b)
		case dv.CanFloat():
			f, ok := parseSpecialFloat(s)
			if !ok {
				var e error
				if f, e = strconv.ParseFloat(s, bits); e != nil {
					return false
				}
			}
			return set(0, 0, f, false, false, false, false)
		}
	case rv.CanInt():
		v := rv.Int()
		return set(v, uint64(v), float64(v), true, v >= 0, v == 0 || v == 1, v == 1)
	case rv.CanUint():
		u := rv.Uint()
		return set(int64(u), u, float64(u), u <= math.MaxInt64, true, u <= 1, u == 1)
	case rv.CanFloat():
		f := rv.Float()
		ex := math.Trunc(f) == f
		return set(int64(f), uint64(f), f, ex && f >= -0x1p63 && f < 0x1p63, ex && f >= 0 && f < 0x1p64, f == 0 || f == 1, f == 1)
	case rv.Kind() == reflect.Bool:
		return set(0, 0, 0, false, false, true, rv.Bool())
	}
	return false
}
