package sqllex_test

import (
	"math"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/internal/sqllex"
)

func TestSQLLexCore(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"  SELECT 1  ", "SELECT 1"},
		{"SELECT 1;; -- trailing\n", "SELECT 1 -- trailing"},
		{"SELECT 1 /* a /* b */ c */ ;", "SELECT 1 /* a /* b */ c */"},
		{"SELECT ';' , $tag$;$tag$, `a;b`", "SELECT ';' , $tag$;$tag$, `a;b`"},
		{"SELECT 1-;-- comment", "SELECT 1- -- comment"},
		{"SELECT 0x1a_2, 0b101_0, 1.5e-2, t.1", "SELECT 0x1a_2, 0b101_0, 1.5e-2, t.1"},
	} {
		if got, err := sqllex.ValidateSingleStatement(tc.in); err != nil || got != tc.want {
			t.Errorf("ValidateSingleStatement(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"", "   ", "-- only", "/* only */", "SELECT 1; SELECT 2", "SELECT 1; /* c */ SELECT 2",
		"SELECT 'unterm", "SELECT $a$unterm", "SELECT /* nested /* unterm */", "SELECT 1 */", "SELECT \\", "SELECT \x00", "SELECT \xff",
	} {
		if got, err := sqllex.ValidateSingleStatement(bad); err == nil {
			t.Errorf("ValidateSingleStatement(%q) succeeded: %q", bad, got)
		}
	}
	if sqllex.CompactStatement("SELECT \n\t 1") != "SELECT 1" ||
		sqllex.QuoteSQLString("a'b\\c\n\x00") != `'a\'b\\c\n\0'` ||
		sqllex.EscapeHTTPEscapedText("a\tb\nc\\\x00") != `a\tb\nc\\\0` ||
		sqllex.QuoteNativeFieldDump("a'b\nc") != `'a\'b\nc'` ||
		sqllex.FormatFloat64SQL(math.NaN()) != "nan" || sqllex.FormatFloat64SQL(math.Inf(1)) != "inf" ||
		sqllex.FormatFloat64SQL(2) != "2.0" || sqllex.FormatFloat32SQL(1.5) != "1.5" ||
		sqllex.ValidateQueryID("ok-123_abc") != nil || sqllex.ValidateQueryID("bad id") == nil ||
		sqllex.ValidateQueryID(strings.Repeat("a", 101)) == nil ||
		!sqllex.ReservedSettingKey("param_x") || !sqllex.ReservedSettingKey("query_id") || sqllex.ReservedSettingKey("max_threads") {
		t.Fatal("sqllex invariant mismatch")
	}
	if got, err := sqllex.FormatJSONSegments([]string{"http.status", "a`b"}); err != nil || got != "`http.status`.`a``b`" {
		t.Fatalf("FormatJSONSegments = (%q, %v)", got, err)
	}
	if _, err := sqllex.QuoteBacktick("bad\x00"); err == nil {
		t.Fatal("expected control byte error")
	}

	for _, tc := range []struct {
		in    string
		pairs []string
		want  string
	}{
		{"SELECT 1", []string{"max_threads = 1"}, "SELECT 1 SETTINGS max_threads = 1"},
		{"SELECT 1 -- trailing", []string{"max_threads = 1"}, "SELECT 1 SETTINGS max_threads = 1 -- trailing"},
		{"SELECT 1 SETTINGS a = 1", []string{"b = 2"}, "SELECT 1 SETTINGS a = 1, b = 2"},
		{"INSERT INTO `t` (`id`) VALUES (1)", []string{"async_insert = 0"}, "INSERT INTO `t` (`id`) SETTINGS async_insert = 0 VALUES (1)"},
		{"INSERT INTO `t` (`id`) SETTINGS a = 1 VALUES (1)", []string{"async_insert = 0"}, "INSERT INTO `t` (`id`) SETTINGS a = 1, async_insert = 0 VALUES (1)"},
		{"SELECT 1 FORMAT TabSeparated", []string{"max_threads = 1"}, "SELECT 1 SETTINGS max_threads = 1 FORMAT TabSeparated"},
		{"BEGIN TRANSACTION", []string{"async_insert = 0"}, "BEGIN TRANSACTION"},
	} {
		if got, err := sqllex.MergeSettingsClause(tc.in, tc.pairs); err != nil || got != tc.want {
			t.Fatalf("MergeSettingsClause(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}

	rw, names, ok, err := sqllex.RewriteNamedSlotsToQMark("SELECT '{ckp_1:String}', $h${ckp_1:String}$h$, {ckp_2:Int64}, {ckp_1:String}", func(n string) bool {
		return n == "ckp_1" || n == "ckp_2"
	})
	if err != nil || !ok || rw != "SELECT '{ckp_1:String}', $h${ckp_1:String}$h$, ?, ?" || len(names) != 2 || names[0] != "ckp_2" || names[1] != "ckp_1" {
		t.Fatalf("RewriteNamedSlotsToQMark = (%q, %v, %v, %v)", rw, names, ok, err)
	}
}
