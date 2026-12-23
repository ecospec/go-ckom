package chtype

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func TestStorageShells(t *testing.T) {
	for _, tc := range []struct {
		decl, storage, value string
		nullable, numeric    bool
	}{
		{"Nullable(LowCardinality(String))", "Nullable(String)", "String", true, false},
		{"LowCardinality(Nullable(DateTime))", "Nullable(DateTime)", "DateTime", true, false},
		{"Nullable(SimpleAggregateFunction(max, LowCardinality(DateTime('Asia/Shanghai'))))", "Nullable(DateTime('Asia/Shanghai'))", "DateTime('Asia/Shanghai')", true, false},
		{"LowCardinality(SimpleAggregateFunction(max, Nullable(DateTime)))", "Nullable(DateTime)", "DateTime", true, false},
		{"SimpleAggregateFunction(sum, UInt8, UInt64)", "UInt64", "UInt64", false, true},
		{"SimpleAggregateFunction(max, Nullable(Decimal64(5)))", "Nullable(Decimal64(5))", "Decimal64(5)", true, true},
		{"AggregateFunction(sum, UInt64)", "AggregateFunction(sum, UInt64)", "AggregateFunction(sum, UInt64)", false, false},
		{"Variant(UInt8)", "Variant(UInt8)", "Variant(UInt8)", true, false},
		{"Dynamic", "Dynamic", "Dynamic", true, false},
		{"Null", "Null", "Null", true, false},
		{"Nothing", "Nothing", "Nothing", true, false},
		{"Bool", "Bool", "Bool", false, false},
		{"BFloat16", "BFloat16", "BFloat16", false, true},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			d := MustParse(tc.decl)
			if s := UnwrapStorage(d); s.Format() != tc.storage {
				t.Errorf("storage %s want %s", s, tc.storage)
			}
			if v := UnwrapValueType(d); v.Format() != tc.value {
				t.Errorf("value %s want %s", v, tc.value)
			}
			if IsNullable(d) != tc.nullable || IsNumeric(d) != tc.numeric || d.Format() != tc.decl {
				t.Fatal(d)
			}
		})
	}
	if d := UnwrapLowCardinality(MustParse("LowCardinality(SimpleAggregateFunction(max, Nullable(UInt8)))")); d.Kind() != SimpleAggregateFunction {
		t.Fatal(d)
	}
	if d := UnwrapSimpleAggregate(MustParse("SimpleAggregateFunction(max, SimpleAggregateFunction(min, UInt8, LowCardinality(UInt16)))")); d.Format() != "LowCardinality(UInt16)" {
		t.Fatal(d)
	}
}

func TestRebindInstantUTC(t *testing.T) {
	for _, tc := range []struct{ input, whole, fractional string }{
		{"DateTime", "DateTime('UTC')", "DateTime('UTC')"},
		{"DateTime('Asia/Shanghai')", "DateTime('UTC')", "DateTime('UTC')"},
		{"DateTime64(0)", "DateTime64(0, 'UTC')", "DateTime64(3, 'UTC')"},
		{"DateTime64(2, 'Asia/Shanghai')", "DateTime64(2, 'UTC')", "DateTime64(3, 'UTC')"},
		{"DateTime64(8)", "DateTime64(8, 'UTC')", "DateTime64(8, 'UTC')"},
		{"Nullable(LowCardinality(DateTime))", "Nullable(DateTime('UTC'))", "Nullable(DateTime('UTC'))"},
		{"LowCardinality(Nullable(DateTime))", "Nullable(DateTime('UTC'))", "Nullable(DateTime('UTC'))"},
		{"SimpleAggregateFunction(max, Nullable(LowCardinality(DateTime)))", "Nullable(DateTime('UTC'))", "Nullable(DateTime('UTC'))"},
		{"Nullable(SimpleAggregateFunction(max, DateTime64(9, 'Asia/Shanghai')))", "Nullable(DateTime64(9, 'UTC'))", "Nullable(DateTime64(9, 'UTC'))"},
		{"LowCardinality(UInt8)", "UInt8", "UInt8"},
	} {
		d := MustParse(tc.input)
		if got := RebindInstantUTC(d, false); got.Format() != tc.whole {
			t.Errorf("%s whole = %s, want %s", d, got, tc.whole)
		}
		if got := RebindInstantUTC(d, true); got.Format() != tc.fractional {
			t.Errorf("%s fractional = %s, want %s", d, got, tc.fractional)
		}
	}
}

func TestRebindParameterType(t *testing.T) {
	whole := time.Unix(1, 0)
	sub := time.Unix(-1, 999_000_000)
	dt := cktype.MustParseDateTime64("1969-12-31 23:59:59.999999", 6)
	dtWhole := cktype.MustParseDateTime64("1970-01-01 00:00:00.000", 3)
	const wall = "2020-01-01 12:00:00"
	for _, tc := range []struct {
		name, desc string
		val        any
		want       string
	}{
		{"seconds", "DateTime('Asia/Shanghai')", whole, "DateTime('UTC')"},
		{"subseconds-datetime-preserved", "DateTime", sub, "DateTime('UTC')"},
		{"submillisecond-datetime-preserved", "DateTime", time.Unix(1, 1), "DateTime('UTC')"},
		{"subseconds-dt64-promoted", "DateTime64(0)", sub, "DateTime64(3, 'UTC')"},
		{"wide-precision", "DateTime64(7)", cktype.Some(new(dt)), "DateTime64(7, 'UTC')"},
		{"datetime64-whole", "DateTime", dtWhole, "DateTime('UTC')"},
		{"nullable-outside", "Nullable(LowCardinality(DateTime64(2)))", new(sub), "Nullable(DateTime64(3, 'UTC'))"},
		{"nullable-inside", "SimpleAggregateFunction(max, Nullable(DateTime))", cktype.Some(sub), "Nullable(DateTime('UTC'))"},
		{"null", "LowCardinality(Nullable(DateTime))", cktype.Null[time.Time](), "Nullable(DateTime)"},
		{"strings", "LowCardinality(DateTime('Asia/Shanghai'))", wall, "DateTime('Asia/Shanghai')"},
		{"empty", "Array(LowCardinality(DateTime))", []time.Time{}, "Array(DateTime)"},
		{"array", "Array(LowCardinality(Nullable(DateTime)))", []any{whole, new(sub), cktype.Null[time.Time]()}, "Array(Nullable(DateTime('UTC')))"},
		{"array-of-tuple", "Array(Tuple(a DateTime, b DateTime64(0)))", [][]time.Time{{whole, sub}, {whole, whole}}, "Array(Tuple(a DateTime('UTC'), b DateTime64(3, 'UTC')))"},
		{"array-of-array", "Array(Array(DateTime64(1)))", [][]time.Time{{whole}, {sub}}, "Array(Array(DateTime64(3, 'UTC')))"},
		{"map-independent", "Map(DateTime, DateTime64(2))", map[time.Time]time.Time{whole: sub}, "Map(DateTime('UTC'), DateTime64(3, 'UTC'))"},
		{"map-key-string", "Map(DateTime('Asia/Shanghai'), DateTime64(0))", map[string]time.Time{wall: sub}, "Map(DateTime('Asia/Shanghai'), DateTime64(3, 'UTC'))"},
		{"map-value-string", "Map(DateTime, DateTime('Asia/Shanghai'))", []cktype.MapEntry[time.Time, string]{{Key: whole, Value: wall}}, "Map(DateTime('UTC'), DateTime('Asia/Shanghai'))"},
		{"tuple-independent", "Tuple(a DateTime, b DateTime64(0), c DateTime('Asia/Shanghai'))", [3]any{whole, sub, wall}, "Tuple(a DateTime('UTC'), b DateTime64(3, 'UTC'), c DateTime('Asia/Shanghai'))"},
		{"numeric", "SimpleAggregateFunction(sum, UInt8)", 1, "UInt8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := MustParse(tc.desc)
			got, err := RebindParameterType(d, tc.val)
			if err != nil || got.Format() != tc.want || !d.Equal(MustParse(tc.desc)) {
				t.Fatalf("got %s, %v, want %s", got, err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		desc string
		val  any
	}{
		{"Array(DateTime)", []any{whole, wall}},
		{"Array(Array(DateTime))", []any{[]any{whole}, []any{wall}}},
		{"Array(Tuple(a DateTime, b DateTime))", []any{[]any{whole, wall}}},
		{"Array(LowCardinality(Nullable(DateTime)))", []any{cktype.Some(whole), cktype.Some(wall)}},
		{"Map(DateTime, UInt8)", []cktype.MapEntry[any, int]{{Key: whole, Value: 1}, {Key: wall, Value: 2}}},
		{"Map(String, Tuple(a DateTime, b UInt8))", map[string]any{"a": []any{wall, 1}, "b": []any{whole, 2}}},
		{"Map(String, DateTime)", map[string]any{"a": whole, "b": wall}},
	} {
		_, err := RebindParameterType(MustParse(tc.desc), tc.val)
		if err == nil || !strings.Contains(err.Error(), "mixes datetime instants with datetime strings") {
			t.Errorf("%s mixed values: %v", tc.desc, err)
		}
	}
	for _, tc := range []struct {
		desc string
		val  any
	}{
		{"Array(UInt8)", 0},
		{"Map(UInt8, String)", []int{}},
		{"Tuple(UInt8, String)", [1]int{1}},
		{"Nullable(DateTime)", cktype.None[time.Time]()},
		{"Array(DateTime)", []any{cktype.None[time.Time]()}},
		{"Array(Array(Nothing))", [][]struct{}{{}, make([]struct{}, maxCollectionItems)}},
		{"Array(Map(UInt8, Nothing))", []any{map[int]any{}, tooManyMapEntries()}},
	} {
		if _, err := RebindParameterType(MustParse(tc.desc), tc.val); err == nil {
			t.Errorf("accepted invalid %s value", tc.desc)
		}
	}
	if _, err := RebindParameterType(TypeDesc{}, nil); err == nil {
		t.Fatal("accepted invalid descriptor")
	}
}

func tooManyMapEntries() any {
	// A slice represents an ordered Map, including repeated keys.
	return make([]cktype.MapEntry[struct{}, struct{}], maxCollectionItems)
}
