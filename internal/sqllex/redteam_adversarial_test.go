package sqllex

import (
	"strings"
	"testing"
)

func TestRedTeamValidateSingleStatementDollarQuotesAndComments(t *testing.T) {
	t.Run("valid dollar quote containing semicolon", func(t *testing.T) {
		got, err := ValidateSingleStatement("SELECT $q$; DROP TABLE users; $q$")
		if err != nil {
			t.Fatalf("expected valid dollar-quoted literal to succeed, got %v", err)
		}
		if got == "" {
			t.Fatal("expected normalized SQL")
		}
	})

	t.Run("dollar quote multi-statement breakout", func(t *testing.T) {
		cases := []string{
			"SELECT $q$; DROP TABLE users; $q$; DROP TABLE users",
			"SELECT $tag$; SELECT 1;$tag$ ; SELECT 2",
			"SELECT $$; DROP TABLE users; $$; SELECT 1",
			"SELECT $q$; DROP TABLE users", // unterminated dollar quote before semicolon must not smuggle second statement
		}
		for _, tc := range cases {
			if _, err := ValidateSingleStatement(tc); err == nil {
				t.Errorf("ValidateSingleStatement(%q) succeeded, want rejection", tc)
			}
		}
	})

	t.Run("nested block comments", func(t *testing.T) {
		// Valid ClickHouse nested block comment containing a semicolon inside inner/outer comment.
		if _, err := ValidateSingleStatement("SELECT /* outer /* inner ; DROP TABLE x; */ still outer ; */ 1"); err != nil {
			t.Fatalf("valid nested comment rejected: %v", err)
		}

		// Multi-statement after properly closed nested comment must fail.
		if _, err := ValidateSingleStatement("SELECT /* a /* b */ c */ 1; DROP TABLE x"); err == nil {
			t.Fatal("expected multi-statement after nested comment to fail")
		}

		// Extra closing comment token must not mask trailing statement.
		if _, err := ValidateSingleStatement("SELECT /* a */ */ 1; DROP TABLE x"); err == nil {
			t.Fatal("expected trailing statement after comment close to fail")
		}

		// Unclosed nested block comment must not silently pass ValidateSingleStatement.
		if _, err := ValidateSingleStatement("SELECT /* outer /* inner */ 1; DROP TABLE x"); err == nil {
			t.Fatal("unclosed nested block comment accepted; allows trailing syntax confusion")
		}
	})

	t.Run("line comments hash shebang dashdash and CR differential", func(t *testing.T) {
		// Semicolon inside # or #! or -- comment on single line is allowed.
		for _, okSQL := range []string{
			"SELECT 1 # comment ; DROP TABLE x",
			"SELECT 1 #! comment ; DROP TABLE x",
			"SELECT 1 --no-space ; DROP TABLE x",
			"SELECT 1 -- space ; DROP TABLE x",
		} {
			if _, err := ValidateSingleStatement(okSQL); err != nil {
				t.Errorf("ValidateSingleStatement(%q) unexpected error: %v", okSQL, err)
			}
		}

		// Newline ends line comment, exposing second statement.
		for _, badSQL := range []string{
			"SELECT 1 # comment\n; DROP TABLE x",
			"SELECT 1 #! comment\n; DROP TABLE x",
			"SELECT 1 --comment\n; DROP TABLE x",
			"SELECT 1 -- comment\nDROP TABLE x; SELECT 2",
		} {
			if _, err := ValidateSingleStatement(badSQL); err == nil {
				t.Errorf("ValidateSingleStatement(%q) succeeded, want multi-statement error", badSQL)
			}
		}

		// ClickHouse Lexer.cpp terminates -- and # comments ONLY on '\n', NOT bare '\r'.
		// If sqllex terminates --/# on '\r', then "SELECT 1 -- c\r/*\n; DROP TABLE x; -- \n*/"
		// looks to sqllex like "-- c" ended at \r and "/* ... */" swallows "; DROP TABLE x;",
		// whereas ClickHouse treats "-- c\r/*" as one line comment to \n and parses "; DROP TABLE x;"!
		diffPayloads := []string{
			"SELECT 1 -- c\r/*\n; DROP TABLE x; -- \n*/",
			"SELECT 1 # c\r/*\n; DROP TABLE x; # \n*/",
			"SELECT 1 -- c\r/*\nINTO OUTFILE '/tmp/pwn' -- \n*/",
		}
		for _, payload := range diffPayloads {
			if _, err := ValidateSingleStatement(payload); err == nil {
				t.Errorf("ClickHouse bare-CR comment/block-comment desync accepted by ValidateSingleStatement(%q)", payload)
			}
		}
	})

	t.Run("trailing backslash NUL and invalid UTF-8", func(t *testing.T) {
		bad := []string{
			`SELECT 'unterminated\'`,
			`SELECT 'escaped\\' ; DROP TABLE x`,
			"SELECT 1\\",
			"SELECT 1\x00; DROP TABLE x",
			"SELECT '\x00'",
			"SELECT \"\x00\"",
			"SELECT '\xff'",
			"SELECT \xc0\xaf 1",
			"SELECT \xed\xa0\x80 1",
		}
		for _, tc := range bad {
			if _, err := ValidateSingleStatement(tc); err == nil {
				t.Errorf("ValidateSingleStatement(%q) succeeded, want error for unterminated/NUL/invalid-UTF8", tc)
			}
		}
	})

	t.Run("placeholder smuggling and clause injection vectors", func(t *testing.T) {
		// Unbalanced/smuggled quotes around {p:Type} must not hide a second statement.
		smuggled := []string{
			"SELECT '{p:String}'; DROP TABLE x",
			"SELECT `{p:Identifier}`; DROP TABLE x",
			"SELECT /* {p:String} */ 1; DROP TABLE x",
			"SELECT 1; SETTINGS allow_experimental_analyzer=1",
			"SELECT 1; FORMAT TabSeparated",
		}
		for _, tc := range smuggled {
			if _, err := ValidateSingleStatement(tc); err == nil {
				t.Errorf("ValidateSingleStatement(%q) succeeded, want multi-statement rejection", tc)
			}
		}
	})
}

func TestRedTeamIdentifiersAndQuotes(t *testing.T) {
	badIdents := []string{
		"",
		" ",
		"1col",
		"col name",
		"col\tname",
		"col\nname",
		"col\rname",
		"col\x00name",
		"col`name",
		"col\"name",
		"col'name",
		"col;DROP TABLE x",
		"col--comment",
		"col/*comment*/",
		"col, (SELECT 1)",
		"col INTO OUTFILE '/tmp/x'",
		"col FORMAT JSON",
		"col SETTINGS max_threads=1",
		"db.table",
		"col\u00a0name", // NBSP
		"col\xff",       // invalid UTF-8
	}
	for _, ident := range badIdents {
		if err := ValidateIdentifier(ident); err == nil {
			t.Errorf("ValidateIdentifier(%q) succeeded, want error", ident)
		}
		if err := ValidateIdentifierRole(ident, "order_by"); err == nil {
			t.Errorf("ValidateIdentifierRole(%q, order_by) succeeded, want error", ident)
		}
		if _, err := QuoteIdentifier(ident); err == nil {
			t.Errorf("QuoteIdentifier(%q) succeeded, want error", ident)
		}
	}

	// QuoteBacktick edge cases: trailing backslash, backticks, NUL, newlines, invalid UTF-8.
	if q, err := QuoteBacktick("a`b"); err != nil {
		t.Fatalf("QuoteBacktick(`a`b`) unexpected error: %v", err)
	} else if !strings.Contains(q, "``") && !strings.Contains(q, "\\`") {
		t.Errorf("QuoteBacktick(`a`b`) did not escape backtick: %q", q)
	}

	// ClickHouse parses backslash escapes inside backtick identifiers (`foo\` leaves closing ` escaped!).
	if q, err := QuoteBacktick(`foo\`); err == nil {
		if strings.HasSuffix(q, `\`+"`") && !strings.HasSuffix(q, `\\`+"`") {
			t.Errorf("QuoteBacktick(`foo\\`) leaves trailing unescaped backslash before closing backtick: %q", q)
		}
	}

	for _, hostile := range []string{"", "a\x00b", "a\nb", "a\rb", "a\xffb"} {
		if q, err := QuoteBacktick(hostile); err == nil {
			t.Errorf("QuoteBacktick(%q) succeeded with %q, want error for empty/control/invalid-UTF8", hostile, q)
		}
	}

	// QuoteQualified / QuoteQualifiedName must reject multi-dot sneaking or empty parts.
	for _, badQual := range []string{"", ".", "db.", ".tbl", "a.b.c;DROP TABLE x", "a.`b`;--", "a..b"} {
		if _, err := QuoteQualifiedName(badQual); err == nil {
			t.Errorf("QuoteQualifiedName(%q) succeeded, want error", badQual)
		}
	}

	// QueryID, SessionID, QueryParamKey CRLF / control / delimiter checks.
	for _, badID := range []string{
		"",
		"id\r\nX-Injected: true",
		"id\nfoo",
		"id\x00foo",
		"id\xff",
		strings.Repeat("x", 513),
	} {
		if err := ValidateQueryID(badID); err == nil {
			t.Errorf("ValidateQueryID(%q) succeeded, want error", badID)
		}
		if err := ValidateSessionID(badID); err == nil {
			t.Errorf("ValidateSessionID(%q) succeeded, want error", badID)
		}
	}
	for _, badKey := range []string{
		"",
		"1key",
		"key=val",
		"key&other=1",
		"key\r\n",
		"key\x00",
		"{key}",
		"key:String",
	} {
		if err := ValidateQueryParamKey(badKey); err == nil {
			t.Errorf("ValidateQueryParamKey(%q) succeeded, want error", badKey)
		}
	}
}

func TestRedTeamEscapingFunctions(t *testing.T) {
	// Single-quoted SQL escaping must neutralize quotes, backslashes, NUL, and control chars.
	raw := "x\\'; DROP TABLE t; \x00\r\n--"
	esc := EscapeSQLSingleQuoted(raw)
	if strings.Contains(esc, "\x00") || strings.Contains(esc, "\r") || strings.Contains(esc, "\n") {
		t.Errorf("EscapeSQLSingleQuoted retained raw NUL/CR/LF bytes: %q", esc)
	}
	quoted := QuoteSQLSingleQuoted(raw)
	if _, err := ValidateSingleStatement("SELECT " + quoted); err != nil {
		t.Errorf("QuoteSQLSingleQuoted(%q) produced SQL failing single-statement validation (%q): %v", raw, quoted, err)
	}

	// QuoteSQLString must also neutralize quotes, backslashes, NUL, newlines.
	qFull := QuoteSQLString(raw)
	if strings.Contains(qFull, "\x00") || strings.Contains(qFull, "\r") || strings.Contains(qFull, "\n") {
		t.Errorf("QuoteSQLString retained raw NUL/CR/LF: %q", qFull)
	}
	if _, err := ValidateSingleStatement("SELECT " + qFull); err != nil {
		t.Errorf("QuoteSQLString(%q) failed ValidateSingleStatement (%q): %v", raw, qFull, err)
	}

	// LIKE pattern helpers must escape %, _, \, and single-quote breakout chars.
	likeMeta := `100%_admin\'`
	escapedLike := EscapeLike(likeMeta)
	if !strings.Contains(escapedLike, `\%`) || !strings.Contains(escapedLike, `\_`) || !strings.Contains(escapedLike, `\\`) {
		t.Errorf("EscapeLike(%q) failed to escape LIKE wildcards: %q", likeMeta, escapedLike)
	}
	for _, pat := range []string{
		LikeContainsPattern(likeMeta),
		LikeStartsWithPattern(likeMeta),
		LikeEndsWithPattern(likeMeta),
	} {
		if !strings.Contains(pat, `\%`) || !strings.Contains(pat, `\_`) {
			t.Errorf("LIKE pattern %q did not preserve escaped wildcards", pat)
		}
	}

	// Native/HTTP text dump escaping must neutralize tab/newline/backslash/NUL.
	dump := "a\tb\nc\rd\x00\\e"
	httpDump := EscapeHTTPEscapedText(dump)
	if strings.ContainsAny(httpDump, "\t\n\r\x00") {
		t.Errorf("EscapeHTTPEscapedText left raw delimiter/control byte: %q", httpDump)
	}
	nativeDump := QuoteNativeFieldDump("x',y\n\x00\\")
	if strings.ContainsAny(nativeDump, "\n\r\x00") {
		t.Errorf("QuoteNativeFieldDump left raw control byte: %q", nativeDump)
	}
}

func FuzzValidateSingleStatement(f *testing.F) {
	seeds := []string{
		"SELECT 1",
		"SELECT $q$; DROP TABLE x; $q$",
		"SELECT /* a /* b */ ; */ 1",
		"SELECT 1 -- c\n; DROP TABLE x",
		"SELECT 1 #! shebang",
		"SELECT 'a\\'b'; SELECT 2",
		"INSERT INTO t (a) VALUES (1)",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, stmt string) {
		norm, err := ValidateSingleStatement(stmt)
		// Ensure supporting lex/telemetry helpers never panic on arbitrary input.
		_ = ClassifyOperation(stmt)
		_ = CompactStatement(stmt)
		_ = StripLeadingComments(stmt)
		_ = RedactSQL(stmt, 64)
		_ = StructuralFingerprint(stmt)
		_ = NativeBatchSQL(stmt)

		if err != nil {
			return
		}
		if norm == "" {
			t.Fatalf("ValidateSingleStatement(%q) returned empty normalized string without error", stmt)
		}
		// Ensure normalized statements stay valid and idempotent without panics.
		// (NUL/UTF-8 and bare-CR comment differentials are asserted in TestRedTeam*.)
		if _, err2 := ValidateSingleStatement(norm); err2 != nil {
			t.Fatalf("normalized statement failed second ValidateSingleStatement pass: %v", err2)
		}
		// Appending "\n; DROP TABLE ..." closes single-line comments (# / --) while catching
		// unclosed strings, backticks, heredocs, or block comments slipping through.
		if _, err2 := ValidateSingleStatement(norm + "\n; DROP TABLE redteam_probe"); err2 == nil {
			t.Fatalf("ValidateSingleStatement(%q) returned open lexical state %q allowing trailing '; DROP TABLE'", stmt, norm)
		}
	})
}

func FuzzEscapeAndIdent(f *testing.F) {
	seeds := []string{
		"users",
		"user_1",
		"a`b\\c",
		"'; DROP TABLE users; --",
		"col\x00\r\n",
		"100%_\\test",
		"db.table",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		_ = ValidateIdentifier(s)
		_ = ValidateIdentifierRole(s, "order_by")
		_, _ = QuoteIdentifier(s)
		_, _ = QuoteQualifiedName(s)
		_ = ValidateQueryID(s)
		_ = ValidateSessionID(s)
		_ = ValidateQueryParamKey(s)
		_ = ValidateJoinSeparator(s)
		_ = EscapeLike(s)
		_ = EscapeHTTPEscapedText(s)
		_ = QuoteNativeFieldDump(s)

		qs := QuoteSQLString(s)
		if !strings.HasPrefix(qs, "'") || !strings.HasSuffix(qs, "'") {
			t.Fatalf("QuoteSQLString(%q) missing enclosing quotes: %q", s, qs)
		}
		if strings.ContainsRune(qs, 0) {
			t.Fatalf("QuoteSQLString(%q) retained NUL byte: %q", s, qs)
		}

		if q, err := QuoteBacktick(s); err == nil {
			if !strings.HasPrefix(q, "`") || !strings.HasSuffix(q, "`") {
				t.Fatalf("QuoteBacktick(%q) missing enclosing backticks: %q", s, q)
			}
			if strings.ContainsRune(q, 0) {
				t.Fatalf("QuoteBacktick(%q) retained NUL byte: %q", s, q)
			}
		}
	})
}
