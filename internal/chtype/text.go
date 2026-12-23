package chtype

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type textFormat uint8

const (
	httpText textFormat = iota
	nestedText
	sqlText
	typedSQLText
)

func FormatHTTPParam(desc TypeDesc, val any) (string, error) {
	if desc.Kind() == Identifier {
		s, ok := val.(string)
		if !ok {
			return "", fmt.Errorf("chtype: Identifier parameter requires string, got %T", val)
		}
		if err := sqllex.ValidateIdentifier(s); err != nil {
			return "", fmt.Errorf("chtype: invalid Identifier parameter %q: %w", s, err)
		}
		return s, nil
	}
	if d := UnwrapValueType(desc); d.Kind() == Decimal {
		if value, ok := val.(cktype.Decimal); ok {
			return decimalText(d, value)
		}
	}
	return formatText(desc, val, httpText)
}

func decimalText(d TypeDesc, value cktype.Decimal) (string, error) {
	var buf [32]byte
	spec := d.DecimalSpec()
	if _, err := spec.AppendBinary(buf[:0], value); err != nil {
		return "", err
	}
	if value.Scale() == int32(spec.Scale) {
		return value.String(), nil
	}
	aligned, err := value.Quantize(int32(spec.Scale), cktype.RoundExact)
	return aligned.String(), err
}

func FormatNativeParam(desc TypeDesc, val any) (string, error) {
	text, err := FormatHTTPParam(desc, val)
	if err != nil {
		return "", err
	}
	return sqllex.QuoteNativeFieldDump(text), nil
}
func FormatSQLLiteral(desc TypeDesc, val any) (string, error) { return formatText(desc, val, sqlText) }
func FormatTypedSQLLiteral(desc TypeDesc, val any) (string, error) {
	return formatText(desc, val, typedSQLText)
}

func formatText(d TypeDesc, val any, mode textFormat) (string, error) {
	if isPlainValue(val) && val != nil {
		switch ud := UnwrapValueType(d); ud.Kind() {
		case Int8, Int16, Int32, Int64, UInt8, UInt16, UInt32, UInt64, String, Bool, Float32, Float64, Decimal, Date, Date32, DateTime, DateTime32, DateTime64:
			return scalarText(ud, val, mode)
		}
	}
	var out strings.Builder
	if err := appendText(&out, d, val, mode); err != nil {
		return "", err
	}
	return out.String(), nil
}

func appendFastArray[T any](out *strings.Builder, s []T, write func(*strings.Builder, T)) {
	out.WriteByte('[')
	for i, item := range s {
		if i > 0 {
			out.WriteByte(',')
		}
		write(out, item)
	}
	out.WriteByte(']')
}

func tryAppendFastArray(out *strings.Builder, elem Kind, v any) bool {
	var numBuf [24]byte
	switch s := v.(type) {
	case []uint8:
		if elem == UInt8 && len(s) <= maxCollectionItems {
			appendFastArray(out, s, func(o *strings.Builder, b uint8) { o.Write(strconv.AppendUint(numBuf[:0], uint64(b), 10)) })
			return true
		}
	case []string:
		if elem == String && len(s) <= maxCollectionItems {
			appendFastArray(out, s, func(o *strings.Builder, item string) { o.WriteString(sqllex.QuoteSQLString(item)) })
			return true
		}
	case []int64:
		if elem == Int64 && len(s) <= maxCollectionItems {
			appendFastArray(out, s, func(o *strings.Builder, item int64) { o.Write(strconv.AppendInt(numBuf[:0], item, 10)) })
			return true
		}
	case []uint64:
		if elem == UInt64 && len(s) <= maxCollectionItems {
			appendFastArray(out, s, func(o *strings.Builder, item uint64) { o.Write(strconv.AppendUint(numBuf[:0], item, 10)) })
			return true
		}
	}
	return false
}

func appendText(out *strings.Builder, d TypeDesc, val any, mode textFormat) error {
	v, err := unwrapValue(val)
	if err != nil {
		return err
	}
	ud := UnwrapValueType(d)
	if v == nil || isNullTagged(ud.Kind(), v) {
		if !IsNullable(d) {
			return fmt.Errorf("chtype: %s does not accept NULL", d.Kind())
		}
		if mode == httpText {
			out.WriteString(sqllex.HTTPEscapedTextNull)
		} else {
			out.WriteString("NULL")
		}
		return nil
	}
	d, nested := ud, mode
	if mode == httpText {
		nested = nestedText
	}
	switch d.Kind() {
	case Array, Tuple, QBit, Nested:
		if d.Kind() == Array && tryAppendFastArray(out, d.Elem().Kind(), v) {
			return nil
		}
		items, err := sequence(d, v)
		if err != nil {
			return err
		}
		open, close := byte('['), byte(']')
		if d.Kind() == Tuple {
			open, close = '(', ')'
		}
		out.WriteByte(open)
		for i := range items.Len() {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := appendText(out, d.item(i), items.Index(i).Interface(), nested); err != nil {
				return fmt.Errorf("chtype: %s item %d: %w", d.Kind(), i, err)
			}
		}
		out.WriteByte(close)
	case Variant, Dynamic:
		var typeName string
		var inner any
		switch x := v.(type) {
		case cktype.Variant:
			if d.Kind() == Variant {
				typeName, inner = x.Type(), x.Value()
			}
		case cktype.Dynamic:
			if d.Kind() == Dynamic {
				typeName, inner = x.Type(), x.Value()
			}
		}
		if typeName == "" {
			return valueError(d, v)
		}
		_, member, payload, err := resolveTaggedMember(d, typeName, inner)
		if err != nil {
			return err
		}
		return appendText(out, member, payload, mode)
	case Map:
		entries, unordered, err := mapEntries(d, v)
		if err != nil {
			return err
		}
		out.WriteByte('{')
		if unordered {
			parts := make([]string, 0, len(entries))
			for _, e := range entries {
				var item strings.Builder
				if err := appendMapText(&item, d, e, nested); err != nil {
					return err
				}
				parts = append(parts, item.String())
			}
			slices.Sort(parts)
			out.WriteString(strings.Join(parts, ","))
		} else {
			for i, e := range entries {
				if i > 0 {
					out.WriteByte(',')
				}
				if err := appendMapText(out, d, e, nested); err != nil {
					return err
				}
			}
		}
		out.WriteByte('}')
	default:
		s, err := scalarText(d, v, mode)
		if err != nil {
			return err
		}
		out.WriteString(s)
	}
	return nil
}

func appendMapText(out *strings.Builder, d TypeDesc, entry cktype.MapEntry[any, any], mode textFormat) error {
	if err := appendText(out, d.Key(), entry.Key, mode); err != nil {
		return fmt.Errorf("chtype: Map key: %w", err)
	}
	out.WriteByte(':')
	if err := appendText(out, d.Value(), entry.Value, mode); err != nil {
		return fmt.Errorf("chtype: Map value: %w", err)
	}
	return nil
}

func quoteValue(s string, mode textFormat) string {
	if mode == httpText {
		return sqllex.EscapeHTTPEscapedText(s)
	}
	return sqllex.QuoteSQLString(s)
}

func scalarText(d TypeDesc, val any, mode textFormat) (string, error) {
	isSQL := mode == sqlText || mode == typedSQLText
	if d.Kind().has(instant) {
		s, err := datetimeText(d, val, isSQL)
		if err != nil {
			return "", err
		}
		if mode != typedSQLText {
			return quoteValue(s, mode), nil
		}
		quoted, tzArg := sqllex.QuoteSQLString(s), ""
		if d.Timezone() != "" {
			tzArg = ", " + sqllex.QuoteSQLString(d.Timezone())
		}
		if d.Kind() == DateTime64 {
			return fmt.Sprintf("toDateTime64(%s, %d%s)", quoted, d.Precision(), tzArg), nil
		}
		return fmt.Sprintf("toDateTime(%s%s)", quoted, tzArg), nil
	}
	v, err := scalarValue(d, val)
	if err != nil {
		return "", err
	}
	switch x := v.(type) {
	case bool:
		if mode == httpText {
			if x {
				return "1", nil
			}
			return "0", nil
		}
		if mode == nestedText {
			return strings.ToUpper(strconv.FormatBool(x)), nil
		}
		return strconv.FormatBool(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		if isSQL {
			return sqllex.FormatFloat32SQL(x), nil
		}
		return floatText(float64(x), 32, mode), nil
	case float64:
		return floatText(x, 64, mode), nil
	case cktype.BFloat16:
		return floatText(float64(x.Float32()), 32, mode), nil
	case cktype.Decimal:
		text, err := decimalText(d, x)
		if err != nil {
			return "", err
		}
		if mode == typedSQLText {
			return fmt.Sprintf("CAST(%s AS %s)", sqllex.QuoteSQLString(text), d.CanonicalDecimal().Format()), nil
		}
		return text, nil
	case cktype.Int128, cktype.Int256, cktype.UInt128, cktype.UInt256:
		digits := integerText(x)
		if mode == typedSQLText {
			return fmt.Sprintf("CAST(%s AS %s)", sqllex.QuoteSQLString(digits), d.Kind()), nil
		}
		return digits, nil
	case cktype.Date, cktype.Date32:
		s := fmt.Sprint(x)
		if mode == typedSQLText {
			return fmt.Sprintf("to%s(%s)", d.Kind(), sqllex.QuoteSQLString(s)), nil
		}
		return quoteValue(s, mode), nil
	case string:
		return quoteValue(x, mode), nil
	case EnumMember:
		return quoteValue(x.Name, mode), nil
	case cktype.Interval:
		if isSQL {
			return "INTERVAL " + strconv.FormatInt(x.Int64(), 10) + " " + x.Unit().SQLUnit(), nil
		}
		return strconv.FormatInt(x.Int64(), 10), nil
	case cktype.Point, cktype.Ring, cktype.LineString, cktype.MultiPoint, cktype.MultiLineString, cktype.Polygon, cktype.MultiPolygon:
		return formatGeoText(x, mode), nil
	case cktype.Geometry:
		inner := formatGeoText(x.Value(), mode)
		if isSQL {
			return "CAST(CAST(" + inner + ", '" + x.Type() + "'), 'Geometry')", nil
		}
		return inner, nil
	default:
		return quoteValue(fmt.Sprint(x), mode), nil
	}
}

func formatGeoText(v any, mode textFormat) string {
	var out strings.Builder
	appendGeoText(&out, v, mode)
	return out.String()
}
func appendGeoText(out *strings.Builder, v any, mode textFormat) {
	if p, ok := v.(cktype.Point); ok {
		fmt.Fprintf(out, "(%s,%s)", floatText(p.X(), 64, mode), floatText(p.Y(), 64, mode))
		return
	}
	rv := reflect.ValueOf(v)
	out.WriteByte('[')
	for i := range rv.Len() {
		if i > 0 {
			out.WriteByte(',')
		}
		appendGeoText(out, rv.Index(i).Interface(), mode)
	}
	out.WriteByte(']')
}
func floatText(v float64, bits int, mode textFormat) string {
	if mode == sqlText || mode == typedSQLText {
		return sqllex.FormatFloat64SQL(v)
	}
	return strings.ToLower(strings.TrimPrefix(strconv.FormatFloat(v, 'g', -1, bits), "+"))
}
