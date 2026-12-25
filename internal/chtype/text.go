package chtype

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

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

func wrapSingleAlloc(b []byte) (string, string) {
	nat := string(append(b, '\''))
	return nat[1 : len(nat)-1], nat
}
func needsParamEscape(s string) bool {
	for i := range len(s) {
		if c := s[i]; c == '\'' || c == '\\' || c == '\n' || c == '\r' || c == '\t' || c == 0 {
			return true
		}
	}
	return false
}

func FormatParamPair(desc TypeDesc, val any) (httpOut, nativeOut string, err error) {
	if desc.Kind() == Identifier {
		s, err := FormatHTTPParam(desc, val)
		return s, sqllex.QuoteNativeFieldDump(s), err
	}
	if val == nil {
		if !IsNullable(desc) {
			return "", "", fmt.Errorf("chtype: %s does not accept NULL", desc.Kind())
		}
		return sqllex.HTTPEscapedTextNull, `'\\N'`, nil
	}
	ud := UnwrapValueType(desc)
	var buf [128]byte
	buf[0] = '\''
	switch x := val.(type) {
	case string:
		if ud.Kind() == String && !needsParamEscape(x) {
			if len(x)+2 <= len(buf) {
				h, nat := wrapSingleAlloc(buf[:1+copy(buf[1:], x)])
				return h, nat, nil
			}
			return x, "'" + x + "'", nil
		}
	case bool:
		if ud.Kind() == Bool {
			if x {
				return "1", "'1'", nil
			}
			return "0", "'0'", nil
		}
	case int:
		if ud.Kind() == Int64 {
			h, nat := wrapSingleAlloc(strconv.AppendInt(buf[:1], int64(x), 10))
			return h, nat, nil
		}
	case int64:
		if ud.Kind() == Int64 {
			h, nat := wrapSingleAlloc(strconv.AppendInt(buf[:1], x, 10))
			return h, nat, nil
		}
	case uint64:
		if ud.Kind() == UInt64 {
			h, nat := wrapSingleAlloc(strconv.AppendUint(buf[:1], x, 10))
			return h, nat, nil
		}
	case cktype.Decimal:
		if ud.Kind() == Decimal {
			var bin [32]byte
			spec := ud.DecimalSpec()
			if _, err := spec.AppendBinary(bin[:0], x); err != nil {
				return "", "", err
			}
			if x.Scale() != int32(spec.Scale) {
				if x, err = x.Quantize(int32(spec.Scale), cktype.RoundExact); err != nil {
					return "", "", err
				}
			}
			b, err := x.AppendText(buf[:1])
			if err != nil {
				return "", "", err
			}
			h, nat := wrapSingleAlloc(b)
			return h, nat, nil
		}
	case []uint8:
		if ud.Kind() == Array && ud.Elem().Kind() == UInt8 && len(x) <= 24 {
			b := append(buf[:1], '[')
			for i, v := range x {
				if i > 0 {
					b = append(b, ',')
				}
				b = strconv.AppendUint(b, uint64(v), 10)
			}
			h, nat := wrapSingleAlloc(append(b, ']'))
			return h, nat, nil
		}
	case time.Time:
		if ud.Kind() == DateTime && (ud.Timezone() == "" || ud.Timezone() == "UTC") && !x.IsZero() {
			if u := x.Unix(); u >= 0 && u <= 0xffffffff {
				h, nat := wrapSingleAlloc(x.UTC().AppendFormat(buf[:1], "2006-01-02 15:04:05"))
				return h, nat, nil
			}
		}
	case interface{ AppendText([]byte) ([]byte, error) }:
		if k := ud.Kind(); k == UUID || k == Date || k == Date32 {
			if b, err := x.AppendText(buf[:1]); err == nil {
				h, nat := wrapSingleAlloc(b)
				return h, nat, nil
			}
		}
	}
	ht, err := FormatHTTPParam(desc, val)
	if err != nil {
		return "", "", err
	}
	return ht, sqllex.QuoteNativeFieldDump(ht), nil
}

func FormatHTTPParam(desc TypeDesc, val any) (string, error) {
	if desc.Kind() == Identifier {
		s, ok := val.(string)
		if !ok {
			return "", fmt.Errorf("chtype: Identifier requires string, got %T", val)
		}
		return s, sqllex.ValidateIdentifier(s)
	}
	return formatText(desc, val, httpText)
}
func FormatSQLLiteral(desc TypeDesc, val any) (string, error) { return formatText(desc, val, sqlText) }
func FormatTypedSQLLiteral(desc TypeDesc, val any) (string, error) {
	return formatText(desc, val, typedSQLText)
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
func formatText(d TypeDesc, val any, mode textFormat) (string, error) {
	if isPlainValue(val) && val != nil {
		if k := UnwrapValueType(d).Kind(); k >= Bool && k <= Decimal {
			return scalarText(UnwrapValueType(d), val, mode)
		}
	}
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
	case Array, Tuple, QBit:
		items, err := sequence(d, v)
		if err != nil {
			return err
		}
		open, closeB := byte('['), byte(']')
		if d.Kind() == Tuple {
			open, closeB = '(', ')'
		}
		out.WriteByte(open)
		for i := range items.Len() {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := appendText(out, d.item(i), items.Index(i).Interface(), nested); err != nil {
				return err
			}
		}
		out.WriteByte(closeB)
	case Variant, Dynamic:
		var typeName string
		var inner any
		if x, ok := v.(cktype.Variant); ok && d.Kind() == Variant {
			typeName, inner = x.Type(), x.Value()
		} else if x, ok := v.(cktype.Dynamic); ok && d.Kind() == Dynamic {
			typeName, inner = x.Type(), x.Value()
		}
		if typeName == "" {
			return valueError(d, v)
		}
		member, payload, err := resolveTaggedMember(d, typeName, inner)
		if err != nil {
			return err
		}
		if mode == typedSQLText {
			out.WriteString("CAST(")
			if err := appendText(out, member, payload, typedSQLText); err != nil {
				return err
			}
			out.WriteString(" AS " + d.Format() + ")")
			return nil
		}
		return appendText(out, member, payload, mode)
	case Map:
		rv := reflect.ValueOf(v)
		if rv.Kind() != reflect.Map || rv.Len() > maxCollectionItems {
			return valueError(d, v)
		}
		out.WriteByte('{')
		parts := make([]string, 0, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			var item strings.Builder
			if err := appendText(&item, d.Key(), it.Key().Interface(), nested); err != nil {
				return err
			}
			item.WriteByte(':')
			if err := appendText(&item, d.Value(), it.Value().Interface(), nested); err != nil {
				return err
			}
			parts = append(parts, item.String())
		}
		slices.Sort(parts)
		out.WriteString(strings.Join(parts, ","))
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
		if err != nil || mode != typedSQLText {
			return quoteValue(s, mode), err
		}
		tzArg := ""
		if d.Timezone() != "" {
			tzArg = ", " + sqllex.QuoteSQLString(d.Timezone())
		}
		if d.Kind() == DateTime64 {
			return fmt.Sprintf("toDateTime64(%s, %d%s)", sqllex.QuoteSQLString(s), d.Precision(), tzArg), nil
		}
		return fmt.Sprintf("toDateTime(%s%s)", sqllex.QuoteSQLString(s), tzArg), nil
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
		if err != nil || mode != typedSQLText {
			return text, err
		}
		return fmt.Sprintf("CAST(%s AS %s)", sqllex.QuoteSQLString(text), d.canonicalFormat()), nil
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
	case cktype.UUID:
		s := x.String()
		if mode == typedSQLText {
			return fmt.Sprintf("toUUID(%s)", sqllex.QuoteSQLString(s)), nil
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
	default:
		return quoteValue(fmt.Sprint(x), mode), nil
	}
}
func floatText(v float64, bits int, mode textFormat) string {
	if mode == sqlText || mode == typedSQLText {
		return sqllex.FormatFloat64SQL(v)
	}
	return strings.ToLower(strings.TrimPrefix(strconv.FormatFloat(v, 'g', -1, bits), "+"))
}
