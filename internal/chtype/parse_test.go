package chtype

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func TestParseCanonical(t *testing.T) {
	cases := []struct{ input, want string }{
		{"Array ( Tuple(name String, score UInt8, at DateTime64(3,'UTC')) )", "Array(Tuple(name String, score UInt8, at DateTime64(3, 'UTC')))"},
		{"Tuple(name String, UInt8, tag LowCardinality(String))", ""},
		{"Tuple(String, name Array (UInt8), DateTime64(3, 'UTC'), Enum8('a,b' = 1))", "Tuple(String, name Array(UInt8), DateTime64(3, 'UTC'), Enum8('a,b' = 1))"},
		{"Tuple(x Int64, `y.a` Int64, `y.b` Int64)", ""},
		{"Tuple(`a``b` Int64, `x y` String)", ""},
		{"Tuple(`x` Int64)", "Tuple(x Int64)"},
		{"Nested(`a.b` Int64, c String)", ""},
		{"Nullable(LowCardinality(String))", ""},
		{"Nested(name String, score UInt8)", ""},
		{"Map(String, Array(UInt8))", ""},
		{"FixedString(8)", ""},
		{"FixedString(1048576)", ""},
		{"Decimal(10, 2)", ""},
		{"Decimal(76, 76)", ""},
		{"Decimal32(2)", ""},
		{"Decimal64(4)", ""},
		{"Decimal128(8)", ""},
		{"Decimal256(16)", ""},
		{"DateTime('UTC')", ""},
		{"DateTime64(3, 'UTC')", ""},
		{"DateTime64(0)", ""},
		{"DateTime64(9)", ""},
		{"Time64(6)", ""},
		{"Enum8('active' = 1, 'paused' = -2)", ""},
		{`Enum8('a\Nb'=1)`, `Enum8('a\\Nb' = 1)`},
		{`Enum8('a\xFFb'=1)`, `Enum8('a\xFFb' = 1)`},
		{"Enum16('big' = 1000)", ""},
		{"Enum8('min' = -128, 'max' = 127, '' = 0)", ""},
		{"Enum16('min'= -32768, 'max' =32767)", "Enum16('min' = -32768, 'max' = 32767)"},
		{`Enum8('a''b'=-1,'a\\b'=2,'a\nb'=3,'%;--/* */"` + "`" + `'=4,'a\%\_'=5,'a\zb'=6)`,
			`Enum8('a\'b' = -1, 'a\\b' = 2, 'a\x0Ab' = 3, '%;--/* */"` + "`" + `' = 4, 'a\\%\\_' = 5, 'a\\zb' = 6)`},
		{"AggregateFunction ( count )", "AggregateFunction(count)"},
		{"AggregateFunction(sum, UInt64)", ""},
		{"AggregateFunction(quantile(0.5), Float64)", ""},
		{"AggregateFunction(topK ( 10 ), String)", "AggregateFunction(topK(10), String)"},
		{"AggregateFunction(sequenceMatch('(?1)(?2)'), DateTime)", ""},
		{"AggregateFunction(f( 1e-3,'a,b)', -2), UInt8, String)", "AggregateFunction(f(1e-3, 'a,b)', -2), UInt8, String)"},
		{"SimpleAggregateFunction(sum, UInt64)", ""},
		{"SimpleAggregateFunction(sum, UInt8, UInt64)", ""},
		{"Object('json')", ""},
		{"QBit(Float32, 128)", ""},
		{"QBit(Float64, 9)", ""},
		{"QBit(BFloat16, 1)", ""},
		{"QBit(Float32, 1048576)", ""},
		{"Variant(UInt8, String, Int64, Array(Int8))", "Variant(Array(Int8), Int64, String, UInt8)"},
		{"Dynamic(max_types = 255)", "Dynamic(max_types=255)"},
		{"Dynamic ( )", "Dynamic"},
		{"JSON()", "JSON"},
		{"JSON(max_dynamic_paths=1048576)", ""},
		{"Nullable(JSON)", ""},
		{"JSON(SKIP z, z.b UInt8, SKIP REGEXP '^z', max_dynamic_types=255, a DateTime64(3, 'UTC'), SKIP a.b, SKIP REGEXP '^a', max_dynamic_paths = 0)",
			"JSON(max_dynamic_paths=0, max_dynamic_types=255, a DateTime64(3, 'UTC'), z.b UInt8, SKIP a.b, SKIP z, SKIP REGEXP '^a', SKIP REGEXP '^z')"},
		{"DateTime32('UTC')", ""},
		{"MultiPoint", ""},
		{"Geometry", ""},
		{"GEOMETRY", "Geometry"},
	}
	for k := Nothing; k < Kind(len(typeSpecs)); k++ {
		switch k {
		case FixedString, DateTime64, Time64, Decimal, Enum8, Enum16, Nullable, LowCardinality, Array,
			Tuple, Map, Nested, Variant, Object, QBit, SimpleAggregateFunction, AggregateFunction:
			continue
		}
		cases = append(cases, struct{ input, want string }{k.String(), k.String()})
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			d, err := Parse(" " + tc.input + " ")
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = tc.input
			}
			if got := d.Format(); got != want {
				t.Fatalf("Format = %q, want %q", got, want)
			}
			if d.String() != want || !d.Equal(MustParse(want)) || !d.Equal(d) {
				t.Fatalf("String or Equal failed for %q", d)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	for _, input := range []string{
		"", " ", "\x00String", "DateTime('UT\tC')", "String\x7f", "\nUInt8", "UInt8; DROP TABLE t",
		"UInt8 -- comment", "Array(/* x */UInt8)", "UInt8*/", "`UInt8`", `"UInt8"`,
		"Array(UInt8", "Array((UInt8)", "Array(UInt8) String", "Array(UInt8)String)", "UInt8)",
		"Tuple(UInt8,,String)", "Tuple(UInt8,)", "Tuple(,UInt8)", "Tuple()", "Array", "String()", "Object",
		"Nullable(UInt8, String)", "Nullable(Nullable(String))", "Nullable(LowCardinality(Nullable(String)))",
		"Nullable(SimpleAggregateFunction(max, Nullable(DateTime)))",
		"Nullable(LowCardinality(SimpleAggregateFunction(groupArrayArray, Array(UInt8))))",
		"Tuple('bad name' UInt8)", "Tuple(Array(UInt8) value)", "Tuple(1bad UInt8)", "Tuple(name Unknown)",
		"Tuple(x UInt8, x String)", "Tuple(`y.a` Int64, `y.a` String)", "Tuple(`x` Int64, x String)",
		"Tuple(`` Int64)", "Tuple(`a\\xFFb` Int64)", "Tuple(`UInt8`)",
		"Nested(UInt8)", "Nested(name Unknown)", "Nested(x UInt8, x UInt8)",
		"Map(String)", "Map(Nullable(String), UInt8)", "Map(LowCardinality(Nullable(String)), UInt8)",
		"Map(String, Unknown)", "Map(String, UInt8, UInt8)",
		"FixedString()", "FixedString(1, 2)", "FixedString(-1)", "FixedString(0)", "FixedString(01)",
		"FixedString(+1)", "FixedString(100000000000000000000000000000)",
		"FixedString(1048577)", "QBit(Float32, 1048577)", "JSON(max_dynamic_paths=1048577)",
		"Enum8('a\xffb' = 1)", "JSON(`a\\xFFb` String)",
		"Decimal(10)", "Decimal(10 2)", "Decimal(0, 0)", "Decimal(77, 1)", "Decimal(2, 3)",
		"Decimal32(1, 2)", "Decimal32(10)", "Decimal64(19)", "Decimal128(39)", "Decimal256(77)",
		"DateTime('UTC', 'extra')", "DateTime('UTC' trailing)", "DateTime('')", "DateTime(UTC)",
		"DateTime64(1, 'UTC', 'extra')", "DateTime64(10)", "DateTime64(-1)", "DateTime64(3,)",
		"Time64()", "Time64(1, 2)", "Time64(10)",
		"Enum8(active = 1)", "Enum8('bad\\\\)", "Enum8('active' = one)", "Enum8('a' 1)", "Enum8()",
		"Enum8('lo' = -129)", "Enum8('hi' = 128)", "Enum16('lo' = -32769)", "Enum16('hi' = 32768)",
		"Enum16('a' = 1.1)", "Enum8('a'=+2)", "Enum8('a'=01)", "Enum8('a'=1, 'a'=2)", "Enum16('a'=1, 'b'=1)",
		`Enum8('a\x41'=1,'aA'=2)`, `Enum8('a\x0'=1)`, `Enum8('a\x-z'=1)`, "Enum16('bad\\",
		"LowCardinality(LowCardinality(UInt8))", "Array(Unknown)",
		"Variant()", "Variant(UInt8,UInt8)", "Variant(Decimal32(2), Decimal(9,2))", "Variant(Array(Decimal32(2)), Array(Decimal(9,2)))",
		"Variant(Nullable(UInt8))", "Variant(Variant(UInt8))", "Variant(Nothing)", "Variant(Null)",
		"Dynamic(max_types=0)", "Dynamic(max_types=256)", "Dynamic(max_types)", "Dynamic(other=4)",
		"Dynamic(max_types=1,max_types=2)", "JSON(other=1)", "JSON(max_dynamic_paths=-1)",
		"JSON(max_dynamic_paths=0, max_dynamic_paths=1)", "JSON(max_dynamic_types=1, max_dynamic_types=2)",
		"JSON(max_dynamic_types=0)", "JSON(max_dynamic_types=256)", "JSON(a UInt8, a UInt8)",
		"JSON(a UInt8, SKIP a)", "JSON(SKIP a, SKIP a)", "JSON(SKIP REGEXP 'a', SKIP REGEXP 'a')",
		"JSON(SKIP REGEXP)", "JSON(SKIP 'a')", "JSON(SKIP .a)", "JSON(a..b UInt8)", "JSON(a.0b UInt8)",
		"JSON(a NoSuchType)", "JSON(a UInt8,)",
		"AggregateFunction(sum(), UInt64)", "AggregateFunction()", "AggregateFunction(count,)",
		"AggregateFunction(quantile(now()), Float64)", "SimpleAggregateFunction(sum)",
		"AggregateFunction(quantile(0.5 + 0.1), Float64)", "SimpleAggregateFunction(quantile(0.5), Float64)",
		"SimpleAggregateFunction(0bad, Float64)", "AggregateFunction(a-b, Float64)", "AggregateFunction(sum, Unknown)",
		"Object('json', 'extra')", "Object('xml')", "Object(json)", "QBit(Float32)", "QBit(Float32, nope)",
		"QBit(Float32, 0)", "QBit(Float32, -1)", "QBit(Int8, 4)", "QBit(UInt8, 8)", "QBit(Float32, 8, 4)", "QBit(BFloat16, 1, 0)", "QBit(BFloat16, 1, 2, 3)", "concat(String)",
	} {
		t.Run(fmt.Sprintf("%q", input), func(t *testing.T) {
			if d, err := Parse(input); err == nil || d.Kind() != Invalid {
				t.Fatalf("Parse accepted %q as %s", input, d)
			}
		})
	}
	for _, shape := range []string{
		"Array(UInt8)", "Map(String, UInt8)", "Tuple(UInt8)", "Nested(x UInt8)",
		"Variant(UInt8)", "Dynamic", "JSON",
	} {
		for _, wrapper := range []string{"Nullable", "LowCardinality", "Nullable(LowCardinality"} {
			if shape == "JSON" && wrapper == "Nullable" {
				continue
			}
			closing := strings.Repeat(")", strings.Count(wrapper, "(")+1)
			s := wrapper + "(" + shape + closing
			if _, err := Parse(s); err == nil {
				t.Errorf("accepted %s", s)
			}
		}
	}
}

func TestAggregateSignatures(t *testing.T) {
	for in, want := range map[string]string{
		" sum ":                "sum",
		"quantile (0.5, 0.9)":  "quantile(0.5, 0.9)",
		"f('a;--/* */', -0.1)": "f('a;--/* */', -0.1)",
	} {
		if got, err := NormalizeAggregateFunctionSignature(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, s := range []string{"", "1", "a.b", "sum()", "sum(1,)", "sum(1) extra", "sum';--'"} {
		if _, err := NormalizeAggregateFunctionSignature(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestCanonicalDecimalEquality(t *testing.T) {
	a := MustParse("Array(Variant(Decimal32(2), Decimal64(2)))")
	b := MustParse("Array(Variant(Decimal(9, 2), Decimal(18, 2)))")
	if !a.Equal(b) || a.Format() == b.Format() || a.Equal(MustParse("Array(Variant(Decimal32(1), Decimal64(2)))")) {
		t.Fatalf("unexpected decimal alias equality for %s and %s", a, b)
	}
}

func TestNesting(t *testing.T) {
	for _, depth := range []int{90, 100, 101, 5000} {
		s := strings.Repeat("Array(", depth) + "Int32" + strings.Repeat(")", depth)
		d, err := Parse(s)
		if depth > MaxNestingDepth {
			if err == nil || !strings.Contains(err.Error(), "nested deeper than 100") {
				t.Errorf("depth %d: %v", depth, err)
			}
		} else if err != nil || d.Format() != s {
			t.Errorf("depth %d: %v", depth, err)
		}
	}
}

func TestMustParsePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("MustParse accepted an unknown type")
		}
	}()
	MustParse("Unknown")
}

func TestDescriptorAccessorsAndOwnership(t *testing.T) {
	d := MustParse("Decimal32(3)")
	if d.Kind() != Decimal || d.Precision() != 9 || d.Scale() != 3 ||
		d.DecimalSpec() != (cktype.DecimalSpec{Precision: 9, Scale: 3}) || d.CanonicalDecimal().Format() != "Decimal(9, 3)" {
		t.Fatal(d)
	}
	for _, s := range []string{"DateTime", "DateTime64(7, 'UTC')", "DateTime64(2, 'Asia/Shanghai')"} {
		d := MustParse(s)
		spec, err := d.DateTime64Spec()
		loc, locErr := d.Location()
		if err != nil || locErr != nil || spec.Precision != d.Precision() || spec.Location != loc {
			t.Fatalf("%s = %v, %v", d, spec, err)
		}
	}
	if loc, _ := MustParse("DateTime").Location(); loc != time.UTC {
		t.Fatal(loc)
	}
	if _, err := MustParse("DateTime64(2, 'Bogus/Zone')").DateTime64Spec(); err == nil {
		t.Fatal("accepted unknown location")
	}
	if MustParse("FixedString(7)").FixedLen() != 7 {
		t.Fatal("incorrect FixedString length")
	}
	m := MustParse("Map(String, QBit(Float32, 7))")
	if m.Key().Kind() != String || m.Value().QBitDim() != 7 || m.Value().Elem().Kind() != Float32 {
		t.Fatal(m)
	}
	e := MustParse(`Enum8('a\'b'=1,'a\\b'=2,'a\x7F'=3)`)
	enum := e.EnumMembers()
	if !reflect.DeepEqual(enum, []EnumMember{{"a'b", 1}, {"a\\b", 2}, {"a\x7f", 3}}) {
		t.Fatal(enum)
	}
	enum[0].Name = "changed"
	tuple := MustParse("Tuple(x String, UInt8)")
	fields := tuple.TupleFields()
	if fields[0].Name != "x" || fields[1].Name != "" || fields[1].Type.Kind() != UInt8 {
		t.Fatal(fields)
	}
	fields[0] = Field{}
	nested := MustParse("Nested(x UInt8)")
	nested.NestedFields()[0] = Field{}
	agg := MustParse("AggregateFunction(topK(3), UInt8)")
	args := agg.AggArgs()
	if agg.AggFunc() != "topK(3)" || args[0].Kind() != UInt8 {
		t.Fatal(agg, args)
	}
	args[0] = TypeDesc{}
	count, err := Parse("AggregateFunction(count)")
	if err != nil || count.AggFunc() != "count" || len(count.AggArgs()) != 0 {
		t.Fatalf("count aggregate descriptor = %s, args = %v, error = %v", count, count.AggArgs(), err)
	}
	variant := MustParse("Variant(UInt8, String)")
	variant.Variants()[0] = TypeDesc{}
	json := MustParse("JSON(max_dynamic_paths=0, max_dynamic_types=3, a String, SKIP b, SKIP REGEXP 'c')")
	if json.MaxDynamicPaths() != 0 || !json.HasMaxDynamicPaths() || json.MaxDynamicTypes() != 3 ||
		MustParse("Dynamic(max_types=7)").MaxDynamicTypes() != 7 || MustParse("JSON").HasMaxDynamicPaths() {
		t.Fatal(json)
	}
	json.JSONHints()[0] = JSONHint{}
	json.JSONSkips()[0] = "changed"
	json.JSONSkipRegexps()[0] = "changed"
	for d, want := range map[TypeDesc]string{
		e:     `Enum8('a\'b' = 1, 'a\\b' = 2, 'a\x7F' = 3)`,
		tuple: "Tuple(x String, UInt8)", nested: "Nested(x UInt8)", agg: "AggregateFunction(topK(3), UInt8)",
		variant: "Variant(String, UInt8)", json: "JSON(max_dynamic_paths=0, max_dynamic_types=3, a String, SKIP b, SKIP REGEXP 'c')",
	} {
		if d.Format() != want {
			t.Errorf("accessor changed %q to %q", want, d)
		}
	}
	var zero TypeDesc
	if zero.Kind() != Invalid || zero.Precision() != 0 || zero.Scale() != 0 || zero.DecimalSpec() != (cktype.DecimalSpec{}) ||
		zero.CanonicalDecimal() != zero || zero.FixedLen() != 0 || zero.Timezone() != "" || zero.EnumMembers() != nil ||
		zero.Elem() != zero || zero.Key() != zero || zero.Value() != zero || zero.TupleFields() != nil ||
		zero.NestedFields() != nil || zero.Variants() != nil || zero.MaxDynamicTypes() != 0 || zero.MaxDynamicPaths() != 0 ||
		zero.HasMaxDynamicPaths() || zero.JSONHints() != nil || zero.JSONSkips() != nil || zero.JSONSkipRegexps() != nil ||
		zero.QBitDim() != 0 || zero.AggFunc() != "" || zero.AggArgs() != nil || zero.String() != "" || Kind(255).String() != "" ||
		zero.Equal(d) {
		t.Fatal("invalid descriptor did not return zero metadata")
	}
}

func FuzzParseRoundTrip(f *testing.F) {
	for _, seed := range []string{
		"UInt8", "Array(Tuple(a UInt8, b String))", "Variant(UInt8, Decimal32(3))", "JSON(a UInt8, SKIP REGEXP '^a')",
		"DateTime64(9, 'UTC')", "Enum8('a''b'=3)", "Enum16('bad\\", "UInt8;SELECT", "SimpleAggregateFunction(sum, Int8)",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		d, err := Parse(input)
		if err != nil {
			return
		}
		s := d.Format()
		again, err := Parse(s)
		if err != nil || !d.Equal(again) {
			t.Fatalf("round trip %q -> %q: %v", input, s, err)
		}
	})
}

func TestParseSQLAliasesAndCaseInsensitivity(t *testing.T) {
	cases := []struct{ input, want string }{
		// Case-insensitive canonical types
		{"bool", "Bool"},
		{"BOOL", "Bool"},
		{"boolean", "Bool"},
		{"BOOLEAN", "Bool"},
		{"date", "Date"},
		{"date32", "Date32"},
		{"datetime", "DateTime"},
		{"datetime('UTC')", "DateTime('UTC')"},
		{"datetime32", "DateTime32"},
		{"datetime32('UTC')", "DateTime32('UTC')"},
		{"datetime64(3, 'UTC')", "DateTime64(3, 'UTC')"},
		{"decimal(10, 2)", "Decimal(10, 2)"},
		{"decimal32(2)", "Decimal32(2)"},
		{"decimal64(4)", "Decimal64(4)"},
		{"decimal128(8)", "Decimal128(8)"},
		{"decimal256(16)", "Decimal256(16)"},
		{"enum('a' = 1, 'b' = -2)", "Enum8('a' = 1, 'b' = -2)"},
		{"ENUM('a' = 1000)", "Enum16('a' = 1000)"},
		{"json", "JSON"},
		{"time", "Time"},
		{"time64(6)", "Time64(6)"},

		// Integer aliases
		{"INT", "Int32"},
		{"int(11)", "Int32"},
		{"INT SIGNED", "Int32"},
		{"INT UNSIGNED", "UInt32"},
		{"INTEGER", "Int32"},
		{"integer(10)", "Int32"},
		{"INTEGER SIGNED", "Int32"},
		{"INTEGER UNSIGNED", "UInt32"},
		{"MEDIUMINT", "Int32"},
		{"MEDIUMINT SIGNED", "Int32"},
		{"MEDIUMINT UNSIGNED", "UInt32"},
		{"BIGINT", "Int64"},
		{"bigint(20)", "Int64"},
		{"BIGINT SIGNED", "Int64"},
		{"BIGINT UNSIGNED", "UInt64"},
		{"SMALLINT", "Int16"},
		{"SMALLINT SIGNED", "Int16"},
		{"SMALLINT UNSIGNED", "UInt16"},
		{"TINYINT", "Int8"},
		{"TINYINT(1)", "Int8"},
		{"TINYINT SIGNED", "Int8"},
		{"TINYINT UNSIGNED", "UInt8"},
		{"INT1", "Int8"},
		{"INT1 SIGNED", "Int8"},
		{"INT1 UNSIGNED", "UInt8"},
		{"BYTE", "Int8"},
		{"SIGNED", "Int64"},
		{"UNSIGNED", "UInt64"},
		{"BIT", "UInt64"},
		{"SET", "UInt64"},
		{"YEAR", "UInt16"},
		{"YEAR(4)", "UInt16"},

		// Float aliases
		{"FLOAT", "Float32"},
		{"FLOAT(10)", "Float32"},
		{"REAL", "Float32"},
		{"SINGLE", "Float32"},
		{"DOUBLE", "Float64"},
		{"DOUBLE(10, 2)", "Float64"},
		{"DOUBLE PRECISION", "Float64"},

		// Decimal aliases
		{"DEC", "Decimal(10, 0)"},
		{"DEC(12)", "Decimal(12, 0)"},
		{"DEC(12, 4)", "Decimal(12, 4)"},
		{"NUMERIC", "Decimal(10, 0)"},
		{"NUMERIC(18)", "Decimal(18, 0)"},
		{"NUMERIC(18, 6)", "Decimal(18, 6)"},
		{"FIXED", "Decimal(10, 0)"},
		{"FIXED(8, 2)", "Decimal(8, 2)"},

		// Temporal / Network / Geo aliases
		{"TIMESTAMP", "DateTime"},
		{"TIMESTAMP('UTC')", "DateTime('UTC')"},
		{"TIMESTAMP(3)", "DateTime64(3)"},
		{"TIMESTAMP(6, 'Asia/Tokyo')", "DateTime64(6, 'Asia/Tokyo')"},
		{"INET4", "IPv4"},
		{"INET6", "IPv6"},
		{"GEOMETRY", "Geometry"},

		// String / Binary aliases
		{"BINARY(8)", "FixedString(8)"},
		{"BINARY LARGE OBJECT", "String"},
		{"BINARY VARYING(64)", "String"},
		{"BLOB", "String"},
		{"BYTEA", "String"},
		{"CHAR", "String"},
		{"CHAR(10)", "String"},
		{"CHAR LARGE OBJECT", "String"},
		{"CHAR VARYING(100)", "String"},
		{"CHARACTER", "String"},
		{"CHARACTER LARGE OBJECT", "String"},
		{"CHARACTER VARYING(50)", "String"},
		{"CLOB", "String"},
		{"LONGBLOB", "String"},
		{"LONGTEXT", "String"},
		{"MEDIUMBLOB", "String"},
		{"MEDIUMTEXT", "String"},
		{"NATIONAL CHAR", "String"},
		{"NATIONAL CHAR(10)", "String"},
		{"NATIONAL CHAR VARYING(20)", "String"},
		{"NATIONAL CHARACTER", "String"},
		{"NATIONAL CHARACTER LARGE OBJECT", "String"},
		{"NATIONAL CHARACTER VARYING(30)", "String"},
		{"NCHAR", "String"},
		{"NCHAR LARGE OBJECT", "String"},
		{"NCHAR VARYING(16)", "String"},
		{"NVARCHAR(32)", "String"},
		{"TEXT", "String"},
		{"TINYBLOB", "String"},
		{"TINYTEXT", "String"},
		{"VARBINARY(16)", "String"},
		{"VARCHAR(255)", "String"},
		{"VARCHAR2(128)", "String"},

		// Composite with aliases
		{"Tuple(a INT UNSIGNED, b VARCHAR(10), DOUBLE PRECISION)", "Tuple(a UInt32, b String, Float64)"},
		{"Array(NUMERIC(10, 2))", "Array(Decimal(10, 2))"},
		{"Nullable(BINARY(4))", "Nullable(FixedString(4))"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			d, err := Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.input, err)
			}
			if got := d.Format(); got != tc.want {
				t.Fatalf("Parse(%q).Format() = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
	// GEOMETRY is case-sensitive in ClickHouse
	for _, bad := range []string{"geometry", "Geometry()", "BINARY", "int64", "string"} {
		if d, err := Parse(bad); err == nil {
			t.Fatalf("Parse(%q) unexpectedly succeeded as %s", bad, d)
		}
	}
	if !MustParse("DateTime32").Equal(MustParse("DateTime")) {
		t.Fatal("DateTime32 should equal DateTime canonically")
	}
}

func TestParseTupleUnnamedSignedUnsignedAliases(t *testing.T) {
	cases := []struct{ input, want string }{
		{"Tuple(INT SIGNED)", "Tuple(Int32)"},
		{"Tuple(INT UNSIGNED)", "Tuple(UInt32)"},
		{"Tuple(INTEGER SIGNED)", "Tuple(Int32)"},
		{"Tuple(INTEGER UNSIGNED)", "Tuple(UInt32)"},
		{"Tuple(MEDIUMINT SIGNED)", "Tuple(Int32)"},
		{"Tuple(MEDIUMINT UNSIGNED)", "Tuple(UInt32)"},
		{"Tuple(BIGINT SIGNED)", "Tuple(Int64)"},
		{"Tuple(BIGINT UNSIGNED)", "Tuple(UInt64)"},
		{"Tuple(SMALLINT SIGNED)", "Tuple(Int16)"},
		{"Tuple(SMALLINT UNSIGNED)", "Tuple(UInt16)"},
		{"Tuple(TINYINT SIGNED)", "Tuple(Int8)"},
		{"Tuple(TINYINT UNSIGNED)", "Tuple(UInt8)"},
		{"Tuple(INT1 SIGNED)", "Tuple(Int8)"},
		{"Tuple(INT1 UNSIGNED)", "Tuple(UInt8)"},
		{"Tuple(INT UNSIGNED, INT SIGNED)", "Tuple(UInt32, Int32)"},
		{"Tuple(INT UNSIGNED(10), INT INT)", "Tuple(UInt32, INT Int32)"},
		{"Tuple(SIGNED Int64, UNSIGNED String)", "Tuple(SIGNED Int64, UNSIGNED String)"},
		{"Nested(a INT UNSIGNED, b BIGINT SIGNED)", "Nested(a UInt32, b Int64)"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			d, err := Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.input, err)
			}
			if got := d.Format(); got != tc.want {
				t.Fatalf("Parse(%q).Format() = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
	if d, err := Parse("Nested(INT)"); err == nil {
		t.Fatalf("Parse(\"Nested(INT)\") unexpectedly succeeded as %s", d)
	}
}
