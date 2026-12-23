// Package sqllex provides lexical utilities for ClickHouse SQL and parameter text.
package sqllex

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

func isDigit(c byte) bool {
	return c-'0' <= '9'-'0'
}

func isIdentifierStart(c byte) bool {
	return c == '_' || (c|32)-'a' <= 'z'-'a'
}

func isWordByte(c byte) bool {
	return isIdentifierStart(c) || isDigit(c)
}

func isIdentifier(name string) bool {
	return name != "" && isIdentifierStart(name[0]) && wordEnd(name, false) == len(name)
}

// ValidateIdentifier checks the ASCII identifier grammar.
func ValidateIdentifier(name string) error {
	return ValidateIdentifierRole(name, "identifier")
}

// ValidateIdentifierRole checks the ASCII identifier grammar and labels errors
// with the role the identifier plays.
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

// ValidatePath checks each identifier in a dotted name.
func ValidatePath(path string) error {
	for part := range strings.SplitSeq(path, ".") {
		if err := ValidateIdentifier(part); err != nil {
			return err
		}
	}
	return nil
}

// FormatJSONSegments quotes each explicit JSON path segment using backticks
// when required, cleanly preserving nested paths, flat dotted OTel keys
// (e.g. "http.response.status_code"), and special characters (e.g. "@timestamp").
func FormatJSONSegments(segments []string) (string, error) {
	if len(segments) == 0 {
		return "", errors.New("JSON path requires at least one segment")
	}
	var out strings.Builder
	for i, seg := range segments {
		q, err := QuoteBacktick(seg)
		if err != nil {
			return "", fmt.Errorf("JSON path segment %d: %w", i, err)
		}
		if i > 0 {
			out.WriteByte('.')
		}
		out.WriteString(q)
	}
	return out.String(), nil
}

// ValidPlainText accepts UTF-8 text without ASCII control characters.
func ValidPlainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 127 })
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

// QuoteIdentifier strictly validates name and quotes it as a SQL identifier.
func QuoteIdentifier(name string) (string, error) {
	if err := ValidateIdentifier(name); err != nil {
		return "", err
	}
	return "`" + name + "`", nil
}

var backtickEscaper = strings.NewReplacer(`\`, `\\`, "`", "``")

// QuoteBacktick quotes a nonempty UTF-8 identifier without ASCII controls.
func QuoteBacktick(name string) (string, error) {
	if name == "" || !utf8.ValidString(name) {
		return "", errors.New("backtick identifier must be nonempty and valid UTF-8")
	}
	for i := range len(name) {
		if b := name[i]; b < 0x20 || b == 0x7f {
			return "", errors.New("backtick identifier contains an ASCII control byte")
		}
	}
	return "`" + backtickEscaper.Replace(name) + "`", nil
}

// QuoteQualified strictly validates and quotes each component of a name.
func QuoteQualified(parts ...string) (string, error) {
	if len(parts) == 0 {
		return "", errors.New("qualified name requires at least one identifier")
	}
	quoted := make([]string, len(parts))
	for i, part := range parts {
		var err error
		quoted[i], err = QuoteIdentifier(part)
		if err != nil {
			return "", err
		}
	}
	return strings.Join(quoted, "."), nil
}

// QuoteQualifiedName splits a dotted name into strictly validated components.
func QuoteQualifiedName(dotted string) (string, error) {
	return QuoteQualified(strings.Split(dotted, ".")...)
}

// ValidateJoinSeparator accepts a nonempty mix of whitespace, commas and parentheses.
func ValidateJoinSeparator(sep string) error {
	if sep != "" && strings.IndexFunc(sep, func(r rune) bool {
		return !isSpace(r) && r != ',' && r != '(' && r != ')'
	}) < 0 {
		return nil
	}
	return fmt.Errorf("invalid SQL join separator %q", sep)
}

// ValidateQueryID checks the shared ClickHouse query/session ID grammar.
func ValidateQueryID(id string) error {
	return validateID(id, "query_id")
}

// ValidateSessionID checks the shared ClickHouse query/session ID grammar.
func ValidateSessionID(id string) error {
	return validateID(id, "session_id")
}

func validateID(id, label string) error {
	if len(id) >= 1 && len(id) <= 100 {
		for i := range len(id) {
			if !isWordByte(id[i]) && id[i] != '-' {
				return fmt.Errorf("invalid %s %q", label, id)
			}
		}
		return nil
	}
	return fmt.Errorf("invalid %s length %d: want 1 to 100 bytes", label, len(id))
}

// ValidateQueryParamKey checks the parameter key grammar and length.
func ValidateQueryParamKey(key string) error {
	if len(key) > 100 || !isIdentifier(key) {
		return fmt.Errorf("invalid query parameter key %q", key)
	}
	return nil
}
