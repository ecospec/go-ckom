package chtype_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
)

func TestParseAndEqual(t *testing.T) {
	valid := []struct{ in, want string }{
		{"UInt64", "UInt64"},
		{"Decimal(18,4)", "Decimal(18, 4)"},
		{"Decimal64(4)", "Decimal64(4)"},
		{"DateTime64(3, 'UTC')", "DateTime64(3, 'UTC')"},
		{"LowCardinality(Nullable(String))", "LowCardinality(Nullable(String))"},
		{"Array(Tuple(id UInt64, tag String))", "Array(Tuple(id UInt64, tag String))"},
		{"Map(String, Array(UInt8))", "Map(String, Array(UInt8))"},
		{"Enum8('a' = 1, 'b' = -2)", "Enum8('a' = 1, 'b' = -2)"},
		{"JSON(max_dynamic_paths=10, max_dynamic_types=4, a.b Int64, SKIP c, SKIP REGEXP '^x')", "JSON(max_dynamic_paths=10, max_dynamic_types=4, a.b Int64, SKIP c, SKIP REGEXP '^x')"},
		{"AggregateFunction(quantile(0.95), Float64)", "AggregateFunction(quantile(0.95), Float64)"},
		{"QBit(Float32, 4)", "QBit(Float32, 4)"},
		{"Variant(String, Int64)", "Variant(Int64, String)"},
	}
	for _, tc := range valid {
		d, err := chtype.Parse(tc.in)
		if err != nil || d.Format() != tc.want {
			t.Errorf("Parse(%q) = (%q, %v), want (%q, nil)", tc.in, d.Format(), err, tc.want)
		}
	}
	if !chtype.MustParse("Decimal(18, 4)").Equal(chtype.MustParse("Decimal64(4)")) {
		t.Fatal("Decimal(18,4) should equal Decimal64(4)")
	}
	if !chtype.MustParse("Variant(String, Int64)").Equal(chtype.MustParse("Variant(Int64, String)")) {
		t.Fatal("Variant equality should ignore order")
	}
	invalid := []string{
		"", "UnknownType", "Nullable(Nullable(Int64))", "Nullable(Array(Int64))",
		"Decimal(0, 0)", "Decimal(10, 11)", "FixedString(0)", "DateTime64(10)",
		"Enum8('a' = 200)", "QBit(String, 4)", "Int64 trailing",
		strings.Repeat("Array(", 105) + "Int64" + strings.Repeat(")", 105),
	}
	for _, in := range invalid {
		if d, err := chtype.Parse(in); err == nil {
			t.Errorf("Parse(%q) unexpectedly succeeded: %s", in, d.Format())
		}
	}
}

func TestRebindAndFormatting(t *testing.T) {
	ts := time.Date(2025, 1, 2, 3, 4, 5, 123_000_000, time.UTC)
	d, err := chtype.RebindParameterType(chtype.MustParse("LowCardinality(DateTime('America/New_York'))"), ts)
	if err != nil || d.Format() != "DateTime('UTC')" {
		t.Fatalf("Rebind DateTime = (%q, %v)", d.Format(), err)
	}
	d64, err := chtype.RebindParameterType(chtype.MustParse("DateTime64(0, 'Asia/Tokyo')"), ts)
	if err != nil || d64.Format() != "DateTime64(3, 'UTC')" {
		t.Fatalf("Rebind DateTime64 = (%q, %v)", d64.Format(), err)
	}
	if _, err := chtype.RebindParameterType(chtype.MustParse("Array(DateTime('UTC'))"), []any{ts, "2025-01-02 03:04:05"}); err == nil {
		t.Fatal("expected mixed instant/string error")
	}
	cases := []struct {
		typ  string
		val  any
		http string
		sql  string
	}{
		{"UInt64", uint64(42), "42", "42"},
		{"Int16", int16(-7), "-7", "-7"},
		{"String", "a'b\nc", `a'b\nc`, `'a\'b\nc'`},
		{"Bool", true, "1", "true"},
		{"Array(UInt8)", []uint8{1, 2, 255}, "[1,2,255]", "[1,2,255]"},
		{"Decimal(18, 4)", cktype.MustParseDecimal("12.34"), "12.3400", "12.3400"},
		{"Nullable(String)", cktype.Null[string](), `\N`, "NULL"},
		{"Date", cktype.MustParseDate("2025-01-02"), "2025-01-02", "'2025-01-02'"},
		{"Map(String, Int64)", map[string]int64{"b": 2, "a": 1}, "{'a':1,'b':2}", "{'a':1,'b':2}"},
	}
	for _, tc := range cases {
		td := chtype.MustParse(tc.typ)
		if got, err := chtype.FormatHTTPParam(td, tc.val); err != nil || got != tc.http {
			t.Errorf("FormatHTTPParam(%s) = (%q, %v), want %q", tc.typ, got, err, tc.http)
		}
		if got, err := chtype.FormatSQLLiteral(td, tc.val); err != nil || got != tc.sql {
			t.Errorf("FormatSQLLiteral(%s) = (%q, %v), want %q", tc.typ, got, err, tc.sql)
		}
	}
	if got, err := chtype.FormatTypedSQLLiteral(chtype.MustParse("Decimal64(4)"), cktype.MustParseDecimal("1.5")); err != nil || got != "CAST('1.5000' AS Decimal(18, 4))" {
		t.Fatalf("FormatTypedSQLLiteral = (%q, %v)", got, err)
	}
	if _, err := chtype.FormatHTTPParam(chtype.MustParse("Int8"), int64(200)); err == nil {
		t.Fatal("expected Int8 overflow error")
	}
}
