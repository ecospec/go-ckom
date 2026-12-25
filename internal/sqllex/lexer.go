package sqllex

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

func isSpace(r rune) bool           { return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r)) }
func isDigit(c byte) bool           { return c-'0' <= 9 }
func isIdentifierStart(c byte) bool { return c == '_' || (c|32)-'a' <= 25 }
func WordByte(b byte) bool          { return isIdentifierStart(b) || isDigit(b) }
func WordEnd(s string, i int) int {
	for i < len(s) && WordByte(s[i]) {
		i++
	}
	return i
}
func isIdentifier(name string) bool {
	return name != "" && isIdentifierStart(name[0]) && WordEnd(name, 1) == len(name)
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
		return token{kind, l.sql[start:], true}
	}
	l.pos += size
	return token{kind, l.sql[start:l.pos], false}
}

func scanOpaque(s string) (tokenKind, int) {
	if len(s) == 0 {
		return 0, 0
	}
	switch c := s[0]; {
	case c == '#' || (c == '-' && len(s) > 1 && s[1] == '-'):
		if end := strings.IndexByte(s, '\n'); end >= 0 {
			return lineComment, end
		}
		return lineComment, len(s)
	case c == '/' && len(s) > 1 && s[1] == '*':
		for depth, i := 1, 2; i < len(s); {
			j := strings.IndexByte(s[i:], '*')
			if j < 0 {
				return blockComment, -1
			}
			pos := i + j
			if pos > i && s[pos-1] == '/' {
				depth, i = depth+1, pos+1
			} else if pos+1 < len(s) && s[pos+1] == '/' {
				if depth--; depth == 0 {
					return blockComment, pos + 2
				}
				i = pos + 2
			} else {
				i = pos + 1
			}
		}
		return blockComment, -1
	case c == '\'' || c == '"' || c == '`':
		for i := 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case c:
				if i+1 >= len(s) || s[i+1] != c {
					return tokenKind(c), i + 1
				}
				i++
			}
		}
		return tokenKind(c), -1
	case c == '$':
		if end := WordEnd(s, 1); end < len(s) && s[end] == '$' {
			delim := s[:end+1]
			if closing := strings.Index(s[len(delim):], delim); closing >= 0 {
				return heredoc, closing + 2*len(delim)
			}
			return heredoc, -1
		}
	}
	return 0, 0
}

func QuotedEnd(s string) int {
	if _, n := scanOpaque(s); n >= 0 {
		return n
	}
	return len(s)
}
func OpaqueToken(s string) int {
	k, n := scanOpaque(s)
	if k == 0 {
		return 0
	}
	if n < 0 && (k == '\'' || k == '"' || k == '`') {
		return len(s)
	}
	return max(n, 0)
}

func (l *lexer) next() token {
	s := l.sql[l.pos:]
	if s == "" {
		return token{kind: endOfSQL}
	}
	c := s[0]
	if c == ' ' || (c >= '\t' && c <= '\r') || c >= utf8.RuneSelf {
		if trimmed := strings.TrimLeftFunc(s, isSpace); len(trimmed) < len(s) {
			return l.take(space, len(s)-len(trimmed))
		}
	}
	if k, n := scanOpaque(s); k != 0 {
		return l.take(k, n)
	}
	if isDigit(c) || (c == '.' && len(s) > 1 && isDigit(s[1])) {
		i := 1
		for i < len(s) && (WordByte(s[i]) || s[i] == '.' || ((s[i] == '+' || s[i] == '-') && ((s[i-1]|32) == 'e' || (s[i-1]|32) == 'p'))) {
			i++
		}
		if c == '.' && l.pos > 0 && WordByte(l.sql[l.pos-1]) {
			return l.take(word, i)
		}
		return l.take(number, i)
	}
	if WordByte(c) {
		allowDollar, i := isIdentifierStart(c), 1
		for i < len(s) && (WordByte(s[i]) || (allowDollar && s[i] == '$')) {
			i++
		}
		return l.take(word, i)
	}
	if c < utf8.RuneSelf {
		return l.take(tokenKind(c), 1)
	}
	_, size := utf8.DecodeRuneInString(s)
	return l.take(tokenKind(c), size)
}

func ValidateSingleStatement(stmt string) (string, error) {
	if !utf8.ValidString(stmt) || strings.IndexByte(stmt, 0) >= 0 {
		return "", errors.New("SQL statement must be valid UTF-8 without NUL bytes")
	}
	var normalized strings.Builder
	sawCode, keepFrom, scan := false, 0, lexer{sql: stmt}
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
				return "", errors.New("unterminated quoted text or heredoc in SQL statement")
			}
			sawCode = true
		}
	}
}

func CompactStatement(stmt string) string {
	return strings.Join(strings.FieldsFunc(stmt, isSpace), " ")
}

func peekCodeToken(l lexer) (token, lexer) {
	for {
		t := l.next()
		if t.kind == space || t.kind == lineComment || t.kind == blockComment {
			continue
		}
		return t, l
	}
}

// MergeSettingsClause merges pre-formatted "key = val" pairs into a validated
// single ClickHouse SQL statement at its grammatically valid SETTINGS position:
// extending an existing top-level SETTINGS list when present, placing SETTINGS
// before top-level VALUES (on INSERT) or FORMAT, and skipping transaction
// control statements (BEGIN / COMMIT / ROLLBACK).
func MergeSettingsClause(stmt string, pairs []string) (string, error) {
	clean, err := ValidateSingleStatement(stmt)
	if err != nil || len(pairs) == 0 {
		return clean, err
	}
	var (
		scan        = lexer{sql: clean}
		parenDepth  int
		firstWord   string
		prevKind    tokenKind
		prevWord    string
		hasSettings bool
		lastCodeEnd int
	)
loop:
	for {
		t := scan.next()
		switch t.kind {
		case endOfSQL:
			break loop
		case space, lineComment, blockComment:
			continue
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case word:
			if parenDepth == 0 {
				uw := strings.ToUpper(t.text)
				if firstWord == "" {
					firstWord = uw
					if uw == "BEGIN" || uw == "COMMIT" || uw == "ROLLBACK" {
						return clean, nil
					}
				}
				switch {
				case uw == "SETTINGS":
					if t1, l1 := peekCodeToken(scan); t1.kind == word {
						if t2, _ := peekCodeToken(l1); t2.kind == '=' {
							hasSettings = true
						}
					}
				case uw == "VALUES" && firstWord == "INSERT" && prevKind != ',' && prevWord != "AS":
					break loop
				case uw == "FORMAT" && prevKind != ',' && prevWord != "SELECT" && prevWord != "AS":
					if t1, l1 := peekCodeToken(scan); t1.kind == word {
						if t2, _ := peekCodeToken(l1); t2.kind == endOfSQL {
							break loop
						}
					}
				}
				prevWord = uw
			}
		}
		if t.kind != word {
			prevWord = ""
		}
		prevKind = t.kind
		lastCodeEnd = scan.pos
	}
	if lastCodeEnd == 0 {
		return clean, nil
	}
	prefix := " SETTINGS "
	if hasSettings {
		prefix = ", "
	}
	merged := clean[:lastCodeEnd] + prefix + strings.Join(pairs, ", ") + clean[lastCodeEnd:]
	return ValidateSingleStatement(merged)
}

// RewriteNamedSlotsToQMark replaces unquoted ClickHouse {name:Type} parameter
// placeholders matched by hasParam with '?' positional markers in lexical order.
func RewriteNamedSlotsToQMark(stmt string, hasParam func(name string) bool) (string, []string, bool, error) {
	clean, err := ValidateSingleStatement(stmt)
	if err != nil {
		return "", nil, false, err
	}
	var (
		b         strings.Builder
		slotNames []string
		scan      = lexer{sql: clean}
		last      int
		changed   bool
	)
	for {
		start := scan.pos
		t := scan.next()
		if t.kind == endOfSQL {
			break
		}
		if t.kind != '{' {
			continue
		}
		end := strings.IndexByte(clean[start+1:], '}')
		if end <= 0 {
			continue
		}
		slot := clean[start+1 : start+1+end]
		name, _, hasColon := strings.Cut(slot, ":")
		if !hasColon {
			continue
		}
		name = strings.TrimSpace(name)
		if hasParam == nil || !hasParam(name) {
			continue
		}
		b.WriteString(clean[last:start])
		b.WriteByte('?')
		slotNames = append(slotNames, name)
		scan.pos = start + 1 + end + 1
		last = scan.pos
		changed = true
	}
	if !changed {
		return clean, nil, false, nil
	}
	b.WriteString(clean[last:])
	return b.String(), slotNames, true, nil
}
