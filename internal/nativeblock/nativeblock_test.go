package nativeblock

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

func must[T any](t *testing.T, v T, err error) T {
	t.Helper()
	ok(t, err)
	return v
}
func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustFail(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
}
func col(t *testing.T, typ string) Column {
	t.Helper()
	c, err := InferColumn(typ)
	return must(t, c, err)
}
func appendRows(t *testing.T, c Column, rows ...any) {
	t.Helper()
	for _, v := range rows {
		ok(t, c.AppendAny(v))
	}
}
func assertRows(t *testing.T, c Column, rows ...any) {
	t.Helper()
	if c.Rows() != len(rows) {
		t.Fatalf("%s has %d rows, want %d", c.Type(), c.Rows(), len(rows))
	}
	for i, v := range rows {
		got := c.RowAny(i)
		switch want := v.(type) {
		case cktype.JSONDoc:
			if doc, ok := got.(cktype.JSONDoc); ok && doc.String() == want.String() {
				continue
			}
		case cktype.Variant:
			if val, ok := got.(cktype.Variant); ok && val.Type() == want.Type() && reflect.DeepEqual(val.Value(), want.Value()) {
				continue
			}
		case cktype.Dynamic:
			if val, ok := got.(cktype.Dynamic); ok && val.Type() == want.Type() && reflect.DeepEqual(val.Value(), want.Value()) {
				continue
			}
		case cktype.Decimal:
			if val, ok := got.(cktype.Decimal); ok && val.Equal(want) {
				continue
			}
		default:
			if reflect.DeepEqual(got, want) {
				continue
			}
		}
		t.Fatalf("%s row %d = %#v, want %#v", c.Type(), i, got, v)
	}
}
func body(t *testing.T, c Column) []byte {
	t.Helper()
	w := wire.NewWriter(nil)
	ok(t, writeColumn(output{Writer: w}, c))
	return w.Bytes()
}
func fromHex(t *testing.T, s string) []byte {
	t.Helper()
	v, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	return must(t, v, err)
}
func wireBytes(t *testing.T, c Column, want string) {
	t.Helper()
	if got, expected := body(t, c), fromHex(t, want); !bytes.Equal(got, expected) {
		t.Fatalf("%s got %x want %x", c.Type(), got, expected)
	}
}
func reader(b []byte) *wire.Reader { return wire.NewReader(bytes.NewReader(b)) }
func variant(t *testing.T, kind string, v any) cktype.Variant {
	t.Helper()
	x, err := cktype.NewVariant(kind, v)
	return must(t, x, err)
}
func dynamic(t *testing.T, kind string, v any) cktype.Dynamic {
	t.Helper()
	x, err := cktype.NewDynamic(kind, v)
	return must(t, x, err)
}

func TestAllColumns(t *testing.T) {
	point := cktype.Point{1.25, -2.5}
	ring := cktype.Ring{point, {0, 0}}
	line := cktype.LineString{point}
	poly := cktype.Polygon{ring}
	dt1 := time.Date(2000, 1, 2, 3, 4, 5, 0, time.UTC)
	singapore, err := time.LoadLocation("Asia/Singapore")
	ok(t, err)
	dt2 := cktype.MustParseDateTime64("1969-12-31 23:59:59.123", 3)
	time64 := cktype.MustParseTime64("-01:02:03.123", 3)
	dec := cktype.MustParseDecimal("-123.45")
	uuid := cktype.MustParseUUID("00112233-4455-6677-8899-aabbccddeeff")
	entries := []cktype.MapEntry[any, any]{{Key: "a", Value: int32(1)}, {Key: "a", Value: int32(2)}}
	v := variant(t, "String", "a")
	d := dynamic(t, "UInt64", uint64(20))
	j := cktype.MustParseJSONDoc([]byte(`{"a":1}`))
	rows := []struct {
		typ     string
		in, out any
	}{
		{"Int8", int8(-2), nil}, {"Int16", int16(-257), nil}, {"Int32", int32(-1000), nil}, {"Int64", int64(math.MinInt64), nil},
		{"Int128", cktype.Int128FromInt64(-18), nil}, {"Int256", cktype.Int256FromInt64(-33), nil},
		{"UInt8", uint8(9), nil}, {"UInt16", uint16(258), nil}, {"UInt32", uint32(0xdeadbeef), nil}, {"UInt64", uint64(math.MaxUint64), nil},
		{"UInt128", cktype.MustParseUInt128("340282366920938463463374607431768211455"), nil},
		{"UInt256", cktype.MustParseUInt256("115792089237316195423570985008687907853269984665640564039457584007913129639935"), nil},
		{"Float32", float32(-1.5), nil}, {"Float64", float64(0.1), nil}, {"BFloat16", cktype.BFloat16FromFloat32(1.25), nil},
		{"Bool", true, nil}, {"String", []byte("x\x00\xff"), "x\x00\xff"}, {"FixedString(4)", []byte("ab"), "ab\x00\x00"},
		{"UUID", uuid, nil}, {"IPv4", netip.MustParseAddr("1.2.3.4"), nil}, {"IPv6", netip.MustParseAddr("2001:db8::1"), nil},
		{"Date", cktype.MustParseDate("2020-01-01"), nil}, {"Date32", cktype.MustParseDate32("1900-01-01"), nil},
		{"DateTime('Asia/Singapore')", dt1, dt1.In(singapore)}, {"DateTime64(3)", dt2, nil},
		{"Time", cktype.MustParseTime("-01:02:03"), nil}, {"Time64(3)", time64, nil},
		{"Decimal(8,2)", dec, nil}, {"Decimal64(2)", dec, nil}, {"Decimal128(2)", dec, nil}, {"Decimal256(2)", dec, nil},
		{"Enum8('low'=-2, 'high'=3)", int8(-2), "low"}, {"Enum16('wide'=12345)", "wide", nil},
		{"Nullable(UInt32)", cktype.Some(uint32(19)), uint32(19)}, {"LowCardinality(Nullable(String))", "", nil},
		{"Array(UInt32)", []uint32{4, 5}, []any{uint32(4), uint32(5)}},
		{"Tuple(a UInt32,b String)", struct {
			A uint32
			B string
		}{4, "x"}, []any{uint32(4), "x"}},
		{"Map(String,Int32)", entries, nil}, {"Nested(a UInt32,b String)", []any{[]any{uint32(1), "z"}}, []any{[]any{uint32(1), "z"}}},
		{"SimpleAggregateFunction(sum, UInt64)", uint64(42), nil}, {"Variant(String, UInt64)", v, nil}, {"Dynamic", d, nil},
		{"JSON", j, nil}, {"QBit(Int8,4)", []int8{-3, 0, 5, 127}, nil},
		{"QBit(BFloat16,2)", []cktype.BFloat16{0x8000, 0x7fc2}, nil},
		{"QBit(Float32,1)", []float32{1.1}, nil}, {"QBit(Float64,2)", []float64{1.0000000000000002, -2.5}, nil},
		{"Point", point, nil}, {"Ring", ring, nil}, {"LineString", line, nil}, {"Polygon", poly, nil},
		{"MultiPolygon", cktype.MultiPolygon{poly}, nil}, {"MultiLineString", cktype.MultiLineString{line}, nil},
		{"Nothing", nil, nil}, {"Null", nil, nil},
	}
	var columns []NamedColumn
	var expected []any
	for i, row := range rows {
		c := col(t, row.typ)
		appendRows(t, c, row.in)
		want := row.out
		if want == nil {
			want = row.in
		}
		assertRows(t, c, want)
		columns = append(columns, NamedColumn{Name: fmt.Sprintf("c%d", i), Column: c})
		expected = append(expected, want)
	}
	b, err := NewBlock(columns...)
	ok(t, err)
	for _, rev := range []int{RevisionHTTP, RevisionTCP} {
		t.Run(fmt.Sprint(rev), func(t *testing.T) {
			var buf bytes.Buffer
			ok(t, b.EncodeTo(&buf, rev))
			w := wire.NewWriter(nil)
			ok(t, b.Encode(w, rev))
			if !bytes.Equal(buf.Bytes(), w.Bytes()) {
				t.Fatal("stream and buffer differ")
			}
			buf.WriteByte(0xe7)
			var got Block
			ok(t, got.DecodeFrom(&buf, rev))
			if got.Rows != 1 || len(got.Columns) != len(columns) || !bytes.Equal(buf.Bytes(), []byte{0xe7}) {
				t.Fatalf("invalid block boundary")
			}
			for i, n := range got.Columns {
				assertRows(t, n.Column, expected[i])
				n.Column.Reset()
				assertRows(t, n.Column)
				mustFail(t, n.Column.AppendAny(make(chan int)))
				if n.Column.Rows() != 0 {
					t.Fatal("invalid append changed row count")
				}
			}
		})
	}
}

func TestScalarGolden(t *testing.T) {
	for _, tc := range []struct {
		typ, hex string
		v        any
	}{
		{"UUID", "7766554433221100 ffeeddccbbaa9988", cktype.MustParseUUID("00112233-4455-6677-8899-aabbccddeeff")},
		{"IPv4", "04030201", netip.MustParseAddr("1.2.3.4")},
		{"IPv6", "00000000000000000000ffff01020304", netip.MustParseAddr("::ffff:1.2.3.4")},
		{"Date32", "ffffffff", cktype.Date32(-1)},
		{"DateTime", "ffffffff", time.Unix(math.MaxUint32, 0).UTC()},
		{"DateTime64(3)", "ffffffffffffffff", cktype.MustParseDateTime64("1969-12-31 23:59:59.999", 3)},
		{"Time64(3)", "ffffffffffffffff", cktype.MustParseTime64("-00:00:00.001", 3)},
		{"Decimal32(2)", "c7cfffff", cktype.MustParseDecimal("-123.45")},
		{"Enum16('wide'=-512)", "00fe", "wide"}, {"Bool", "01", true}, {"Nothing", "00", nil},
		{"BFloat16", "c17f", cktype.BFloat16(0x7fc1)}, {"Float32", "00000080", math.Float32frombits(1 << 31)},
		{"Float64", "010000000000f87f", math.Float64frombits(0x7ff8000000000001)},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			c := col(t, tc.typ)
			appendRows(t, c, tc.v)
			wireBytes(t, c, tc.hex)
			c.Reset()
			ok(t, c.DecodeColumn(reader(fromHex(t, tc.hex)), 1))
			wireBytes(t, c, tc.hex)
			payload := fromHex(t, tc.hex)
			mustFail(t, c.DecodeColumn(reader(payload[:len(payload)-1]), 1))
		})
	}
	for _, typ := range []string{"FixedString(2)", "Enum8('a'=5)", "IPv4", "IPv6", "DateTime", "DateTime64(3)", "Time64(3)", "Point", "QBit(Float32,2)"} {
		c := col(t, typ)
		switch c := c.(type) {
		case *ColFixedString:
			mustFail(t, c.AppendAny("toolong"))
		case *ColEnum8:
			mustFail(t, c.AppendAny(int8(4)))
			mustFail(t, c.DecodeColumn(reader([]byte{4}), 1))
		case *ColIPv4:
			mustFail(t, c.AppendAny(netip.MustParseAddr("::1")))
		case *ColIPv6:
			mustFail(t, c.AppendAny(netip.MustParseAddr("fe80::1%en0")))
		case *ColDateTime:
			mustFail(t, c.AppendAny(time.Unix(-1, 0)))
		case *ColDateTime64:
			mustFail(t, c.AppendAny(time.Unix(0, 1)))
		case *ColTime64:
			mustFail(t, c.AppendAny(cktype.MustParseTime64("00:00:00.0001", 4)))
		case *ColPoint:
			mustFail(t, c.AppendAny(cktype.Point{math.NaN(), 0}))
		case *ColQBit:
			mustFail(t, c.AppendAny([]float32{1}))
		}
	}
	for _, typ := range []string{"Decimal32(2)", "Decimal64(2)", "Decimal128(2)", "Decimal256(2)"} {
		mustFail(t, col(t, typ).AppendAny(cktype.MustParseDecimal("0.001")))
	}
	mustFail(t, col(t, "Decimal(2,0)").AppendAny(cktype.MustParseDecimal("100")))
	ok(t, col(t, "Decimal(2,0)").AppendAny(int32(99)))
	mustFail(t, col(t, "Decimal(2,0)").DecodeColumn(reader([]byte{100, 0, 0, 0}), 1))
	mustFail(t, col(t, "Bool").DecodeColumn(reader([]byte{2}), 1))
}

func TestGeoNativeTupleLayout(t *testing.T) {
	const (
		one    = "0100000000000000 "
		two    = "0200000000000000 "
		points = "000000000000f03f 0000000000000040 0000000000000840 0000000000001040"
	)
	first, second := cktype.Point{1, 3}, cktype.Point{2, 4}
	for _, tc := range []struct {
		typ  string
		hex  string
		rows []any
	}{
		{"Point", points, []any{first, second}},
		{"Ring", two + points, []any{cktype.Ring{first, second}}},
		{"LineString", two + points, []any{cktype.LineString{first, second}}},
		{"MultiLineString", one + two + points, []any{cktype.MultiLineString{{first, second}}}},
		{"Polygon", one + two + points, []any{cktype.Polygon{{first, second}}}},
		{"MultiPolygon", one + one + two + points, []any{cktype.MultiPolygon{{{first, second}}}}},
	} {
		t.Run(tc.typ+"/encode", func(t *testing.T) {
			c := col(t, tc.typ)
			appendRows(t, c, tc.rows...)
			wireBytes(t, c, tc.hex)
		})
		t.Run(tc.typ+"/decode", func(t *testing.T) {
			c := col(t, tc.typ)
			b := fromHex(t, tc.hex)
			ok(t, c.DecodeColumn(reader(b), len(tc.rows)))
			assertRows(t, c, tc.rows...)
			mustFail(t, c.DecodeColumn(reader(b[:len(b)-1]), len(tc.rows)))
		})
	}
}

func TestComposites(t *testing.T) {
	c := col(t, "Nullable(UInt8)")
	u := uint8(17)
	var p *uint8
	appendRows(t, c, cktype.Null[uint8](), &u, p, new(cktype.Some(uint8(200))))
	mustFail(t, c.AppendAny(cktype.None[uint8]()))
	wireBytes(t, c, "01000100 001100c8")
	assertRows(t, c, nil, uint8(17), nil, uint8(200))
	b := col(t, "Array(LowCardinality(Nullable(String)))")
	appendRows(t, b, []any{}, []any{})
	blk, err := NewBlock(NamedColumn{Name: "a", Column: b})
	ok(t, err)
	w := wire.NewWriter(nil)
	ok(t, blk.Encode(w, RevisionHTTP))
	gold := []byte{1, 2, 1, 'a'}
	gold = wire.AppendString(gold, b.Type())
	gold = wire.AppendUInt64(gold, 1)
	gold = append(gold, make([]byte, 16)...)
	if !bytes.Equal(w.Bytes(), gold) {
		t.Fatalf("nested empty wire got %x want %x", w.Bytes(), gold)
	}
	var decoded Block
	ok(t, decoded.Decode(reader(gold), RevisionHTTP))
	assertRows(t, decoded.Columns[0].Column, []any{}, []any{})

	agg := col(t, "SimpleAggregateFunction(any, LowCardinality(String))")
	appendRows(t, agg, "a", "a")
	expectState(t, agg, "0100000000000000")

	a := col(t, "Array(UInt8)")
	appendRows(t, a, []uint8{1})
	mustFail(t, a.AppendAny([]any{uint8(2), "wrong"}))
	assertRows(t, a, []any{uint8(1)})

	tuple := col(t, "Tuple(x UInt8,y String)")
	appendRows(t, tuple, map[string]any{"x": uint8(1), "y": "a"})
	mustFail(t, tuple.AppendAny([]any{uint8(2), 3}))
	mustFail(t, tuple.AppendAny(map[string]any{"x": uint8(2), "z": "b"}))
	mustFail(t, tuple.AppendAny(struct {
		x uint8
		Y string
	}{2, "b"}))
	assertRows(t, tuple, []any{uint8(1), "a"})

	quotedTuple := col(t, "Tuple(x Int64, `y.a` Int64, `y.b` Int64)")
	if got := quotedTuple.Type(); got != "Tuple(x Int64, `y.a` Int64, `y.b` Int64)" {
		t.Fatalf("quotedTuple.Type() = %q", got)
	}
	appendRows(t, quotedTuple, map[string]any{"x": int64(1), "y.a": int64(2), "y.b": int64(3)})
	assertRows(t, quotedTuple, []any{int64(1), int64(2), int64(3)})
	vJSON, err := jsonValue(quotedTuple, []byte(`{"x":1,"y.a":2,"y.b":3}`))
	ok(t, err)
	if !reflect.DeepEqual(vJSON, []any{int64(1), int64(2), int64(3)}) {
		t.Fatalf("jsonValue(quotedTuple) = %#v", vJSON)
	}
	bQT, err := NewBlock(NamedColumn{Name: "c0", Column: quotedTuple})
	ok(t, err)
	bDec := &Block{}
	var buf bytes.Buffer
	ok(t, bQT.EncodeTo(&buf, RevisionTCP))
	ok(t, bDec.Decode(reader(buf.Bytes()), RevisionTCP))
	if bDec.Columns[0].Column.Type() != "Tuple(x Int64, `y.a` Int64, `y.b` Int64)" {
		t.Fatalf("decoded Type() = %q", bDec.Columns[0].Column.Type())
	}
	assertRows(t, bDec.Columns[0].Column, []any{int64(1), int64(2), int64(3)})

	m := col(t, "Map(String,UInt64)")
	appendRows(t, m, []cktype.MapEntry[string, uint64]{{Key: "a", Value: 1}, {Key: "a", Value: 2}}, map[string]uint64{"q": 3})
	mustFail(t, m.AppendAny([]cktype.MapEntry[any, any]{{Key: "b", Value: uint64(1)}, {Key: "b", Value: "b"}}))
	mustFail(t, m.AppendAny([]struct {
		Key   string
		Value uint64
	}{{"b", 1}}))
	assertRows(t, m, []cktype.MapEntry[any, any]{{Key: "a", Value: uint64(1)}, {Key: "a", Value: uint64(2)}}, []cktype.MapEntry[any, any]{{Key: "q", Value: uint64(3)}})
	wireBytes(t, m, "0200000000000000 0300000000000000 016101610171 0100000000000000 0200000000000000 0300000000000000")

	for _, typ := range []string{"Array(UInt8)", "Array(Nullable(UInt8))", "Map(String,UInt8)", "Tuple(Array(UInt8), UInt8)"} {
		for _, offsets := range [][]byte{wire.AppendUInt64(nil, maxItems+1), wire.AppendUInt64(wire.AppendUInt64(nil, 2), 1), {1, 2, 3}} {
			mustFail(t, col(t, typ).DecodeColumn(reader(offsets), 2))
		}
		mustFail(t, col(t, typ).DecodeColumn(reader(nil), -1))
	}

	nulls := col(t, "Nullable(FixedString(2))")
	appendRows(t, nulls, nil)
	wireBytes(t, nulls, "010000")
	for _, typ := range []string{"IPv4", "IPv6", "Enum8('x'=1)", "DateTime", "DateTime64(4)", "Time64(9)", "Nothing", "QBit(BFloat16,1)"} {
		c := col(t, "Nullable("+typ+")")
		appendRows(t, c, nil)
		assertRows(t, c, nil)
		body(t, c)
	}
}

func expectState(t *testing.T, c Column, hex string) {
	t.Helper()
	w := wire.NewWriter(nil)
	ok(t, encodeStates(output{Writer: w}, c))
	if want := fromHex(t, hex); !bytes.Equal(w.Bytes(), want) {
		t.Fatalf("%s state = %x want %x", c.Type(), w.Bytes(), want)
	}
}
func stateAndBody(t *testing.T, c Column) []byte {
	t.Helper()
	w := wire.NewWriter(nil)
	ok(t, encodeStates(output{Writer: w}, c))
	ok(t, writeColumn(output{Writer: w}, c))
	return w.Bytes()
}
func decodeStateAndBody(t *testing.T, c Column, b []byte, n int) error {
	t.Helper()
	r := bytes.NewReader(b)
	w := wire.NewReader(r)
	if err := decodeStates(w, 0, c); err != nil {
		return err
	}
	if err := c.DecodeColumn(w, n); err != nil {
		return err
	}
	if r.Len() != 0 {
		return fmt.Errorf("%d trailing bytes", r.Len())
	}
	return nil
}

func TestLowCardinalityGoldens(t *testing.T) {
	c := col(t, "LowCardinality(Nullable(String))")
	appendRows(t, c, nil, "", "x", "x", new("x"))
	expectState(t, c, "0100000000000000")
	wireBytes(t, c, "0006000000000000 0300000000000000 00000178 0500000000000000 0001020202")
	d := col(t, c.Type())
	ok(t, decodeStateAndBody(t, d, stateAndBody(t, c), 5))
	appendRows(t, d, "x", nil)
	assertRows(t, d, nil, "", "x", "x", "x", "x", nil)
	for _, n := range []int{1, 256, 257, 65536, 65537} {
		x := col(t, "LowCardinality(UInt32)")
		for i := range n {
			ok(t, x.AppendAny(uint32(i)))
		}
		raw := body(t, x)
		want := uint64(0)
		if n > 256 {
			want = 1
		}
		if n > 65536 {
			want = 2
		}
		if got := binary.LittleEndian.Uint64(raw[:8]); got != 0x600|want {
			t.Fatalf("%d entries flag %x", n, got)
		}
		ok(t, x.DecodeColumn(reader(raw), n))
		if x.RowAny(n-1) != uint32(n-1) {
			t.Fatal("bad last row")
		}
	}
	raw := body(t, c)
	for _, change := range []struct {
		index int
		value byte
	}{{0, 4}, {1, 1}, {1, 4}, {8, 0}, {20, 4}, {24, 3}} {
		bad := slices.Clone(raw)
		bad[change.index] = change.value
		mustFail(t, col(t, c.Type()).DecodeColumn(reader(bad), 5))
	}
	mustFail(t, col(t, c.Type()).DecodeColumn(reader(raw[:len(raw)-1]), 5))
	mustFail(t, decodeStates(reader(make([]byte, 8)), 0, c))
	mustFail(t, decodeStates(reader(nil), 0, c))
	f := col(t, "LowCardinality(Float64)")
	appendRows(t, f, float64(0), math.Copysign(0, -1), math.Float64frombits(0x7ff8000000000001), math.Float64frombits(0x7ff8000000000001))
	if f.(*ColLowCardinality).Dictionary.Rows() != 3 {
		t.Fatal("lost float bits or failed to deduplicate NaN")
	}
}

func TestTaggedGoldens(t *testing.T) {
	v := col(t, "Variant(UInt64, String)")
	if v.Type() != "Variant(String, UInt64)" {
		t.Fatalf("noncanonical %s", v.Type())
	}
	a, b := variant(t, "UInt64", uint64(11)), variant(t, "String", "a")
	appendRows(t, v, a, nil, b, b)
	expectState(t, v, "0000000000000000")
	wireBytes(t, v, "01ff0000 01610161 0b00000000000000")
	mustFail(t, v.AppendAny(variant(t, "Float64", 1.5)))
	mustFail(t, v.AppendAny(variant(t, "Int64", int64(1))))
	mustFail(t, decodeStates(reader(wire.AppendUInt64(nil, 1)), 0, v))
	mustFail(t, col(t, v.Type()).DecodeColumn(reader([]byte{2}), 1))
	mustFail(t, col(t, v.Type()).DecodeColumn(reader([]byte{1}), 1))
	ok(t, decodeStateAndBody(t, col(t, v.Type()), stateAndBody(t, v), 4))

	for _, mode := range []uint64{DynamicLegacy, DynamicFlattened} {
		c := &ColDynamic{Mode: mode}
		s, u := dynamic(t, "String", "x"), dynamic(t, "UInt32", uint32(42))
		appendRows(t, c, u, nil, s, u)
		var golden []byte
		if mode == DynamicLegacy {
			golden = fromHex(t, "0100000000000000 2002 06537472696e67 0655496e743332 0000000000000000 02ff0102 0178 2a0000002a000000")
		} else {
			golden = fromHex(t, "0300000000000000 02 0655496e743332 06537472696e67 00020100 2a0000002a000000 0178")
		}
		if got := stateAndBody(t, c); !bytes.Equal(got, golden) {
			t.Fatalf("mode %d got %x want %x", mode, got, golden)
		}
		d := col(t, "Dynamic")
		ok(t, decodeStateAndBody(t, d, golden, 4))
		assertRows(t, d, u, cktype.NullDynamic(), s, u)
		if mode == DynamicLegacy {
			bad := slices.Clone(golden)
			bad[len(bad)-14] = 0
			err := decodeStateAndBody(t, col(t, "Dynamic"), bad, 4)
			if err == nil || !strings.Contains(err.Error(), "SharedVariant") {
				t.Fatalf("expected SharedVariant error, got %v", err)
			}
		}
	}
	d := &ColDynamic{Mode: DynamicLegacy, MaxTypes: 1}
	appendRows(t, d, dynamic(t, "UInt8", uint8(1)))
	mustFail(t, d.AppendAny(dynamic(t, "String", "a")))
	mustFail(t, d.AppendAny(dynamic(t, "NoType", 1)))
	mustFail(t, decodeStates(reader(wire.AppendUInt64(nil, 2)), 0, d))
	w := wire.NewWriter(nil)
	w.WriteUInt64(3)
	w.WriteLen(256)
	for i := range 256 {
		w.WriteString(fmt.Sprintf("FixedString(%d)", i+1))
	}
	w.WriteUInt16(256)
	x := col(t, "Dynamic")
	ok(t, decodeStateAndBody(t, x, w.Bytes(), 1))
	assertRows(t, x, cktype.NullDynamic())
	for _, width := range []uint64{0, 1, 2, 3} {
		w := wire.NewWriter(nil)
		ok(t, writeIndex(output{Writer: w}, width, 7))
		n, err := readIndex(reader(w.Bytes()), width)
		ok(t, err)
		if n != 7 {
			t.Fatal(n)
		}
	}
}

func TestJSONLayouts(t *testing.T) {
	stringCol := col(t, "JSON")
	appendRows(t, stringCol, map[string]any{"a": 1}, []byte(`{"foo":"bar"}`), nil, "null")
	expectState(t, stringCol, "0100000000000000")
	wireBytes(t, stringCol, "077b2261223a317d 0d7b22666f6f223a22626172227d 046e756c6c 046e756c6c")
	for _, v := range []any{[]byte(`[1]`), `{"x":1, "x":2}`, `{"x":1}{}`, `{"x":`, map[string]any{"bad": math.Inf(1)}} {
		mustFail(t, stringCol.AppendAny(v))
	}
	d := col(t, "JSON")
	ok(t, decodeStateAndBody(t, d, stateAndBody(t, stringCol), 4))
	assertRows(t, d, cktype.MustParseJSONDoc([]byte(`{"a":1}`)), cktype.MustParseJSONDoc([]byte(`{"foo":"bar"}`)), nil, nil)
	mustFail(t, d.DecodeColumn(reader([]byte{1, '{'}), 1))
	mustFail(t, d.DecodeColumn(reader(wire.AppendUVarInt(nil, cktype.DefaultMaxJSONDocBytes+1)), 1))

	for _, mode := range []uint64{JSONLegacy, JSONFlattened} {
		typ := "JSON(max_dynamic_paths=3, a UInt8, obj.b String, SKIP ignored, SKIP REGEXP '^secret')"
		c := col(t, typ).(*ColJSON)
		c.Mode = mode
		appendRows(t, c, `{"a":42,"obj":{"b":"x","d":"y"},"extra":[1,null,true],"ignored":{"x":1},"secret_key":2}`, map[string]any{"a": uint8(3), "another": uint64(math.MaxUint64)})
		mustFail(t, c.AppendAny(`{"a":256,"obj":{"b":"no"}}`))
		want0 := cktype.MustParseJSONDoc([]byte(`{"a":42,"extra":[1,null,true],"obj":{"b":"x","d":"y"}}`))
		want1 := cktype.MustParseJSONDoc([]byte(`{"a":3,"another":18446744073709551615,"obj":{"b":""}}`))
		assertRows(t, c, want0, want1)
		raw := stateAndBody(t, c)
		got := col(t, typ)
		ok(t, decodeStateAndBody(t, got, raw, 2))
		assertRows(t, got, want0, want1)
		mustFail(t, decodeStateAndBody(t, col(t, typ), raw[:len(raw)-1], 2))
		if mode == JSONLegacy {
			bad := slices.Clone(raw)
			bad[len(bad)-1] = 1
			err := decodeStateAndBody(t, col(t, typ), bad, 2)
			if err == nil || !strings.Contains(err.Error(), "JSON shared") {
				t.Fatal(err)
			}
		}
		c.Reset()
		assertRows(t, c)
		appendRows(t, c, `{"a":1}`)
	}
	flat := &ColJSON{Mode: JSONFlattened}
	appendRows(t, flat, `{"x":2}`, `{}`)
	want := fromHex(t, "0300000000000000 01 0178 0300000000000000 01 05496e743634 0001 0200000000000000")
	if raw := stateAndBody(t, flat); !bytes.Equal(raw, want) {
		t.Fatalf("flattened JSON got %x want %x", raw, want)
	}
	legacy := &ColJSON{Mode: JSONLegacy, MaxDynamicPaths: 1}
	appendRows(t, legacy, `{}`)
	expectState(t, legacy, "0000000000000000 0100")
	wireBytes(t, legacy, "0000000000000000")
	mustFail(t, legacy.AppendAny(`{"x":1,"y":2}`))
	assertRows(t, legacy, cktype.JSONDoc{})
	legacy.Mode = 2
	mustFail(t, legacy.AppendAny(`{}`))
	mustFail(t, encodeStates(output{Writer: wire.NewWriter(nil)}, legacy))
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil)}, legacy))
	mustFail(t, legacy.DecodeColumn(reader(nil), 0))
	mustFail(t, decodeStates(reader(wire.AppendUInt64(nil, 2)), 0, legacy))
	for _, bad := range []string{
		"0300000000000000 02 0178 0178",
		"0000000000000000 0001 0178",
		"0300000000000000 01 02",
		"0300000000000000 01 0178",
	} {
		mustFail(t, decodeStates(reader(fromHex(t, bad)), 0, &ColJSON{}))
	}
}

func TestJSONHintConversions(t *testing.T) {
	typeExpr := "JSON(dt DateTime, dt64 DateTime64(3), tm Time64(3), amount Decimal(9,2), vec QBit(Float32,2), item Tuple(a UInt8,b String), m Map(UInt8, String), t Map(String, UInt8), flag Enum8('yes'=1), point Point, line LineString, ip IPv6, a Array(Nullable(UInt8)), v Variant(String,UInt64), sub JSON)"
	c := col(t, typeExpr).(*ColJSON)
	c.Mode = JSONFlattened
	doc := `{"dt":"2000-01-01 00:00:00","dt64":"2000-01-01 00:00:00.001","tm":"01:02:03.001","amount":"3.50","vec":[1.1,-1],"item":{"a":2,"b":"x"},"m":{"1":"q"},"t":[["k",9],["k",8]],"flag":"yes","point":[1,2],"line":[[1,2]],"ip":"::1","a":[null,2],"v":"s","sub":{"k":true}}`
	appendRows(t, c, doc)
	raw := stateAndBody(t, c)
	got := col(t, typeExpr)
	ok(t, decodeStateAndBody(t, got, raw, 1))
	if a, b := got.RowAny(0), c.RowAny(0); !reflect.DeepEqual(a, b) || a == nil {
		t.Fatalf("JSON hint projection %v %v", a, b)
	}
	mustFail(t, c.AppendAny(`{"dt":"garbage"}`))
	mustFail(t, c.AppendAny(`{"m":{"no":"q"}}`))
	mustFail(t, c.AppendAny(`{"item":[1]}`))
	mustFail(t, c.AppendAny(`{"a":[-1]}`))
	mustFail(t, c.AppendAny(`{"dup":{"x":1},"dup.x":2}`))
	if c.Rows() != 1 {
		t.Fatal("failed append changed JSON rows")
	}
}

func TestQBitPlanes(t *testing.T) {
	c, err := NewColQBit(chtype.Float64, 9)
	ok(t, err)
	v := []float64{math.Copysign(0, -1), 0, 0, 1.0000000000000002, 0, 0, 0, 0, math.Copysign(0, -1)}
	v2 := []float64{0, 0, 0, 0, 0, 0, 0, 1.0000000000000004, 0}
	appendRows(t, c, cktype.MustNewQBit(v), v2)
	want := make([]byte, 64*4)
	want[0], want[1] = 1, 1
	for bit := 52; bit <= 61; bit++ { // Exponent 0x3ff puts ten consecutive ones at bits 52..61.
		want[(63-bit)*4+1] = 8
		want[(63-bit)*4+3] = 128
	}
	want[63*4+1] = 8
	want[62*4+3] = 128
	if got := body(t, c); !bytes.Equal(want, got) {
		t.Fatalf("planes got %x want %x", got, want)
	}
	dec := col(t, c.Type())
	ok(t, dec.DecodeColumn(reader(want), 2))
	assertRows(t, dec, v, v2)
	mustFail(t, dec.DecodeColumn(reader(want[:len(want)-1]), 2))
	mustFail(t, dec.DecodeColumn(reader(nil), maxItems+1))
	for _, tc := range []struct {
		element chtype.Kind
		dim     int
	}{{chtype.UInt8, 2}, {chtype.Float32, 0}, {chtype.Float64, maxColumnDim + 1}} {
		_, err := NewColQBit(tc.element, tc.dim)
		mustFail(t, err)
	}

	// Exact wire bytes from ClickHouse 26.11.15.10 for CAST([-3, 0, 5, 127], 'QBit(Int8, 4)') FORMAT Native.
	i8Col, err := NewColQBit(chtype.Int8, 4)
	ok(t, err)
	appendRows(t, i8Col, cktype.MustNewQBit([]int8{-3, 0, 5, 127}))
	wantI8 := []byte{0x01, 0x09, 0x09, 0x09, 0x09, 0x0d, 0x08, 0x0d}
	if got := body(t, i8Col); !bytes.Equal(got, wantI8) {
		t.Fatalf("QBit(Int8, 4) planes got %x, want %x", got, wantI8)
	}
	i8Dec := col(t, "QBit(Int8, 4)")
	ok(t, i8Dec.DecodeColumn(reader(wantI8), 1))
	assertRows(t, i8Dec, []int8{-3, 0, 5, 127})
}

func TestBlockGoldenAndMalformed(t *testing.T) {
	c := col(t, "UInt8")
	appendRows(t, c, uint8(7))
	b, err := NewBlock(NamedColumn{Name: "x", Column: c})
	ok(t, err)
	for _, tc := range []struct {
		rev     int
		hexText string
	}{
		{RevisionHTTP, "010101780555496e743807"},
		{RevisionTCP, "010002ffffffff00 010101780555496e74380007"},
	} {
		w := wire.NewWriter(nil)
		ok(t, b.Encode(w, tc.rev))
		got := w.Bytes()
		if !bytes.Equal(got, fromHex(t, tc.hexText)) {
			t.Fatalf("got %x", got)
		}
		for i := range len(got) {
			var out Block
			mustFail(t, out.Decode(reader(got[:i]), tc.rev))
		}
		if tc.rev == RevisionTCP {
			for _, flag := range []byte{1, 2, 255} {
				bad := slices.Clone(got)
				bad[len(bad)-2] = flag
				var out Block
				mustFail(t, out.Decode(reader(bad), tc.rev))
			}
		}
	}
	b.Info = BlockInfo{Overflows: true, BucketNum: 0, HasBucket: true}
	var buf bytes.Buffer
	ok(t, b.EncodeTo(&buf, RevisionTCP))
	var d Block
	ok(t, d.DecodeFrom(&buf, RevisionTCP))
	if d.Info != b.Info {
		t.Fatalf("unexpected BlockInfo %#v", d.Info)
	}
	for _, hex := range []string{"03", "0102", "01000100", "02", "02000000000000"} {
		mustFail(t, d.Decode(reader(fromHex(t, hex)), RevisionTCP))
	}
	ok(t, d.Decode(reader([]byte{0, 0, 0}), RevisionTCP))
	if d.Info.BucketNum != -1 || d.Rows != 0 {
		t.Fatal(d)
	}
	_, err = NewBlock(NamedColumn{Name: "nil"})
	mustFail(t, err)
	var typedNil *ColString
	_, err = NewBlock(NamedColumn{Name: "typed-nil", Column: typedNil})
	mustFail(t, err)
	cr := &ColArray{}
	cr.Values = cr
	_, err = NewBlock(NamedColumn{Name: "cycle", Column: cr})
	mustFail(t, err)
	for _, block := range []*Block{
		{Rows: 1, Columns: []NamedColumn{{Name: "bad", Column: col(t, "Int8")}}},
		{Rows: -1}, {Rows: maxRows + 1}, {Columns: make([]NamedColumn, maxColumns+1)},
		{Rows: 1, Columns: []NamedColumn{{Name: "array", Column: &ColArray{Offsets: []uint64{5}, Values: c}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "bool", Column: &ColNullable{Nulls: []byte{2}, Inner: c}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: strings.Repeat("x", maxPathLen+1), Column: c}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "bad", Column: &ColEnum8{}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "bad", Column: &ColFixedString{Size: 4, Data: []string{"bad"}}}}},
	} {
		var dst bytes.Buffer
		mustFail(t, block.EncodeTo(&dst, RevisionTCP))
		if dst.Len() != 0 {
			t.Fatal("preflight emitted bytes")
		}
	}
	for _, data := range [][]byte{
		wire.AppendUVarInt(nil, maxColumns+1),
		wire.AppendUVarInt([]byte{1}, maxRows+1),
		wire.AppendUVarInt([]byte{1, 0}, maxPathLen+1),
		wire.AppendString([]byte{1, 0, 1, 'x'}, "InvalidType"),
	} {
		mustFail(t, d.Decode(reader(data), RevisionHTTP))
	}
	mustFail(t, d.Decode(reader(nil), 1))
	mustFail(t, b.EncodeTo(io.Discard, 1))
	schema, err := NewBlock(NamedColumn{Name: "schema", Column: col(t, "Array(LowCardinality(String))")})
	ok(t, err)
	var plain bytes.Buffer
	ok(t, schema.EncodeTo(&plain, RevisionHTTP))
	ok(t, d.DecodeFrom(&plain, RevisionHTTP))
	if len(d.Columns) != 1 || d.Rows != 0 || plain.Len() != 0 {
		t.Fatal(d)
	}
}

func TestFrameWrappers(t *testing.T) {
	c := col(t, "String")
	data := strings.Repeat("abcd", 800_000)
	appendRows(t, c, data)
	block, err := NewBlock(NamedColumn{Name: "s", Column: c})
	ok(t, err)
	var packed bytes.Buffer
	ok(t, block.EncodeCompressed(&packed, RevisionTCP, chframe.MethodLZ4))
	raw := slices.Clone(packed.Bytes())
	for i := range 4 {
		if packed.Len() < chframe.HeaderSize {
			t.Fatal("missing frame")
		}
		header := packed.Bytes()[:chframe.HeaderSize]
		size := int(binary.LittleEndian.Uint32(header[17:21]))
		out := int(binary.LittleEndian.Uint32(header[21:25]))
		if header[16] != byte(chframe.MethodLZ4) || out > 1<<20 || (i < 3 && out != 1<<20) {
			t.Fatalf("frame %d header %x", i, header)
		}
		packed.Next(size + chframe.ChecksumSize)
	}
	if packed.Len() != 0 {
		t.Fatal("extra frame")
	}
	input := bytes.NewBuffer(append(slices.Clone(raw), 9, 8))
	var out Block
	ok(t, out.DecodeCompressed(input, RevisionTCP))
	assertRows(t, out.Columns[0].Column, data)
	if !bytes.Equal(input.Bytes(), []byte{9, 8}) {
		t.Fatal("read beyond compressed block")
	}
	for _, change := range []func([]byte) []byte{
		func(p []byte) []byte { p[0] ^= 1; return p },
		func(p []byte) []byte { return p[:len(p)-1] },
	} {
		mustFail(t, out.DecodeCompressed(bytes.NewReader(change(slices.Clone(raw))), RevisionTCP))
	}

	copyEncode := func(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }
	copyDecode := func(dst, src []byte, n int) ([]byte, error) {
		if n != len(src) {
			return nil, io.ErrUnexpectedEOF
		}
		return append(dst, src...), nil
	}
	zero := &Block{}
	var compressed bytes.Buffer
	hook := chframe.WithZSTD(copyEncode, copyDecode)
	ok(t, zero.EncodeCompressed(&compressed, RevisionHTTP, chframe.MethodZSTD, hook))
	err = out.DecodeCompressed(bytes.NewReader(compressed.Bytes()), RevisionHTTP)
	if !errors.Is(err, chframe.ErrUnsupportedCompressionMethod) {
		t.Fatal(err)
	}
	ok(t, out.DecodeCompressed(&compressed, RevisionHTTP, hook))
	err = zero.EncodeCompressed(io.Discard, RevisionHTTP, chframe.MethodZSTD)
	if !errors.Is(err, chframe.ErrUnsupportedCompressionMethod) {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	ok(t, zero.EncodeTo(&plain, RevisionHTTP))
	ok(t, zero.EncodeTo(&plain, RevisionHTTP))
	chunks := chframe.NewFrameWriter(chframe.MethodNone)
	pair, err := chunks.Compress(plain.Bytes())
	ok(t, err)
	fr := chframe.NewFrameReader(bytes.NewReader(pair))
	ok(t, out.DecodeFramed(fr, RevisionHTTP))
	if fr.Buffered() != 2 {
		t.Fatal("lost logical remainder")
	}
	ok(t, out.DecodeFramed(fr, RevisionHTTP))
	mustFail(t, out.DecodeCompressed(bytes.NewReader(pair), RevisionHTTP))
	mustFail(t, out.DecodeFramed(fr, RevisionHTTP))
	mustFail(t, block.EncodeTo(failingWriter{}, RevisionHTTP))
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRecursiveStateTruncationAndShortWrites(t *testing.T) {
	dynamicRow := dynamic(t, "Array(LowCardinality(String))", []string{"one", "two"})
	variantRow := variant(t, "Array(LowCardinality(String))", []string{"three"})
	for _, tc := range []struct {
		typ  string
		rows []any
	}{
		{"Nullable(LowCardinality(String))", []any{"x", nil, "y"}},
		{"Array(Dynamic)", []any{[]cktype.Dynamic{}, []cktype.Dynamic{dynamicRow}}},
		{"Array(JSON)", []any{[]any{}, []any{`{"a":1}`}}},
		{"Array(Variant(Array(LowCardinality(String)), UInt8))", []any{[]cktype.Variant{}, []cktype.Variant{variantRow}}},
		{"Tuple(a Array(LowCardinality(String)), b Nullable(UInt32))", []any{[]any{[]string{"x"}, nil}}},
		{"Map(LowCardinality(String), Array(Dynamic))", []any{[]cktype.MapEntry[string, []cktype.Dynamic]{{Key: "k", Value: []cktype.Dynamic{dynamicRow}}}}},
		{"SimpleAggregateFunction(any, LowCardinality(Nullable(String)))", []any{nil, "x", "y"}},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			c := col(t, tc.typ)
			appendRows(t, c, tc.rows...)
			good := stateAndBody(t, c)
			for i := range len(good) {
				x := col(t, tc.typ)
				mustFail(t, decodeStateAndBody(t, x, good[:i], len(tc.rows)))
			}
			x := col(t, tc.typ)
			ok(t, decodeStateAndBody(t, x, good, len(tc.rows)))
			if actual := stateAndBody(t, x); !bytes.Equal(good, actual) {
				t.Fatalf("wire round trip: %x vs %x", good, actual)
			}
			for i := range len(good) {
				w := wire.NewWriter(nil, wire.WithMaxBufferLen(i))
				err := encodeStates(output{Writer: w}, c)
				if err == nil {
					err = writeColumn(output{Writer: w}, c)
				}
				requireNativeError(t, err, wire.ErrBufferLimitExceeded)
			}
		})
	}
	for _, mode := range []uint64{JSONLegacy, JSONString, JSONFlattened} {
		c := col(t, "JSON(a LowCardinality(String))").(*ColJSON)
		c.Mode = mode
		appendRows(t, c, `{"a":"k","b":1}`, `{}`)
		good := stateAndBody(t, c)
		for i := range len(good) {
			mustFail(t, decodeStateAndBody(t, col(t, c.Type()), good[:i], 2))
			w := wire.NewWriter(nil, wire.WithMaxBufferLen(i))
			err := encodeStates(output{Writer: w}, c)
			if err == nil {
				err = writeColumn(output{Writer: w}, c)
			}
			requireNativeError(t, err, wire.ErrBufferLimitExceeded)
		}
	}
}

func requireNativeError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error %v, want %v", got, want)
	}
}

func TestAppendRollbackAcrossNestedColumns(t *testing.T) {
	for _, tc := range []struct {
		kind string
		v    any
		want any
	}{
		{"Nullable(UInt8)", uint8(1), uint8(1)},
		{"Array(UInt8)", []uint8{1}, []any{uint8(1)}},
		{"Tuple(UInt8,String)", []any{uint8(1), "x"}, []any{uint8(1), "x"}},
		{"Map(UInt8,String)", map[uint8]string{1: "v"}, []cktype.MapEntry[any, any]{{Key: uint8(1), Value: "v"}}},
		{"SimpleAggregateFunction(sum, UInt8)", uint8(1), uint8(1)},
		{"JSON", `{"a":1}`, cktype.MustParseJSONDoc([]byte(`{"a":1}`))},
		{"Dynamic", dynamic(t, "Int16", int16(1)), dynamic(t, "Int16", int16(1))},
		{"Variant(Int16,String)", variant(t, "Int16", int16(1)), variant(t, "Int16", int16(1))},
		{"LowCardinality(UInt8)", uint8(1), uint8(1)},
		{"QBit(Float32,1)", []float32{1}, []float32{1}},
		{"Ring", cktype.Ring{{1, 2}}, cktype.Ring{{1, 2}}},
		{"Nothing", nil, nil},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c := col(t, "Tuple("+tc.kind+", String)")
			appendRows(t, c, []any{tc.v, "good"})
			mustFail(t, c.AppendAny([]any{tc.v, false}))
			if c.Rows() != 1 {
				t.Fatal(c.Rows())
			}
			first := c.(*ColTuple).Fields[0].Column
			assertRows(t, first, tc.want)
			body(t, first)
			ok(t, appendDefault(c))
			if c.Rows() != 2 {
				t.Fatal(c.Rows())
			}
		})
	}
	c := col(t, "JSON").(*ColJSON)
	c.Mode = JSONFlattened
	wrapper := &ColTuple{Fields: []NamedColumn{{Column: c}, {Column: &ColUInt8{}}}}
	mustFail(t, wrapper.AppendAny([]any{`{"v":"a"}`, "bad"}))
	ok(t, wrapper.AppendAny([]any{`{"v":"b"}`, uint8(2)}))
	assertRows(t, c, cktype.MustParseJSONDoc([]byte(`{"v":"b"}`)))
}

func TestColumnConfigAndMalformedBodies(t *testing.T) {
	for _, typ := range []string{
		"AggregateFunction(sum, UInt8)", "Object('json')", "Array(AggregateFunction(sum, UInt8))",
		"Map(AggregateFunction(sum, UInt8), UInt8)", "Map(UInt8, AggregateFunction(sum, UInt8))",
		"Tuple(UInt8, AggregateFunction(sum, UInt8))", "Nested(a AggregateFunction(sum, UInt8))",
		"SimpleAggregateFunction(any, AggregateFunction(sum, UInt8))",
		"Variant(AggregateFunction(sum, UInt8), String)", "DateTime64(3,'Unknown/Invalid')", "DateTime('Unknown/Invalid')",
		"JSON(a AggregateFunction(sum, UInt8))", "JSON(SKIP REGEXP '[')", "FixedString(999999999)", strings.Repeat("X", maxTypeLen+1),
	} {
		_, err := InferColumn(typ)
		mustFail(t, err)
	}
	for _, c := range []Column{
		&ColFixedString{Size: 0}, &ColDecimal32{Precision: 10}, &ColDecimal64{Scale: 255},
		&ColFixedString{Size: 2, Data: []string{"x"}}, &ColEnum8{Data: []int8{99}},
		&ColDateTime64{Precision: 255, Data: []cktype.DateTime64{{}}},
		&ColTime64{Precision: 255, Data: []cktype.Time64{{}}},
		&ColIPv4{Data: []netip.Addr{netip.IPv6Unspecified()}},
		&ColIPv6{Data: []netip.Addr{netip.IPv4Unspecified()}},
		&ColTime{Data: []cktype.Time{math.MaxInt32}},
		&ColPoint{Data: []cktype.Point{{1, math.NaN()}}},
		&ColDecimal32{Precision: 9, Data: []int32{math.MaxInt32}},
		&ColNullable{Nulls: []byte{0}, Inner: &ColUInt8{}},
		&ColTuple{Fields: []NamedColumn{{Column: &ColUInt8{Data: []uint8{1}}}, {Column: &ColString{}}}},
		&ColArray{Offsets: []uint64{2, 1}, Values: &ColUInt8{}},
		&ColArray{Offsets: []uint64{maxItems + 1}, Values: &ColUInt8{}},
		&ColLowCardinality{Dictionary: &ColString{}, indexes: []uint64{0}},
		&ColLowCardinality{Dictionary: &ColString{Data: []string{"z"}}, indexes: []uint64{1}},
		&ColQBit{Element: chtype.Float64, Dim: 2, rows: 1},
		&ColQBit{Element: chtype.BFloat16, Dim: 2, rows: 1, planes: make([][]byte, 16)},
	} {
		mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil)}, c))
	}
	c := &ColFixedString{Size: wire.DefaultMaxStringLen}
	mustFail(t, c.DecodeColumn(reader(nil), 3))
	c.Size = 0
	mustFail(t, c.DecodeColumn(reader(nil), 1))
	mustFail(t, c.AppendAny("x"))
	n := col(t, "Nullable(UInt8)")
	mustFail(t, n.DecodeColumn(reader([]byte{2, 0}), 1))
	mustFail(t, n.DecodeColumn(reader(nil), -1))
	d := col(t, "DateTime64(3,'Asia/Singapore')")
	appendRows(t, d, time.Unix(0, 0))
	expect := cktype.DateTime64Spec{Precision: 3, Location: time.UTC}
	_, _, err := expect.ReadBinary(body(t, d))
	ok(t, err)
	q := col(t, "QBit(BFloat16,2)")
	appendRows(t, q, cktype.MustNewQBit([]cktype.BFloat16{1, 2}))
	f := col(t, "QBit(Float32,2)")
	appendRows(t, f, cktype.MustNewQBit([]float32{1, 2}))
	g := col(t, "Ring")
	appendRows(t, g, []cktype.Point{{1, 2}})
	mustFail(t, g.AppendAny(cktype.Ring{{3, 4}, {math.NaN(), 1}}))
	assertRows(t, g, cktype.Ring{{1, 2}})
	for _, c := range []Column{&ColTuple{}, &ColDecimal32{Scale: 2}, &ColJSON{Mode: JSONString}, &ColDynamic{MaxTypes: 3}} {
		if c.Type() == "" {
			t.Fatal("missing type")
		}
		if c.Rows() != 0 {
			t.Fatal("unexpected rows")
		}
	}
	emptyRow := &Block{Columns: []NamedColumn{{Name: "invalid", Column: &ColArray{Values: &ColUInt8{Data: []uint8{1}}}}}}
	mustFail(t, emptyRow.EncodeTo(io.Discard, RevisionHTTP))
}

type adapterColumn struct {
	Column
	stateErr, bodyErr error
}

func (c *adapterColumn) AppendAny(v any) error {
	if v == nil {
		v = uint8(0)
	}
	return c.Column.AppendAny(v)
}
func (c *adapterColumn) EncodeState(w *wire.Writer) error {
	if c.stateErr != nil {
		return c.stateErr
	}
	return w.WriteUInt8(0)
}
func (c *adapterColumn) DecodeState(r *wire.Reader) error {
	_, err := r.ReadUInt8()
	return err
}
func (c *adapterColumn) EncodeColumn(w *wire.Writer) error {
	if c.bodyErr != nil {
		return c.bodyErr
	}
	return writeColumn(output{Writer: w}, c.Column)
}

func TestCustomColumnsAndFailurePropagation(t *testing.T) {
	child := &adapterColumn{Column: &ColUInt8{}}
	nullable := &ColNullable{Inner: child}
	appendRows(t, nullable, nil, uint8(9))
	assertRows(t, nullable, nil, uint8(9))
	raw := stateAndBody(t, nullable)
	other := &ColNullable{Inner: &adapterColumn{Column: &ColUInt8{}}}
	ok(t, decodeStateAndBody(t, other, raw, 2))
	mustFail(t, decodeStates(reader(nil), 0, other))
	mustFail(t, decodeStates(reader(nil), chtype.MaxNestingDepth+1, child))
	tuple := &ColTuple{Fields: []NamedColumn{{Column: child}, {Column: &ColString{Data: []string{"a", "b"}}}}}
	mustFail(t, tuple.AppendAny([]any{uint8(7), false}))
	assertRows(t, child, uint8(0), uint8(9))
	b, err := NewBlock(NamedColumn{Name: "x", Column: child})
	ok(t, err)
	boom := errors.New("custom error")
	child.stateErr = boom
	requireNativeError(t, b.Encode(wire.NewWriter(nil), RevisionHTTP), boom)
	child.stateErr = nil
	child.bodyErr = boom
	requireNativeError(t, b.EncodeTo(io.Discard, RevisionHTTP), boom)
	child.bodyErr = nil

	var block Block
	w := wire.NewWriter(nil)
	w.WriteLen(1)
	w.WriteLen(1)
	w.WriteString("x")
	w.WriteString("LowCardinality(String)")
	mustFail(t, block.Decode(reader(w.Bytes()), RevisionHTTP))
	for n := range 15 {
		ordinary := &Block{Rows: 1, Columns: []NamedColumn{{Name: "x", Column: &ColUInt8{Data: []uint8{1}}}}}
		w := wire.NewWriter(nil, wire.WithMaxBufferLen(n))
		requireNativeError(t, ordinary.Encode(w, RevisionTCP), wire.ErrBufferLimitExceeded)
	}
	rawWriter := output{Writer: wire.NewWriter(failingWriter{}), stream: true}
	requireNativeError(t, rawWriter.raw(make([]byte, flushSize)), io.ErrClosedPipe)
	requireNativeError(t, (output{Writer: wire.NewWriter(io.Discard, wire.WithMaxBufferLen(0)), stream: true}).raw([]byte{1}), wire.ErrBufferLimitExceeded)
	requireNativeError(t, (output{Writer: wire.NewWriter(io.Discard, wire.WithMaxBufferLen(0)), stream: true}).str("x"), wire.ErrBufferLimitExceeded)
	requireNativeError(t, (output{Writer: wire.NewWriter(io.Discard, wire.WithMaxBufferLen(1)), stream: true}).str("x"), wire.ErrBufferLimitExceeded)
	requireNativeError(t, (output{Writer: wire.NewWriter(failingWriter{}), stream: true}).str(strings.Repeat("x", flushSize)), io.ErrClosedPipe)
}

func TestMalformedTaggedAndRegistryRollback(t *testing.T) {
	for _, types := range [][]string{
		{"bad-type"}, {"Nothing"}, {"AggregateFunction(sum, UInt8)"}, {"UInt8", "UInt8"},
	} {
		w := wire.NewWriter(nil)
		w.WriteUInt64(DynamicFlattened)
		w.WriteLen(len(types))
		for _, s := range types {
			w.WriteString(s)
		}
		mustFail(t, decodeStates(reader(w.Bytes()), 0, &ColDynamic{}))
	}
	d := &ColDynamic{Mode: DynamicLegacy, MaxTypes: 1}
	v := dynamic(t, "UInt8", uint8(12))
	mustFail(t, d.AppendAny(dynamic(t, "Nothing", 1)))
	mustFail(t, d.AppendAny(dynamic(t, "AggregateFunction(sum, UInt8)", 1)))
	mustFail(t, d.AppendAny(dynamic(t, "UInt8", "wrong")))
	tuple := &ColTuple{Fields: []NamedColumn{{Column: d}, {Column: &ColString{}}}}
	mustFail(t, tuple.AppendAny([]any{v, false}))
	appendRows(t, tuple, []any{dynamic(t, "String", "now fits"), "ok"})
	for _, bad := range []*ColDynamic{{Mode: 2}, {Mode: DynamicLegacy, MaxTypes: 256}} {
		mustFail(t, encodeStates(output{Writer: wire.NewWriter(nil)}, bad))
	}
	null := col(t, "Variant(UInt8,String)")
	appendRows(t, null, cktype.NullVariant())
	assertRows(t, null, cktype.NullVariant())
	mustFail(t, null.AppendAny(variant(t, "!bad", 1)))
	wrap := &ColDynamic{}
	taggedNull := dynamic(t, "Nullable(UInt8)", cktype.Null[uint8]())
	appendRows(t, wrap, taggedNull)
	got := wrap.RowAny(0).(cktype.Dynamic)
	if got.Type() != taggedNull.Type() || got.IsNull() {
		t.Fatal(got)
	}
	ok(t, wrap.AppendAny(got))
	var cycle any
	cycle = &cycle
	mustFail(t, col(t, "Nullable(UInt8)").AppendAny(cycle))

	j := &ColJSON{Mode: JSONLegacy, MaxDynamicPaths: 1}
	row := &ColTuple{Fields: []NamedColumn{{Column: j}, {Column: &ColString{}}}}
	mustFail(t, row.AppendAny([]any{`{"a":1}`, false}))
	appendRows(t, row, []any{`{"b":2}`, "fits"})
	x := &ColJSON{}
	ok(t, decodeStateAndBody(t, x, stateAndBody(t, j), 1))
	if !bytes.Equal(stateAndBody(t, x), stateAndBody(t, j)) {
		t.Fatal("legacy max-paths round trip")
	}
}

func TestStructuredJSONEdgeValues(t *testing.T) {
	c := col(t, "JSON(a Nullable(UInt8), a.b String, alias SimpleAggregateFunction(sum, UInt8), f QBit(Float64,2), b QBit(BFloat16,1), v Variant(String, UInt64), vt Tuple(x UInt8, y String), m Map(UInt8, UInt8), arr Array(UInt8))").(*ColJSON)
	c.Mode = JSONFlattened
	appendRows(t, c, `{"a":null,"a.b":"nested","alias":3,"f":[1.2345678901234567,2],"b":[1.5],"v":7,"vt":{"x":4,"y":"y"},"m":{"1":2},"arr":[3],"extra":[{},1.5],"ignored":null}`)
	got := c.RowAny(0).(cktype.JSONDoc)
	for _, s := range []string{`"a":null`, `"a.b":"nested"`, `"extra":[{},1.5]`, `"alias":3`, `1.2345678901234567`} {
		if !strings.Contains(got.String(), s) {
			t.Fatalf("%s missing %s", got.String(), s)
		}
	}
	for _, doc := range []string{
		`{"v":{}}`, `{"vt":1}`, `{"vt":{"y":"z"}}`, `{"arr":true}`,
		`{"m":42}`, `{"m":[["x",1]]}`, `{"m":[[1,"x"]]}`, `{"m":{"1":"x"}}`,
		`{"extra":[1e999]}`, `{"extra":1e999}`, `{"extra":false,"m":{"1":"x"}}`,
	} {
		mustFail(t, c.AppendAny(doc))
	}
	j := &ColJSON{Mode: JSONFlattened}
	appendRows(t, j, `{"x":"initial","z":1}`)
	mustFail(t, j.AppendAny(`{"x":1e999,"z":1}`))
	ok(t, j.AppendAny(`{"x":"still healthy"}`))
	doc := j.RowAny(1).(cktype.JSONDoc)
	if doc.String() != `{"x":"still healthy"}` {
		t.Fatal(doc)
	}
	j.Mode = JSONString
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil)}, j))
	s := &ColJSON{Mode: JSONString}
	appendRows(t, s, `{}`)
	s.Mode = JSONFlattened
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil)}, s))
	if _, err := jsonValue(&adapterColumn{Column: &ColUInt8{}}, []byte("42")); err == nil {
		t.Fatal("no JSON conversion for custom column")
	}
	for _, v := range []any{float32(1.5), float32(math.Inf(1)), math.Inf(-1), cktype.BFloat16(0x7fc1), cktype.BFloat16(0x3f80)} {
		got := projectJSON(v)
		switch v {
		case float32(1.5), cktype.BFloat16(0x3f80):
			if got != v {
				t.Fatal(got)
			}
		default:
			if got != nil {
				t.Fatal(got)
			}
		}
	}
}

func TestLocalDictionaryAndScalarBoundaryErrors(t *testing.T) {
	c := col(t, "LowCardinality(Nullable(Float32))").(*ColLowCardinality)
	mustFail(t, c.AppendAny(cktype.None[float32]()))
	ok(t, appendDefault(c))
	appendRows(t, c, math.Float32frombits(0x7fc00001), math.Float32frombits(0x7fc00001))
	if c.Dictionary.Rows() != 2 {
		t.Fatal(c.Dictionary.Rows())
	}
	for _, tc := range []struct {
		typ string
		v   any
	}{
		{"Decimal(9,2)", cktype.MustParseDecimal("-0.01")},
		{"DateTime64(2)", cktype.MustParseDateTime64("2000-01-01 00:00:00.01", 2)},
		{"Time64(1)", cktype.MustParseTime64("-00:00:00.1", 1)},
		{"Nothing", nil},
	} {
		l := col(t, "LowCardinality("+tc.typ+")").(*ColLowCardinality)
		appendRows(t, l, tc.v, tc.v)
		if l.Dictionary.Rows() != 1 {
			t.Fatal(l.Dictionary.Rows())
		}
	}
	if indexWidth(math.MaxUint64) != 3 {
		t.Fatal("wrong width")
	}
	mustFail(t, c.DecodeColumn(reader(nil), -1))
	bad := body(t, c)
	bad[len(bad)-1] = 255
	mustFail(t, c.DecodeColumn(reader(bad), 3))
	mustFail(t, (&ColDecimal32{Scale: 255}).AppendAny(int32(1)))
	mustFail(t, (&ColDecimal32{Scale: 255}).DecodeColumn(reader(nil), 1))
	mustFail(t, (&ColDecimal32{}).AppendAny(int32(math.MaxInt32)))
	if (&ColDecimal32{Data: []int32{math.MaxInt32}}).RowAny(0) != nil {
		t.Fatal("invalid coefficient projected")
	}
	mustFail(t, appendDefault(&ColEnum8{}))
	mustFail(t, (&ColNullable{Inner: &ColFixedString{}}).AppendAny(nil))
	mustFail(t, (&ColTuple{Fields: []NamedColumn{{Column: &ColUInt8{}}, {Column: &ColFixedString{}}}}).appendDefault())
	mustFail(t, (&ColQBit{}).AppendAny([]float32{}))
	mustFail(t, (&ColQBit{Element: chtype.BFloat16, Dim: 0}).AppendAny([]cktype.BFloat16{}))
	q := &ColQBit{Element: chtype.BFloat16, Dim: 1}
	appendRows(t, q, []cktype.BFloat16{1})
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil, wire.WithMaxBufferLen(0))}, q))
	mustFail(t, (&ColQBit{}).DecodeColumn(reader(nil), 0))
	mustFail(t, (&ColNothing{}).DecodeColumn(reader(nil), -1))
	n := &ColNothing{}
	appendRows(t, n, nil)
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil, wire.WithMaxBufferLen(0))}, n))
	x := &ColFixedString{Size: 1}
	appendRows(t, x, "x")
	mustFail(t, writeColumn(output{Writer: wire.NewWriter(nil, wire.WithMaxBufferLen(0))}, x))
	mustFail(t, (&ColTime{}).AppendAny(cktype.Time(math.MaxInt32)))
	mustFail(t, (&ColTime{}).DecodeColumn(reader(nil), 1))
	if got := (&ColDateTime{Location: time.UTC}).Type(); got != "DateTime('UTC')" {
		t.Fatal(got)
	}
	if got := chtype.QuoteTypeLiteral("a'\\\x01"); got != "'a\\'\\\\\\x01'" {
		t.Fatalf("got %q", got)
	}
}

func TestLegacyDynamicSortsWireNamesAndTaggedJSONValues(t *testing.T) {
	w := wire.NewWriter(nil)
	w.WriteUInt64(DynamicLegacy)
	w.WriteLen(32)
	w.WriteLen(2)
	w.WriteString("FixedString(10)")
	w.WriteString("FixedString( 2)")
	w.WriteUInt64(0)
	w.WriteUInt8(0)
	w.WriteUInt8(1)
	w.WriteRaw([]byte("ababcdefghij"))
	c := col(t, "Dynamic").(*ColDynamic)
	ok(t, decodeStateAndBody(t, c, w.Bytes(), 2))
	assertRows(t, c, dynamic(t, "FixedString(2)", "ab"), dynamic(t, "FixedString(10)", "abcdefghij"))
	reencoded := stateAndBody(t, c)
	ok(t, decodeStateAndBody(t, col(t, "Dynamic"), reencoded, 2))

	var v cktype.Variant
	ok(t, json.Unmarshal([]byte(`{"type":"Int64","value":-123}`), &v))
	var d cktype.Dynamic
	ok(t, json.Unmarshal([]byte(`{"type":"Array(UInt8)","value":[1,2]}`), &d))
	vc := col(t, "Variant(Int64,String)")
	dc := col(t, "Dynamic")
	appendRows(t, vc, v)
	appendRows(t, dc, d)
	assertRows(t, vc, variant(t, "Int64", int64(-123)))
	assertRows(t, dc, dynamic(t, "Array(UInt8)", []any{uint8(1), uint8(2)}))
}

func TestIntervalMultiPointGeometryAndDateTime32(t *testing.T) {
	// 1. All 11 Interval* columns
	for _, tc := range []struct {
		typ  string
		unit cktype.IntervalUnit
	}{
		{"IntervalNanosecond", cktype.Nanosecond},
		{"IntervalMicrosecond", cktype.Microsecond},
		{"IntervalMillisecond", cktype.Millisecond},
		{"IntervalSecond", cktype.Second},
		{"IntervalMinute", cktype.Minute},
		{"IntervalHour", cktype.Hour},
		{"IntervalDay", cktype.Day},
		{"IntervalWeek", cktype.Week},
		{"IntervalMonth", cktype.Month},
		{"IntervalQuarter", cktype.Quarter},
		{"IntervalYear", cktype.Year},
	} {
		c := col(t, tc.typ)
		if c.Type() != tc.typ {
			t.Fatalf("Type() = %q, want %q", c.Type(), tc.typ)
		}
		v1 := cktype.MustNewInterval(-7, tc.unit)
		v2 := cktype.MustNewInterval(42, tc.unit)
		appendRows(t, c, v1, v2)
		raw := stateAndBody(t, c)
		decoded := col(t, tc.typ)
		ok(t, decodeStateAndBody(t, decoded, raw, 2))
		assertRows(t, decoded, v1, v2)
		// Reject mismatched unit
		wrongUnit := cktype.Day
		if tc.unit == cktype.Day {
			wrongUnit = cktype.Hour
		}
		mustFail(t, c.AppendAny(cktype.MustNewInterval(1, wrongUnit)))
		mustFail(t, c.AppendAny(int64(1)))
	}

	// 2. MultiPoint column
	mpCol := col(t, "MultiPoint")
	if mpCol.Type() != "MultiPoint" {
		t.Fatalf("Type() = %q", mpCol.Type())
	}
	mp1 := cktype.MultiPoint{{1, 2}, {3.5, -4.5}}
	mp2 := cktype.MultiPoint{}
	appendRows(t, mpCol, mp1, mp2)
	mpRaw := stateAndBody(t, mpCol)
	mpDec := col(t, "MultiPoint")
	ok(t, decodeStateAndBody(t, mpDec, mpRaw, 2))
	assertRows(t, mpDec, mp1, mp2)

	// 3. DateTime32 column
	dt32 := col(t, "DateTime32('UTC')")
	ts := time.Unix(1700000000, 0).UTC()
	appendRows(t, dt32, ts)
	dt32Raw := stateAndBody(t, dt32)
	dt32Dec := col(t, "DateTime32('UTC')")
	ok(t, decodeStateAndBody(t, dt32Dec, dt32Raw, 1))
	assertRows(t, dt32Dec, ts)

	// 4. Geometry column: all 7 members (0..6) + NULL (0xFF) and exact ClickHouse 26.11.15.10 wire bytes
	mustGeo := func(v any) cktype.Geometry {
		g, err := cktype.NewGeometry(v)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	p := cktype.Point{1.5, 2.5}
	gCol := col(t, "Geometry")
	if gCol.Type() != "Geometry" {
		t.Fatalf("Type() = %q", gCol.Type())
	}
	vals := []any{
		mustGeo(cktype.LineString{p}),
		mustGeo(cktype.MultiLineString{{{1, 2}}}),
		mustGeo(cktype.MultiPolygon{{{{1, 2}}}}),
		mustGeo(p),
		mustGeo(cktype.Polygon{{{1, 2}}}),
		mustGeo(cktype.Ring{p}),
		mustGeo(cktype.MultiPoint{p}),
		cktype.NullGeometry(),
	}
	appendRows(t, gCol, vals...)
	gRaw := stateAndBody(t, gCol)
	gDec := col(t, "Geometry")
	ok(t, decodeStateAndBody(t, gDec, gRaw, len(vals)))
	for i, want := range vals {
		got := gDec.RowAny(i).(cktype.Geometry)
		w := want.(cktype.Geometry)
		if got.Type() != w.Type() || !reflect.DeepEqual(got.Value(), w.Value()) {
			t.Fatalf("Geometry row %d = (%s, %#v), want (%s, %#v)", i, got.Type(), got.Value(), w.Type(), w.Value())
		}
	}

	// Verify exact wire bytes for Geometry(Point(1.5, 2.5)) matching live ClickHouse 26.11.15.10 Native block
	single := col(t, "Geometry")
	appendRows(t, single, mustGeo(p))
	wireBytes := stateAndBody(t, single)
	// Expected: 8-byte UInt64(0) Variant state + 1-byte disc 0x03 (Point) + 1.5 (f64 LE) + 2.5 (f64 LE)
	wantWire := []byte{
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x03,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xf8, 0x3f,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x40,
	}
	if !bytes.Equal(wireBytes, wantWire) {
		t.Fatalf("Geometry wire = %x, want %x", wireBytes, wantWire)
	}
}
