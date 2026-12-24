// Package sqllex provides lexical utilities for ClickHouse SQL and parameter text.
package sqllex

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const HTTPEscapedTextNull = `\N`

var (
	sqlStringEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\x00", `\0`, "\b", `\b`, "\f", `\f`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\v", `\v`)
	httpEscaper      = strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\x00", `\0`)
	fieldDumpEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\0`)
	backtickEscaper  = strings.NewReplacer(`\`, `\\`, "`", "``")
)

func EscapeSQLSingleQuoted(s string) string {
	for i := range len(s) {
		if b := s[i]; b == '\\' || b == '\'' || b == 0 || (b >= '\b' && b <= '\r') {
			return sqlStringEscaper.Replace(s)
		}
	}
	return s
}
func QuoteSQLString(s string) string { return "'" + EscapeSQLSingleQuoted(s) + "'" }
func EscapeHTTPEscapedText(s string) string {
	for i := range len(s) {
		if b := s[i]; b == '\\' || b == '\t' || b == '\n' || b == '\r' || b == 0 {
			return httpEscaper.Replace(s)
		}
	}
	return s
}
func QuoteNativeFieldDump(s string) string {
	for i := range len(s) {
		if b := s[i]; b == '\\' || b == '\'' || b == '\n' || b == '\r' || b == '\t' || b == 0 {
			return "'" + fieldDumpEscaper.Replace(s) + "'"
		}
	}
	return "'" + s + "'"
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
func FormatFloat64SQL(x float64) string { var b [32]byte; return string(appendFloatSQL(b[:0], x, 'g')) }
func FormatFloat32SQL(x float32) string {
	var b [64]byte
	return string(appendFloatSQL(b[:0], float64(x), 'f'))
}
func ValidateIdentifier(name string) error { return ValidateIdentifierRole(name, "identifier") }
func ValidateIdentifierRole(name, role string) error {
	if isIdentifier(name) {
		return nil
	}
	return fmt.Errorf("invalid %s %q", role, name)
}
func WriteQuotedIdentifier(b *strings.Builder, name string) error {
	if err := ValidateIdentifier(name); err != nil {
		return err
	}
	b.WriteByte('`')
	b.WriteString(name)
	b.WriteByte('`')
	return nil
}
func ValidateBacktick(name string) error {
	if name == "" || !utf8.ValidString(name) {
		return errors.New("invalid backtick identifier")
	}
	for i := range len(name) {
		if name[i] < 0x20 || name[i] == 0x7f {
			return errors.New("invalid backtick identifier")
		}
	}
	return nil
}
func WriteQuotedBacktick(b *strings.Builder, name string) error {
	if err := ValidateBacktick(name); err != nil {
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
func QuoteBacktick(name string) (string, error) {
	var b strings.Builder
	err := WriteQuotedBacktick(&b, name)
	return b.String(), err
}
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
func ReservedSettingKey(key string) bool {
	switch key {
	case "query", "query_id", "database", "session_id", "session_timeout", "session_check", "role", "default_format", "user", "username", "password":
		return true
	}
	return strings.HasPrefix(key, "param_")
}
func ValidateQueryID(id string) error   { return validateID(id, "query_id") }
func ValidateSessionID(id string) error { return validateID(id, "session_id") }
func validateID(id, label string) error {
	if len(id) < 1 || len(id) > 100 {
		return fmt.Errorf("invalid %s %q", label, id)
	}
	for i := range len(id) {
		if !WordByte(id[i]) && id[i] != '-' {
			return fmt.Errorf("invalid %s %q", label, id)
		}
	}
	return nil
}
