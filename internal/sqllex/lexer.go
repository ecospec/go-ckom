package sqllex

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Match the whitespace used by ck-orm's JavaScript compactor.
func isSpace(r rune) bool {
	return r == '\uFEFF' || r != '\u0085' && unicode.IsSpace(r)
}

type tokenKind int

const (
	endOfSQL tokenKind = 256 + iota
	space
	lineComment
	blockComment
	heredoc
	word
	number
)

type token struct {
	kind         tokenKind
	text         string
	unterminated bool
}

type lexer struct {
	sql string
	pos int
}

func (l *lexer) take(kind tokenKind, size int) token {
	start := l.pos
	if size < 0 {
		l.pos = len(l.sql)
		return token{kind: kind, text: l.sql[start:], unterminated: true}
	}
	l.pos += size
	return token{kind: kind, text: l.sql[start:l.pos]}
}

var numericLiteral = regexp.MustCompile(
	`^(?:0[xX](?:[0-9a-fA-F_]+(?:\.[0-9a-fA-F_]*)?|\.[0-9a-fA-F_]+)(?:[pP][+-]?[0-9_]+)?|` +
		`0[bB][01_]+|(?:[0-9][0-9_]*(?:\.[0-9_]*)?|\.[0-9][0-9_]*)(?:[eE][+-]?[0-9_]+)?)`,
)

func numericEnd(s string) int {
	i := 0
	for i < len(s) && (isDigit(s[i]) || s[i] == '_') {
		i++
	}
	if i < len(s) && strings.ContainsRune(".eExXbB", rune(s[i])) {
		return len(numericLiteral.FindString(s))
	}
	return i
}

func (l *lexer) next() token {
	s := l.sql[l.pos:]
	if s == "" {
		return token{kind: endOfSQL}
	}
	c := s[0]
	if c <= ' ' || c >= utf8.RuneSelf {
		if trimmed := strings.TrimLeftFunc(s, isSpace); len(trimmed) < len(s) {
			return l.take(space, len(s)-len(trimmed))
		}
	}
	switch {
	case c == '#' || strings.HasPrefix(s, "--"):
		end := strings.IndexByte(s, '\n')
		if end < 0 {
			end = len(s)
		}
		return l.take(lineComment, end)
	case strings.HasPrefix(s, "/*"):
		return l.take(blockComment, blockCommentEnd(s))
	case c == '\'' || c == '"' || c == '`':
		return l.take(tokenKind(c), quoteEnd(s, c))
	case c == '$':
		if end := 1 + wordEnd(s[1:], false); end < len(s) && s[end] == '$' {
			delimiter := s[:end+1]
			closing := strings.Index(s[len(delimiter):], delimiter)
			if closing < 0 {
				return l.take(heredoc, -1)
			}
			return l.take(heredoc, closing+2*len(delimiter))
		}
	}
	if isDigit(c) || c == '.' && len(s) > 1 && isDigit(s[1]) {
		end := numericEnd(s)
		if end > 0 && (end == len(s) || !isWordByte(s[end])) {
			if c == '.' && l.pos > 0 && isWordByte(l.sql[l.pos-1]) {
				// Keep tuple field syntax such as tuple_column.1 intact.
				return l.take(word, end)
			}
			return l.take(number, end)
		}
	}
	if isWordByte(c) {
		// A dollar inside an identifier cannot start a heredoc.
		return l.take(word, wordEnd(s, isIdentifierStart(c)))
	}
	_, size := utf8.DecodeRuneInString(s)
	return l.take(tokenKind(c), size)
}

func wordEnd(s string, dollar bool) int {
	for i := range len(s) {
		if !isWordByte(s[i]) && !(dollar && s[i] == '$') {
			return i
		}
	}
	return len(s)
}

func (t token) matches(expected string) bool {
	return t.kind == word && strings.EqualFold(t.text, expected)
}

func (l *lexer) skipParens(allow func(token) bool) bool {
	for depth := 1; depth > 0; {
		t := l.nextSignificant()
		switch t.kind {
		case '(':
			depth++
		case ')':
			depth--
		case endOfSQL:
			return false
		default:
			if allow != nil && !allow(t) {
				return false
			}
		}
	}
	return true
}

func blockCommentEnd(s string) int {
	depth := 1
	for i := 2; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

func quoteEnd(s string, delimiter byte) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case delimiter:
			if i+1 >= len(s) || s[i+1] != delimiter {
				return i + 1
			}
			i++
		}
	}
	return -1
}

// ValidateSingleStatement removes trailing statement terminators and trims SQL.
// Whitespace and comments may follow a terminator, and comments are retained.
func ValidateSingleStatement(stmt string) (string, error) {
	return validateSingleStatement(stmt, false)
}

// ValidateCompiledStatement validates IR-compiled SQL while allowing its
// internal {\x00orm_param...} placeholder markers before token verification.
func ValidateCompiledStatement(stmt string) (string, error) {
	return validateSingleStatement(stmt, true)
}

func hasOnlyCompiledMarkers(stmt string) bool {
	for start := 0; ; {
		offset := strings.IndexByte(stmt[start:], 0)
		if offset < 0 {
			return true
		}
		i := start + offset
		if i == 0 || stmt[i-1] != '{' || !strings.HasPrefix(stmt[i+1:], "orm_param") {
			return false
		}
		start = i + 1
	}
}

func validateSingleStatement(stmt string, allowCompiledMarker bool) (string, error) {
	if !utf8.ValidString(stmt) || (!allowCompiledMarker && strings.ContainsRune(stmt, 0)) ||
		(allowCompiledMarker && !hasOnlyCompiledMarkers(stmt)) {
		return "", errors.New("SQL statement must be valid UTF-8 without NUL bytes")
	}
	var normalized strings.Builder
	var sawCode bool
	keepFrom := 0
	scan := lexer{sql: stmt}
	for {
		start := scan.pos
		t := scan.next()
		switch t.kind {
		case endOfSQL:
			if !sawCode {
				return "", errors.New("SQL statement is empty")
			}
			if keepFrom == 0 {
				return strings.TrimFunc(stmt, isSpace), nil
			}
			normalized.WriteString(stmt[keepFrom:])
			return strings.TrimFunc(normalized.String(), isSpace), nil
		case space:
		case lineComment:
			// Removing a terminator must not turn a preceding '-' into a comment.
			if keepFrom != 0 && start == keepFrom && strings.HasPrefix(t.text, "--") && strings.HasSuffix(normalized.String(), "-") {
				normalized.WriteByte(' ')
			}
		case blockComment:
			if t.unterminated {
				return "", errors.New("unterminated block comment in SQL statement")
			}
		case ';':
			normalized.WriteString(stmt[keepFrom:start])
			keepFrom = scan.pos
		case '\\':
			return "", errors.New("unexpected backslash in SQL statement")
		default:
			if keepFrom != 0 {
				return "", errors.New("SQL contains multiple statements")
			}
			if t.kind == '*' && strings.HasPrefix(stmt[scan.pos:], "/") && !strings.HasPrefix(stmt[scan.pos:], "/*") {
				return "", errors.New("unexpected block comment terminator in SQL statement")
			}
			if t.unterminated {
				if t.kind == heredoc {
					return "", errors.New("unterminated heredoc in SQL statement")
				}
				return "", errors.New("unterminated quoted text in SQL statement")
			}
			sawCode = true
		}
	}
}
