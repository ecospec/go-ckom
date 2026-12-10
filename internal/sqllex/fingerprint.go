package sqllex

import (
	"fmt"
	"hash/fnv"
	"regexp"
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
		if !scan.nextSignificant().matches(expected) {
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
	case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "CALL", "CREATE", "ALTER", "DROP", "TRUNCATE",
		"EXCHANGE", "KILL", "USE", "BACKUP", "RESTORE", "BEGIN", "COMMIT", "ROLLBACK", "UNDROP", "MOVE", "FREEZE", "UNFREEZE",
		"SET", "OPTIMIZE", "SYSTEM", "RENAME", "ATTACH", "DETACH", "GRANT", "REVOKE",
		"SHOW", "DESCRIBE", "DESC", "EXPLAIN", "EXISTS", "CHECK", "WATCH":
		return op
	case "WITH":
		for {
			t := scan.nextSignificant()
			switch t.kind {
			case endOfSQL, ';', ')':
				return "QUERY"
			case '(':
				if !scan.skipParens(nil) {
					return "QUERY"
				}
			case word:
				switch op := strings.ToUpper(t.text); op {
				case "SELECT", "INSERT", "UPDATE", "DELETE":
					return op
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
		if !scan.skipParens(isTypeArgument) {
			return 0
		}
		next = scan.nextSignificant()
	}
	if next.kind == '}' {
		return scan.pos
	}
	return 0
}

func isTypeArgument(t token) bool {
	switch t.kind {
	case word, number, '\'', '"', '`', ',', '=', '+', '-':
		return !t.unterminated
	}
	return false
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

var trailingFormat = regexp.MustCompile("(?i)(?:^|[^a-z0-9_$])(FORMAT)( +[a-z_][a-z0-9_]*| *\"[a-z_][a-z0-9_]*\"| *`[a-z_][a-z0-9_]*`)$")

// TrailingFormat reports whether stmt ends with a trailing FORMAT clause outside
// comments and string literals, returning the unquoted format name.
func TrailingFormat(stmt string) (string, bool) {
	code := RedactSQL(stmt, 0)
	match := trailingFormat.FindStringSubmatchIndex(code)
	if match == nil || !canPrecedeFormat(strings.TrimSpace(code[:match[2]])) {
		return "", false
	}
	return strings.Trim(code[match[4]:match[5]], " \"`"), true
}

// HasTrailingFormat reports whether stmt ends with a trailing FORMAT clause.
func HasTrailingFormat(stmt string) bool {
	_, ok := TrailingFormat(stmt)
	return ok
}

func canPrecedeFormat(code string) bool {
	last := lastSQLWord(code)
	switch last {
	case "", "SELECT", "DISTINCT", "FROM", "JOIN", "AS", "BY", "WHERE", "PREWHERE",
		"HAVING", "AND", "OR", "XOR", "NOT", "IN", "BETWEEN", "ON", "WHEN", "THEN", "ELSE",
		",", ".", "=", "+", "-", "/", "%", "<", ">", "|", "&", "^":
		return false
	case "ALL":
		// GROUP BY ALL / ORDER BY ALL is a complete clause, unlike SELECT ALL <col>.
		if before, _, ok := strings.CutLast(code, " "); ok && lastSQLWord(strings.TrimSpace(before)) == "BY" {
			return true
		}
		return false
	case "*":
		switch lastSQLWord(strings.TrimSpace(code[:len(code)-1])) {
		case "SELECT", "DISTINCT", "ALL", ".", ",":
			return true
		}
		return false
	default:
		return true
	}
}

func lastSQLWord(code string) string {
	if code == "" {
		return ""
	}
	tail := code[len(code)-1]
	if strings.ContainsRune(",.=+-*/%<>|&^", rune(tail)) {
		return string(tail)
	}
	if _, last, ok := strings.CutLast(code, " "); ok {
		code = last
	}
	return strings.ToUpper(code)
}
