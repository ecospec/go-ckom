package sqllex

import (
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func isSpace(r rune) bool { return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r)) }
func isASCIISpace(b byte) bool {
	return b == ' ' || (b >= '\t' && b <= '\r')
}
func isDigit(c byte) bool           { return c-'0' <= '9'-'0' }
func isHex(c byte) bool             { return isDigit(c) || (c|32)-'a' <= 'f'-'a' }
func isIdentifierStart(c byte) bool { return c == '_' || (c|32)-'a' <= 'z'-'a' }

// WordByte reports whether b can appear in an ASCII SQL identifier or keyword.
func WordByte(b byte) bool { return isIdentifierStart(b) || isDigit(b) }

// WordEnd scans forward from start while WordByte holds.
func WordEnd(s string, start int) int {
	for start < len(s) && WordByte(s[start]) {
		start++
	}
	return start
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
	start        int
	unterminated bool
}

func (t token) matches(expected string) bool {
	return t.kind == word && strings.EqualFold(t.text, expected)
}

type lexer struct {
	sql string
	pos int
}

func (l *lexer) take(kind tokenKind, size int) token {
	start := l.pos
	if size < 0 {
		l.pos = len(l.sql)
		return token{kind: kind, text: l.sql[start:], start: start, unterminated: true}
	}
	l.pos += size
	return token{kind: kind, text: l.sql[start:l.pos], start: start}
}

func numericEnd(s string) int {
	n := len(s)
	if n == 0 {
		return 0
	}
	if n >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		i := 2
		intStart := i
		for i < n && (isHex(s[i]) || s[i] == '_') {
			i++
		}
		hasInt := i > intStart
		hasFrac := false
		if i < n && s[i] == '.' {
			j := i + 1
			for j < n && (isHex(s[j]) || s[j] == '_') {
				j++
			}
			if hasInt || j > i+1 {
				hasFrac = j > i+1
				i = j
			}
		}
		if !hasInt && !hasFrac {
			return 1
		}
		if i < n && (s[i] == 'p' || s[i] == 'P') {
			j := i + 1
			if j < n && (s[j] == '+' || s[j] == '-') {
				j++
			}
			expStart := j
			for j < n && (isDigit(s[j]) || s[j] == '_') {
				j++
			}
			if j > expStart {
				i = j
			}
		}
		return i
	}
	if n >= 2 && s[0] == '0' && (s[1] == 'b' || s[1] == 'B') {
		i := 2
		for i < n && (s[i] == '0' || s[i] == '1' || s[i] == '_') {
			i++
		}
		if i > 2 {
			return i
		}
		return 1
	}
	i := 0
	if s[0] == '.' {
		if n < 2 || !isDigit(s[1]) {
			return 0
		}
		i = 2
		for i < n && (isDigit(s[i]) || s[i] == '_') {
			i++
		}
	} else {
		if !isDigit(s[0]) {
			return 0
		}
		i = 1
		for i < n && (isDigit(s[i]) || s[i] == '_') {
			i++
		}
		if i < n && s[i] == '.' {
			i++
			for i < n && (isDigit(s[i]) || s[i] == '_') {
				i++
			}
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j < n && (s[j] == '+' || s[j] == '-') {
			j++
		}
		expStart := j
		for j < n && (isDigit(s[j]) || s[j] == '_') {
			j++
		}
		if j > expStart {
			i = j
		}
	}
	return i
}

func (l *lexer) next() token {
	s := l.sql[l.pos:]
	if s == "" {
		return token{kind: endOfSQL, start: l.pos}
	}
	c := s[0]
	if isASCIISpace(c) {
		i := 1
		for i < len(s) && isASCIISpace(s[i]) {
			i++
		}
		if i < len(s) && s[i] >= utf8.RuneSelf {
			if trimmed := strings.TrimLeftFunc(s[i:], isSpace); len(trimmed) < len(s)-i {
				i = len(s) - len(trimmed)
			}
		}
		return l.take(space, i)
	}
	if c >= utf8.RuneSelf {
		if trimmed := strings.TrimLeftFunc(s, isSpace); len(trimmed) < len(s) {
			return l.take(space, len(s)-len(trimmed))
		}
	}
	switch {
	case c == '#' || (c == '-' && len(s) > 1 && s[1] == '-'):
		if end := strings.IndexByte(s, '\n'); end >= 0 {
			return l.take(lineComment, end)
		}
		return l.take(lineComment, len(s))
	case c == '/' && len(s) > 1 && s[1] == '*':
		return l.take(blockComment, blockCommentEnd(s))
	case c == '\'' || c == '"' || c == '`':
		return l.take(tokenKind(c), quoteEnd(s, c))
	case c == '$':
		if end := WordEnd(s, 1); end < len(s) && s[end] == '$' {
			delim := s[:end+1]
			if closing := strings.Index(s[len(delim):], delim); closing >= 0 {
				return l.take(heredoc, closing+2*len(delim))
			}
			return l.take(heredoc, -1)
		}
	}
	if isDigit(c) || (c == '.' && len(s) > 1 && isDigit(s[1])) {
		if end := numericEnd(s); end > 0 && (end == len(s) || !WordByte(s[end])) {
			if c == '.' && l.pos > 0 && WordByte(l.sql[l.pos-1]) {
				return l.take(word, end)
			}
			return l.take(number, end)
		}
	}
	if WordByte(c) {
		allowDollar := isIdentifierStart(c)
		i := 1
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

func (l *lexer) nextSignificant() token {
	for {
		t := l.next()
		if t.kind != space && t.kind != lineComment && t.kind != blockComment {
			return t
		}
	}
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
	for i := 2; i < len(s); {
		j := strings.IndexByte(s[i:], '*')
		if j < 0 {
			return -1
		}
		pos := i + j
		if pos > i && s[pos-1] == '/' {
			depth++
			i = pos + 1
		} else if pos+1 < len(s) && s[pos+1] == '/' {
			depth--
			i = pos + 2
			if depth == 0 {
				return i
			}
		} else {
			i = pos + 1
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

// QuotedEnd returns the byte length of the quoted token beginning at s[0], or len(s) if unterminated.
func QuotedEnd(s string) int {
	if len(s) == 0 {
		return 0
	}
	if n := quoteEnd(s, s[0]); n >= 0 {
		return n
	}
	return len(s)
}

// OpaqueToken returns the byte length of a comment, quoted literal/identifier, or heredoc at s[0].
func OpaqueToken(s string) int {
	if len(s) == 0 {
		return 0
	}
	switch {
	case s[0] == '#', len(s) > 1 && s[0] == '-' && s[1] == '-':
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return i
		}
		return len(s)
	case len(s) > 1 && s[0] == '/' && s[1] == '*':
		if n := blockCommentEnd(s); n >= 0 {
			return n
		}
		return 0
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

// SkipTrivia returns the leading byte length of whitespace and SQL comments in s.
func SkipTrivia(s string) int {
	scan := lexer{sql: s}
	for {
		start := scan.pos
		t := scan.next()
		if t.kind != space && t.kind != lineComment && (t.kind != blockComment || t.unterminated) {
			return start
		}
	}
}

// ValidateSingleStatement removes trailing statement terminators and trims SQL.
func ValidateSingleStatement(stmt string) (string, error) {
	if !utf8.ValidString(stmt) || strings.IndexByte(stmt, 0) >= 0 {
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
				return trimSQLSpace(stmt), nil
			}
			normalized.WriteString(stmt[keepFrom:])
			return trimSQLSpace(normalized.String()), nil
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
				if t.kind == heredoc {
					return "", errors.New("unterminated heredoc in SQL statement")
				}
				return "", errors.New("unterminated quoted text in SQL statement")
			}
			sawCode = true
		}
	}
}

func trimSQLSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isASCIISpace(s[start]) {
		start++
	}
	for end > start && isASCIISpace(s[end-1]) {
		end--
	}
	s = s[start:end]
	if s == "" || (s[0] < utf8.RuneSelf && s[len(s)-1] < utf8.RuneSelf) {
		return s
	}
	return strings.TrimFunc(s, isSpace)
}

// CompactStatement collapses whitespace runs and trims the statement.
func CompactStatement(stmt string) string { return strings.Join(strings.FieldsFunc(stmt, isSpace), " ") }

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
		if !scan.skipParens(func(t token) bool {
			switch t.kind {
			case word, number, '\'', '"', '`', ',', '=', '+', '-':
				return !t.unterminated
			}
			return false
		}) {
			return 0
		}
		next = scan.nextSignificant()
	}
	if next.kind == '}' {
		return scan.pos
	}
	return 0
}

func redactSQL(stmt string, maxLen int) string {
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
func StructuralFingerprint(stmt string) string { return redactSQL(stmt, 4096) }

// StructuralFingerprintHash hashes the bounded, redacted SQL with FNV-1a.
func StructuralFingerprintHash(stmt string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(StructuralFingerprint(stmt)))
	return fmt.Sprintf("%08x", h.Sum32())
}

// TrailingFormat reports whether stmt ends with a trailing FORMAT clause outside
// comments and string literals, returning the unquoted format name.
func TrailingFormat(stmt string) (string, bool) {
	var t0, t1, t2, t3 token // sliding window of last 4 significant tokens (t3 = latest)
	count := 0
	scan := lexer{sql: stmt}
	for {
		t := scan.nextSignificant()
		if t.kind == endOfSQL {
			break
		}
		t0, t1, t2, t3 = t1, t2, t3, t
		count++
	}
	if count < 3 || !t2.matches("FORMAT") {
		return "", false
	}
	var fmtName string
	switch t3.kind {
	case word:
		fmtName = t3.text
	case '"', '`':
		if t3.unterminated || len(t3.text) < 2 {
			return "", false
		}
		fmtName = t3.text[1 : len(t3.text)-1]
	default:
		return "", false
	}
	if !isIdentifier(fmtName) || !canPrecedeFormatTok(t1, t0) {
		return "", false
	}
	return fmtName, true
}

func canPrecedeFormatTok(prev, beforePrev token) bool {
	if prev.kind == 0 {
		return false
	}
	if prev.kind == word {
		switch strings.ToUpper(prev.text) {
		case "SELECT", "DISTINCT", "FROM", "JOIN", "AS", "BY", "WHERE", "PREWHERE",
			"HAVING", "AND", "OR", "XOR", "NOT", "IN", "BETWEEN", "ON", "WHEN", "THEN", "ELSE":
			return false
		case "ALL":
			return beforePrev.matches("BY")
		}
		return true
	}
	switch prev.kind {
	case '*':
		if beforePrev.kind == '.' || beforePrev.kind == ',' {
			return true
		}
		if beforePrev.kind == word {
			switch strings.ToUpper(beforePrev.text) {
			case "SELECT", "DISTINCT", "ALL":
				return true
			}
		}
		return false
	case ',', '.', '=', '+', '-', '/', '%', '<', '>', '|', '&', '^':
		return false
	}
	return true
}

// HasTopLevelWithTotals reports whether stmt contains a top-level WITH TOTALS clause.
func HasTopLevelWithTotals(stmt string) bool {
	depth := 0
	var prev token
	pendingTotals := false
	scan := lexer{sql: stmt}
	for {
		t := scan.nextSignificant()
		if t.kind == endOfSQL {
			return pendingTotals
		}
		if t.kind == '(' {
			if depth == 0 && pendingTotals {
				return true
			}
			depth++
			prev = token{}
			continue
		}
		if t.kind == ')' {
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				prev = token{}
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if pendingTotals {
			if t.matches("AS") {
				pendingTotals = false
				prev = token{}
				continue
			}
			return true
		}
		if t.matches("TOTALS") && prev.matches("WITH") {
			pendingTotals = true
		} else {
			prev = t
		}
	}
}

// NativeBatchSQL adds a data format to a bare INSERT table header.
func NativeBatchSQL(stmt string) string {
	sql, err := ValidateSingleStatement(stmt)
	if err != nil {
		return stmt
	}
	scan := lexer{sql: sql}
	if !scan.nextSignificant().matches("INSERT") || !scan.nextSignificant().matches("INTO") {
		return stmt
	}
	next := scan.nextSignificant()
	if next.matches("TABLE") {
		next = scan.nextSignificant()
	}
	var end int
	for {
		switch next.kind {
		case word, '"', '`':
		default:
			return stmt
		}
		end = scan.pos
		next = scan.nextSignificant()
		if next.kind != '.' {
			break
		}
		next = scan.nextSignificant()
	}
	if next.kind == '(' {
		if !scan.skipParens(nil) {
			return stmt
		}
		end = scan.pos
		next = scan.nextSignificant()
	}
	if next.kind == endOfSQL {
		return sql[:end] + " FORMAT Native" + sql[end:]
	}
	if next.matches("FORMAT") &&
		strings.EqualFold(strings.Trim(scan.nextSignificant().text, "\"`"), "Native") &&
		scan.nextSignificant().kind == endOfSQL {
		return sql
	}
	return stmt
}

// StripNativeInsertFormat strips a trailing FORMAT Native clause from stmt.
func StripNativeInsertFormat(stmt string) string {
	clean, err := ValidateSingleStatement(stmt)
	if err != nil {
		return strings.TrimSuffix(stmt, " FORMAT Native")
	}
	fmtName, ok := TrailingFormat(clean)
	if !ok || !strings.EqualFold(fmtName, "Native") {
		return stmt
	}
	depth, lastFormatStart := 0, -1
	scan := lexer{sql: clean}
	for {
		t := scan.nextSignificant()
		if t.kind == endOfSQL {
			break
		}
		switch t.kind {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && t.matches("FORMAT") {
				lastFormatStart = t.start
			}
		}
	}
	if lastFormatStart >= 0 {
		return strings.TrimSpace(clean[:lastFormatStart])
	}
	return stmt
}
