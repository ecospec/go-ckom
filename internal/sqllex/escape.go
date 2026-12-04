package sqllex

import (
	"bytes"
	"math"
	"reflect"
	"strconv"
	"strings"
)

var (
	sqlStringEscaper = strings.NewReplacer(
		`\`, `\\`, `'`, `\'`, "\x00", `\0`, "\b", `\b`, "\f", `\f`,
		"\n", `\n`, "\r", `\r`, "\t", `\t`, "\v", `\v`,
	)
	likeEscaper      = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	httpEscaper      = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\x00", `\0`)
	fieldDumpEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\0`)
)

// EscapeSQLSingleQuoted escapes a single-quoted SQL literal body.
func EscapeSQLSingleQuoted(s string) string { return EscapeSQLString(s) }

// QuoteSQLSingleQuoted escapes and wraps a literal in single quotes.
func QuoteSQLSingleQuoted(s string) string { return "'" + EscapeSQLSingleQuoted(s) + "'" }

// EscapeSQLString escapes a SQL string body, including control characters.
func EscapeSQLString(s string) string { return sqlStringEscaper.Replace(s) }

// QuoteSQLString returns a complete SQL string literal.
func QuoteSQLString(s string) string { return "'" + EscapeSQLString(s) + "'" }

// EscapeLike escapes the SQL LIKE wildcards and the escape character.
func EscapeLike(s string) string { return likeEscaper.Replace(s) }

// LikeContainsPattern matches values containing the literal text s.
func LikeContainsPattern(s string) string { return "%" + EscapeLike(s) + "%" }

// LikeStartsWithPattern matches values starting with the literal text s.
func LikeStartsWithPattern(s string) string { return EscapeLike(s) + "%" }

// LikeEndsWithPattern matches values ending with the literal text s.
func LikeEndsWithPattern(s string) string { return "%" + EscapeLike(s) }

// HTTPEscapedTextNull is the whole-field NULL sentinel for parameter text.
const HTTPEscapedTextNull = `\N`

// EscapeHTTPEscapedText encodes a non-null string parameter as escaped text.
func EscapeHTTPEscapedText(s string) string { return httpEscaper.Replace(s) }

// EscapeNativeFieldDump adds the outer Field dump escapes to parameter text.
func EscapeNativeFieldDump(s string) string { return fieldDumpEscaper.Replace(s) }

// QuoteNativeFieldDump wraps parameter text in a quoted Field dump.
func QuoteNativeFieldDump(s string) string { return "'" + EscapeNativeFieldDump(s) + "'" }

// AppendFloat64SQL appends a ClickHouse floating-point literal to dst.
func AppendFloat64SQL(dst []byte, x float64) []byte {
	return appendFloatSQL(dst, x, 'g')
}

func appendFloatSQL(dst []byte, x float64, format byte) []byte {
	switch {
	case math.IsNaN(x):
		return append(dst, "nan"...)
	case math.IsInf(x, 1):
		return append(dst, "inf"...)
	case math.IsInf(x, -1):
		return append(dst, "-inf"...)
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, x, format, -1, 64)
	if bytes.IndexAny(dst[start:], ".eE") < 0 {
		dst = append(dst, ".0"...)
	}
	return dst
}

// FormatFloat64SQL returns a ClickHouse floating-point literal.
func FormatFloat64SQL(x float64) string { return string(AppendFloat64SQL(nil, x)) }

// FormatFloat32SQL uses fixed-point notation because the Values reader can
// round the mantissa to Float32 before applying a decimal exponent.
func FormatFloat32SQL(x float32) string { return string(appendFloatSQL(nil, float64(x), 'f')) }

// SettingText formats a scalar setting before transport validation or SQL quoting.
func SettingText(value any, finiteOnly bool) (string, bool) {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		return v.String(), true
	case reflect.Bool:
		if v.Bool() {
			return "1", true
		}
		return "0", true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), true
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		return strconv.FormatFloat(f, 'g', -1, v.Type().Bits()), !finiteOnly || !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return "", false
}
