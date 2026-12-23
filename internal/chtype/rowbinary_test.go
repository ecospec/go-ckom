package chtype

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/wire"
)

func rowReader(data []byte, options ...wire.ReaderOption) *wire.Reader {
	return wire.NewReader(bytes.NewReader(data), options...)
}

func mustVariant(typeName string, val any) cktype.Variant {
	v, err := cktype.NewVariant(typeName, val)
	if err != nil {
		panic(err)
	}
	return v
}

type binaryFixture struct {
	decl, golden string
	in, out      any
}

func checkBinaryFixture(t *testing.T, tc binaryFixture) {
	t.Helper()
	d := MustParse(tc.decl)
	expected, err := hex.DecodeString(tc.golden)
	if err != nil {
		t.Fatal(err)
	}
	dst := []byte{0xfe}
	appended, err := AppendRowBinaryValue(dst, d, tc.in)
	if err != nil || !bytes.Equal(appended, append([]byte{0xfe}, expected...)) {
		t.Fatalf("append %s = %x, %v; want prefix fe and %x", d, appended, err, expected)
	}
	w := wire.NewWriter(nil)
	if err := WriteRowBinaryValue(w, d, tc.in); err != nil || !bytes.Equal(w.Bytes(), expected) {
		t.Fatalf("write %s = %x, %v; want %x", d, w.Bytes(), err, expected)
	}
	src := bytes.NewReader(append(expected, 0x71))
	got, err := ReadRowBinaryValue(wire.NewReader(src), d)
	if err != nil || !reflect.DeepEqual(got, tc.out) || src.Len() != 1 {
		t.Fatalf("decode %s = %#v, %v with %d remaining; want %#v", d, got, err, src.Len(), tc.out)
	}
	reencoded, err := AppendRowBinaryValue(nil, d, got)
	if err != nil || !bytes.Equal(reencoded, expected) {
		t.Fatalf("re-encode %s = %x, %v; want %x", d, reencoded, err, expected)
	}
	for n := range len(expected) {
		got, err := ReadRowBinaryValue(rowReader(expected[:n]), d)
		if err == nil || got != nil || !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			t.Fatalf("truncated %s at %d/%d decoded as %#v, %v", d, n, len(expected), got, err)
		}
	}
}

func TestRowBinaryScalarFixtures(t *testing.T) {
	ip4 := netip.MustParseAddr("1.2.3.4")
	ip6 := netip.MustParseAddr("2001:db8::1")
	mapped := netip.MustParseAddr("::ffff:1.2.3.4")
	uuid := cktype.MustParseUUID(uuidExample)
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	aboveUnixNano := time.Date(2299, 12, 31, 23, 59, 59, 123456000, time.UTC)
	aboveUnixNanoDT := cktype.MustParseDateTime64("2299-12-31 23:59:59.123456Z", 6, cktype.WithLocation(time.UTC))
	const hugeUInt256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	for _, tc := range []binaryFixture{
		{"Bool", "01", true, true},
		{"Bool", "00", false, false},
		{"Int8", "80", -128, int8(-128)},
		{"Int16", "0080", "-32768", int16(-32768)},
		{"Int32", "00000080", int32(math.MinInt32), int32(math.MinInt32)},
		{"Int64", "0000000000000080", cktype.MustParseInt128("-9223372036854775808"), int64(math.MinInt64)},
		{"Int128", strings.Repeat("ff", 16), "-1", cktype.MustParseInt128("-1")},
		{"Int256", "fe" + strings.Repeat("ff", 31), cktype.MustParseInt256("-2"), cktype.MustParseInt256("-2")},
		{"UInt8", "ff", 255, uint8(255)},
		{"UInt16", "ffff", "65535", uint16(math.MaxUint16)},
		{"UInt32", "ffffffff", uint32(math.MaxUint32), uint32(math.MaxUint32)},
		{"UInt64", "ffffffffffffffff", cktype.MustParseUInt128("18446744073709551615"), uint64(math.MaxUint64)},
		{"UInt128", "00000000000000000100000000000000", "18446744073709551616", cktype.MustParseUInt128("18446744073709551616")},
		{"UInt256", strings.Repeat("ff", 32), hugeUInt256, cktype.MustParseUInt256(hugeUInt256)},
		{"Float32", "0000a03f", "1.25", float32(1.25)},
		{"Float64", "000000000000f07f", math.Inf(1), math.Inf(1)},
		{"BFloat16", "817f", cktype.BFloat16FromBits(0x7f81), cktype.BFloat16FromBits(0x7f81)},
		{"String", "047800ff79", []byte{'x', 0, 0xff, 'y'}, "x\x00\xffy"},
		{"String", "00", "", ""},
		{"FixedString(4)", "61000000", "a", "a\x00\x00\x00"},
		{"FixedString(2)", "6100", [2]byte{'a', 0}, "a\x00"},
		{"UUID", "7766554433221100ffeeddccbbaa9988", uuid.Bytes(), uuid},
		{"IPv4", "04030201", "1.2.3.4", ip4},
		{"IPv6", "20010db8000000000000000000000001", ip6, ip6},
		{"IPv6", "00000000000000000000ffff01020304", mapped, mapped},
		{"Date", "ffff", cktype.Date(math.MaxUint16), cktype.Date(math.MaxUint16)},
		{"Date32", "ffffffff", cktype.Date32(-1), cktype.Date32(-1)},
		{"DateTime", "ffffffff", time.Unix(math.MaxUint32, 999_000_000), time.Unix(math.MaxUint32, 0).UTC()},
		{"DateTime", "01000000", cktype.MustParseDateTime64("1970-01-01 00:00:01.8", 1), time.Unix(1, 0).UTC()},
		{"DateTime('Asia/Shanghai')", "00000000", "1970-01-01 08:00:00", time.Unix(0, 0).In(zone)},
		{"DateTime64(3, 'UTC')", "ffffffffffffffff", time.Unix(-1, 999_000_000), cktype.MustParseDateTime64("1969-12-31 23:59:59.999", 3, cktype.WithLocation(time.UTC))},
		{"DateTime64(3, 'UTC')", "ffffffffffffffff", cktype.MustParseDateTime64("1969-12-31 23:59:59.9990", 4), cktype.MustParseDateTime64("1969-12-31 23:59:59.999", 3, cktype.WithLocation(time.UTC))},
		{"DateTime64(3, 'UTC')", "ffffffffffffffff", "1969-12-31 23:59:59.999", cktype.MustParseDateTime64("1969-12-31 23:59:59.999", 3, cktype.WithLocation(time.UTC))},
		{"DateTime64(6)", fmt.Sprintf("%x", wire.AppendInt64(nil, aboveUnixNano.Unix()*1_000_000+123456)), aboveUnixNano, aboveUnixNanoDT},
		{"Time", "ffffffff", cktype.Time(-1), cktype.Time(-1)},
		{"Time64(2)", "ffffffffffffffff", cktype.MustParseTime64("-00:00:00.010", 3), cktype.MustParseTime64("-00:00:00.01", 2)},
		{"Enum8('left'=-128, 'right'=127)", "80", "left", "left"},
		{"Enum16('up'=32767, 'down'=-32768)", "0080", -32768, "down"},
		{"Decimal32(2)", "2efbffff", cktype.MustParseDecimal("-12.3400"), cktype.MustParseDecimal("-12.34")},
		{"Decimal(10, 2)", "2efbffffffffffff", "-12.34", cktype.MustParseDecimal("-12.34")},
		{"Decimal128(8)", strings.Repeat("ff", 16), "-0.00000001", cktype.MustParseDecimal("-0.00000001")},
		{"Decimal256(16)", strings.Repeat("ff", 32), "-0.0000000000000001", cktype.MustParseDecimal("-0.0000000000000001")},
		{"Nothing", "", nil, nil},
		{"Null", "", nil, nil},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			checkBinaryFixture(t, tc)
		})
	}
}

func TestRowBinaryContainers(t *testing.T) {
	type anyEntry = cktype.MapEntry[any, any]
	negZero := math.Copysign(0, -1)
	for _, tc := range []binaryFixture{
		{"Nullable(Nothing)", "01", nil, nil},
		{"Nullable(UInt8)", "01", cktype.Null[uint8](), nil},
		{"Nullable(UInt8)", "0000", cktype.Some(uint8(0)), uint8(0)},
		{"LowCardinality(Nullable(String))", "01", nil, nil},
		{"Nullable(LowCardinality(String))", "000161", "a", "a"},
		{"SimpleAggregateFunction(max, Nullable(LowCardinality(String)))", "000161", "a", "a"},
		{"SimpleAggregateFunction(max, UInt8, Int16)", "feff", -2, int16(-2)},
		{"Array(UInt16)", "0201000201", [2]uint16{1, 258}, []any{uint16(1), uint16(258)}},
		{"Array(Nothing)", "02", []any{nil, nil}, []any{nil, nil}},
		{"Array(Nullable(String))", "03000161010000", []any{"a", nil, ""}, []any{"a", nil, ""}},
		{"Tuple(a UInt8, b Nullable(String), c Array(Int8))", "ff0102ff01", [3]any{255, nil, []int8{-1, 1}}, []any{uint8(255), nil, []any{int8(-1), int8(1)}}},
		{"Map(String, Nullable(UInt8))", "03017a0001016101017a0002",
			[]cktype.MapEntry[string, any]{{Key: "z", Value: uint8(1)}, {Key: "a"}, {Key: "z", Value: uint8(2)}},
			[]anyEntry{{Key: "z", Value: uint8(1)}, {Key: "a"}, {Key: "z", Value: uint8(2)}}},
		{"Map(String, Tuple(UInt8, String))", "020161010178017a020179",
			map[string][2]any{"z": {2, "y"}, "a": {1, "x"}},
			[]anyEntry{{Key: "a", Value: []any{uint8(1), "x"}}, {Key: "z", Value: []any{uint8(2), "y"}}}},
		{"QBit(Float32, 1)", "010000a03f", []float32{1.25}, cktype.MustNewQBit([]float32{1.25})},
		{"QBit(Float64, 2)", "02010000000000f03f0000000000000080", cktype.MustNewQBit([]float64{1.0000000000000002, negZero}), cktype.MustNewQBit([]float64{1.0000000000000002, negZero})},
		{"QBit(BFloat16, 2)", "02c03f0080", []cktype.BFloat16{0x3fc0, 0x8000}, cktype.MustNewQBit([]cktype.BFloat16{0x3fc0, 0x8000})},
		{"Nested(a UInt8, b String)", "02010178020179", []struct {
			A uint8
			B string
		}{{A: 1, B: "x"}, {A: 2, B: "y"}}, []any{[]any{uint8(1), "x"}, []any{uint8(2), "y"}}},
		{"Variant(String, UInt8)", "ff", cktype.NullVariant(), cktype.NullVariant()},
		{"Variant(String, UInt8)", "00026869", mustVariant("String", "hi"), mustVariant("String", "hi")},
		{"Variant(String, UInt8)", "012a", mustVariant("UInt8", uint8(42)), mustVariant("UInt8", uint8(42))},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			checkBinaryFixture(t, tc)
		})
	}
	deepDesc := strings.Repeat("Array(", MaxNestingDepth) + "UInt8" + strings.Repeat(")", MaxNestingDepth)
	var value any = uint8(9)
	for range MaxNestingDepth {
		value = []any{value}
	}
	checkBinaryFixture(t, binaryFixture{deepDesc, strings.Repeat("01", MaxNestingDepth) + "09", value, value})
}

func TestRowBinaryHeader(t *testing.T) {
	columns := []ColumnSchema{
		{Name: "id", Type: MustParse("UInt8")},
		{Name: "b c", Type: MustParse("Nullable(String)")},
	}
	wireData := []byte("\x02\x02id\x03b c\x05UInt8\x10Nullable(String)")
	w := wire.NewWriter(nil)
	if err := WriteRowBinaryHeader(w, columns); err != nil || !bytes.Equal(w.Bytes(), wireData) {
		t.Fatalf("header = %x, %v; want %x", w.Bytes(), err, wireData)
	}
	src := bytes.NewReader(append(wireData, 0x71))
	got, err := ReadRowBinaryHeader(wire.NewReader(src))
	if err != nil || !reflect.DeepEqual([]string{got[0].Name, got[1].Name}, []string{"id", "b c"}) ||
		!got[0].Type.Equal(columns[0].Type) || !got[1].Type.Equal(columns[1].Type) || src.Len() != 1 {
		t.Fatalf("header = %v, %v", got, err)
	}
	for n := range len(wireData) {
		if out, err := ReadRowBinaryHeader(rowReader(wireData[:n])); out != nil || err == nil {
			t.Errorf("accepted truncated header at %d: %v, %v", n, out, err)
		}
	}
	aliased := wire.AppendString([]byte{1, 1, 'z'}, "Variant(UInt8, String)")
	if cols, err := ReadRowBinaryHeader(rowReader(aliased)); err != nil || cols[0].Type.Format() != "Variant(String, UInt8)" {
		t.Fatalf("header canonicalization = %v, %v", cols, err)
	}
	w.ResetBuffer()
	if err := WriteRowBinaryHeader(w, nil); err != nil || !bytes.Equal(w.Bytes(), []byte{0}) {
		t.Fatalf("empty header = %x, %v", w.Bytes(), err)
	}
	if cols, err := ReadRowBinaryHeader(rowReader(w.Bytes())); err != nil || len(cols) != 0 {
		t.Fatalf("empty header = %v, %v", cols, err)
	}
	for _, src := range [][]byte{
		wire.AppendUVarInt(nil, maxHeaderColumns+1),
		wire.AppendString([]byte{1, 1, 'a'}, "UInt8;SELECT"),
		append(bytes.Repeat([]byte{0x80}, 9), 0x02),
	} {
		if cols, err := ReadRowBinaryHeader(rowReader(src)); err == nil || cols != nil {
			t.Errorf("accepted invalid header %x: %v, %v", src, cols, err)
		}
	}
	if _, err := ReadRowBinaryHeader(rowReader(wireData, wire.WithMaxStringLen(4))); !errors.Is(err, wire.ErrSizeLimitExceeded) {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		writer  *wire.Writer
		columns []ColumnSchema
	}{
		{wire.NewWriter(nil, wire.WithMaxBufferLen(0)), columns},
		{wire.NewWriter(nil, wire.WithMaxStringLen(1)), columns},
		{wire.NewWriter(nil, wire.WithMaxStringLen(4)), columns},
		{wire.NewWriter(nil), make([]ColumnSchema, maxHeaderColumns+1)},
		{wire.NewWriter(nil), []ColumnSchema{{Name: "bad"}}},
	} {
		if err := WriteRowBinaryHeader(tc.writer, tc.columns); err == nil {
			t.Error("accepted invalid header or exceeded writer budget")
		}
	}
}

func TestRowBinaryRejectsInvalidWrite(t *testing.T) {
	for _, tc := range []struct {
		decl string
		val  any
	}{
		{"Bool", nil}, {"Nullable(UInt8)", cktype.None[uint8]()}, {"Nothing", 1},
		{"Int8", 128}, {"UInt16", -1}, {"String", false}, {"Float32", math.MaxFloat64},
		{"Decimal(3, 2)", "10"}, {"Decimal(3, 2)", "0.001"},
		{"FixedString(2)", []byte("hi!")},
		{"IPv4", "2001:db8::1"}, {"IPv6", "fe80::1%eth0"}, {"UUID", "bad"},
		{"Date32", cktype.Date32(math.MaxInt32)}, {"Time", cktype.Time(math.MaxInt32)},
		{"Time64(0)", cktype.MustParseTime64("00:00:00.1", 1)},
		{"DateTime", time.Unix(-1, 0)}, {"DateTime", time.Unix(math.MaxUint32+1, 0)},
		{"DateTime('Bogus/Zone')", time.Unix(1, 0)}, {"DateTime", "bad"},
		{"DateTime64(3)", time.Unix(0, 1)}, {"DateTime64(3)", "1970-01-01 00:00:00.0001"},
		{"DateTime64(3)", time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"DateTime64(3)", cktype.MustParseDateTime64("1970-01-01 00:00:00.0001", 4)},
		{"DateTime64(3)", 1}, {"Enum8('a'=1)", "b"}, {"Enum16('a'=1)", 2},
		{"Array(UInt8)", 1}, {"Array(UInt8)", []int{1, -1}}, {"Array(Array(Nothing))", [][]struct{}{make([]struct{}, maxCollectionItems)}},
		{"Tuple(UInt8, UInt8)", []int{1}}, {"QBit(Float32, 2)", []float32{1}},
		{"Map(String, UInt8)", []int{}}, {"Map(UInt8, String)", map[string]string{"x": "v"}},
		{"Map(UInt8, String)", map[uint8]int{1: 1}},
		{"Map(UInt8, String)", []cktype.MapEntry[int, int]{{Key: 1, Value: 1}}},
		{"JSON", cktype.JSONDoc{}}, {"Variant(UInt8)", 1}, {"Variant(UInt8)", mustVariant("String", "x")}, {"AggregateFunction(sum, UInt64)", 1},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			d := MustParse(tc.decl)
			dst := []byte{0xfe}
			got, err := AppendRowBinaryValue(dst, d, tc.val)
			if err == nil || !bytes.Equal(got, dst) {
				t.Errorf("append %T = %x, %v", tc.val, got, err)
			}
			w := wire.NewWriter(nil)
			if err := w.WriteUInt8(0xfe); err != nil {
				t.Fatal(err)
			}
			if err := WriteRowBinaryValue(w, d, tc.val); err == nil || !bytes.Equal(w.Bytes(), dst) || w.Err() != nil {
				t.Errorf("write %T = %x, %v / %v", tc.val, w.Bytes(), err, w.Err())
			}
		})
	}
}

func TestRowBinaryRejectsMalformedRead(t *testing.T) {
	for _, tc := range []struct {
		desc string
		src  []byte
		opts []wire.ReaderOption
	}{
		{"Bool", []byte{2}, nil},
		{"Nullable(String)", []byte{2}, nil},
		{"Nullable(Nothing)", []byte{0}, nil},
		{"Enum8('yes'=1)", []byte{2}, nil},
		{"Enum16('yes'=1)", []byte{2, 0}, nil},
		{"Date32", wire.AppendInt32(nil, math.MaxInt32), nil},
		{"DateTime('Bogus/Zone')", make([]byte, 4), nil},
		{"DateTime64(0, 'Bogus/Zone')", make([]byte, 8), nil},
		{"DateTime64(0)", wire.AppendInt64(nil, math.MaxInt64), nil},
		{"Time", wire.AppendInt32(nil, math.MaxInt32), nil},
		{"Time64(3)", wire.AppendInt64(nil, math.MaxInt64), nil},
		{"String", []byte{2, 'a', 'b'}, []wire.ReaderOption{wire.WithMaxStringLen(1)}},
		{"FixedString(2)", []byte{'a', 'b'}, []wire.ReaderOption{wire.WithMaxAllocLen(1)}},
		{"Array(Nothing)", wire.AppendUVarInt(nil, maxCollectionItems+1), nil},
		{"Array(Array(Nothing))", wire.AppendUVarInt([]byte{2}, maxCollectionItems), nil},
		{"Array(UInt8)", []byte{2, 1, 2}, []wire.ReaderOption{wire.WithMaxAllocLen(1)}},
		{"Array(UInt8)", append(bytes.Repeat([]byte{0x80}, 9), 0x02), nil},
		{"Map(String, UInt8)", wire.AppendUVarInt(nil, maxCollectionItems+1), nil},
		{"QBit(Float64, 2)", []byte{1}, nil},
		{"Variant(UInt8)", []byte{1}, nil},
		{"JSON", []byte{0}, nil},
	} {
		if got, err := ReadRowBinaryValue(rowReader(tc.src, tc.opts...), MustParse(tc.desc)); err == nil || got != nil {
			t.Errorf("%s accepted bad wire data %x: %v, %v", tc.desc, tc.src, got, err)
		}
	}
	if _, err := ReadRowBinaryValue(rowReader(nil), TypeDesc{}); err == nil {
		t.Fatal("accepted invalid descriptor")
	}
}

func TestRowBinaryRejectsOversizedFixedStringDescriptor(t *testing.T) {
	// Construct the descriptor directly to exercise the codec's own size checks.
	d := TypeDesc{&typeNode{kind: FixedString, number: wire.DefaultMaxStringLen + 1}}
	prefix := []byte{0xfe}
	if got, err := AppendRowBinaryValue(prefix, d, ""); !errors.Is(err, wire.ErrSizeLimitExceeded) || !bytes.Equal(got, prefix) {
		t.Errorf("append oversized FixedString = %x, %v", got, err)
	}
	if got, err := ReadRowBinaryValue(rowReader(nil), d); !errors.Is(err, wire.ErrSizeLimitExceeded) || got != nil {
		t.Errorf("read oversized FixedString = %v, %v", got, err)
	}
}

func TestRowBinaryWriterLimitsAndPadding(t *testing.T) {
	t.Run("configured limit on nested string", func(t *testing.T) {
		var target bytes.Buffer
		w := wire.NewWriter(&target, wire.WithMaxStringLen(1))
		d := MustParse("Map(String, Array(String))")
		in := map[string][]string{"k": {"ab"}}
		if err := WriteRowBinaryValue(w, d, in); !errors.Is(err, wire.ErrSizeLimitExceeded) {
			t.Fatalf("write error = %v", err)
		}
		if err := WriteRowBinaryValue(w, MustParse("UInt8"), 1); !errors.Is(err, wire.ErrSizeLimitExceeded) {
			t.Fatalf("sticky error = %v", err)
		}
		if err := w.Flush(); !errors.Is(err, wire.ErrSizeLimitExceeded) || target.Len() != 0 {
			t.Fatalf("failed field flushed %x, %v", target.Bytes(), err)
		}
	})
	t.Run("configured buffer limit", func(t *testing.T) {
		d := MustParse("Tuple(UInt8, String, UInt8)")
		for _, budget := range []int{0, 4} {
			w := wire.NewWriter(nil, wire.WithMaxBufferLen(budget))
			if err := WriteRowBinaryValue(w, d, []any{1, "ab", 2}); !errors.Is(err, wire.ErrBufferLimitExceeded) {
				t.Fatal(err)
			}
		}
	})
	t.Run("padding over reused capacity", func(t *testing.T) {
		dst := []byte("Xpoison")
		got, err := AppendRowBinaryValue(dst[:1], MustParse("FixedString(4)"), "a")
		if err != nil || string(got) != "Xa\x00\x00\x00" {
			t.Fatal(got, err)
		}
	})
	t.Run("absolute row budget", func(t *testing.T) {
		for _, tc := range []struct {
			decl  string
			val   any
			limit int
		}{
			{"UInt16", 1, 1}, {"String", "ab", 0}, {"String", "ab", 2}, {"FixedString(2)", "", 1},
			{"Nullable(UInt8)", 1, 0}, {"Array(UInt8)", []uint8{}, 0}, {"Map(UInt8, UInt8)", map[uint8]uint8{}, 0},
		} {
			b := rowBuffer{limit: tc.limit}
			budget := maxCollectionItems
			if err := b.encode(MustParse(tc.decl), tc.val, &budget); !errors.Is(err, wire.ErrBufferLimitExceeded) {
				t.Errorf("%s at byte limit %d: %v", tc.decl, tc.limit, err)
			}
		}
	})
}

func TestMapDeterminismWithNonReflexiveKeys(t *testing.T) {
	nan := math.Float64frombits(0x7ff8000000000001)
	in := make(map[float64]uint8)
	in[nan] = 2
	in[nan] = 1
	d := MustParse("Map(Float64, UInt8)")
	data := []byte{2}
	data = wire.AppendUInt8(wire.AppendFloat64(data, nan), 1)
	data = wire.AppendUInt8(wire.AppendFloat64(data, nan), 2)
	for range 20 {
		got, err := AppendRowBinaryValue(nil, d, in)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("map wire = %x, %v; want %x", got, err, data)
		}
		param, err := FormatHTTPParam(d, in)
		if err != nil || param != "{nan:1,nan:2}" {
			t.Fatalf("map parameter = %q, %v", param, err)
		}
	}
}

func TestRowBinaryCumulativeReadBudget(t *testing.T) {
	for _, tc := range []struct{ decl, data string }{
		{"Array(String)", "\x02\x02ab\x02cd"},
		{"Tuple(FixedString(2), FixedString(2))", "abcd"},
	} {
		budget := rowReadBudget{items: 10, bytes: 3}
		if _, err := readValue(rowReader([]byte(tc.data)), MustParse(tc.decl), &budget); !errors.Is(err, wire.ErrSizeLimitExceeded) {
			t.Errorf("%s exceeded byte budget: %v", tc.decl, err)
		}
	}
}

func TestRowBinaryIntervalAndGeo(t *testing.T) {
	mustGeo := func(v any) cktype.Geometry {
		g, err := cktype.NewGeometry(v)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	p1, p2 := cktype.Point{1.5, -2.5}, cktype.Point{3, 4}
	cases := []struct {
		decl string
		val  any
	}{
		{"IntervalNanosecond", cktype.MustNewInterval(-5, cktype.Nanosecond)},
		{"IntervalMicrosecond", cktype.MustNewInterval(10, cktype.Microsecond)},
		{"IntervalMillisecond", cktype.MustNewInterval(20, cktype.Millisecond)},
		{"IntervalSecond", cktype.MustNewInterval(30, cktype.Second)},
		{"IntervalMinute", cktype.MustNewInterval(40, cktype.Minute)},
		{"IntervalHour", cktype.MustNewInterval(50, cktype.Hour)},
		{"IntervalDay", cktype.MustNewInterval(60, cktype.Day)},
		{"IntervalWeek", cktype.MustNewInterval(70, cktype.Week)},
		{"IntervalMonth", cktype.MustNewInterval(80, cktype.Month)},
		{"IntervalQuarter", cktype.MustNewInterval(90, cktype.Quarter)},
		{"IntervalYear", cktype.MustNewInterval(100, cktype.Year)},
		{"DateTime32('UTC')", time.Unix(1700000000, 0).UTC()},
		{"Point", p1},
		{"Ring", cktype.Ring{p1, p2}},
		{"LineString", cktype.LineString{p1, p2}},
		{"MultiPoint", cktype.MultiPoint{p1, p2}},
		{"MultiLineString", cktype.MultiLineString{{p1, p2}}},
		{"Polygon", cktype.Polygon{{p1, p2}}},
		{"MultiPolygon", cktype.MultiPolygon{{{p1, p2}}}},
		{"Geometry", cktype.NullGeometry()},
		{"Geometry", mustGeo(cktype.LineString{p1, p2})},
		{"Geometry", mustGeo(cktype.MultiLineString{{p1, p2}})},
		{"Geometry", mustGeo(cktype.MultiPolygon{{{p1, p2}}})},
		{"Geometry", mustGeo(p1)},
		{"Geometry", mustGeo(cktype.Polygon{{p1, p2}})},
		{"Geometry", mustGeo(cktype.Ring{p1, p2})},
		{"Geometry", mustGeo(cktype.MultiPoint{p1, p2})},
	}
	for _, tc := range cases {
		t.Run(tc.decl, func(t *testing.T) {
			d := MustParse(tc.decl)
			encoded, err := AppendRowBinaryValue(nil, d, tc.val)
			if err != nil {
				t.Fatalf("AppendRowBinaryValue(%s): %v", tc.decl, err)
			}
			r := rowReader(encoded)
			got, err := ReadRowBinaryValue(r, d)
			if err != nil {
				t.Fatalf("ReadRowBinaryValue(%s): %v", tc.decl, err)
			}
			if _, tailErr := r.ReadByte(); tailErr != io.EOF {
				t.Fatalf("%s left unread bytes after decode: %v (encoded len=%d)", tc.decl, tailErr, len(encoded))
			}
			if !reflect.DeepEqual(got, tc.val) {
				t.Fatalf("%s roundtrip = %#v, want %#v", tc.decl, got, tc.val)
			}
		})
	}
	// DateTime32 RowBinary is 4-byte UInt32 and truncates subsecond time.Time values like DateTime.
	dt32 := MustParse("DateTime32('UTC')")
	subsec := time.Unix(1700000000, 123456789).UTC()
	wantSec := time.Unix(1700000000, 0).UTC()
	for _, in := range []any{
		subsec,
		cktype.MustParseDateTime64("2023-11-14 22:13:20.999Z", 3),
		"2023-11-14 22:13:20.500",
	} {
		encoded, err := AppendRowBinaryValue(nil, dt32, in)
		if err != nil {
			t.Fatalf("AppendRowBinaryValue(DateTime32, %T): %v", in, err)
		}
		if len(encoded) != 4 {
			t.Fatalf("DateTime32(%T) encoded %d bytes, want 4", in, len(encoded))
		}
		r := rowReader(encoded)
		got, err := ReadRowBinaryValue(r, dt32)
		if err != nil {
			t.Fatalf("ReadRowBinaryValue(DateTime32, %T): %v", in, err)
		}
		if _, tailErr := r.ReadByte(); tailErr != io.EOF {
			t.Fatalf("DateTime32(%T) left unread bytes: %v", in, tailErr)
		}
		if !reflect.DeepEqual(got, wantSec) {
			t.Fatalf("DateTime32(%T) = %v, want %v", in, got, wantSec)
		}
	}
	// Mismatched interval unit rejected
	if _, err := AppendRowBinaryValue(nil, MustParse("IntervalDay"), cktype.MustNewInterval(1, cktype.Hour)); err == nil {
		t.Fatal("accepted mismatched interval unit")
	}
	// Invalid Geometry tag rejected
	if _, err := ReadRowBinaryValue(rowReader([]byte{7}), MustParse("Geometry")); err == nil {
		t.Fatal("accepted invalid Geometry tag 7")
	}
}
