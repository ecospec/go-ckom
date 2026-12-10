package chtype

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type textFormat uint8

const (
	httpText textFormat = iota
	nestedText
	sqlText
)

func FormatHTTPParam(desc TypeDesc, val any) (string, error) {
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

func FormatSQLLiteral(desc TypeDesc, val any) (string, error) {
	return formatText(desc, val, sqlText)
}

func FormatSQLValueOrDefault(desc TypeDesc, val any) (string, error) {
	v, err := unwrapValue(val)
	if errors.Is(err, errUnset) {
		return "DEFAULT", nil
	}
	if err != nil {
		return "", err
	}
	return FormatSQLLiteral(desc, v)
}

func formatText(d TypeDesc, val any, mode textFormat) (string, error) {
	var out strings.Builder
	if err := appendText(&out, d, val, mode); err != nil {
		return "", err
	}
	return out.String(), nil
}

func appendText(out *strings.Builder, d TypeDesc, val any, mode textFormat) error {
	v, err := unwrapValue(val)
	if err != nil {
		return err
	}
	if g, ok := v.(cktype.Geometry); ok && g.IsNull() {
		v = nil
	}
	if v == nil {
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
	d = UnwrapValueType(d)
	nested := mode
	if mode == httpText {
		nested = nestedText
	}
	switch d.Kind() {
	case Array, Tuple, QBit:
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
			elem := d.item(i)
			if err := appendText(out, elem, items.Index(i).Interface(), nested); err != nil {
				return fmt.Errorf("chtype: %s item %d: %w", d.Kind(), i, err)
			}
		}
		out.WriteByte(close)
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
	if d.Kind().has(instant) {
		s, err := datetimeText(d, val, mode == sqlText)
		if err != nil {
			return "", err
		}
		return quoteValue(s, mode), nil
	}
	v, err := scalarValue(d, val)
	if err != nil {
		return "", err
	}
	switch x := v.(type) {
	case bool:
		s := strconv.FormatBool(x)
		switch mode {
		case httpText:
			if x {
				return "1", nil
			}
			return "0", nil
		case nestedText:
			return strings.ToUpper(s), nil
		default:
			return s, nil
		}
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case float32:
		if mode == sqlText {
			return sqllex.FormatFloat32SQL(x), nil
		}
		return floatText(float64(x), 32, mode), nil
	case float64:
		return floatText(x, 64, mode), nil
	case cktype.BFloat16:
		return floatText(float64(x.Float32()), 32, mode), nil
	case cktype.Decimal:
		return decimalText(d, x)
	case cktype.Int128, cktype.Int256, cktype.UInt128, cktype.UInt256:
		return integerText(x), nil
	case string:
		return quoteValue(x, mode), nil
	case EnumMember:
		return quoteValue(x.Name, mode), nil
	case cktype.Interval:
		if mode == sqlText {
			return "INTERVAL " + strconv.FormatInt(x.Int64(), 10) + " " + x.Unit().SQLUnit(), nil
		}
		return strconv.FormatInt(x.Int64(), 10), nil
	case cktype.Point, cktype.Ring, cktype.LineString, cktype.MultiPoint, cktype.MultiLineString, cktype.Polygon, cktype.MultiPolygon:
		return formatGeoText(x, mode), nil
	case cktype.Geometry:
		inner := formatGeoText(x.Value(), mode)
		if mode == sqlText {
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
	switch x := v.(type) {
	case cktype.Point:
		out.WriteByte('(')
		out.WriteString(floatText(x.X(), 64, mode))
		out.WriteByte(',')
		out.WriteString(floatText(x.Y(), 64, mode))
		out.WriteByte(')')
	case cktype.Ring:
		appendGeoSlice(out, x, mode)
	case cktype.LineString:
		appendGeoSlice(out, x, mode)
	case cktype.MultiPoint:
		appendGeoSlice(out, x, mode)
	case cktype.MultiLineString:
		appendGeoSlice(out, x, mode)
	case cktype.Polygon:
		appendGeoSlice(out, x, mode)
	case cktype.MultiPolygon:
		appendGeoSlice(out, x, mode)
	}
}

func appendGeoSlice[S ~[]E, E any](out *strings.Builder, items S, mode textFormat) {
	out.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			out.WriteByte(',')
		}
		appendGeoText(out, item, mode)
	}
	out.WriteByte(']')
}

func floatText(v float64, bits int, mode textFormat) string {
	if mode == sqlText {
		return sqllex.FormatFloat64SQL(v)
	}
	return strings.ToLower(strings.TrimPrefix(strconv.FormatFloat(v, 'g', -1, bits), "+"))
}
