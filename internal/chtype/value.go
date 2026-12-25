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

var nullablePkg = reflect.TypeFor[cktype.Nullable[any]]().PkgPath()

func valueError(d TypeDesc, val any) error {
	return fmt.Errorf("chtype: invalid %s value %T", d.Kind(), val)
}
func isNullTagged(k Kind, v any) bool {
	if nuller, ok := v.(interface{ IsNull() bool }); ok && (k == Variant || k == Dynamic) {
		return nuller.IsNull()
	}
	return false
}
func resolveTaggedMember(d TypeDesc, typeName string, val any) (TypeDesc, any, error) {
	member, err := Parse(typeName)
	if err != nil {
		return TypeDesc{}, nil, err
	}
	if d.Kind() == Variant {
		idx := slices.IndexFunc(d.args, func(c TypeDesc) bool { return c.Equal(member) })
		if idx < 0 {
			return TypeDesc{}, nil, fmt.Errorf("chtype: %q not in %s", typeName, d.Format())
		}
		member = d.args[idx]
	} else if member.Kind() == Nothing || member.Kind() == Null {
		return TypeDesc{}, nil, fmt.Errorf("chtype: invalid Dynamic member %s", member.Format())
	}
	if raw, ok := val.(jsontext.Value); ok {
		if member.Kind() == JSON {
			val = []byte(raw)
		} else if raw.Kind() == '"' {
			var s string
			err = jsonv2.Unmarshal(raw, &s)
			val = s
		} else if raw.Kind() == 't' || raw.Kind() == 'f' {
			val = raw.Kind() == 't'
		} else if raw.Kind() == '0' {
			val = string(raw)
		}
	}
	return member, val, err
}
func ResolveTaggedParam(d TypeDesc, val any) (TypeDesc, any, bool, error) {
	ud := UnwrapValueType(d)
	if ud.Kind() != Dynamic && ud.Kind() != Variant {
		return TypeDesc{}, nil, false, valueError(d, val)
	}
	v, err := unwrapValue(val)
	if err != nil {
		return TypeDesc{}, nil, false, err
	}
	if v == nil || isNullTagged(ud.Kind(), v) {
		return TypeDesc{}, nil, true, nil
	}
	var typeName string
	var inner any
	switch x := v.(type) {
	case cktype.Dynamic:
		if ud.Kind() == Dynamic {
			typeName, inner = x.Type(), x.Value()
		}
	case cktype.Variant:
		if ud.Kind() == Variant {
			typeName, inner = x.Type(), x.Value()
		}
	}
	if typeName == "" {
		return TypeDesc{}, nil, false, valueError(d, val)
	}
	member, payload, err := resolveTaggedMember(ud, typeName, inner)
	if err != nil {
		return TypeDesc{}, nil, false, err
	}
	return member, payload, false, nil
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
		if !rv.IsValid() || (rv.Kind() == reflect.Pointer && rv.IsNil()) {
			return nil, nil
		}
		if rv.Kind() == reflect.Pointer {
			val = rv.Elem().Interface()
			continue
		}
		if rv.Type().PkgPath() == nullablePkg && strings.HasPrefix(rv.Type().Name(), "Nullable[") {
			if v, ok := val.(interface{ AnyValue() (any, bool) }); ok {
				inner, valid := v.AnyValue()
				if !valid {
					return nil, nil
				}
				if irv := reflect.ValueOf(inner); !irv.IsValid() || (irv.Kind() == reflect.Pointer && irv.IsNil()) {
					return nil, errors.New("chtype: valid Nullable requires non-nil value")
				}
				val = inner
				continue
			}
		}
		return val, nil
	}
	return nil, fmt.Errorf("chtype: indirection exceeds %d", MaxNestingDepth)
}
func (d TypeDesc) item(i int) TypeDesc {
	if d.Kind() == Tuple {
		return d.fields[i].Type
	}
	if d.Kind() == Map {
		return d.args[i]
	}
	return d.Elem()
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
	if d.Kind() == Tuple && len(d.fields) > 0 {
		if rv := reflect.ValueOf(val); rv.IsValid() && rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
			items := make([]any, len(d.fields))
			for i, f := range d.fields {
				if f.Name == "" {
					return reflect.Value{}, valueError(d, val)
				}
				mv := rv.MapIndex(reflect.ValueOf(f.Name).Convert(rv.Type().Key()))
				if !mv.IsValid() {
					return reflect.Value{}, fmt.Errorf("chtype: named Tuple missing field %q", f.Name)
				}
				items[i] = mv.Interface()
			}
			return reflect.ValueOf(items), nil
		}
	}
	v := reflect.ValueOf(val)
	if (v.Kind() != reflect.Array && v.Kind() != reflect.Slice) || v.Len() > maxCollectionItems ||
		(d.Kind() == Tuple && v.Len() != len(d.fields)) || (d.Kind() == QBit && v.Len() != d.number) {
		return reflect.Value{}, valueError(d, val)
	}
	return v, nil
}
func storageCore(d TypeDesc) TypeDesc {
	for d.Kind() == LowCardinality || d.Kind() == SimpleAggregateFunction {
		d = d.Elem()
	}
	return d
}
func UnwrapStorage(d TypeDesc) TypeDesc {
	if d = storageCore(d); d.Kind() == Nullable {
		if child := UnwrapStorage(d.Elem()); child != d.Elem() {
			return replaceArg(d, 0, child)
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
func rebindInstantUTC(d TypeDesc, hasFrac bool) TypeDesc {
	switch d = storageCore(d); d.Kind() {
	case Nullable:
		if elem := rebindInstantUTC(d.Elem(), hasFrac); elem != d.Elem() {
			return replaceArg(d, 0, elem)
		}
	case DateTime:
		if d.timezone != "UTC" {
			return MustParse("DateTime('UTC')")
		}
	case DateTime64:
		prec := d.precision
		if hasFrac {
			prec = max(prec, 3)
		}
		if d.timezone != "UTC" || prec != d.precision {
			return MustParse("DateTime64(" + strconv.Itoa(int(prec)) + ", 'UTC')")
		}
	}
	return d
}
func needsRebind(d TypeDesc) bool {
	switch d.Kind() {
	case Invalid, LowCardinality, SimpleAggregateFunction, DateTime, DateTime64:
		return true
	case Nullable, Array:
		return needsRebind(d.Elem())
	case Map:
		return needsRebind(d.Key()) || needsRebind(d.Value())
	case Tuple:
		return slices.ContainsFunc(d.fields, func(f Field) bool { return needsRebind(f.Type) })
	}
	return false
}
func isPlainValue(val any) bool {
	switch val.(type) {
	case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64,
		cktype.Decimal, cktype.UUID, cktype.Date, cktype.Date32, cktype.Int128, cktype.UInt128, cktype.Int256, cktype.UInt256, cktype.BFloat16,
		[]uint8, []string, []int64, []uint64, []int32, []uint32, []float64, []float32:
		return true
	}
	return false
}

func RebindParameterType(d TypeDesc, val any) (TypeDesc, error) {
	if !needsRebind(d) && isPlainValue(val) {
		return d, nil
	}
	if tm, ok := val.(time.Time); ok && (d.Kind() == DateTime || d.Kind() == DateTime64) {
		return rebindInstantUTC(d, tm.Nanosecond() != 0), nil
	}
	out, _, err := rebind(d, []any{val})
	return out, err
}

func rebind(d TypeDesc, vals []any) (TypeDesc, uint8, error) {
	if d = storageCore(d); d.Kind() == Nullable {
		elem, ev, err := rebind(d.Elem(), vals)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if elem != d.Elem() {
			d = replaceArg(d, 0, elem)
		}
		return d, ev, nil
	}
	if d.Kind() == Invalid {
		return TypeDesc{}, 0, valueError(d, nil)
	}
	var ev uint8 // bit0=instant, bit1=frac, bit2=string
	var groups [][]any
	if d.Kind() == Array {
		groups = make([][]any, 1)
	} else if d.Kind() == Map {
		groups = make([][]any, 2)
	} else if d.Kind() == Tuple {
		groups = make([][]any, len(d.fields))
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
		case DateTime, DateTime64:
			switch t := v.(type) {
			case time.Time:
				ev |= 1
				if t.Nanosecond() != 0 {
					ev |= 2
				}
			case cktype.DateTime64:
				ev |= 1
				if t.Time().Nanosecond() != 0 {
					ev |= 2
				}
			case cktype.Ticks64:
				ev |= 1
				if t.Precision > 0 {
					ev |= 2
				}
			default:
				if reflect.ValueOf(v).Kind() == reflect.String {
					ev |= 4
				}
			}
		case Array, Tuple:
			items, err := sequence(d, v)
			if err != nil {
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
			rv := reflect.ValueOf(v)
			if rv.Kind() != reflect.Map || rv.Len() > maxCollectionItems {
				return TypeDesc{}, 0, valueError(d, v)
			}
			for it := rv.MapRange(); it.Next(); {
				groups[0], groups[1] = append(groups[0], it.Key().Interface()), append(groups[1], it.Value().Interface())
			}
		}
	}
	if ev&1 != 0 {
		d = rebindInstantUTC(d, ev&2 != 0)
	}
	if len(groups) == 0 {
		return d, ev, nil
	}
	n := *d.typeNode
	n.formatted, n.canonical, n.fields, n.args = "", "", slices.Clone(n.fields), slices.Clone(n.args)
	for i, group := range groups {
		bound, sub, err := rebind(d.item(i), group)
		if err != nil || (d.Kind() != Tuple && sub&5 == 5) {
			return TypeDesc{}, 0, cmpErr(err, fmt.Errorf("chtype: %s mixes datetime instants and strings", d.Kind()))
		}
		ev |= sub
		if d.Kind() == Tuple {
			n.fields[i].Type = bound
		} else {
			n.args[i] = bound
		}
	}
	return TypeDesc{&n}, ev, nil
}
func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
func integerText(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	}
	switch v := reflect.ValueOf(val); {
	case v.Kind() == reflect.String:
		return v.String()
	case v.CanInt():
		return strconv.FormatInt(v.Int(), 10)
	case v.CanUint():
		return strconv.FormatUint(v.Uint(), 10)
	}
	return ""
}
func coerceInt(val any, bits int, signed bool) (int64, uint64, error) {
	if s := integerText(val); signed {
		v, err := strconv.ParseInt(s, 10, bits)
		return v, 0, err
	} else {
		v, err := strconv.ParseUint(s, 10, bits)
		return 0, v, err
	}
}
func floatValue(val any, bits int) (float64, error) {
	if v := reflect.ValueOf(val); v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64 {
		f := v.Float()
		if bits == 32 && !math.IsInf(f, 0) && math.IsInf(float64(float32(f)), 0) {
			return 0, errors.New("chtype: Float32 overflow")
		}
		return f, nil
	}
	if s := integerText(val); true {
		if f, ok := ParseSpecialFloat(s); ok {
			return f, nil
		}
		return strconv.ParseFloat(s, bits)
	}
	return 0, nil
}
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
		if v := reflect.ValueOf(val); v.Kind() == reflect.String {
			s = v.String()
		} else if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			s = string(v.Bytes())
		} else {
			return "", valueError(d, val)
		}
	}
	if d.Kind() == FixedString && len(s) > d.number {
		return "", fmt.Errorf("chtype: FixedString(%d) overflow", d.number)
	}
	return s, nil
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
		return cktype.FormatTime64Param(v.Time(), d.precision, tz)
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
		if iv, ok := val.(cktype.Interval); ok && iv.Unit() == unit {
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
		return v, v.Scan(val)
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
		if err == nil && !math.IsInf(v, 0) && out.Bits()&0x7fff == 0x7f80 {
			err = errors.New("chtype: BFloat16 overflow")
		}
		return out, err
	case String, FixedString:
		return stringValue(d, val)
	case UUID:
		switch v := val.(type) {
		case cktype.UUID:
			return v, nil
		case [16]byte:
			return cktype.UUID(v), nil
		case string:
			return cktype.ParseUUID(v)
		}
	case IPv4, IPv6:
		addr, _ := val.(netip.Addr)
		if s, ok := val.(string); ok {
			var err error
			if addr, err = netip.ParseAddr(s); err != nil {
				return netip.Addr{}, err
			}
		}
		if (k == IPv4 && addr.Is4()) || (k == IPv6 && addr.Is6() && addr.Zone() == "") {
			return addr, nil
		}
	case Enum8, Enum16:
		if rv := reflect.ValueOf(val); rv.Kind() == reflect.String {
			if i := slices.IndexFunc(d.enum, func(m EnumMember) bool { return m.Name == rv.String() }); i >= 0 {
				return d.enum[i], nil
			}
		} else if code, _, err := coerceInt(val, 16, true); err == nil {
			if i := slices.IndexFunc(d.enum, func(m EnumMember) bool { return m.Value == int16(code) }); i >= 0 {
				return d.enum[i], nil
			}
		}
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
	case JSON:
		switch v := val.(type) {
		case cktype.JSONDoc:
			return v, nil
		case string:
			return cktype.ParseJSONDoc([]byte(v))
		case []byte:
			return cktype.ParseJSONDoc(v)
		}
	}
	return nil, valueError(d, val)
}
