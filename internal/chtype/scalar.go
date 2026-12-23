package chtype

import (
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func integerText(val any) string {
	switch v := val.(type) {
	case cktype.Int128:
		return v.String()
	case cktype.UInt128:
		return v.String()
	case cktype.Int256:
		return v.String()
	case cktype.UInt256:
		return v.String()
	}
	v := reflect.ValueOf(val)
	switch v.Kind() {
	case reflect.String:
		return v.String()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10)
	}
	return ""
}

var decimalFloat = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

func floatValue(val any, bits int) (float64, error) {
	v := reflect.ValueOf(val)
	switch v.Kind() {
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if bits == 32 && !math.IsInf(f, 0) && math.IsInf(float64(float32(f)), 0) {
			return 0, fmt.Errorf("chtype: Float32 overflow")
		}
		return f, nil
	}
	s := integerText(val)
	if f, ok := ParseSpecialFloat(s); ok {
		return f, nil
	}
	if !decimalFloat.MatchString(s) {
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
	default:
		return 0, false
	}
}

func stringValue(d TypeDesc, val any) (string, error) {
	v := reflect.ValueOf(val)
	var s string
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
		u, err := cktype.ParseUUID(v)
		if err == nil && strings.EqualFold(u.String(), v) {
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
		addr, err = netip.ParseAddr(v)
		if err != nil {
			return netip.Addr{}, err
		}
	}
	if d.Kind() == IPv4 && addr.Is4() || d.Kind() == IPv6 && addr.Is6() && addr.Zone() == "" {
		return addr, nil
	}
	return netip.Addr{}, valueError(d, val)
}

func enumValue(d TypeDesc, val any) (EnumMember, error) {
	v := reflect.ValueOf(val)
	if v.Kind() == reflect.String {
		label := v.String()
		for _, m := range d.enum {
			if m.Name == label {
				return m, nil
			}
		}
	} else if code, err := strconv.ParseInt(integerText(val), 10, 16); err == nil {
		for _, m := range d.enum {
			if m.Value == int16(code) {
				return m, nil
			}
		}
	}
	return EnumMember{}, fmt.Errorf("chtype: unknown %s label or code (%T)", d.Kind(), val)
}

func time64Value(d TypeDesc, val any) (cktype.Time64, error) {
	switch v := val.(type) {
	case cktype.Time64:
		return cktype.ParseTime64(v.String(), d.precision)
	case string:
		return cktype.ParseTime64(v, d.precision)
	}
	return cktype.Time64{}, valueError(d, val)
}

func datetimeText(d TypeDesc, val any, sql bool) (string, error) {
	if v := reflect.ValueOf(val); v.Kind() == reflect.String {
		return v.String(), nil
	}
	loc := time.UTC
	if sql {
		var err error
		loc, err = d.Location()
		if err != nil {
			return "", err
		}
	}
	switch v := val.(type) {
	case time.Time:
		if d.Kind() == DateTime64 {
			if err := cktype.ValidateDateTime64Time(v); err != nil {
				return "", err
			}
			tz := ""
			if sql {
				tz = d.timezone
			}
			return cktype.FormatTime64Param(v, d.precision, tz)
		}
		layout := "2006-01-02 15:04:05"
		if d.precision != 0 {
			layout += "." + strings.Repeat("0", int(d.precision))
		}
		return v.In(loc).Format(layout), nil
	case cktype.Ticks64:
		tm, err := v.Time()
		if err != nil {
			return "", err
		}
		tz := ""
		if sql {
			tz = d.timezone
		}
		return cktype.FormatTime64Param(tm, d.precision, tz)
	case cktype.DateTime64:
		day, clock, _ := strings.Cut(v.In(loc).String(), "T")
		// The remaining suffix is the fractional part followed by the UTC offset.
		text := day + " " + clock[:8]
		if d.precision > 0 {
			frac := clock[8:]
			if v.Precision() != 0 {
				frac = frac[1 : 1+int(v.Precision())]
			} else {
				frac = ""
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

// scalarValue normalizes input into the exact Go carrier for the declared type.
// ConvertScalar converts a compatible Go value to the exact Native column type.
func ConvertScalar(d TypeDesc, val any) (any, error) {
	v, err := scalarValue(d, val)
	if err != nil {
		return nil, err
	}
	switch d.Kind() {
	case Int8:
		v = int8(v.(int64))
	case Int16:
		v = int16(v.(int64))
	case Int32:
		v = int32(v.(int64))
	case UInt8:
		v = uint8(v.(uint64))
	case UInt16:
		v = uint16(v.(uint64))
	case UInt32:
		v = uint32(v.(uint64))
	case Enum8, Enum16:
		v = v.(EnumMember).Name
	}
	return v, nil
}

func scalarValue(d TypeDesc, val any) (any, error) {
	k := d.Kind()
	if k >= Int8 && k <= UInt64 && k != Int128 && k != Int256 {
		spec := typeSpecs[k]
		if spec.signed {
			if v, ok := val.(int64); ok && spec.bits == 64 {
				return v, nil
			}
			return strconv.ParseInt(integerText(val), 10, spec.bits)
		}
		if v, ok := val.(uint64); ok && spec.bits == 64 {
			return v, nil
		}
		return strconv.ParseUint(integerText(val), 10, spec.bits)
	}
	if unit, ok := k.IntervalUnit(); ok {
		switch iv := val.(type) {
		case cktype.Interval:
			if iv.Unit() != unit {
				return nil, fmt.Errorf("chtype: %s requires unit %s, got %s", k, unit, iv.Unit())
			}
			return iv, nil
		default:
			n, err := strconv.ParseInt(integerText(val), 10, 64)
			if err != nil {
				return nil, err
			}
			return cktype.NewInterval(n, unit)
		}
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
		var v cktype.Decimal
		err := v.Scan(val)
		return v, err
	case Float32:
		if v, ok := val.(float32); ok {
			return v, nil
		}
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
		return time64Value(d, val)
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
		return pointValue(d, val)
	case Ring:
		return ringValue(d, val)
	case LineString:
		return lineStringValue(d, val)
	case MultiPoint:
		return multiPointValue(d, val)
	case MultiLineString:
		return multiLineStringValue(d, val)
	case Polygon:
		return polygonValue(d, val)
	case MultiPolygon:
		return multiPolygonValue(d, val)
	case Geometry:
		if g, ok := val.(cktype.Geometry); ok {
			if err := g.Validate(); err != nil {
				return nil, err
			}
			return g, nil
		}
		g, err := cktype.NewGeometry(val)
		if err != nil {
			return nil, valueError(d, val)
		}
		return g, nil
	}
	return nil, valueError(d, val)
}

func pointValue(d TypeDesc, val any) (cktype.Point, error) {
	switch v := val.(type) {
	case cktype.Point:
		return v, v.Validate()
	case [2]float64:
		p := cktype.Point(v)
		return p, p.Validate()
	}
	return cktype.Point{}, valueError(d, val)
}

func ringValue(d TypeDesc, val any) (cktype.Ring, error) {
	switch v := val.(type) {
	case cktype.Ring:
		return v, v.Validate()
	case []cktype.Point:
		r := cktype.Ring(v)
		return r, r.Validate()
	}
	return nil, valueError(d, val)
}

func lineStringValue(d TypeDesc, val any) (cktype.LineString, error) {
	switch v := val.(type) {
	case cktype.LineString:
		return v, v.Validate()
	case []cktype.Point:
		ls := cktype.LineString(v)
		return ls, ls.Validate()
	}
	return nil, valueError(d, val)
}

func multiPointValue(d TypeDesc, val any) (cktype.MultiPoint, error) {
	switch v := val.(type) {
	case cktype.MultiPoint:
		return v, v.Validate()
	case []cktype.Point:
		mp := cktype.MultiPoint(v)
		return mp, mp.Validate()
	}
	return nil, valueError(d, val)
}

func multiLineStringValue(d TypeDesc, val any) (cktype.MultiLineString, error) {
	switch v := val.(type) {
	case cktype.MultiLineString:
		return v, v.Validate()
	case []cktype.LineString:
		mls := cktype.MultiLineString(v)
		return mls, mls.Validate()
	}
	return nil, valueError(d, val)
}

func polygonValue(d TypeDesc, val any) (cktype.Polygon, error) {
	switch v := val.(type) {
	case cktype.Polygon:
		return v, v.Validate()
	case []cktype.Ring:
		p := cktype.Polygon(v)
		return p, p.Validate()
	}
	return nil, valueError(d, val)
}

func multiPolygonValue(d TypeDesc, val any) (cktype.MultiPolygon, error) {
	switch v := val.(type) {
	case cktype.MultiPolygon:
		return v, v.Validate()
	case []cktype.Polygon:
		mp := cktype.MultiPolygon(v)
		return mp, mp.Validate()
	}
	return nil, valueError(d, val)
}
