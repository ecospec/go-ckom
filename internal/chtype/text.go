package chtype

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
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
		return formatIdentifierParam(val)
	}
	if d := UnwrapValueType(desc); d.Kind() == Decimal {
		if value, ok := val.(cktype.Decimal); ok {
			return decimalText(d, value)
		}
	}
	return formatText(desc, val, httpText)
}

func formatIdentifierParam(val any) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", fmt.Errorf("chtype: Identifier parameter requires string, got %T", val)
	}
	if err := sqllex.ValidateIdentifier(s); err != nil {
		return "", fmt.Errorf("chtype: invalid Identifier parameter %q: %w", s, err)
	}
	return s, nil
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

// FormatTypedSQLLiteral formats a SQL expression literal preserving exact
// ClickHouse types for Decimal, wide 128/256-bit integers, Date/Date32, and
// DateTime/DateTime64 so ClickHouse does not infer Float64 or String.
func FormatTypedSQLLiteral(desc TypeDesc, val any) (string, error) {
	return formatText(desc, val, typedSQLText)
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
	switch x := v.(type) {
	case cktype.Geometry:
		if x.IsNull() && UnwrapValueType(d).Kind() == Geometry {
			v = nil
		}
	case cktype.Variant:
		if x.IsNull() && UnwrapValueType(d).Kind() == Variant {
			v = nil
		}
	case cktype.Dynamic:
		if x.IsNull() && UnwrapValueType(d).Kind() == Dynamic {
			v = nil
		}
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
	case Array, Tuple, QBit, Nested:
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
	case Variant:
		xv, ok := v.(cktype.Variant)
		if !ok {
			return valueError(d, v)
		}
		memberDesc, err := Parse(xv.Type())
		if err != nil {
			return fmt.Errorf("chtype: Variant member type %q: %w", xv.Type(), err)
		}
		if !slices.ContainsFunc(d.args, func(candidate TypeDesc) bool { return candidate.Equal(memberDesc) }) {
			return fmt.Errorf("chtype: %q is not a member of %s", xv.Type(), d.Format())
		}
		payload, err := taggedPayload(memberDesc, xv.Value())
		if err != nil {
			return err
		}
		return appendText(out, memberDesc, payload, mode)
	case Dynamic:
		xd, ok := v.(cktype.Dynamic)
		if !ok {
			return valueError(d, v)
		}
		memberDesc, err := Parse(xd.Type())
		if err != nil {
			return fmt.Errorf("chtype: Dynamic value type %q: %w", xd.Type(), err)
		}
		if memberDesc.Kind() == Nothing || memberDesc.Kind() == Null {
			return fmt.Errorf("chtype: invalid Dynamic member type %s", memberDesc.Format())
		}
		payload, err := taggedPayload(memberDesc, xd.Value())
		if err != nil {
			return err
		}
		return appendText(out, memberDesc, payload, mode)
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

func taggedPayload(d TypeDesc, val any) (any, error) {
	raw, ok := val.(jsontext.Value)
	if !ok {
		return val, nil
	}
	if d.Kind() == JSON || d.Kind() == Object {
		return []byte(raw), nil
	}
	switch raw.Kind() {
	case '"':
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return s, nil
	case 't', 'f':
		return raw.Kind() == 't', nil
	case '0':
		return string(raw), nil
	default:
		return val, nil
	}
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
		if mode == typedSQLText {
			quoted := sqllex.QuoteSQLString(s)
			if d.Kind() == DateTime64 {
				if d.Timezone() != "" {
					return fmt.Sprintf("toDateTime64(%s, %d, %s)", quoted, d.Precision(), sqllex.QuoteSQLString(d.Timezone())), nil
				}
				return fmt.Sprintf("toDateTime64(%s, %d)", quoted, d.Precision()), nil
			}
			if d.Timezone() != "" {
				return fmt.Sprintf("toDateTime(%s, %s)", quoted, sqllex.QuoteSQLString(d.Timezone())), nil
			}
			return fmt.Sprintf("toDateTime(%s)", quoted), nil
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
			return fmt.Sprintf("CAST(%s AS %s)", sqllex.QuoteSQLString(digits), d.Kind().String()), nil
		}
		return digits, nil
	case cktype.Date:
		if mode == typedSQLText {
			return fmt.Sprintf("toDate(%s)", sqllex.QuoteSQLString(x.String())), nil
		}
		return quoteValue(x.String(), mode), nil
	case cktype.Date32:
		if mode == typedSQLText {
			return fmt.Sprintf("toDate32(%s)", sqllex.QuoteSQLString(x.String())), nil
		}
		return quoteValue(x.String(), mode), nil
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
	if mode == sqlText || mode == typedSQLText {
		return sqllex.FormatFloat64SQL(v)
	}
	return strings.ToLower(strings.TrimPrefix(strconv.FormatFloat(v, 'g', -1, bits), "+"))
}
