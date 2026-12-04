package sqllex

import (
	"strings"
	"testing"
)

func TestIdentifiers(t *testing.T) {
	for _, name := range []string{"a", "_", "_x2", "CamelCase_123", strings.Repeat("x", 101)} {
		if err := ValidateIdentifierRole(name, "function"); err != nil {
			t.Errorf("ValidateIdentifierRole(%q) = %v", name, err)
		}
		if got, err := QuoteIdentifier(name); err != nil || got != "`"+name+"`" {
			t.Errorf("QuoteIdentifier(%q) = %q, %v", name, got, err)
		}
	}
	for _, name := range []string{
		"", "1a", "a b", "a.b", "a`b", "a'b", `a"b`, "a-b", "a$", "élément", "a你好", "a\u2028", "a\u2029", "a\n", "a\x00", "a\xff",
	} {
		if err := ValidateIdentifier(name); err == nil {
			t.Errorf("ValidateIdentifier accepted %q", name)
		}
		if got, err := QuoteIdentifier(name); err == nil || got != "" {
			t.Errorf("QuoteIdentifier(%q) = %q, %v; want an error and empty output", name, got, err)
		}
	}
	for _, role := range []string{"", "identifier", "nested column", "function", "aggregate function", "simple aggregate function", "table"} {
		want := role
		if role == "" || role == "identifier" {
			want = "SQL identifier"
		}
		if err := ValidateIdentifierRole("0bad", role); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ValidateIdentifierRole(0bad, %q) = %v; want an error mentioning %q", role, err, want)
		}
	}
}

func TestQuoteBacktick(t *testing.T) {
	for _, tt := range []struct{ name, want string }{
		{"a`b``", "`a``b`````"},
		{"pré fix.'\"\u2028", "`pré fix.'\"\u2028`"},
		{"a\\`b\\", "`a\\\\``b\\\\`"},
	} {
		got, err := QuoteBacktick(tt.name)
		if err != nil || got != tt.want {
			t.Errorf("QuoteBacktick(%q) = %q, %v; want %q", tt.name, got, err, tt.want)
		}
		if normalized, err := ValidateSingleStatement("SELECT " + got + ";"); err != nil || normalized != "SELECT "+got {
			t.Errorf("quoted identifier %q failed SQL lexing: %q, %v", got, normalized, err)
		}
	}
	for _, name := range []string{"", "before\x00after", "a\rb", "a\nb", "a\tb", "a\x1fb", "a\x7fb", "a\xffb"} {
		if got, err := QuoteBacktick(name); err == nil || got != "" {
			t.Errorf("QuoteBacktick(%q) = %q, %v; want an error", name, got, err)
		}
	}
}

func TestQuoteQualified(t *testing.T) {
	if got, err := QuoteQualified("db", "table", "col_1"); err != nil || got != "`db`.`table`.`col_1`" {
		t.Errorf("QuoteQualified = %q, %v", got, err)
	}
	if _, err := QuoteQualified(); err == nil {
		t.Error("QuoteQualified accepted no parts")
	}
	if _, err := QuoteQualified("a.b"); err == nil {
		t.Error("QuoteQualified accepted a dotted part")
	}
	for name, want := range map[string]string{"a": "`a`", "db.table": "`db`.`table`", "db.table.col": "`db`.`table`.`col`"} {
		if got, err := QuoteQualifiedName(name); err != nil || got != want {
			t.Errorf("QuoteQualifiedName(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"", ".", ".a", "a.", "a..b", "a.1b", "a.b `"} {
		if got, err := QuoteQualifiedName(name); err == nil || got != "" {
			t.Errorf("QuoteQualifiedName(%q) = %q, %v; want an error", name, got, err)
		}
	}
}

func TestValidateJoinSeparator(t *testing.T) {
	for _, sep := range []string{",", " ", "\t\n\r\v\f ,()", "\u00a0\u2028 ,"} {
		if err := ValidateJoinSeparator(sep); err != nil {
			t.Errorf("ValidateJoinSeparator(%q) = %v", sep, err)
		}
	}
	for _, sep := range []string{"", " OR ", ";", "--", "#", "/* */", "'", "`", "+", ",\x00"} {
		if err := ValidateJoinSeparator(sep); err == nil {
			t.Errorf("ValidateJoinSeparator accepted %q", sep)
		}
	}
}

func TestQueryAndSessionIDs(t *testing.T) {
	for _, validator := range []struct {
		label string
		check func(string) error
	}{{"query_id", ValidateQueryID}, {"session_id", ValidateSessionID}} {
		t.Run(validator.label, func(t *testing.T) {
			for _, id := range []string{"0", "-", "_", "a_Z0-9", strings.Repeat("a", 100)} {
				if err := validator.check(id); err != nil {
					t.Errorf("rejected %q: %v", id, err)
				}
			}
			for _, id := range []string{"", strings.Repeat("a", 101), "a.b", "a b", "'", "a\n", "a\u2028", "x\x00", "é"} {
				if err := validator.check(id); err == nil || !strings.Contains(err.Error(), validator.label) {
					t.Errorf("validation of %q = %v; want a %s error", id, err, validator.label)
				}
			}
		})
	}
}

func TestValidateQueryParamKey(t *testing.T) {
	for _, key := range []string{"_", "z2_Z", "_" + strings.Repeat("9", 99)} {
		if err := ValidateQueryParamKey(key); err != nil {
			t.Errorf("ValidateQueryParamKey(%q) = %v", key, err)
		}
	}
	for _, key := range []string{"", "0a", "a-b", "á", "a\x00", "a\n", "a\u2028", strings.Repeat("a", 101)} {
		if err := ValidateQueryParamKey(key); err == nil {
			t.Errorf("ValidateQueryParamKey accepted %q", key)
		}
	}
}
