package sqllex

import (
	"strings"
	"testing"
)

func TestValidateSingleStatement(t *testing.T) {
	for _, tt := range []struct{ name, sql, want string }{
		{"simple", " \tSELECT 1 \r\n", "SELECT 1"},
		{"multiple terminators", "\nSELECT 1; \t;;  ", "SELECT 1"},
		{"trailing trivia", " SELECT 1; /* ; /* nested */ x */ ;# tail;", "SELECT 1 /* ; /* nested */ x */ # tail;"},
		{"line comment EOF", "SELECT 1 --comment ;", "SELECT 1 --comment ;"},
		{"hash comment EOF", "SELECT 1;#! comment ;", "SELECT 1#! comment ;"},
		{"CR and LF", "-- leading\r# another\nSELECT 1;-- last", "-- leading\r# another\nSELECT 1-- last"},
		{"single escape", `SELECT 'a\';b', 'x\\';`, `SELECT 'a\';b', 'x\\'`},
		{"single double delimiter", `SELECT 'a'';b', '';`, `SELECT 'a'';b', ''`},
		{"double escape", `SELECT "a\";b";`, `SELECT "a\";b"`},
		{"double double delimiter", `SELECT "a"";b";`, `SELECT "a"";b"`},
		{"backtick escape", "SELECT `a\\`;b`;", "SELECT `a\\`;b`"},
		{"backtick double delimiter", "SELECT `a``;b`;", "SELECT `a``;b`"},
		{"heredocs", `SELECT $$'"/*;#$$, $tag$;--$tag$, $1_a$/*;*/$1_a$;`, `SELECT $$'"/*;#$$, $tag$;--$tag$, $1_a$/*;*/$1_a$`},
		{"adjacent heredocs", `SELECT $$one$$$t$;two$t$;`, `SELECT $$one$$$t$;two$t$`},
		{"empty heredocs", `SELECT $$$$, $x$$x$;`, `SELECT $$$$, $x$$x$`},
		{"bare dollars", `SELECT a$b$, a$$b$, 42$t$x$t$, $unclosed_tag, $;`, `SELECT a$b$, a$$b$, 42$t$x$t$, $unclosed_tag, $`},
		{"digit before heredoc", `SELECT 1$q$' $q$, 1.5$q$' $q$, 12abc$q$' $q$`, `SELECT 1$q$' $q$, 1.5$q$' $q$, 12abc$q$' $q$`},
		{"bare CR in hash comment", "SELECT 1; #y\r DROP TABLE t", "SELECT 1 #y\r DROP TABLE t"},
		{"terminators preserve token boundary", `SELECT 1 -;;-- tail`, `SELECT 1 - -- tail`},
		{"outer semicolon before comment", `SELECT 1;/* tail; */`, `SELECT 1/* tail; */`},
		{"asterisk before comment", `SELECT */* note */ FROM t`, `SELECT */* note */ FROM t`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateSingleStatement(tt.sql)
			if err != nil || got != tt.want {
				t.Errorf("ValidateSingleStatement(%q) = %q, %v; want %q", tt.sql, got, err, tt.want)
			}
		})
	}
}

func TestValidateSingleStatementErrors(t *testing.T) {
	for _, tt := range []struct{ sql, wantErr string }{
		{"", "empty"}, {"\r\n\t \u2028", "empty"}, {" ; ; ", "empty"},
		{"#! comment at EOF", "empty"}, {"-- comment", "empty"}, {"/* nested /**/ */;; -- comment", "empty"},
		{"SELECT 1; SELECT 2", "multiple statements"}, {"SELECT 1;/* /* */ */; --x\n#y\n DROP TABLE t", "multiple statements"},
		{"SELECT 1; 'code'", "multiple statements"}, {`SELECT 1; "code"`, "multiple statements"},
		{"SELECT 1; `code`", "multiple statements"}, {`SELECT 1; $tag$code$tag$`, "multiple statements"},
		{`SELECT a$b$; SELECT 2`, "multiple statements"}, {"; SELECT 1", "multiple statements"},
		{"SELECT 'abc", "unterminated quoted"}, {`SELECT 'abc\`, "unterminated quoted"},
		{`SELECT "abc\`, "unterminated quoted"}, {"SELECT `abc\\", "unterminated quoted"},
		{`SELECT "abc""`, "unterminated quoted"}, {"SELECT `abc``", "unterminated quoted"},
		{"SELECT 1 /* comment", "unterminated block comment"}, {"SELECT 1; /* /* nested */", "unterminated block comment"},
		{"SELECT 1 */", "unexpected block comment terminator"},
		{"SELECT $t$secret$T$; SELECT 2", "unterminated heredoc"}, {"SELECT $$secret", "unterminated heredoc"},
		{"SELECT $0$secret", "unterminated heredoc"}, {"SELECT $$ok$$$x$secret", "unterminated heredoc"},
		{"SELECT 42$t$", "unterminated heredoc"}, {`SELECT 1\`, "unexpected backslash"},
		{"SELECT '\x00'", "without NUL"}, {"SELECT '\xff'", "valid UTF-8"},
	} {
		got, err := ValidateSingleStatement(tt.sql)
		if got != "" || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("ValidateSingleStatement(%q) = %q, %v; want %q error", tt.sql, got, err, tt.wantErr)
		}
	}
}

func TestValidateCompiledStatement(t *testing.T) {
	for _, okSQL := range []string{
		"SELECT {\x00orm_param1:Int64};",
		"SELECT 1 -- {\x00orm_param1:Int64}",
	} {
		if _, err := ValidateCompiledStatement(okSQL); err != nil {
			t.Fatalf("ValidateCompiledStatement(%q) unexpected error: %v", okSQL, err)
		}
		if got, err := ValidateSingleStatement(okSQL); err == nil {
			t.Errorf("ValidateSingleStatement(%q) accepted compiled marker %q", okSQL, got)
		}
	}
	for _, bad := range []string{
		"SELECT '\x00'",
		"SELECT {\x00other:Int64}",
		"SELECT { \x00orm_param1:Int64}",
		"SELECT 1; {\x00orm_param1:Int64}",
		"SELECT 1\x00",
	} {
		if got, err := ValidateCompiledStatement(bad); err == nil {
			t.Errorf("ValidateCompiledStatement(%q) = %q, want NUL rejection", bad, got)
		}
		if got, err := ValidateSingleStatement(bad); err == nil {
			t.Errorf("ValidateSingleStatement(%q) = %q, want NUL rejection", bad, got)
		}
	}
}

func FuzzStatementNormalization(f *testing.F) {
	for _, seed := range []string{
		"", "SELECT 1; SELECT 2", "SELECT 1 -;;-- tail", "SELECT /* /* nested */ */ $$;$$;", "SELECT 'abc\\",
		"SELECT `a``;b`; # tail", "SELECT a$b$;", "SELECT $1$first$1$$$second$$;",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, stmt string) {
		if normalized, err := ValidateSingleStatement(stmt); err == nil {
			if got, err := ValidateSingleStatement(normalized); err != nil || got != normalized {
				t.Fatalf("normalizing %q yielded %q, which then normalized to %q, %v", stmt, normalized, got, err)
			}
		}

		quoted := "SELECT " + QuoteSQLString(strings.ToValidUTF8(stmt, "\uFFFD"))
		if got, err := ValidateSingleStatement(quoted + ";"); err != nil || got != quoted {
			t.Errorf("normalization failed after quoting %q: %q, %v", stmt, got, err)
		}
		if got := RedactSQL(quoted, 0); got != "SELECT ?" {
			t.Errorf("redaction failed after quoting %q: %q", stmt, got)
		}
	})
}
