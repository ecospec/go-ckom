package sqllex_test

import (
	"math"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/internal/sqllex"
)

func TestValidateSingleStatement(t *testing.T) {
	valid := []struct{ in, want string }{
		{"  SELECT 1  ", "SELECT 1"},
		{"SELECT 1;; -- trailing\n", "SELECT 1 -- trailing"},
		{"SELECT 1 /* a /* b */ c */ ;", "SELECT 1 /* a /* b */ c */"},
		{"SELECT ';' , $tag$;$tag$, `a;b`", "SELECT ';' , $tag$;$tag$, `a;b`"},
		{"SELECT 1-;-- comment", "SELECT 1- -- comment"},
		{"SELECT 0x1a_2, 0b101_0, 1.5e-2, t.1", "SELECT 0x1a_2, 0b101_0, 1.5e-2, t.1"},
	}
	for _, tc := range valid {
		got, err := sqllex.ValidateSingleStatement(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ValidateSingleStatement(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
	invalid := []string{
		"", "   ", "-- only comment", "/* only block */", "SELECT 1; SELECT 2",
		"SELECT 1; /* c */ SELECT 2", "SELECT 'unterminated", "SELECT $a$unterminated",
		"SELECT /* nested /* unterminated */", "SELECT 1 */", "SELECT \\", "SELECT \x00", "SELECT \xff",
	}
	for _, in := range invalid {
		if got, err := sqllex.ValidateSingleStatement(in); err == nil {
			t.Errorf("ValidateSingleStatement(%q) unexpectedly succeeded: %q", in, got)
		}
	}
}

func TestClassifyAndTrailingFormat(t *testing.T) {
	ops := []struct{ sql, want string }{
		{"/* c */ select 1", "SELECT"},
		{"WITH cte AS (SELECT 1) INSERT INTO t SELECT * FROM cte", "INSERT"},
		{"WITH (1 + 2) AS x SELECT x", "SELECT"},
		{"BEGIN TRANSACTION", "BEGIN"},
		{"123", "QUERY"},
	}
	for _, tc := range ops {
		if got := sqllex.ClassifyOperation(tc.sql); got != tc.want {
			t.Errorf("ClassifyOperation(%q) = %q, want %q", tc.sql, got, tc.want)
		}
	}
	fmts := []struct {
		sql  string
		name string
		ok   bool
	}{
		{"SELECT 1 FORMAT JSON", "JSON", true},
		{"SELECT 1 FORMAT `Native` -- ok", "Native", true},
		{"SELECT * FORMAT JSONEachRow", "JSONEachRow", true},
		{"SELECT a FROM t GROUP BY ALL FORMAT TabSeparated", "TabSeparated", true},
		{"SELECT FORMAT JSON", "", false},
		{"SELECT 1 + FORMAT JSON", "", false},
		{"SELECT 1 FORMAT JSON;", "", false},
		{"SELECT 'FORMAT JSON'", "", false},
		{"SELECT a FORMAT", "", false},
	}
	for _, tc := range fmts {
		name, ok := sqllex.TrailingFormat(tc.sql)
		if ok != tc.ok || name != tc.name {
			t.Errorf("TrailingFormat(%q) = (%q, %v), want (%q, %v)", tc.sql, name, ok, tc.name, tc.ok)
		}
	}
	if !sqllex.HasLeadingWords("/* c */ insert into t", "INSERT", "INTO") {
		t.Fatal("HasLeadingWords failed")
	}
	if !sqllex.HasTopLevelWithTotals("SELECT a FROM t GROUP BY a WITH TOTALS") {
		t.Fatal("expected WITH TOTALS")
	}
	if sqllex.HasTopLevelWithTotals("SELECT * FROM (SELECT 1 GROUP BY 1 WITH TOTALS)") ||
		sqllex.HasTopLevelWithTotals("WITH totals AS (SELECT 1) SELECT * FROM totals") {
		t.Fatal("unexpected WITH TOTALS match")
	}
	if got := sqllex.NativeBatchSQL("INSERT INTO db.t (a, b)"); got != "INSERT INTO db.t (a, b) FORMAT Native" {
		t.Fatalf("NativeBatchSQL = %q", got)
	}
	if got := sqllex.StripNativeInsertFormat("INSERT INTO t (a) FORMAT Native"); got != "INSERT INTO t (a)" {
		t.Fatalf("StripNativeInsertFormat = %q", got)
	}
}

func TestFingerprintAndText(t *testing.T) {
	fp := sqllex.StructuralFingerprint("SELECT 'secret', 42, {ckp_1:Decimal(18, 4)} -- comment")
	if fp != "SELECT ?, ?, {ckp_1:Decimal(18, 4)}" {
		t.Fatalf("StructuralFingerprint = %q", fp)
	}
	if len(sqllex.StructuralFingerprintHash("SELECT 1")) != 8 {
		t.Fatal("expected 8-char hash")
	}
	if got := sqllex.QuoteSQLString("a'b\\c\n\x00"); got != `'a\'b\\c\n\0'` {
		t.Fatalf("QuoteSQLString = %q", got)
	}
	if got := sqllex.EscapeHTTPEscapedText("a\tb\nc\\\x00"); got != `a\tb\nc\\\0` {
		t.Fatalf("EscapeHTTPEscapedText = %q", got)
	}
	if got := sqllex.QuoteNativeFieldDump("a'b\nc"); got != `'a\'b\nc'` {
		t.Fatalf("QuoteNativeFieldDump = %q", got)
	}
	if sqllex.FormatFloat64SQL(math.NaN()) != "nan" || sqllex.FormatFloat64SQL(math.Inf(1)) != "inf" ||
		sqllex.FormatFloat64SQL(2) != "2.0" || sqllex.FormatFloat32SQL(1.5) != "1.5" {
		t.Fatal("float formatting mismatch")
	}
	if got, err := sqllex.QuoteQualifiedName("db.tbl"); err != nil || got != "`db`.`tbl`" {
		t.Fatalf("QuoteQualifiedName = (%q, %v)", got, err)
	}
	if got, err := sqllex.FormatJSONSegments([]string{"http.status", "a`b"}); err != nil || got != "`http.status`.`a``b`" {
		t.Fatalf("FormatJSONSegments = (%q, %v)", got, err)
	}
	if _, err := sqllex.QuoteBacktick("bad\x00"); err == nil {
		t.Fatal("expected control byte error")
	}
	if sqllex.ValidateQueryID("ok-123_abc") != nil || sqllex.ValidateQueryID("bad id") == nil ||
		sqllex.ValidateQueryID(strings.Repeat("a", 101)) == nil {
		t.Fatal("ValidateQueryID mismatch")
	}
	if !sqllex.ReservedSettingKey("param_x") || !sqllex.ReservedSettingKey("query_id") || sqllex.ReservedSettingKey("max_threads") {
		t.Fatal("ReservedSettingKey mismatch")
	}
	if txt, ok := sqllex.SettingText(math.NaN(), true); ok || txt != "NaN" {
		t.Fatalf("SettingText(NaN, true) = (%q, %v)", txt, ok)
	}
}
