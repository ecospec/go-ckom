package sqllex

import (
	"fmt"
	"hash/fnv"
	"strings"
	"unicode/utf8"
)

// CompactStatement collapses whitespace runs and trims the statement.
func CompactStatement(stmt string) string {
	return strings.Join(strings.FieldsFunc(stmt, isSpace), " ")
}

func (l *lexer) nextSignificant() token {
	for {
		t := l.next()
		if t.kind != space && t.kind != lineComment && t.kind != blockComment {
			return t
		}
	}
}

// StripLeadingComments removes whitespace and comments before the first SQL token.
func StripLeadingComments(stmt string) string {
	scan := lexer{sql: stmt}
	first := scan.nextSignificant()
	return stmt[scan.pos-len(first.text):]
}

// HasLeadingWords matches the first SQL word tokens, ignoring whitespace, comments and case.
func HasLeadingWords(stmt string, words ...string) bool {
	scan := lexer{sql: stmt}
	for _, expected := range words {
		actual := scan.nextSignificant()
		if actual.kind != word || !strings.EqualFold(actual.text, expected) {
			return false
		}
	}
	return true
}

// ClassifyOperation returns a known leading SQL operation or QUERY.
func ClassifyOperation(stmt string) string {
	scan := lexer{sql: stmt}
	first := scan.nextSignificant()
	if first.kind != word {
		return "QUERY"
	}
	switch op := strings.ToUpper(first.text); op {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "CALL", "CREATE", "ALTER", "DROP", "TRUNCATE":
		return op
	case "WITH":
		depth := 0
		for {
			t := scan.nextSignificant()
			switch t.kind {
			case endOfSQL:
				return "QUERY"
			case ';':
				if depth == 0 {
					return "QUERY"
				}
			case '(':
				depth++
			case ')':
				if depth == 0 {
					return "QUERY"
				}
				depth--
			case word:
				if depth == 0 {
					switch op := strings.ToUpper(t.text); op {
					case "SELECT", "INSERT", "UPDATE", "DELETE":
						return op
					}
				}
			}
		}
	}
	return "QUERY"
}

func fnvHex(s string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return fmt.Sprintf("%08x", h.Sum32())
}

// StatementHash returns the eight-digit FNV-1a hash of the compact statement.
func StatementHash(stmt string) string {
	return fnvHex(CompactStatement(stmt))
}

// paramEnd locates a complete {key:Type} placeholder so that numeric type
// arguments stay visible. String literals within type arguments are still redacted.
func paramEnd(scan lexer) int {
	key := scan.nextSignificant()
	if key.kind != word || ValidateQueryParamKey(key.text) != nil || scan.nextSignificant().kind != ':' {
		return 0
	}
	if typ := scan.nextSignificant(); typ.kind != word || !isIdentifier(typ.text) {
		return 0
	}
	next := scan.nextSignificant()
	if next.kind == '(' {
		depth := 1
		for depth > 0 {
			t := scan.nextSignificant()
			if t.unterminated {
				return 0
			}
			switch t.kind {
			case '(':
				depth++
			case ')':
				depth--
			case word, number, '\'', '"', '`', ',', '=', '+', '-':
			default:
				return 0
			}
		}
		next = scan.nextSignificant()
	}
	if next.kind == '}' {
		return scan.pos
	}
	return 0
}

// RedactSQL removes comments and masks single-quoted, heredoc and numeric
// literals. A positive maxLen bounds the result in bytes at a UTF-8 boundary.
func RedactSQL(stmt string, maxLen int) string {
	var out strings.Builder
	var pendingSpace bool
	placeholderEnd := 0
	scan := lexer{sql: stmt}
	for {
		t := scan.next()
		text := t.text
		switch t.kind {
		case endOfSQL:
			return out.String()
		case space, lineComment, blockComment:
			pendingSpace = out.Len() > 0
			continue
		case '\'', heredoc:
			text = "?"
		case '"', '`':
			if t.unterminated {
				text = "?"
			}
		case number:
			if scan.pos > placeholderEnd {
				text = "?"
			}
		case '{':
			placeholderEnd = paramEnd(scan)
		}
		if pendingSpace {
			out.WriteByte(' ')
			pendingSpace = false
		}
		if maxLen > 0 && len(text) >= maxLen-out.Len() {
			end := maxLen - out.Len()
			for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
				end--
			}
			out.WriteString(text[:end])
			return strings.TrimRightFunc(out.String(), isSpace)
		}
		out.WriteString(text)
	}
}

// StructuralFingerprint returns redacted SQL capped at 4096 bytes.
func StructuralFingerprint(stmt string) string {
	return RedactSQL(stmt, 4096)
}

// StructuralFingerprintHash hashes the bounded, redacted SQL with FNV-1a.
func StructuralFingerprintHash(stmt string) string {
	return fnvHex(StructuralFingerprint(stmt))
}
