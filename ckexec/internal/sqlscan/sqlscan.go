// Package sqlscan provides shared top-level SQL lexical scanning utilities
// for Layer 4 subpackages.
package sqlscan

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/internal/sqllex"
)

// SkipTrivia returns the leading byte length of whitespace and SQL comments in s.
func SkipTrivia(s string) int {
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r)):
			i += size
		case r == '#' || strings.HasPrefix(s[i:], "--") || strings.HasPrefix(s[i:], "/*"):
			i += OpaqueToken(s[i:])
		default:
			return i
		}
	}
	return i
}

// OpaqueToken returns the byte length of a comment, quoted literal/identifier,
// or dollar-quoted string starting at s[0], or 0 otherwise.
func OpaqueToken(s string) int {
	if len(s) == 0 {
		return 0
	}
	switch {
	case s[0] == '#', strings.HasPrefix(s, "--"):
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return i
		}
		return len(s)
	case strings.HasPrefix(s, "/*"):
		depth := 1
		for i := 2; i+1 < len(s); {
			switch s[i : i+2] {
			case "/*":
				depth++
				i += 2
			case "*/":
				depth--
				i += 2
				if depth == 0 {
					return i
				}
			default:
				i++
			}
		}
	case s[0] == '\'', s[0] == '"', s[0] == '`':
		return QuotedEnd(s)
	case s[0] == '$':
		if i := WordEnd(s, 1); i < len(s) && s[i] == '$' {
			tag := s[:i+1]
			if idx := strings.Index(s[i+1:], tag); idx >= 0 {
				return 2*len(tag) + idx
			}
		}
	}
	return 0
}

// QuotedEnd returns the byte length of the quoted token beginning at s[0].
func QuotedEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[0]:
			if i+1 == len(s) || s[i+1] != s[0] {
				return i + 1
			}
			i++
		}
	}
	return len(s)
}

// WordByte reports whether b can appear in a SQL identifier or keyword token.
func WordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || (b >= '0' && b <= '9')
}

// WordEnd scans forward from start while WordByte holds.
func WordEnd(s string, start int) int {
	end := start
	for end < len(s) && WordByte(s[end]) {
		end++
	}
	return end
}

// HasTopLevelWithTotals reports whether sqlText contains a top-level WITH TOTALS
// clause outside strings, identifiers, comments, heredocs, and parenthesized groups.
func HasTopLevelWithTotals(sqlText string) bool {
	depth := 0
	prevWord := ""
	pendingTotals := false
	for i := 0; i < len(sqlText); {
		s := sqlText[i:]
		if n := SkipTrivia(s); n != 0 {
			i += n
			continue
		}
		if n := OpaqueToken(s); n != 0 {
			if depth == 0 {
				if pendingTotals {
					return true
				}
				prevWord = ""
			}
			i += n
			continue
		}
		b := s[0]
		if b == '(' {
			if depth == 0 && pendingTotals {
				return true
			}
			depth++
			prevWord = ""
			i++
			continue
		}
		if b == ')' {
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				prevWord = ""
			}
			i++
			continue
		}
		if WordByte(b) {
			end := WordEnd(s, 1)
			w := s[:end]
			if depth == 0 {
				if pendingTotals {
					if !strings.EqualFold(w, "AS") {
						return true
					}
					pendingTotals = false
					prevWord = ""
					i += end
					continue
				}
				if strings.EqualFold(w, "TOTALS") && strings.EqualFold(prevWord, "WITH") {
					pendingTotals = true
				} else {
					prevWord = w
				}
			}
			i += end
			continue
		}
		if depth == 0 {
			if pendingTotals {
				return true
			}
			prevWord = ""
		}
		i++
	}
	return pendingTotals
}

// StripNativeInsertFormat strips a trailing FORMAT Native clause from stmt.
func StripNativeInsertFormat(stmt string) string {
	clean, err := sqllex.ValidateSingleStatement(stmt)
	if err != nil {
		return strings.TrimSuffix(stmt, " FORMAT Native")
	}
	fmtName, ok := sqllex.TrailingFormat(clean)
	if !ok || !strings.EqualFold(fmtName, "Native") {
		return stmt
	}
	depth := 0
	lastFormatStart := -1
	for i := 0; i < len(clean); {
		s := clean[i:]
		if n := SkipTrivia(s); n != 0 {
			i += n
			continue
		}
		if n := OpaqueToken(s); n != 0 {
			i += n
			continue
		}
		switch s[0] {
		case '(':
			depth++
			i++
		case ')':
			if depth > 0 {
				depth--
			}
			i++
		default:
			if WordByte(s[0]) {
				end := WordEnd(s, 1)
				if depth == 0 && strings.EqualFold(s[:end], "FORMAT") {
					lastFormatStart = i
				}
				i += end
			} else {
				i++
			}
		}
	}
	if lastFormatStart >= 0 {
		return strings.TrimSpace(clean[:lastFormatStart])
	}
	return stmt
}
