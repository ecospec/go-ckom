// Package sqllex provides lexical utilities for ClickHouse SQL and parameter text.
package sqllex

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

// HTTPEscapedTextNull is the whole-field NULL sentinel for parameter text.
const HTTPEscapedTextNull = `\N`

var (
	sqlStringEscaper = strings.NewReplacer(
		`\`, `\\`, `'`, `\'`, "\x00", `\0`, "\b", `\b`, "\f", `\f`,
		"\n", `\n`, "\r", `\r`, "\t", `\t`, "\v", `\v`,
	)
	httpEscaper      = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\x00", `\0`)
	fieldDumpEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\0`)
	backtickEscaper  = strings.NewReplacer(`\`, `\\`, "`", "``")
)

func needsSQLEscape(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '\\', '\'', 0, '\b', '\f', '\n', '\r', '\t', '\v':
			return true
		}
	}
	return false
}

func needsHTTPEscape(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '\\', '\t', '\n', '\r', 0:
			return true
		}
	}
	return false
}

func needsFieldDumpEscape(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '\\', '\'', '\n', '\r', '\t', 0:
			return true
		}
	}
	return false
}

// EscapeSQLSingleQuoted escapes a single-quoted SQL literal body.
func EscapeSQLSingleQuoted(s string) string {
	if !needsSQLEscape(s) {
		return s
	}
	return sqlStringEscaper.Replace(s)
}

// QuoteSQLString returns a complete single-quoted SQL string literal.
func QuoteSQLString(s string) string { return "'" + EscapeSQLSingleQuoted(s) + "'" }

// EscapeHTTPEscapedText encodes a non-null string parameter as TSV-escaped text.
func EscapeHTTPEscapedText(s string) string {
	if !needsHTTPEscape(s) {
		return s
	}
	return httpEscaper.Replace(s)
}

// QuoteNativeFieldDump wraps parameter text in a FieldDump-quoted literal.
func QuoteNativeFieldDump(s string) string {
	if !needsFieldDumpEscape(s) {
		return "'" + s + "'"
	}
	return "'" + fieldDumpEscaper.Replace(s) + "'"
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
	if !bytes.ContainsAny(dst[start:], ".eE") {
		dst = append(dst, ".0"...)
	}
	return dst
}

// FormatFloat64SQL returns a ClickHouse Float64 literal.
func FormatFloat64SQL(x float64) string {
	var buf [32]byte
	return string(appendFloatSQL(buf[:0], x, 'g'))
}

// FormatFloat32SQL returns a ClickHouse Float32 literal using fixed-point notation.
func FormatFloat32SQL(x float32) string {
	var buf [64]byte
	return string(appendFloatSQL(buf[:0], float64(x), 'f'))
}

// SettingText formats a scalar setting before transport validation or SQL quoting.
func SettingText(value any, finiteOnly bool) (string, bool) {
	switch x := value.(type) {
	case string:
		return x, true
	case bool:
		if x {
			return "1", true
		}
		return "0", true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case uint64:
		return strconv.FormatUint(x, 10), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), !finiteOnly || (!math.IsNaN(x) && !math.IsInf(x, 0))
	}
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
		return strconv.FormatFloat(f, 'g', -1, v.Type().Bits()), !finiteOnly || (!math.IsNaN(f) && !math.IsInf(f, 0))
	}
	return "", false
}

// ValidateIdentifier checks the ASCII identifier grammar.
func ValidateIdentifier(name string) error { return ValidateIdentifierRole(name, "identifier") }

// ValidateIdentifierRole checks the ASCII identifier grammar and labels errors with role.
func ValidateIdentifierRole(name, role string) error {
	if isIdentifier(name) {
		return nil
	}
	switch role {
	case "", "identifier":
		return fmt.Errorf("invalid SQL identifier %q", name)
	case "nested column", "function", "aggregate function", "simple aggregate function":
		return fmt.Errorf("invalid %s name %q", role, name)
	default:
		return fmt.Errorf("invalid %s identifier %q", role, name)
	}
}

// WriteQuotedIdentifier validates and writes a backtick-quoted SQL identifier to b.
func WriteQuotedIdentifier(b *strings.Builder, name string) error {
	if err := ValidateIdentifier(name); err != nil {
		return err
	}
	b.WriteByte('`')
	b.WriteString(name)
	b.WriteByte('`')
	return nil
}

// QuoteIdentifier strictly validates name and quotes it as a SQL identifier.
func QuoteIdentifier(name string) (string, error) {
	if err := ValidateIdentifier(name); err != nil {
		return "", err
	}
	return "`" + name + "`", nil
}

// ValidateBacktick validates a nonempty UTF-8 identifier without ASCII controls.
func ValidateBacktick(name string) error { return validateBacktickName(name) }

func validateBacktickName(name string) error {
	if name == "" || !utf8.ValidString(name) {
		return errors.New("backtick identifier must be nonempty and valid UTF-8")
	}
	for i := range len(name) {
		if b := name[i]; b < 0x20 || b == 0x7f {
			return errors.New("backtick identifier contains an ASCII control byte")
		}
	}
	return nil
}

// WriteQuotedBacktick validates and writes a backtick-quoted UTF-8 identifier to b.
func WriteQuotedBacktick(b *strings.Builder, name string) error {
	if err := validateBacktickName(name); err != nil {
		return err
	}
	b.WriteByte('`')
	if strings.IndexByte(name, '\\') < 0 && strings.IndexByte(name, '`') < 0 {
		b.WriteString(name)
	} else {
		_, _ = backtickEscaper.WriteString(b, name)
	}
	b.WriteByte('`')
	return nil
}

// QuoteBacktick quotes a nonempty UTF-8 identifier without ASCII controls.
func QuoteBacktick(name string) (string, error) {
	if err := validateBacktickName(name); err != nil {
		return "", err
	}
	if strings.IndexByte(name, '\\') < 0 && strings.IndexByte(name, '`') < 0 {
		return "`" + name + "`", nil
	}
	return "`" + backtickEscaper.Replace(name) + "`", nil
}

// FormatJSONSegments quotes each explicit JSON path segment using backticks.
func FormatJSONSegments(segments []string) (string, error) {
	if len(segments) == 0 {
		return "", errors.New("JSON path requires at least one segment")
	}
	var out strings.Builder
	for i, seg := range segments {
		if i > 0 {
			out.WriteByte('.')
		}
		if err := WriteQuotedBacktick(&out, seg); err != nil {
			return "", fmt.Errorf("JSON path segment %d: %w", i, err)
		}
	}
	return out.String(), nil
}

// QuoteQualifiedName splits a dotted name into strictly validated components.
func QuoteQualifiedName(dotted string) (string, error) {
	if dotted == "" {
		return "", ValidateIdentifier("")
	}
	if strings.IndexByte(dotted, '.') < 0 {
		return QuoteIdentifier(dotted)
	}
	var b strings.Builder
	b.Grow(len(dotted) + 4)
	for i, part := range strings.Split(dotted, ".") {
		if i > 0 {
			b.WriteByte('.')
		}
		if err := WriteQuotedIdentifier(&b, part); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// ValidPlainText accepts UTF-8 text without ASCII control characters.
func ValidPlainText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for i := range len(s) {
		if s[i] < ' ' || s[i] == 127 {
			return false
		}
	}
	return true
}

// ReservedSettingKey reports whether a lowercase key is reserved for request metadata.
func ReservedSettingKey(key string) bool {
	switch key {
	case "query", "query_id", "database", "session_id", "session_timeout", "session_check",
		"role", "default_format", "user", "username", "password":
		return true
	}
	return strings.HasPrefix(key, "param_")
}

// ValidateQueryID checks the shared ClickHouse query_id grammar.
func ValidateQueryID(id string) error { return validateID(id, "query_id") }

// ValidateSessionID checks the shared ClickHouse session_id grammar.
func ValidateSessionID(id string) error { return validateID(id, "session_id") }

func validateID(id, label string) error {
	if len(id) < 1 || len(id) > 100 {
		return fmt.Errorf("invalid %s length %d: want 1 to 100 bytes", label, len(id))
	}
	for i := range len(id) {
		if !WordByte(id[i]) && id[i] != '-' {
			return fmt.Errorf("invalid %s %q", label, id)
		}
	}
	return nil
}

// ValidateQueryParamKey checks the parameter key grammar and length.
func ValidateQueryParamKey(key string) error {
	if len(key) > 100 || !isIdentifier(key) {
		return fmt.Errorf("invalid query parameter key %q", key)
	}
	return nil
}
