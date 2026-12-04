package chtype

import (
	"strings"
	"testing"
)

func TestRedTeamTypeParserDepthBombs(t *testing.T) {
	buildNested := func(prefix, inner, suffix string, depth int) string {
		var b strings.Builder
		b.Grow(len(prefix)*depth + len(inner) + len(suffix)*depth)
		for range depth {
			b.WriteString(prefix)
		}
		b.WriteString(inner)
		for range depth {
			b.WriteString(suffix)
		}
		return b.String()
	}

	bombs := []struct {
		name string
		expr string
	}{
		{"array_2000", buildNested("Array(", "UInt8", ")", 2000)},
		{"nullable_tuple_1000", buildNested("Nullable(Tuple(", "Int32", "))", 1000)},
		{"map_1500", buildNested("Map(String, ", "Int64", ")", 1500)},
		{"tuple_deep_1000", buildNested("Tuple(Int32, ", "String", ")", 1000)},
		{"agg_array_2000", "AggregateFunction(groupArray, " + buildNested("Array(", "String", ")", 2000) + ")"},
		{"simple_agg_2000", "SimpleAggregateFunction(any, " + buildNested("Array(", "String", ")", 2000) + ")"},
		{"unclosed_parens_2000", strings.Repeat("Array(", 2000) + "Int32"},
		{"at_limit_plus_one", buildNested("Array(", "UInt8", ")", MaxNestingDepth+2)},
	}

	for _, tc := range bombs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.expr); err == nil {
				t.Fatalf("Parse succeeded for depth bomb %s (MaxNestingDepth=%d)", tc.name, MaxNestingDepth)
			}
		})
	}

	t.Run("agg_signature_depth_bomb", func(t *testing.T) {
		deep := "groupArray(" + buildNested("Array(", "Int32", ")", 2000) + ")"
		if _, err := NormalizeAggregateFunctionSignature(deep); err == nil {
			t.Fatal("NormalizeAggregateFunctionSignature accepted depth=2000 expression")
		}
	})
}

func TestRedTeamTypeParserBoundsAndMalformed(t *testing.T) {
	badTypes := []struct {
		name string
		expr string
	}{
		// Enum malformed/unterminated/out-of-range/duplicate
		{"enum8_unterminated", "Enum8('a' = 1, 'unterminated = 2)"},
		{"enum8_escaped_quote", `Enum8('a\' = 1)`},
		{"enum8_invalid_utf8", "Enum8('a\xff' = 1)"},
		{"enum8_control_char", "Enum8('a\n' = 1)"},
		{"enum8_overflow_pos", "Enum8('a' = 128)"},
		{"enum8_overflow_neg", "Enum8('a' = -129)"},
		{"enum16_overflow_pos", "Enum16('a' = 32768)"},
		{"enum16_overflow_neg", "Enum16('a' = -32769)"},
		{"enum8_dup_name", "Enum8('a' = 1, 'a' = 2)"},
		{"enum8_dup_val", "Enum8('a' = 1, 'b' = 1)"},
		{"enum8_empty", "Enum8()"},
		{"enum16_empty", "Enum16()"},

		// Decimal bounds
		{"decimal_0_0", "Decimal(0, 0)"},
		{"decimal_neg_p", "Decimal(-1, 0)"},
		{"decimal_neg_s", "Decimal(10, -1)"},
		{"decimal_scale_gt_prec", "Decimal(10, 11)"},
		{"decimal_999_999", "Decimal(999, 999)"},
		{"decimal_over_max_76", "Decimal(77, 0)"},
		{"decimal32_10", "Decimal32(10)"},
		{"decimal64_19", "Decimal64(19)"},
		{"decimal128_39", "Decimal128(39)"},
		{"decimal256_77", "Decimal256(77)"},

		// FixedString / QBit negative, zero, extreme sizes & integer overflow
		{"fixedstring_0", "FixedString(0)"},
		{"fixedstring_neg", "FixedString(-1)"},
		{"fixedstring_huge_1gb", "FixedString(1000000000)"},
		{"fixedstring_uint64_overflow", "FixedString(99999999999999999999999)"},
		{"qbit_0", "QBit(Float32, 0)"},
		{"qbit_neg", "QBit(Float32, -1)"},
		{"qbit_huge_1gb", "QBit(Float32, 1000000000)"},
		{"qbit_bad_elem", "QBit(String, 4)"},

		// Variant / Dynamic / JSON invalid parameters
		{"variant_empty", "Variant()"},
		{"dynamic_zero", "Dynamic(max_types=0)"},
		{"dynamic_neg", "Dynamic(max_types=-1)"},
		{"dynamic_999999", "Dynamic(max_types=999999)"},
		{"dynamic_overflow", "Dynamic(max_types=99999999999999999999999)"},
		{"json_neg_paths", "JSON(max_dynamic_paths=-1)"},
		{"json_huge_paths", "JSON(max_dynamic_paths=999999999)"},
		{"json_neg_types", "JSON(max_dynamic_types=-1)"},
		{"json_huge_types", "JSON(max_dynamic_types=999999)"},
		{"json_skip_sqli", "JSON(SKIP a.b; DROP TABLE x)"},

		// Other parameter bounds / invalid nesting
		{"datetime64_neg", "DateTime64(-1)"},
		{"datetime64_huge", "DateTime64(999)"},
		{"tuple_empty", "Tuple()"},
		{"lowcardinality_array", "LowCardinality(Array(Int32))"},
		{"nullable_array", "Nullable(Array(Int32))"},
		{"trailing_garbage", "Int32; DROP TABLE x"},
		{"empty_type", ""},
	}

	for _, tc := range badTypes {
		t.Run(tc.name, func(t *testing.T) {
			if desc, err := Parse(tc.expr); err == nil {
				t.Errorf("Parse(%q) succeeded with %+v, want error", tc.expr, desc)
			}
		})
	}
}

func TestRedTeamTypeParserQuotedEscapeN(t *testing.T) {
	// In ClickHouse SQL single-quoted strings, '\N' is NOT a special escape (unlike '\n');
	// ClickHouse treats unknown '\X' inside single quotes as literal 'X' or preserves literal text,
	// whereas stripping '\' before 'N' makes 'a\Nb' resolve identically to 'ab' vs 'aNb'.
	desc, err := Parse(`Enum8('a\Nb' = 1)`)
	if err != nil {
		// Rejecting unknown escape is safe; silently dropping '\' and accepting "ab" is wrong.
		return
	}
	if _, err := FormatSQLLiteral(desc, "ab"); err == nil {
		t.Fatal(`Enum8('a\Nb' = 1) matched enum label "ab" because '\\N' was silently stripped to ""`)
	}
}

func FuzzParseType(f *testing.F) {
	seeds := []string{
		"Int32",
		"Nullable(String)",
		"Array(Tuple(a Int32, b Map(String, Decimal(18, 4))))",
		"Enum8('a' = 1, 'b\\'c' = -2)",
		"JSON(max_dynamic_paths=10, SKIP a.b, SKIP REGEXP '^x')",
		"Variant(Int32, String, Array(UInt64))",
		"Dynamic(max_types=16)",
		"FixedString(16)",
		"QBit(Float32, 8)",
		"AggregateFunction(quantiles(0.5, 0.9), Float64)",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, typeExpr string) {
		_, _ = NormalizeAggregateFunctionSignature(typeExpr)
		desc, err := Parse(typeExpr)
		if err != nil {
			return
		}
		_, _ = FormatHTTPParam(desc, nil)
		_, _ = FormatNativeParam(desc, nil)
		_, _ = FormatSQLLiteral(desc, nil)
	})
}
