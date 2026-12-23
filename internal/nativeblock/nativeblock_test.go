package nativeblock

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustFail(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
}
func col(t *testing.T, typ string) Column {
	t.Helper()
	c, err := InferColumn(typ)
	ok(t, err)
	return c
}
func fromHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	ok(t, err)
	return b
}
func reader(b []byte) *wire.Reader { return wire.NewReader(bytes.NewReader(b)) }
func appendRows(t *testing.T, c Column, rows ...any) {
	t.Helper()
	for _, v := range rows {
		ok(t, c.AppendAny(v))
	}
}
func assertRows(t *testing.T, c Column, rows ...any) {
	t.Helper()
	if c.Rows() != len(rows) {
		t.Fatalf("%s rows = %d, want %d", c.Type(), c.Rows(), len(rows))
	}
	for i, want := range rows {
		got := c.RowAny(i)
		switch w := want.(type) {
		case cktype.JSONDoc:
			if d, ok := got.(cktype.JSONDoc); ok && d.String() == w.String() {
				continue
			}
		case cktype.Variant:
			if v, ok := got.(cktype.Variant); ok && v.Type() == w.Type() && reflect.DeepEqual(v.Value(), w.Value()) {
				continue
			}
		case cktype.Dynamic:
			if v, ok := got.(cktype.Dynamic); ok && v.Type() == w.Type() && reflect.DeepEqual(v.Value(), w.Value()) {
				continue
			}
		case cktype.Decimal:
			if v, ok := got.(cktype.Decimal); ok && v.Equal(w) {
				continue
			}
		default:
			if reflect.DeepEqual(got, want) {
				continue
			}
		}
		t.Fatalf("%s row %d = %#v, want %#v", c.Type(), i, got, want)
	}
}
func stateAndBody(t *testing.T, c Column) []byte {
	t.Helper()
	w := wire.NewWriter(nil)
	ok(t, encodeStates(output{Writer: w}, c))
	ok(t, writeColumn(output{Writer: w}, c))
	return w.Bytes()
}
func decodeStateAndBody(t *testing.T, c Column, raw []byte, rows int) error {
	t.Helper()
	r := reader(raw)
	if err := decodeStates(r, 0, c); err != nil {
		return err
	}
	return c.DecodeColumn(r, rows)
}
func body(t *testing.T, c Column) []byte {
	t.Helper()
	w := wire.NewWriter(nil)
	ok(t, writeColumn(output{Writer: w}, c))
	return w.Bytes()
}
func wireBytes(t *testing.T, c Column, wantHex string) {
	t.Helper()
	if got, want := body(t, c), fromHex(t, wantHex); !bytes.Equal(got, want) {
		t.Fatalf("%s got %x want %x", c.Type(), got, want)
	}
}
func variant(t *testing.T, kind string, v any) cktype.Variant {
	t.Helper()
	x, err := cktype.NewVariant(kind, v)
	ok(t, err)
	return x
}
func dynamic(t *testing.T, kind string, v any) cktype.Dynamic {
	t.Helper()
	x, err := cktype.NewDynamic(kind, v)
	ok(t, err)
	return x
}

func TestAllColumnsRoundTrip(t *testing.T) {
	pt := cktype.Point{1.25, -2.5}
	ring := cktype.Ring{pt, {0, 0}}
	line := cktype.LineString{pt}
	poly := cktype.Polygon{ring}
	mp := cktype.MultiPoint{pt, {3, 4}}
	dt1 := time.Date(2000, 1, 2, 3, 4, 5, 0, time.UTC)
	sg, err := time.LoadLocation("Asia/Singapore")
	ok(t, err)
	dt2 := cktype.MustParseDateTime64("1969-12-31 23:59:59.123", 3)
	t64 := cktype.MustParseTime64("-01:02:03.123", 3)
	dec := cktype.MustParseDecimal("-123.45")
	uuid := cktype.MustParseUUID("00112233-4455-6677-8899-aabbccddeeff")
	iv, _ := cktype.NewInterval(5, cktype.Day)
	geom, _ := cktype.NewGeometry(pt)
	entries := []cktype.MapEntry[any, any]{{Key: "a", Value: int32(1)}, {Key: "a", Value: int32(2)}}

	cases := []struct {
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
		{"UUID", uuid, nil}, {"IPv4", netip.MustParseAddr("192.0.2.1"), nil}, {"IPv6", netip.MustParseAddr("2001:db8::1"), nil},
		{"Date", cktype.MustParseDate("2024-02-29"), nil}, {"Date32", cktype.MustParseDate32("1900-01-01"), nil},
		{"DateTime", dt1, nil}, {"DateTime32('Asia/Singapore')", dt1, dt1.In(sg)},
		{"DateTime64(3, 'Asia/Singapore')", dt2, dt2.In(sg)},
		{"Time", cktype.MustParseTime("01:02:03"), nil}, {"Time64(3)", t64, nil}, {"IntervalDay", iv, nil},
		{"Decimal(9, 2)", dec, nil}, {"Decimal(18, 2)", dec, nil}, {"Decimal(38, 2)", dec, nil}, {"Decimal(76, 2)", dec, nil},
		{"Enum8('a' = 1, 'b' = -2)", "b", nil}, {"Enum16('x' = 300)", int16(300), "x"},
		{"Nullable(Int32)", cktype.Some(int32(7)), int32(7)}, {"Nullable(Int32)", cktype.Null[int32](), nil},
		{"Array(Int16)", []int16{1, -2}, []any{int16(1), int16(-2)}},
		{"Tuple(a Int8, b String)", map[string]any{"a": int8(3), "b": "hi"}, []any{int8(3), "hi"}},
		{"Map(String, Int32)", entries, entries},
		{"LowCardinality(Nullable(String))", "hi", "hi"},
		{"SimpleAggregateFunction(sum, UInt64)", uint64(42), nil},
		{"Variant(UInt64, String)", variant(t, "String", "a"), nil},
		{"Dynamic", dynamic(t, "UInt64", uint64(20)), nil},
		{"JSON", cktype.MustParseJSONDoc([]byte(`{"a":1}`)), nil},
		{"Point", pt, nil}, {"Ring", ring, nil}, {"LineString", line, nil}, {"MultiPoint", mp, nil},
		{"MultiLineString", cktype.MultiLineString{line}, nil}, {"Polygon", poly, nil}, {"MultiPolygon", cktype.MultiPolygon{poly}, nil},
		{"Geometry", geom, nil},
		{"QBit(Float32, 3)", []float32{1, -2, 0.5}, nil},
		{"Nothing", nil, nil},
	}

	cols := make([]NamedColumn, len(cases))
	for i, tc := range cases {
		c := col(t, tc.typ)
		ok(t, c.AppendAny(tc.in))
		cols[i] = NamedColumn{Name: fmt.Sprintf("c%d", i), Column: c}
	}
	blk, err := NewBlock(cols...)
	ok(t, err)
	for _, rev := range []int{RevisionHTTP, RevisionTCP} {
		var buf bytes.Buffer
		ok(t, blk.EncodeTo(&buf, rev))
		var decBlk Block
		ok(t, decBlk.DecodeFrom(&buf, rev))
		for i, tc := range cases {
			want := tc.out
			if want == nil && tc.typ != "Nullable(Int32)" && tc.typ != "Nothing" {
				want = tc.in
			}
			assertRows(t, decBlk.Columns[i].Column, want)
		}
	}
}

func TestGoldensLowCardinalityTaggedJSONQBitAndBlock(t *testing.T) {
	// LowCardinality(Nullable(String))
	lc := col(t, "LowCardinality(Nullable(String))")
	appendRows(t, lc, nil, "", "x", "x", new("x"))
	wireBytes(t, lc, "0006000000000000 0300000000000000 00000178 0500000000000000 0001020202")
	dLC := col(t, lc.Type())
	ok(t, decodeStateAndBody(t, dLC, stateAndBody(t, lc), 5))
	assertRows(t, dLC, nil, "", "x", "x", "x")

	// Variant
	v := col(t, "Variant(UInt64, String)")
	if v.Type() != "Variant(String, UInt64)" {
		t.Fatalf("noncanonical %s", v.Type())
	}
	a, b := variant(t, "UInt64", uint64(11)), variant(t, "String", "a")
	appendRows(t, v, a, nil, b, b)
	wireBytes(t, v, "01ff0000 01610161 0b00000000000000")
	mustFail(t, v.AppendAny(variant(t, "Float64", 1.5)))

	// Dynamic legacy + flattened
	for _, tc := range []struct {
		mode   uint64
		golden string
	}{
		{DynamicLegacy, "0100000000000000 2002 06537472696e67 0655496e743332 0000000000000000 02ff0102 0178 2a0000002a000000"},
		{DynamicFlattened, "0300000000000000 02 0655496e743332 06537472696e67 00020100 2a0000002a000000 0178"},
	} {
		c := &ColDynamic{Mode: tc.mode}
		s, u := dynamic(t, "String", "x"), dynamic(t, "UInt32", uint32(42))
		appendRows(t, c, u, nil, s, u)
		raw := stateAndBody(t, c)
		if !bytes.Equal(raw, fromHex(t, tc.golden)) {
			t.Fatalf("Dynamic mode %d got %x", tc.mode, raw)
		}
		got := col(t, "Dynamic")
		ok(t, decodeStateAndBody(t, got, raw, 4))
		assertRows(t, got, u, cktype.NullDynamic(), s, u)
		if tc.mode == DynamicLegacy {
			bad := slices.Clone(raw)
			bad[len(bad)-14] = 0
			mustFail(t, decodeStateAndBody(t, col(t, "Dynamic"), bad, 4))
		}
	}

	// JSON String, Flattened, Legacy + ClickHouse 26.3 Nullable(JSON) golden
	jc := col(t, "JSON")
	appendRows(t, jc, map[string]any{"a": 1}, []byte(`{"foo":"bar"}`), nil, "null")
	wireBytes(t, jc, "077b2261223a317d 0d7b22666f6f223a22626172227d 046e756c6c 046e756c6c")
	flat := &ColJSON{Mode: JSONFlattened}
	appendRows(t, flat, `{"x":2}`, `{}`)
	if raw, want := stateAndBody(t, flat), fromHex(t, "0300000000000000 01 0178 0300000000000000 01 05496e743634 0001 0200000000000000"); !bytes.Equal(raw, want) {
		t.Fatalf("flattened JSON got %x", raw)
	}
	ch26 := fromHex(t, "010002ffffffff00 0102 077061796c6f6164 234e756c6c61626c65284a534f4e286d61785f64796e616d69635f70617468733d312929 00 "+
		"0300000000000000 02026869016e 0300000000000000 0106537472696e67 0300000000000000 0105496e743634 "+
		"0001 000004746573740474657374 0000 0100000000002000 0100000000002000")
	var chBlk Block
	ok(t, chBlk.DecodeFrom(bytes.NewReader(ch26), RevisionTCP))
	assertRows(t, chBlk.Columns[0].Column, cktype.MustParseJSONDoc([]byte(`{"hi":"test","n":9007199254740993}`)), nil)

	// QBit plane golden
	qb, err := NewColQBit(chtype.Float64, 9)
	ok(t, err)
	v1 := []float64{math.Copysign(0, -1), 0, 0, 1.0000000000000002, 0, 0, 0, 0, math.Copysign(0, -1)}
	v2 := []float64{0, 0, 0, 0, 0, 0, 0, 1.0000000000000004, 0}
	appendRows(t, qb, cktype.MustNewQBit(v1), v2)
	qDec := col(t, qb.Type())
	ok(t, qDec.DecodeColumn(reader(body(t, qb)), 2))
	assertRows(t, qDec, v1, v2)

	// Block TCP/HTTP golden & Framed roundtrip
	u8 := col(t, "UInt8")
	appendRows(t, u8, uint8(7))
	blk, err := NewBlock(NamedColumn{Name: "x", Column: u8})
	ok(t, err)
	for _, tc := range []struct {
		rev int
		hex string
	}{
		{RevisionHTTP, "010101780555496e743807"},
		{RevisionTCP, "010002ffffffff00 010101780555496e74380007"},
	} {
		w := wire.NewWriter(nil)
		ok(t, blk.Encode(w, tc.rev))
		if !bytes.Equal(w.Bytes(), fromHex(t, tc.hex)) {
			t.Fatalf("rev %d got %x", tc.rev, w.Bytes())
		}
		for i := range len(w.Bytes()) {
			var out Block
			mustFail(t, out.Decode(reader(w.Bytes()[:i]), tc.rev))
		}
	}
	var framed bytes.Buffer
	fw := chframe.NewFrameWriter(chframe.MethodLZ4, chframe.WithWriter(&framed))
	ok(t, blk.EncodeFramed(fw, RevisionTCP))
	var dec Block
	ok(t, dec.DecodeFrom(chframe.NewFrameReader(bytes.NewReader(framed.Bytes())), RevisionTCP))
	assertRows(t, dec.Columns[0].Column, uint8(7))
}

func TestBulkFastPathsAndMaskedDecode(t *testing.T) {
	// ColString.AppendPackedBytes & DecodeColumn ownership
	cs := &ColString{}
	ok(t, cs.AppendPackedBytes([]byte("onethree"), []uint32{3, 3, 8}))
	if !slices.Equal(cs.Values(), []string{"one", "", "three"}) {
		t.Fatalf("packed = %q", cs.Values())
	}
	mustFail(t, cs.AppendPackedBytes([]byte("ab"), []uint32{2, 1}))

	// ColArray.AppendByteSlices + ByteValues
	arr := col(t, "Array(UInt8)").(*ColArray)
	ok(t, arr.AppendByteSlices([][]byte{[]byte("ab"), nil, []byte("c")}))
	offs, flat, isBytes := arr.ByteValues()
	if !isBytes || !slices.Equal(offs, []uint64{2, 2, 3}) || string(flat) != "abc" {
		t.Fatalf("ByteValues = %v %q %v", offs, flat, isBytes)
	}

	// ColDateTime64 Ticks / AppendTicks / AppendTimes / Times / DecodeColumn
	dt64 := col(t, "DateTime64(3, 'UTC')").(*ColDateTime64)
	t0 := time.Date(2026, 3, 15, 12, 30, 45, 123_000_000, time.UTC)
	ok(t, dt64.AppendTimes([]time.Time{t0}))
	ok(t, dt64.AppendTicks([]int64{-123}))
	if len(dt64.Ticks()) != 2 || dt64.Times()[0] != t0 || dt64.Times()[1] != time.Unix(-1, 877_000_000).UTC() {
		t.Fatalf("dt64 = %v %v", dt64.Ticks(), dt64.Times())
	}
	mustFail(t, dt64.AppendTimes([]time.Time{time.Unix(0, 1)})) // inexact subseconds
	decDT := col(t, "DateTime64(3, 'UTC')").(*ColDateTime64)
	ok(t, decDT.DecodeColumn(reader(body(t, dt64)), 2))
	if !slices.Equal(decDT.Ticks(), dt64.Ticks()) {
		t.Fatalf("dt64 roundtrip = %v", decDT.Ticks())
	}

	// ColDecimal32/64/128/256 Decimals() + AppendDecimals() + bounds
	for _, spec := range []struct {
		typ string
		val string
		oob string
	}{
		{"Decimal(9, 2)", "1234567.89", "10000000.00"},
		{"Decimal(18, 4)", "-12345678901234.5678", "100000000000000.0000"},
		{"Decimal(38, 6)", "99999999999999999999.123456", ""},
		{"Decimal(76, 2)", "1234567890123456789012345678901234567890.12", ""},
	} {
		c := col(t, spec.typ)
		d := cktype.MustParseDecimal(spec.val)
		switch x := c.(type) {
		case *ColDecimal32:
			ok(t, x.AppendDecimals([]cktype.Decimal{d}))
			if !x.Decimals()[0].Equal(d) {
				t.Fatalf("%s mismatch", spec.typ)
			}
			mustFail(t, x.AppendDecimal(cktype.MustParseDecimal(spec.oob)))
		case *ColDecimal64:
			ok(t, x.AppendDecimals([]cktype.Decimal{d}))
			if !x.Decimals()[0].Equal(d) {
				t.Fatalf("%s mismatch", spec.typ)
			}
			mustFail(t, x.AppendDecimal(cktype.MustParseDecimal(spec.oob)))
		case *ColDecimal128:
			ok(t, x.AppendDecimals([]cktype.Decimal{d}))
			if !x.Decimals()[0].Equal(d) {
				t.Fatalf("%s mismatch", spec.typ)
			}
		case *ColDecimal256:
			ok(t, x.AppendDecimals([]cktype.Decimal{d}))
			if !x.Decimals()[0].Equal(d) {
				t.Fatalf("%s mismatch", spec.typ)
			}
		}
	}

	// Masked Nullable decode skips invalid NULL placeholder slots
	ne := col(t, "Nullable(Enum8('active' = 1, 'paused' = 2))")
	ok(t, ne.DecodeColumn(reader([]byte{0, 1, 0, 1, 0, 2}), 3))
	assertRows(t, ne, "active", nil, "paused")
	nb, err := NewBlock(NamedColumn{Name: "status", Column: ne})
	ok(t, err)
	var out bytes.Buffer
	ok(t, nb.EncodeTo(&out, RevisionTCP))

	// AppendJSON & AppendZero
	sCol := col(t, "Int64")
	ok(t, AppendJSON(sCol, jsontext.Value(`"42"`)))
	ok(t, AppendZero(sCol))
	assertRows(t, sCol, int64(42), int64(0))
	nCol := col(t, "Nullable(String)")
	ok(t, AppendJSON(nCol, jsontext.Value(`"hi"`)))
	ok(t, AppendJSON(nCol, jsontext.Value(`null`)))
	assertRows(t, nCol, "hi", nil)
}

func TestValidationRollbackAndAdversarialLimits(t *testing.T) {
	c := col(t, "UInt8")
	appendRows(t, c, uint8(7))
	// Invalid blocks emit ZERO bytes before failing validation
	for _, blk := range []*Block{
		{Rows: 1, Columns: []NamedColumn{{Name: "bad", Column: col(t, "Int8")}}},
		{Rows: -1}, {Rows: maxRows + 1}, {Columns: make([]NamedColumn, maxColumns+1)},
		{Rows: 1, Columns: []NamedColumn{{Name: "arr", Column: &ColArray{Offsets: []uint64{5}, Values: c}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "null", Column: &ColNullable{Nulls: []byte{2}, Inner: c}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: strings.Repeat("x", maxPathLen+1), Column: c}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "enum", Column: &ColEnum8{}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "fs", Column: &ColFixedString{Size: 4, Data: []string{"bad"}}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "dt64", Column: &ColDateTime64{Precision: 255, ticks: fixed[int64]{values[int64]{Data: []int64{0}}}}}}},
		{Rows: 1, Columns: []NamedColumn{{Name: "pt", Column: &ColPoint{values[cktype.Point]{Data: []cktype.Point{{math.NaN(), 0}}}}}}},
	} {
		var dst bytes.Buffer
		mustFail(t, blk.EncodeTo(&dst, RevisionTCP))
		if dst.Len() != 0 {
			t.Fatalf("invalid block emitted %d bytes", dst.Len())
		}
	}

	// OOM bombs rejected before allocating huge slices
	for _, payload := range [][]byte{
		wire.AppendUVarInt(nil, maxColumns+1),
		wire.AppendUVarInt([]byte{1}, maxRows+1),
		wire.AppendString(wire.AppendUVarInt([]byte{1, 1}, 1), "x"), // truncated
		append(wire.AppendString(wire.AppendString([]byte{1, 1}, "s"), "String"), wire.AppendUVarInt(nil, 2<<30)...),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var b Block
		mustFail(t, b.DecodeFrom(bytes.NewReader(payload), RevisionHTTP))
		runtime.ReadMemStats(&after)
		if after.TotalAlloc-before.TotalAlloc >= 16<<20 {
			t.Fatalf("OOM bomb allocated %d bytes", after.TotalAlloc-before.TotalAlloc)
		}
	}

	// Rollback on failed composite append
	tup := col(t, "Tuple(UInt8, UInt8)")
	appendRows(t, tup, []any{uint8(1), uint8(2)})
	mustFail(t, tup.AppendAny([]any{uint8(3), "bad"}))
	assertRows(t, tup, []any{uint8(1), uint8(2)})
	Truncate(tup, 0)
	if tup.Rows() != 0 {
		t.Fatal("Truncate failed")
	}
	if _, err := NewBlock(NamedColumn{Name: "nil"}); err == nil {
		t.Fatal("accepted nil column")
	}
	cr := &ColArray{}
	cr.Values = cr
	if _, err := NewBlock(NamedColumn{Name: "cycle", Column: cr}); err == nil {
		t.Fatal("accepted cyclic column")
	}
	var b Block
	mustFail(t, b.Decode(reader(nil), 999))
	mustFail(t, b.EncodeTo(io.Discard, 999))
	_ = binary.LittleEndian
	_ = errors.New
}

func FuzzNativeBlockDecode(f *testing.F) {
	b1, _ := hex.DecodeString("010101780555496e743807")
	b2, _ := hex.DecodeString("010002ffffffff00010101780555496e74380007")
	f.Add(b1, false)
	f.Add(b2, true)
	f.Fuzz(func(t *testing.T, data []byte, tcp bool) {
		rev := RevisionHTTP
		if tcp {
			rev = RevisionTCP
		}
		var blk Block
		_ = blk.Decode(wire.NewReader(bytes.NewReader(data), wire.WithMaxAllocLen(64<<10), wire.WithMaxStringLen(64<<10)), rev)
	})
}
