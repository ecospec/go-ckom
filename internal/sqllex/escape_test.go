package sqllex

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestSQLStringEscapers(t *testing.T) {
	input := "é\\'\x00\b\f\n\r\t\v"
	wantSingle := `é\\\'` + "\x00\b\f\n\r\t\v"
	wantString := `é\\\'\0\b\f\n\r\t\v`
	for _, tt := range []struct {
		name, want string
		escape     func(string) string
		quote      func(string) string
	}{
		{"single", wantSingle, EscapeSQLSingleQuoted, QuoteSQLSingleQuoted},
		{"string", wantString, EscapeSQLString, QuoteSQLString},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.escape(input); got != tt.want {
				t.Errorf("escape(%q) = %q; want %q", input, got, tt.want)
			}
			if got := tt.quote(input); got != "'"+tt.want+"'" {
				t.Errorf("quote(%q) = %q; want single quotes around %q", input, got, tt.want)
			}
			if got := tt.quote(""); got != "''" {
				t.Errorf("quote(\"\") = %q; want two single quotes", got)
			}
		})
	}
}

func TestLikePatterns(t *testing.T) {
	input, escaped := `a%_\é`, `a\%\_\\é`
	for _, tt := range []struct {
		name, want, empty string
		pattern           func(string) string
	}{
		{"escape", escaped, "", EscapeLike},
		{"contains", "%" + escaped + "%", "%%", LikeContainsPattern},
		{"starts", escaped + "%", "%", LikeStartsWithPattern},
		{"ends", "%" + escaped, "%", LikeEndsWithPattern},
	} {
		if got := tt.pattern(input); got != tt.want {
			t.Errorf("%s(%q) = %q; want %q", tt.name, input, got, tt.want)
		}
		if got := tt.pattern(""); got != tt.empty {
			t.Errorf("%s(\"\") = %q; want %q", tt.name, got, tt.empty)
		}
	}
}

func TestParameterTextRoundTrip(t *testing.T) {
	// Model readQuoted followed by deserializeTextEscaped for these escapes.
	unescape := strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\n`, "\n", `\r`, "\r", `\t`, "\t", `\0`, "\x00")
	for _, tt := range []struct{ input, http, native string }{
		{"", "", "''"},
		{`\N`, `\\N`, `'\\\\N'`},
		{"\n", `\n`, `'\\n'`},
		{`\n`, `\\n`, `'\\\\n'`},
		{`'`, `'`, `'\''`},
		{`\`, `\\`, `'\\\\'`},
		{"é\t\r\x00", `é\t\r\0`, `'é\\t\\r\\0'`},
	} {
		wire := EscapeHTTPEscapedText(tt.input)
		if wire != tt.http || wire == HTTPEscapedTextNull || unescape.Replace(wire) != tt.input {
			t.Errorf("HTTP text for %q = %q; want %q and an exact round trip", tt.input, wire, tt.http)
		}
		dump := QuoteNativeFieldDump(wire)
		if dump != tt.native {
			t.Errorf("native field dump for %q = %q; want %q", tt.input, dump, tt.native)
		}
		restored := unescape.Replace(dump[1 : len(dump)-1])
		if restored != wire || unescape.Replace(restored) != tt.input {
			t.Errorf("native field dump for %q restored to %q", tt.input, restored)
		}
	}
	if HTTPEscapedTextNull != `\N` || QuoteNativeFieldDump(HTTPEscapedTextNull) != `'\\N'` {
		t.Error("native/HTTP NULL marker changed")
	}
	if got := EscapeNativeFieldDump("\n\r\t\x00\b\v"); got != `\n\r\t\0`+"\b\v" {
		t.Errorf("defensive Field dump escaping = %q", got)
	}
}

func TestFloat64SQL(t *testing.T) {
	for _, tt := range []struct {
		x    float64
		want string
	}{
		{math.NaN(), "nan"}, {math.Inf(1), "inf"}, {math.Inf(-1), "-inf"},
		{0, "0.0"}, {math.Copysign(0, -1), "-0.0"}, {-1, "-1.0"}, {-42, "-42.0"}, {1, "1.0"},
		{1.5, "1.5"}, {1e20, "1e+20"}, {math.SmallestNonzeroFloat64, "5e-324"},
	} {
		if got := FormatFloat64SQL(tt.x); got != tt.want {
			t.Errorf("FormatFloat64SQL(%g) = %q; want %q", tt.x, got, tt.want)
		}
		if got := string(AppendFloat64SQL([]byte("prefix.eE="), tt.x)); got != "prefix.eE="+tt.want {
			t.Errorf("AppendFloat64SQL(%g) = %q; want prefix plus %q", tt.x, got, tt.want)
		}
		if !math.IsNaN(tt.x) && !math.IsInf(tt.x, 0) {
			parsed, err := strconv.ParseFloat(tt.want, 64)
			if err != nil || math.Float64bits(parsed) != math.Float64bits(tt.x) {
				t.Errorf("float literal %q does not round-trip %g", tt.want, tt.x)
			}
		}
	}
}
