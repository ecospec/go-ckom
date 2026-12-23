package chtype

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

const uuidExample = "00112233-4455-6677-8899-aabbccddeeff"

func mustGeo(v any) cktype.Geometry {
	g, err := cktype.NewGeometry(v)
	if err != nil {
		panic(err)
	}
	return g
}

func TestSignedNaN(t *testing.T) {
	for _, input := range []string{"NaN", "+nAn", "-NAN"} {
		for _, bits := range []int{32, 64} {
			got, err := floatValue(input, bits)
			if err != nil || !math.IsNaN(got) || math.Signbit(got) != strings.HasPrefix(input, "-") {
				t.Errorf("floatValue(%q, %d) = %v (signbit %t), %v", input, bits, got, math.Signbit(got), err)
			}
		}
	}
}

func TestTextEscaping(t *testing.T) {
	for _, tc := range []struct {
		desc              string
		val               any
		http, native, sql string
	}{
		{"Nullable(String)", nil, `\N`, `'\\N'`, "NULL"},
		{"Nullable(String)", (*string)(nil), `\N`, `'\\N'`, "NULL"},
		{"LowCardinality(Nullable(String))", cktype.Null[string](), `\N`, `'\\N'`, "NULL"},
		{"SimpleAggregateFunction(max, Nullable(String))", cktype.Null[string](), `\N`, `'\\N'`, "NULL"},
		{"String", cktype.Some(new(`\N`)), `\\N`, `'\\\\N'`, `'\\N'`},
		{"String", "a\nb", `a\nb`, `'a\\nb'`, `'a\nb'`},
		{"String", "a'\\\t\r\x00", `a'\\\t\r\0`, `'a\'\\\\\\t\\r\\0'`, `'a\'\\\t\r\0'`},
		{"String", []byte{0xff, 0}, "\xff" + `\0`, "'\xff" + `\\0'`, "'\xff" + `\0'`},
		{"FixedString(3)", "é", "é", "'é'", "'é'"},
		{"FixedString(2)", [2]byte{'a', 0}, `a\0`, `'a\\0'`, `'a\0'`},
		{`Enum8('a\x0Ab'=1)`, 1, `a\nb`, `'a\\nb'`, `'a\nb'`},
		{`Enum16('a\'b'=-3000)`, "a'b", "a'b", `'a\'b'`, `'a\'b'`},
	} {
		d := MustParse(tc.desc)
		if got, err := FormatHTTPParam(d, tc.val); got != tc.http || err != nil {
			t.Errorf("%s HTTP = %q, %v; want %q", d, got, err, tc.http)
		}
		if got, err := FormatNativeParam(d, tc.val); got != tc.native || err != nil {
			t.Errorf("%s Native = %q, %v; want %q", d, got, err, tc.native)
		}
		if got, err := FormatSQLLiteral(d, tc.val); got != tc.sql || err != nil {
			t.Errorf("%s SQL = %q, %v; want %q", d, got, err, tc.sql)
		}
	}
}

func TestScalarText(t *testing.T) {
	usingUTC := time.Unix(-1, 999_000_000).UTC()
	wide := time.Date(2299, 12, 31, 23, 59, 59, 123456000, time.UTC)
	wideTicks, err := cktype.NewDateTime64(wide, 6)
	if err != nil {
		t.Fatal(err)
	}
	extremeTicks, err := cktype.DateTime64FromTicks(math.MaxInt64, 0, cktype.WithWideRange())
	if err != nil {
		t.Fatal(err)
	}
	epoch := time.Unix(0, 0).UTC()
	date := cktype.MustParseDate("2000-02-29")
	date32 := cktype.MustParseDate32("1900-01-01")
	clock := cktype.MustParseTime("-123:45:06")
	clock64 := cktype.MustParseTime64("-00:00:00.120", 3)
	uuid := cktype.MustParseUUID(uuidExample)
	type label string
	type flag bool
	type small int8
	type fraction float32
	for _, tc := range []struct {
		desc      string
		val       any
		http, sql string
	}{
		{"Nothing", nil, `\N`, "NULL"},
		{"Null", nil, `\N`, "NULL"},
		{"Dynamic", nil, `\N`, "NULL"},
		{"Variant(String)", nil, `\N`, "NULL"},
		{"Bool", flag(true), "1", "true"},
		{"Bool", false, "0", "false"},
		{"Int8", small(-128), "-128", "-128"},
		{"Int16", -32768, "-32768", "-32768"},
		{"Int32", "-2147483648", "-2147483648", "-2147483648"},
		{"Int64", math.MinInt64, "-9223372036854775808", "-9223372036854775808"},
		{"UInt8", "255", "255", "255"},
		{"UInt16", uint16(65535), "65535", "65535"},
		{"UInt32", uint32(math.MaxUint32), "4294967295", "4294967295"},
		{"UInt64", uint64(math.MaxUint64), "18446744073709551615", "18446744073709551615"},
		{"Int128", cktype.MustParseInt128("-170141183460469231731687303715884105728"), "-170141183460469231731687303715884105728", "-170141183460469231731687303715884105728"},
		{"Int256", "-9223372036854775809", "-9223372036854775809", "-9223372036854775809"},
		{"UInt128", "340282366920938463463374607431768211455", "340282366920938463463374607431768211455", "340282366920938463463374607431768211455"},
		{"UInt256", cktype.MustParseUInt256("18446744073709551616"), "18446744073709551616", "18446744073709551616"},
		{"Float32", fraction(1.25), "1.25", "1.25"},
		{"Float32", ".125e1", "1.25", "1.25"},
		{"Float64", "1e2", "100", "100.0"},
		{"Float64", math.Copysign(0, -1), "-0", "-0.0"},
		{"Float64", math.NaN(), "nan", "nan"},
		{"Float32", math.Inf(1), "inf", "inf"},
		{"Float32", math.Inf(-1), "-inf", "-inf"},
		{"Float64", "nan", "nan", "nan"},
		{"Float64", "+Infinity", "inf", "inf"},
		{"Float64", "-Inf", "-inf", "-inf"},
		{"BFloat16", cktype.BFloat16FromBits(0x3fc0), "1.5", "1.5"},
		{"BFloat16", float32(2), "2", "2.0"},
		{"Decimal(4, 2)", cktype.MustParseDecimal("-12.3400"), "-12.34", "-12.34"},
		{"Decimal32(2)", "-1.2", "-1.20", "-1.20"},
		{"Decimal64(0)", int64(500), "500", "500"},
		{"String", label("hey"), "hey", "'hey'"},
		{"UUID", uuid, uuidExample, "'" + uuidExample + "'"},
		{"UUID", uuid.Bytes(), uuidExample, "'" + uuidExample + "'"},
		{"UUID", strings.ToUpper(uuidExample), uuidExample, "'" + uuidExample + "'"},
		{"IPv4", "1.2.3.4", "1.2.3.4", "'1.2.3.4'"},
		{"IPv6", netip.MustParseAddr("2001:db8::1"), "2001:db8::1", "'2001:db8::1'"},
		{"IPv6", "::ffff:1.2.3.4", "::ffff:1.2.3.4", "'::ffff:1.2.3.4'"},
		{"Date", date, "2000-02-29", "'2000-02-29'"},
		{"Date", "2000-02-29", "2000-02-29", "'2000-02-29'"},
		{"Date", time.Date(2000, 2, 29, 12, 0, 0, 0, time.UTC), "2000-02-29", "'2000-02-29'"},
		{"Date32", date32, "1900-01-01", "'1900-01-01'"},
		{"Date32", "1900-01-01", "1900-01-01", "'1900-01-01'"},
		{"Date32", time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), "1900-01-01", "'1900-01-01'"},
		{"Time", clock, "-123:45:06", "'-123:45:06'"},
		{"Time", "-123:45:06", "-123:45:06", "'-123:45:06'"},
		{"Time64(2)", clock64, "-00:00:00.12", "'-00:00:00.12'"},
		{"Time64(2)", "-00:00:00.12", "-00:00:00.12", "'-00:00:00.12'"},
		{"DateTime('Asia/Shanghai')", epoch, "1970-01-01 00:00:00", "'1970-01-01 08:00:00'"},
		{"DateTime64(3, 'Asia/Shanghai')", usingUTC, "1969-12-31 23:59:59.999", "'1970-01-01 07:59:59.999'"},
		{"DateTime64(6)", wide, "2299-12-31 23:59:59.123456", "'2299-12-31 23:59:59.123456'"},
		{"DateTime64(6)", wideTicks, "2299-12-31 23:59:59.123456", "'2299-12-31 23:59:59.123456'"},
		{"DateTime64(0)", extremeTicks, "+292277026596-12-04 15:30:07", "'+292277026596-12-04 15:30:07'"},
		{"DateTime64(3)", extremeTicks, "+292277026596-12-04 15:30:07.000", "'+292277026596-12-04 15:30:07.000'"},
		{"DateTime64(3)", wideTicks, "2299-12-31 23:59:59.123", "'2299-12-31 23:59:59.123'"},
		{"DateTime('Asia/Shanghai')", label("2025-01-01 12:34:56"), "2025-01-01 12:34:56", "'2025-01-01 12:34:56'"},
		{"DateTime", "a'\\;", `a'\\;`, `'a\'\\;'`},
		{"JSON", cktype.MustParseJSONDoc([]byte(`{"x": 18446744073709551615}`)), `{"x": 18446744073709551615}`, `'{"x": 18446744073709551615}'`},
		{"JSON", `{"a":1}`, `{"a":1}`, `'{"a":1}'`},
		{"JSON", []byte(`{"a":2}`), `{"a":2}`, `'{"a":2}'`},
		{"Object('json')", cktype.JSONDoc{}, "{}", "'{}'"},
		{"IntervalDay", cktype.MustNewInterval(5, cktype.Day), "5", "INTERVAL 5 DAY"},
		{"IntervalHour", cktype.MustNewInterval(-3, cktype.Hour), "-3", "INTERVAL -3 HOUR"},
		{"DateTime32('Asia/Shanghai')", epoch, "1970-01-01 00:00:00", "'1970-01-01 08:00:00'"},
		{"Point", cktype.Point{1.5, -2.5}, "(1.5,-2.5)", "(1.5,-2.5)"},
		{"MultiPoint", cktype.MultiPoint{{1, 2}, {3.5, 4}}, "[(1,2),(3.5,4)]", "[(1.0,2.0),(3.5,4.0)]"},
		{"Geometry", cktype.NullGeometry(), `\N`, "NULL"},
		{"Geometry", mustGeo(cktype.MultiPoint{{1, 2}}), "[(1,2)]", "CAST(CAST([(1.0,2.0)], 'MultiPoint'), 'Geometry')"},
		{"Geometry", mustGeo(cktype.Point{1.5, 2.5}), "(1.5,2.5)", "CAST(CAST((1.5,2.5), 'Point'), 'Geometry')"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			d := MustParse(tc.desc)
			got, err := FormatHTTPParam(d, tc.val)
			if err != nil || got != tc.http {
				t.Errorf("HTTP = %q, %v; want %q", got, err, tc.http)
			}
			got, err = FormatSQLLiteral(d, tc.val)
			if err != nil || got != tc.sql {
				t.Errorf("SQL = %q, %v; want %q", got, err, tc.sql)
			}
		})
	}
}

func TestContainerText(t *testing.T) {
	for _, tc := range []struct {
		desc      string
		val       any
		http, sql string
	}{
		{"Array(LowCardinality(Nullable(UInt64)))", []any{"18446744073709551615", cktype.Null[uint64](), cktype.Some(uint64(0))}, "[18446744073709551615,NULL,0]", "[18446744073709551615,NULL,0]"},
		{"Tuple(ok Bool, note String, empty Nullable(String))", [3]any{true, "a\nb", nil}, `(TRUE,'a\nb',NULL)`, `(true,'a\nb',NULL)`},
		{"Array(Tuple(Bool, String, Nullable(String)))", [][]any{{false, `\N`, nil}}, `[(FALSE,'\\N',NULL)]`, `[(false,'\\N',NULL)]`},
		{"Tuple(Date, DateTime64(3), IPv4, Enum8('blue'=1), JSON)", []any{cktype.Date(0), time.Unix(-1, 999_000_000), "1.2.3.4", uint8(1), cktype.JSONDoc{}},
			"('1970-01-01','1969-12-31 23:59:59.999','1.2.3.4','blue','{}')", "('1970-01-01','1969-12-31 23:59:59.999','1.2.3.4','blue','{}')"},
		{"Map(String, Array(Decimal32(2)))", map[string][]string{"z": {"2.3"}, "a": {"9", "-0.1"}}, "{'a':[9.00,-0.10],'z':[2.30]}", "{'a':[9.00,-0.10],'z':[2.30]}"},
		{"Map(String, Bool)", []cktype.MapEntry[string, bool]{{Key: "z", Value: true}, {Key: "a", Value: false}, {Key: "z", Value: false}}, "{'z':TRUE,'a':FALSE,'z':FALSE}", "{'z':true,'a':false,'z':false}"},
		{"Array(Nothing)", []any{}, "[]", "[]"},
		{"Map(UInt8, String)", map[uint8]string(nil), "{}", "{}"},
		{"QBit(Float32, 2)", cktype.MustNewQBit([]float32{1.25, 2}), "[1.25,2]", "[1.25,2.0]"},
		{"QBit(Float64, 1)", cktype.MustNewQBit([]float64{1.25}), "[1.25]", "[1.25]"},
		{"QBit(BFloat16, 1)", cktype.MustNewQBit([]cktype.BFloat16{cktype.BFloat16FromFloat32(1.25)}), "[1.25]", "[1.25]"},
		{"Tuple(a UInt8, b String)", struct {
			A      uint8
			hidden string
			B      string
		}{A: 7, hidden: "skip", B: "hi"}, "(7,'hi')", "(7,'hi')"},
		{"Nested(a UInt8, b String)", []struct {
			A uint8
			B string
		}{{A: 1, B: "x"}, {A: 2, B: "y"}}, "[(1,'x'),(2,'y')]", "[(1,'x'),(2,'y')]"},
		{"Variant(String, UInt64)", cktype.NullVariant(), `\N`, "NULL"},
		{"Dynamic", cktype.NullDynamic(), `\N`, "NULL"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			d := MustParse(tc.desc)
			got, err := FormatHTTPParam(d, tc.val)
			if err != nil || got != tc.http {
				t.Errorf("HTTP = %q, %v; want %q", got, err, tc.http)
			}
			got, err = FormatSQLLiteral(d, tc.val)
			if err != nil || got != tc.sql {
				t.Errorf("SQL = %q, %v; want %q", got, err, tc.sql)
			}
		})
	}
}

func TestTextValidationAndDefault(t *testing.T) {
	var cycle any
	cycle = &cycle
	for _, tc := range []struct {
		desc string
		val  any
	}{
		{"String", nil}, {"String", 37}, {"String", cycle},
		{"String", cktype.Some((*string)(nil))}, {"String", cktype.Some[any](nil)},
		{"Nullable(String)", cktype.None[string]()}, {"UInt8", cktype.None[uint8]()},
		{"Nothing", 1}, {"Variant(UInt8)", 1}, {"Dynamic", 1}, {"Array(UInt8)", struct{}{}},
		{"Array(UInt8)", make([]struct{}, maxCollectionItems+1)}, {"Tuple(UInt8, UInt8)", []int{1}},
		{"QBit(Float64, 2)", []float64{1}}, {"Map(UInt8, String)", 3}, {"Map(UInt8, String)", []int{}},
		{"Map(UInt8, String)", []struct{ Key int }{}}, {"Map(UInt8, String)", map[string]string{"invalid": ""}},
		{"Map(UInt8, String)", map[int]int{1: 1}}, {"Map(UInt8, String)", []cktype.MapEntry[string, string]{{Key: "no"}}},
		{"Map(UInt8, String)", []cktype.MapEntry[int, int]{{Key: 1, Value: 3}}},
		{"FixedString(1)", "é"}, {"Bool", "true"}, {"UInt8", -1}, {"Int8", 128},
		{"Int64", float64(1)}, {"UInt64", "1; SELECT"}, {"Array(UInt64)", []string{"1", "2,3"}},
		{"Int128", "170141183460469231731687303715884105728"}, {"UInt256", "-1"},
		{"Decimal(4, 2)", "1.001"}, {"Decimal(4, 2)", "100.0"}, {"Decimal(4, 2)", "1 --"},
		{"Float64", "1_2"}, {"Float64", "0x1p0"}, {"Float64", "1e999"},
		{"Float32", math.MaxFloat64}, {"BFloat16", float32(math.MaxFloat32)},
		{"Enum8('ok'=1)", "unknown"}, {"Enum16('ok'=-1000)", -1},
		{"UUID", "00112233445566778899aabbccddeeff"}, {"UUID", 123}, {"IPv4", "::1"},
		{"IPv4", "1.2.invalid.4"}, {"IPv6", "fe80::1%eth0"}, {"IPv6", 42},
		{"Date", "bad-date"}, {"Date32", cktype.Date32(math.MinInt32)}, {"Time", cktype.Time(math.MaxInt32)},
		{"Time64(2)", cktype.MustParseTime64("00:00:00.121", 3)}, {"Time64(2)", 12},
		{"DateTime64(3)", 1}, {"JSON", "not-json"},
		{"IntervalDay", cktype.MustNewInterval(5, cktype.Hour)},
		{"IntervalDay", cktype.Interval{}},
		{"MultiPoint", cktype.MultiPoint{{math.NaN(), 0}}},
		{"Geometry", "bad"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			d := MustParse(tc.desc)
			for _, enc := range []func(TypeDesc, any) (string, error){FormatHTTPParam, FormatNativeParam, FormatSQLLiteral} {
				if v, err := enc(d, tc.val); err == nil || v != "" {
					t.Errorf("accepted %T (%q, %v)", tc.val, v, err)
				}
			}
		})
	}
	d := MustParse("Nullable(String)")
	if s, err := FormatSQLValueOrDefault(d, new(cktype.None[string]())); err != nil || s != "DEFAULT" {
		t.Errorf("Unset = %q, %v", s, err)
	}
	if s, err := FormatSQLValueOrDefault(d, cktype.Null[string]()); err != nil || s != "NULL" {
		t.Errorf("Null = %q, %v", s, err)
	}
	if s, err := FormatSQLValueOrDefault(d, cktype.Some("")); err != nil || s != "''" {
		t.Errorf("Present = %q, %v", s, err)
	}
	if _, err := FormatSQLValueOrDefault(d, cycle); err == nil {
		t.Fatal("accepted cyclic pointer")
	}
	if _, err := FormatSQLLiteral(MustParse("DateTime('Bogus/Zone')"), time.Unix(0, 0)); err == nil {
		t.Fatal("accepted invalid SQL literal timezone")
	}
	if _, err := FormatHTTPParam(d, cktype.None[string]()); err == nil || !strings.Contains(err.Error(), "unset Option") {
		t.Fatalf("Unset = %v", err)
	}
}

func TestSQLFloat32FixedPoint(t *testing.T) {
	d := MustParse("Float32")
	for _, tc := range []struct {
		value float32
		want  string
	}{
		{-math.MaxFloat32, "-340282346638528860000000000000000000000.0"},
		{math.SmallestNonzeroFloat32, "0.000000000000000000000000000000000000000000001401298464324817"},
		{0.1, "0.10000000149011612"},
		{float32(math.Copysign(0, -1)), "-0.0"},
	} {
		got, err := FormatSQLLiteral(d, tc.value)
		if err != nil || got != tc.want {
			t.Errorf("SQL Float32 %g = %q, %v; want %q", tc.value, got, err, tc.want)
		}
	}
}

func TestFormatTypedSQLLiteralAndVariantDynamic(t *testing.T) {
	vStr, err := cktype.NewVariant("String", "hi")
	if err != nil {
		t.Fatal(err)
	}
	vBad, err := cktype.NewVariant("Bool", true)
	if err != nil {
		t.Fatal(err)
	}
	dynDec, err := cktype.NewDynamic("Decimal(10, 2)", cktype.MustParseDecimal("12.3"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		desc string
		val  any
		want string
	}{
		{"Nullable(Decimal(10, 2))", nil, "NULL"},
		{"Decimal(10, 2)", cktype.MustParseDecimal("12.3"), "CAST('12.30' AS Decimal(10, 2))"},
		{"Decimal64(4)", "-99.5", "CAST('-99.5000' AS Decimal(18, 4))"},
		{"Int128", "-170141183460469231731687303715884105728", "CAST('-170141183460469231731687303715884105728' AS Int128)"},
		{"UInt128", "340282366920938463463374607431768211455", "CAST('340282366920938463463374607431768211455' AS UInt128)"},
		{"Int256", "-9223372036854775809", "CAST('-9223372036854775809' AS Int256)"},
		{"UInt256", "18446744073709551616", "CAST('18446744073709551616' AS UInt256)"},
		{"Date", "2025-01-15", "toDate('2025-01-15')"},
		{"Date32", "1900-01-01", "toDate32('1900-01-01')"},
		{"DateTime", time.Date(2025, 1, 15, 12, 30, 0, 0, time.UTC), "toDateTime('2025-01-15 12:30:00')"},
		{"DateTime('UTC')", time.Date(2025, 1, 15, 12, 30, 0, 0, time.UTC), "toDateTime('2025-01-15 12:30:00', 'UTC')"},
		{"DateTime64(3)", time.Date(2025, 1, 15, 12, 30, 0, 123_000_000, time.UTC), "toDateTime64('2025-01-15 12:30:00.123', 3)"},
		{"DateTime64(3, 'UTC')", time.Date(2025, 1, 15, 12, 30, 0, 123_000_000, time.UTC), "toDateTime64('2025-01-15 12:30:00.123', 3, 'UTC')"},
		// Ordinary 8..64-bit integers stay bare.
		{"UInt8", uint8(18), "18"},
		{"UInt64", uint64(3600), "3600"},
		{"Int64", int64(-42), "-42"},
		// Variant and Dynamic formatting.
		{"Variant(String, UInt64)", vStr, "'hi'"},
		{"Dynamic", dynDec, "CAST('12.30' AS Decimal(10, 2))"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := FormatTypedSQLLiteral(MustParse(tc.desc), tc.val)
			if err != nil || got != tc.want {
				t.Fatalf("FormatTypedSQLLiteral(%s) = %q, %v; want %q", tc.desc, got, err, tc.want)
			}
		})
	}
	// Non-member Variant rejected.
	if _, err := FormatTypedSQLLiteral(MustParse("Variant(String, UInt64)"), vBad); err == nil {
		t.Fatal("accepted non-member Variant")
	}
	if _, err := FormatHTTPParam(MustParse("Variant(String, UInt64)"), vBad); err == nil {
		t.Fatal("HTTP accepted non-member Variant")
	}
	if got, err := FormatHTTPParam(MustParse("Variant(String, UInt64)"), vStr); err != nil || got != "hi" {
		t.Fatalf("HTTP Variant = %q, %v", got, err)
	}
}
