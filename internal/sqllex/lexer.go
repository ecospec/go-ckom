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

func (l *lexer) next() token {
	s := l.sql[l.pos:]
	if s == "" {
		return token{kind: endOfSQL}
	}
	if trimmed := strings.TrimLeftFunc(s, isSpace); len(trimmed) < len(s) {
		return l.take(space, len(s)-len(trimmed))
	}
	c := s[0]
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
		end := 1
		for end < len(s) && isWordByte(s[end]) {
			end++
		}
		if end < len(s) && s[end] == '$' {
			delimiter := s[:end+1]
			closing := strings.Index(s[len(delimiter):], delimiter)
			if closing < 0 {
				return l.take(heredoc, -1)
			}
			return l.take(heredoc, closing+2*len(delimiter))
		}
	}
	if isDigit(c) || c == '.' && len(s) > 1 && isDigit(s[1]) {
		end := len(numericLiteral.FindString(s))
		if end > 0 && (end == len(s) || !isWordByte(s[end])) {
			if c == '.' && l.pos > 0 && isWordByte(l.sql[l.pos-1]) {
				// Keep tuple field syntax such as tuple_column.1 intact.
				return l.take(word, end)
			}
			return l.take(number, end)
		}
	}
	if identifier := isIdentifierStart(c); identifier || isDigit(c) {
		// A dollar inside an identifier cannot start a heredoc. A completed
		// heredoc ends its token, allowing another one to start immediately.
		end := 1
		for end < len(s) && (isWordByte(s[end]) || identifier && s[end] == '$') {
			end++
		}
		return l.take(word, end)
	}
	_, size := utf8.DecodeRuneInString(s)
	return l.take(tokenKind(c), size)
}

func blockCommentEnd(s string) int {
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
	for i := range len(stmt) {
		if stmt[i] == 0 {
			if i == 0 || stmt[i-1] != '{' || !strings.HasPrefix(stmt[i+1:], "orm_param") {
				return false
			}
		}
	}
	return true
}

func validateSingleStatement(stmt string, allowCompiledMarker bool) (string, error) {
	if !utf8.ValidString(stmt) || (!allowCompiledMarker && strings.ContainsRune(stmt, 0)) ||
		(allowCompiledMarker && !hasOnlyCompiledMarkers(stmt)) {
		return "", errors.New("SQL statement must be valid UTF-8 without NUL bytes")
	}
	var normalized strings.Builder
	var sawCode, sawSemicolon bool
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
			if !sawSemicolon {
				return strings.TrimFunc(stmt, isSpace), nil
			}
			normalized.WriteString(stmt[keepFrom:])
			return strings.TrimFunc(normalized.String(), isSpace), nil
		case space:
		case lineComment:
			// Removing a terminator must not turn a preceding '-' into a comment.
			if sawSemicolon && start == keepFrom && strings.HasPrefix(t.text, "--") && strings.HasSuffix(normalized.String(), "-") {
				normalized.WriteByte(' ')
			}
		case blockComment:
			if t.unterminated {
				return "", errors.New("unterminated block comment in SQL statement")
			}
		case ';':
			sawSemicolon = true
			normalized.WriteString(stmt[keepFrom:start])
			keepFrom = scan.pos
		case '\\':
			return "", errors.New("unexpected backslash in SQL statement")
		default:
			if sawSemicolon {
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
