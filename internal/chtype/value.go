package chtype

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

const maxCollectionItems = 1 << 20

var (
	errUnset        = errors.New("chtype: cannot encode an unset Option")
	optionPackage   = reflect.TypeFor[cktype.Option[any]]().PkgPath()
	geoReflectTypes = [...]reflect.Type{
		Point: reflect.TypeFor[cktype.Point](), Ring: reflect.TypeFor[cktype.Ring](),
		LineString: reflect.TypeFor[cktype.LineString](), MultiPoint: reflect.TypeFor[cktype.MultiPoint](),
		MultiLineString: reflect.TypeFor[cktype.MultiLineString](), Polygon: reflect.TypeFor[cktype.Polygon](),
		MultiPolygon: reflect.TypeFor[cktype.MultiPolygon](),
	}
)

func isNilOrInvalid(v any) bool {
	rv := reflect.ValueOf(v)
	return !rv.IsValid() || rv.Kind() == reflect.Pointer && rv.IsNil()
}

func isNullTagged(k Kind, v any) bool {
	switch x := v.(type) {
	case cktype.Geometry:
		return k == Geometry && x.IsNull()
	case cktype.Variant:
		return k == Variant && x.IsNull()
	case cktype.Dynamic:
		return k == Dynamic && x.IsNull()
	}
	return false
}

func resolveTaggedMember(d TypeDesc, typeName string, val any) (int, TypeDesc, any, error) {
	member, err := Parse(typeName)
	if err != nil {
		return -1, TypeDesc{}, nil, fmt.Errorf("chtype: %s member type %q: %w", d.Kind(), typeName, err)
	}
	idx := -1
	if d.Kind() == Variant {
		if idx = slices.IndexFunc(d.args, func(c TypeDesc) bool { return c.Equal(member) }); idx < 0 {
			return -1, TypeDesc{}, nil, fmt.Errorf("chtype: %q is not a member of %s", typeName, d.Format())
		}
		member = d.args[idx]
	} else if member.Kind() == Nothing || member.Kind() == Null {
		return -1, TypeDesc{}, nil, fmt.Errorf("chtype: invalid Dynamic member type %s", member.Format())
	}
	if raw, ok := val.(jsontext.Value); ok {
		if member.Kind() == JSON || member.Kind() == Object {
			val = []byte(raw)
		} else {
			switch raw.Kind() {
			case '"':
				var s string
				if err := jsonv2.Unmarshal(raw, &s); err != nil {
					return -1, TypeDesc{}, nil, err
				}
				val = s
			case 't', 'f':
				val = raw.Kind() == 't'
			case '0':
				val = string(raw)
			}
		}
	}
	return idx, member, val, nil
}

func unwrapValue(val any) (any, error) {
	if isPlainValue(val) {
		return val, nil
	}
	if _, ok := val.(time.Time); ok {
		return val, nil
	}
	for range MaxNestingDepth + 1 {
		rv := reflect.ValueOf(val)
		if !rv.IsValid() {
			return nil, nil
		}
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return nil, nil
			}
			val = rv.Elem().Interface()
			continue
		}
		if rv.Type().PkgPath() == optionPackage {
			name := rv.Type().Name()
			if v, ok := val.(interface {
				IsNull() bool
				AnyValue() (any, bool)
			}); ok && (strings.HasPrefix(name, "Option[") || strings.HasPrefix(name, "Nullable[")) {
				if opt, ok := val.(interface{ IsUnset() bool }); ok && opt.IsUnset() {
					return nil, errUnset
				}
				if v.IsNull() {
					return nil, nil
				}
				if val, _ = v.AnyValue(); isNilOrInvalid(val) {
					return nil, errors.New("chtype: present Option or valid Nullable requires a non-nil value")
				}
				continue
			}
		}
		return val, nil
	}
	return nil, fmt.Errorf("chtype: value indirection exceeds %d", MaxNestingDepth)
}

func valueError(d TypeDesc, val any) error {
	return fmt.Errorf("chtype: invalid %s value of Go type %T", d.Kind(), val)
}
func (d TypeDesc) item(i int) TypeDesc {
	switch d.Kind() {
	case Tuple:
		return d.fields[i].Type
	case Nested:
		return d.NestedRecord()
	case Map:
		return d.args[i]
	default:
		return d.Elem()
	}
}

func sequence(d TypeDesc, val any) (reflect.Value, error) {
	if d.Kind() == QBit {
		switch v := val.(type) {
		case cktype.QBit[float32]:
			val = v.Values()
		case cktype.QBit[float64]:
			val = v.Values()
		case cktype.QBit[cktype.BFloat16]:
			val = v.Values()
		}
	}
	v := reflect.ValueOf(val)
	if d.Kind() == Tuple && v.Kind() == reflect.Struct {
		t := v.Type()
		fields := make([]any, 0, t.NumField())
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				fields = append(fields, v.Field(i).Interface())
			}
		}
		v = reflect.ValueOf(fields)
	}
	if v.Kind() != reflect.Array && v.Kind() != reflect.Slice {
		return reflect.Value{}, valueError(d, val)
	}
	switch {
	case v.Len() > maxCollectionItems:
		return reflect.Value{}, fmt.Errorf("chtype: %s length %d exceeds %d", d.Kind(), v.Len(), maxCollectionItems)
	case d.Kind() == Tuple && v.Len() != len(d.fields):
		return reflect.Value{}, fmt.Errorf("chtype: Tuple expects %d items, got %d", len(d.fields), v.Len())
	case d.Kind() == QBit && v.Len() != d.number:
		return reflect.Value{}, fmt.Errorf("chtype: QBit expects %d items, got %d", d.number, v.Len())
	}
	return v, nil
}

func mapEntries(d TypeDesc, val any) ([]cktype.MapEntry[any, any], bool, error) {
	v := reflect.ValueOf(val)
	if v.Kind() != reflect.Map && v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, false, valueError(d, val)
	}
	if v.Len() > maxCollectionItems {
		return nil, false, fmt.Errorf("chtype: Map length %d exceeds %d", v.Len(), maxCollectionItems)
	}
	entries := make([]cktype.MapEntry[any, any], 0, v.Len())
	if v.Kind() == reflect.Map {
		for iter := v.MapRange(); iter.Next(); {
			entries = append(entries, cktype.MapEntry[any, any]{Key: iter.Key().Interface(), Value: iter.Value().Interface()})
		}
		return entries, true, nil
	}
	t := v.Type().Elem()
	if t.Kind() != reflect.Struct {
		return nil, false, valueError(d, val)
	}
	key, hasKey := t.FieldByName("Key")
	value, hasValue := t.FieldByName("Value")
	if !hasKey || !hasValue || !key.IsExported() || !value.IsExported() || len(key.Index) != 1 || len(value.Index) != 1 {
		return nil, false, valueError(d, val)
	}
	for i := range v.Len() {
		e := v.Index(i)
		entries = append(entries, cktype.MapEntry[any, any]{Key: e.Field(key.Index[0]).Interface(), Value: e.Field(value.Index[0]).Interface()})
	}
	return entries, false, nil
}

func storageCore(d TypeDesc) TypeDesc {
	for {
		switch d.Kind() {
		case LowCardinality:
			d = d.Elem()
		case SimpleAggregateFunction:
			d = d.args[len(d.args)-1]
		default:
			return d
		}
	}
}
func UnwrapStorage(d TypeDesc) TypeDesc {
	d = storageCore(d)
	if d.Kind() == Nullable {
		if child := UnwrapStorage(d.Elem()); child != d.Elem() {
			d = replaceArg(d, 0, child)
		}
	}
	return d
}
func UnwrapValueType(d TypeDesc) TypeDesc {
	for d = storageCore(d); d.Kind() == Nullable; d = storageCore(d.Elem()) {
	}
	return d
}
func IsNullable(d TypeDesc) bool { return storageCore(d).Kind().has(acceptsNull) }

func replaceArg(d TypeDesc, i int, child TypeDesc) TypeDesc {
	n := *d.typeNode
	n.formatted, n.canonical, n.args = "", "", slices.Clone(n.args)
	n.args[i] = child
	return TypeDesc{&n}
}
func rebindInstantUTC(d TypeDesc, hasSubSecond bool) TypeDesc {
	switch d = storageCore(d); d.Kind() {
	case Nullable:
		return replaceArg(d, 0, rebindInstantUTC(d.Elem(), hasSubSecond))
	case DateTime, DateTime32, DateTime64:
		n := *d.typeNode
		n.formatted, n.canonical = "", ""
		n.setTimezone("UTC")
		if n.kind == DateTime32 {
			n.kind = DateTime
		}
		if hasSubSecond && n.kind == DateTime64 {
			n.precision = max(n.precision, 3)
		}
		return TypeDesc{&n}
	}
	return d
}
func needsRebind(d TypeDesc) bool {
	switch d.Kind() {
	case Invalid, LowCardinality, SimpleAggregateFunction, DateTime, DateTime32, DateTime64:
		return true
	case Nullable, Array:
		return needsRebind(d.Elem())
	case Map:
		return needsRebind(d.Key()) || needsRebind(d.Value())
	case Tuple, Nested:
		return slices.ContainsFunc(d.fields, func(f Field) bool { return needsRebind(f.Type) })
	}
	return false
}
func isPlainValue(val any) bool {
	switch val.(type) {
	case nil, bool, string,
		int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64,
		cktype.Decimal, cktype.UUID, cktype.Date, cktype.Date32,
		cktype.Int128, cktype.UInt128, cktype.Int256, cktype.UInt256, cktype.BFloat16,
		[]uint8, []string, []int64, []uint64, []int32, []uint32, []float64, []float32:
		return true
	}
	return false
}

type datetimeEvidence uint8

const (
	instantEvidence datetimeEvidence = 1 << iota
	fractionEvidence
	stringEvidence
)

// RebindParameterType drops storage shells and rebinds positions containing Go instants.
func RebindParameterType(d TypeDesc, val any) (TypeDesc, error) {
	if !needsRebind(d) && isPlainValue(val) {
		return d, nil
	}
	budget, one := maxCollectionItems, [1]any{val}
	out, _, err := rebind(d, one[:], &budget)
	return out, err
}
func observeDatetime(v any) datetimeEvidence {
	var frac bool
	switch t := v.(type) {
	case time.Time:
		frac = t.Nanosecond() != 0
	case cktype.DateTime64:
		frac = t.Time().Nanosecond() != 0
	case cktype.Ticks64:
		frac = t.Precision > 0
	case string:
		return stringEvidence
	default:
		if reflect.ValueOf(v).Kind() == reflect.String {
			return stringEvidence
		}
		return 0
	}
	if frac {
		return instantEvidence | fractionEvidence
	}
	return instantEvidence
}
func rebind(d TypeDesc, vals []any, budget *int) (TypeDesc, datetimeEvidence, error) {
	if d = storageCore(d); d.Kind() == Nullable {
		elem, ev, err := rebind(d.Elem(), vals, budget)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if elem != d.Elem() {
			d = replaceArg(d, 0, elem)
		}
		return d, ev, nil
	}
	var evidence datetimeEvidence
	var groups [][]any
	switch d.Kind() {
	case Array, Nested:
		groups = make([][]any, 1)
	case Map:
		groups = make([][]any, 2)
	case Tuple:
		groups = make([][]any, len(d.fields))
	case Invalid:
		return TypeDesc{}, 0, valueError(d, nil)
	}
	for _, val := range vals {
		v, err := unwrapValue(val)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if v == nil {
			continue
		}
		switch d.Kind() {
		case DateTime, DateTime32, DateTime64:
			evidence |= observeDatetime(v)
		case Array, Tuple, Nested:
			items, err := sequence(d, v)
			if err != nil {
				return TypeDesc{}, 0, err
			}
			if err := spend(budget, items.Len()); err != nil {
				return TypeDesc{}, 0, err
			}
			for i := range items.Len() {
				pos := 0
				if d.Kind() == Tuple {
					pos = i
				}
				groups[pos] = append(groups[pos], items.Index(i).Interface())
			}
		case Map:
			entries, _, err := mapEntries(d, v)
			if err != nil {
				return TypeDesc{}, 0, err
			}
			if err := spend(budget, len(entries)); err != nil {
				return TypeDesc{}, 0, err
			}
			for _, e := range entries {
				groups[0], groups[1] = append(groups[0], e.Key), append(groups[1], e.Value)
			}
		}
	}
	if evidence&instantEvidence != 0 {
		d = rebindInstantUTC(d, evidence&fractionEvidence != 0)
	}
	if len(groups) == 0 {
		return d, evidence, nil
	}
	n := *d.typeNode
	n.formatted, n.canonical, n.fields, n.args = "", "", slices.Clone(n.fields), slices.Clone(n.args)
	for i, group := range groups {
		bound, observed, err := rebind(d.item(i), group, budget)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if d.Kind() != Tuple && observed&(instantEvidence|stringEvidence) == instantEvidence|stringEvidence {
			return TypeDesc{}, 0, fmt.Errorf("chtype: %s parameter mixes datetime instants with datetime strings", d.Kind())
		}
		evidence |= observed
		switch d.Kind() {
		case Nested:
			n.fields = bound.fields
		case Tuple:
			n.fields[i].Type = bound
		default:
			n.args[i] = bound
		}
	}
	return TypeDesc{&n}, evidence, nil
}

func integerText(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case cktype.Int128, cktype.UInt128, cktype.Int256, cktype.UInt256:
		return v.(fmt.Stringer).String()
	}
	switch v := reflect.ValueOf(val); v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10)
	}
	return ""
}
func coerceInt(val any, bits int, signed bool) (int64, uint64, error) {
	if rv := reflect.ValueOf(val); rv.IsValid() {
		switch rv.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			s := rv.Int()
			if signed {
				minV, maxV := -(int64(1) << (bits - 1)), (int64(1)<<(bits-1))-1
				if s < minV || s > maxV {
					return 0, 0, fmt.Errorf("chtype: integer %d overflows Int%d", s, bits)
				}
				return s, 0, nil
			}
			if s < 0 || uint64(s) > uint64(math.MaxUint64)>>(64-bits) {
				return 0, 0, fmt.Errorf("chtype: integer %d overflows UInt%d", s, bits)
			}
			return 0, uint64(s), nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			u := rv.Uint()
			if signed {
				if u > uint64((int64(1)<<(bits-1))-1) {
					return 0, 0, fmt.Errorf("chtype: integer %d overflows Int%d", u, bits)
				}
				return int64(u), 0, nil
			}
			if u > uint64(math.MaxUint64)>>(64-bits) {
				return 0, 0, fmt.Errorf("chtype: integer %d overflows UInt%d", u, bits)
			}
			return 0, u, nil
		}
	}
	s := integerText(val)
	if signed {
		v, err := strconv.ParseInt(s, 10, bits)
		return v, 0, err
	}
	v, err := strconv.ParseUint(s, 10, bits)
	return 0, v, err
}

func floatValue(val any, bits int) (float64, error) {
	check := func(f float64) (float64, error) {
		if bits == 32 && !math.IsInf(f, 0) && math.IsInf(float64(float32(f)), 0) {
			return 0, fmt.Errorf("chtype: Float32 overflow")
		}
		return f, nil
	}
	if v := reflect.ValueOf(val); v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64 {
		return check(v.Float())
	}
	s := integerText(val)
	if f, ok := ParseSpecialFloat(s); ok {
		return f, nil
	}
	if !isDecimalNumber(s, false) {
		return 0, fmt.Errorf("chtype: invalid floating-point value of Go type %T", val)
	}
	return strconv.ParseFloat(s, bits)
}

// ParseSpecialFloat recognizes ClickHouse spellings of NaN and infinity.
func ParseSpecialFloat(text string) (float64, bool) {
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

func stringValue(d TypeDesc, val any) (string, error) {
	var s string
	switch x := val.(type) {
	case string:
		s = x
	case []byte:
		s = string(x)
	default:
		v := reflect.ValueOf(val)
		switch {
		case v.Kind() == reflect.String:
			s = v.String()
		case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8:
			s = string(v.Bytes())
		case v.Kind() == reflect.Array && v.Type().Elem().Kind() == reflect.Uint8 && d.Kind() == FixedString:
			b := make([]byte, v.Len())
			for i := range b {
				b[i] = byte(v.Index(i).Uint())
			}
			s = string(b)
		default:
			return "", valueError(d, val)
		}
	}
	if d.Kind() == FixedString && len(s) > d.number {
		return "", fmt.Errorf("chtype: FixedString(%d) cannot hold %d bytes", d.number, len(s))
	}
	return s, nil
}
func uuidValue(d TypeDesc, val any) (cktype.UUID, error) {
	switch v := val.(type) {
	case cktype.UUID:
		return v, nil
	case [16]byte:
		return cktype.UUID(v), nil
	case string:
		if u, err := cktype.ParseUUID(v); err == nil && strings.EqualFold(u.String(), v) {
			return u, nil
		}
	}
	return cktype.UUID{}, valueError(d, val)
}
func addrValue(d TypeDesc, val any) (netip.Addr, error) {
	var addr netip.Addr
	switch v := val.(type) {
	case netip.Addr:
		addr = v
	case string:
		var err error
		if addr, err = netip.ParseAddr(v); err != nil {
			return netip.Addr{}, err
		}
	}
	if d.Kind() == IPv4 && addr.Is4() || d.Kind() == IPv6 && addr.Is6() && addr.Zone() == "" {
		return addr, nil
	}
	return netip.Addr{}, valueError(d, val)
}
func enumValue(d TypeDesc, val any) (EnumMember, error) {
	if rv := reflect.ValueOf(val); rv.Kind() == reflect.String {
		label := rv.String()
		for _, m := range d.enum {
			if m.Name == label {
				return m, nil
			}
		}
	} else if code, _, err := coerceInt(val, 16, true); err == nil {
		for _, m := range d.enum {
			if m.Value == int16(code) {
				return m, nil
			}
		}
	}
	return EnumMember{}, fmt.Errorf("chtype: unknown %s label or code (%T)", d.Kind(), val)
}
func datetimeText(d TypeDesc, val any, sql bool) (string, error) {
	if rv := reflect.ValueOf(val); rv.Kind() == reflect.String {
		return rv.String(), nil
	}
	loc, tz := time.UTC, ""
	if sql {
		var err error
		if loc, err = d.Location(); err != nil {
			return "", err
		}
		tz = d.timezone
	}
	switch v := val.(type) {
	case time.Time:
		if d.Kind() == DateTime64 {
			return cktype.FormatTime64Param(v, d.precision, tz)
		}
		return v.In(loc).Format("2006-01-02 15:04:05"), nil
	case cktype.Ticks64:
		tm, err := v.Time()
		if err != nil {
			return "", err
		}
		return cktype.FormatTime64Param(tm, d.precision, tz)
	case cktype.DateTime64:
		day, clock, _ := strings.Cut(v.In(loc).String(), "T")
		text := day + " " + clock[:8]
		if d.precision > 0 {
			frac := ""
			if v.Precision() != 0 {
				frac = clock[9 : 9+int(v.Precision())]
			}
			text += "." + (frac + strings.Repeat("0", int(d.precision)))[:d.precision]
		}
		return text, nil
	}
	return "", valueError(d, val)
}

func exactOrParse[T any](val any, parse func(string) (T, error)) (T, error) {
	if v, ok := val.(T); ok {
		return v, nil
	}
	return parse(integerText(val))
}

func scalarValue(d TypeDesc, val any) (any, error) {
	k := d.Kind()
	if k >= Int8 && k <= UInt64 && k != Int128 && k != Int256 {
		spec := typeSpecs[k]
		s, u, err := coerceInt(val, spec.bits, spec.signed)
		if spec.signed {
			return s, err
		}
		return u, err
	}
	if unit, ok := k.IntervalUnit(); ok {
		if iv, ok := val.(cktype.Interval); ok {
			if iv.Unit() != unit {
				return nil, fmt.Errorf("chtype: %s requires unit %s, got %s", k, unit, iv.Unit())
			}
			return iv, nil
		}
		n, _, err := coerceInt(val, 64, true)
		if err != nil {
			return nil, err
		}
		return cktype.NewInterval(n, unit)
	}
	switch k {
	case Int128:
		return exactOrParse(val, cktype.ParseInt128)
	case UInt128:
		return exactOrParse(val, cktype.ParseUInt128)
	case Int256:
		return exactOrParse(val, cktype.ParseInt256)
	case UInt256:
		return exactOrParse(val, cktype.ParseUInt256)
	case Decimal:
		if dec, ok := val.(cktype.Decimal); ok {
			return dec, nil
		}
		var v cktype.Decimal
		err := v.Scan(val)
		return v, err
	case Float32:
		v, err := floatValue(val, 32)
		return float32(v), err
	case Float64:
		return floatValue(val, 64)
	case BFloat16:
		if v, ok := val.(cktype.BFloat16); ok {
			return v, nil
		}
		v, err := floatValue(val, 32)
		out := cktype.BFloat16FromFloat32(float32(v))
		if err == nil && !math.IsInf(v, 0) && out.IsInf(0) {
			err = fmt.Errorf("chtype: BFloat16 overflow")
		}
		return out, err
	case String, FixedString:
		return stringValue(d, val)
	case UUID:
		return uuidValue(d, val)
	case IPv4, IPv6:
		return addrValue(d, val)
	case Enum8, Enum16:
		return enumValue(d, val)
	case Bool:
		if v := reflect.ValueOf(val); v.Kind() == reflect.Bool {
			return v.Bool(), nil
		}
	case Date:
		switch v := val.(type) {
		case cktype.Date:
			return v, nil
		case time.Time:
			return cktype.DateFromTime(v)
		case string:
			return cktype.ParseDate(v)
		}
	case Date32:
		switch v := val.(type) {
		case cktype.Date32:
			return cktype.Date32FromTime(v.Time())
		case time.Time:
			return cktype.Date32FromTime(v)
		case string:
			return cktype.ParseDate32(v)
		}
	case Time:
		switch v := val.(type) {
		case cktype.Time:
			return cktype.NewTime(v.Seconds())
		case string:
			return cktype.ParseTime(v)
		}
	case Time64:
		if v, ok := val.(cktype.Time64); ok {
			val = v.String()
		}
		if s, ok := val.(string); ok {
			return cktype.ParseTime64(s, d.precision)
		}
	case JSON, Object:
		switch v := val.(type) {
		case cktype.JSONDoc:
			return v, nil
		case string:
			return cktype.ParseJSONDoc([]byte(v))
		case []byte:
			return cktype.ParseJSONDoc(v)
		}
	case Point:
		if v, ok := val.(cktype.Point); ok {
			return v, v.Validate()
		}
		if v, ok := val.([2]float64); ok {
			p := cktype.Point(v)
			return p, p.Validate()
		}
	case Ring, LineString, MultiPoint, MultiLineString, Polygon, MultiPolygon:
		t, rv := geoReflectTypes[k], reflect.ValueOf(val)
		if rv.IsValid() && (rv.Type() == t || rv.Type() == reflect.SliceOf(t.Elem())) {
			g := rv.Convert(t).Interface()
			return g, g.(interface{ Validate() error }).Validate()
		}
	case Geometry:
		if g, ok := val.(cktype.Geometry); ok {
			return g, g.Validate()
		}
		if g, err := cktype.NewGeometry(val); err == nil {
			return g, nil
		}
	}
	return nil, valueError(d, val)
}
