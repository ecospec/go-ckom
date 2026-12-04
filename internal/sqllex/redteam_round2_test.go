package sqllex

import (
	"strings"
	"testing"
)

func TestRedTeamRound2CompiledMarkers(t *testing.T) {
	const marker = "{\x00orm_param1:Int32}"
	for _, tc := range []struct {
		name, sql string
		compiled  bool
	}{
		{"code", "SELECT " + marker, true},
		{"literal", "SELECT '" + marker + "'", true},
		{"identifier", "SELECT `" + marker + "`", true},
		{"heredoc", "SELECT $$" + marker + "$$", true},
		{"line comment", "SELECT 1 -- " + marker, true},
		{"block comment", "SELECT /* " + marker + " */ 1", true},
		{"multiple statements", "SELECT " + marker + "; SELECT 2", false},
		{"second NUL byte", "SELECT '{\x00orm_param1:Int32\x00}'", false},
		{"unrecognized marker", "SELECT '{\x00user_param1:Int32}'", false},
		{"invalid UTF-8", "SELECT " + marker + " /* \xff */", false},
		{"invalid UTF-8 in marker", "SELECT '{\x00orm_param\xff:Int32}'", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := ValidateSingleStatement(tc.sql); err == nil || got != "" {
				t.Errorf("raw validation = %q, %v, want rejection", got, err)
			}
			got, err := ValidateCompiledStatement(tc.sql)
			if tc.compiled && (err != nil || got != tc.sql) || !tc.compiled && (err == nil || got != "") {
				t.Errorf("compiled validation = %q, %v, want accepted=%t", got, err, tc.compiled)
			}
		})
	}
}

func TestRedTeamRound2Separators(t *testing.T) {
	for _, tc := range []struct {
		name, sep string
		ascii     bool
	}{
		{"line separator", "\u2028", false}, {"paragraph separator", "\u2029", false},
		{"nbsp", "\u00a0", false}, {"bom", "\ufeff", false},
		{"vertical tab", "\v", true}, {"form feed", "\f", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := "SELECT" + tc.sep + "1"
			comment := "-- comment" + tc.sep + "; SELECT 'hidden'"
			stmt := comment + "\n" + want + ";"
			got, err := ValidateSingleStatement(stmt)
			if err != nil || got != comment+"\n"+want || StripLeadingComments(got) != want || ClassifyOperation(got) != "SELECT" {
				t.Fatalf("comment boundary changed: %q, %v", got, err)
			}
			if got := StructuralFingerprint(stmt); got != "SELECT ?;" {
				t.Errorf("fingerprint = %q, want SELECT ?;", got)
			}
			if _, err := ValidateSingleStatement("SELECT 1;" + tc.sep + "SELECT 2"); err == nil {
				t.Error("accepted second statement after separator")
			}
			identifier := "left" + tc.sep + "right"
			if err := ValidateIdentifier(identifier); err == nil {
				t.Error("accepted separator in bare identifier")
			}
			quoted, err := QuoteBacktick(identifier)
			if tc.ascii && err == nil || !tc.ascii && (err != nil || quoted != "`"+identifier+"`") {
				t.Errorf("quoted identifier = %q, %v", quoted, err)
			}
			if !tc.ascii && !strings.Contains(StructuralFingerprint("SELECT "+quoted), identifier) {
				t.Error("fingerprint changed separator inside quoted identifier")
			}
		})
	}
}

func TestRedTeamRound2EscapeSingleQuotedControls(t *testing.T) {
	raw := "a'b\\c\x00\r\n\v\f\b\t\u2028\u2029"
	escaped := EscapeSQLSingleQuoted(raw)
	if strings.ContainsAny(escaped, "\x00\r\n\v\f\b\t") {
		t.Fatalf("EscapeSQLSingleQuoted retained raw ASCII controls: %q", escaped)
	}
	want := `a\'b\\c\0\r\n\v\f\b\t` + "\u2028\u2029"
	if escaped != want {
		t.Errorf("EscapeSQLSingleQuoted = %q, want %q", escaped, want)
	}
	stmt := "SELECT " + QuoteSQLSingleQuoted(raw) + ";"
	normalized, err := ValidateSingleStatement(stmt)
	if err != nil || normalized != "SELECT "+QuoteSQLSingleQuoted(raw) {
		t.Errorf("ValidateSingleStatement(%q) = %q, %v", stmt, normalized, err)
	}
}
