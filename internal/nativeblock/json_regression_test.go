package nativeblock

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"math"
	"testing"

	"github.com/ecospec/go-ckom/cktype"
)

func TestJSONAppendRepresentations(t *testing.T) {
	const raw = `{"n":9007199254740993}`
	const number = uint64(9007199254740993)
	doc := cktype.MustParseJSONDoc([]byte(raw))
	inputs := []any{doc, map[string]any{"n": number}, json.RawMessage(raw), struct {
		Number uint64 `json:"n"`
	}{Number: number}}
	for _, revision := range []int{RevisionTCP, RevisionHTTP} {
		for _, input := range inputs {
			column := col(t, "Nullable(JSON(max_dynamic_paths=1))")
			appendRows(t, column, input, nil)
			b, err := NewBlock(NamedColumn{Name: "payload", Column: column})
			block := must(t, b, err)
			var data bytes.Buffer
			ok(t, block.EncodeTo(&data, revision))
			var decoded Block
			ok(t, decoded.DecodeFrom(&data, revision))
			assertRows(t, decoded.Columns[0].Column, doc, nil)
		}
	}
}

func TestJSONFlattenedClickHouseNullable(t *testing.T) {
	// ClickHouse 26.3 FORMAT Native at revision 54460, from a nullable JSON
	// column with max_dynamic_paths=1 and two populated paths.
	data := fromHex(t, "010002ffffffff00 0102 077061796c6f6164 234e756c6c61626c65284a534f4e286d61785f64796e616d69635f70617468733d312929 00 "+
		"0300000000000000 02026869016e 0300000000000000 0106537472696e67 0300000000000000 0105496e743634 "+
		"0001 000004746573740474657374 0000 0100000000002000 0100000000002000")
	var block Block
	ok(t, block.DecodeFrom(bytes.NewReader(data), RevisionTCP))
	assertRows(t, block.Columns[0].Column, cktype.MustParseJSONDoc([]byte(`{"hi":"test","n":9007199254740993}`)), nil)
}

func TestNullableMaskedDecodeSkipsNullPlaceholders(t *testing.T) {
	t.Run("Nullable(Enum8) with zero code on NULL row", func(t *testing.T) {
		c := col(t, "Nullable(Enum8('active' = 1, 'paused' = 2))")
		// Row 0: active (1), Row 1: NULL with wire code 0 (undefined in enum), Row 2: paused (2)
		raw := []byte{
			0, 1, 0, // nulls mask
			1, 0, 2, // enum codes
		}
		ok(t, c.DecodeColumn(reader(raw), 3))
		assertRows(t, c, "active", nil, "paused")
		// Re-encoding a decoded block must succeed cleanly.
		b, err := NewBlock(NamedColumn{Name: "status", Column: c})
		ok(t, err)
		var out bytes.Buffer
		ok(t, b.EncodeTo(&out, RevisionTCP))
		var round Block
		ok(t, round.DecodeFrom(&out, RevisionTCP))
		assertRows(t, round.Columns[0].Column, "active", nil, "paused")
	})

	t.Run("Nullable(Enum16) with zero code on NULL row", func(t *testing.T) {
		c := col(t, "Nullable(Enum16('alpha' = 100, 'beta' = -200))")
		var wire bytes.Buffer
		wire.Write([]byte{1, 0, 1}) // row 0 NULL, row 1 beta, row 2 NULL
		_ = binary.Write(&wire, binary.LittleEndian, int16(0))
		_ = binary.Write(&wire, binary.LittleEndian, int16(-200))
		_ = binary.Write(&wire, binary.LittleEndian, int16(9999))
		ok(t, c.DecodeColumn(reader(wire.Bytes()), 3))
		assertRows(t, c, nil, "beta", nil)
	})

	t.Run("Nullable(Enum8) still rejects invalid code on non-NULL row", func(t *testing.T) {
		c := col(t, "Nullable(Enum8('active' = 1))")
		raw := []byte{0, 0} // non-null row with invalid code 0
		mustFail(t, c.DecodeColumn(reader(raw), 1))
	})

	t.Run("Nullable(Bool) with arbitrary byte on NULL row", func(t *testing.T) {
		c := col(t, "Nullable(Bool)")
		raw := []byte{1, 0, 0xff, 1}
		ok(t, c.DecodeColumn(reader(raw), 2))
		assertRows(t, c, nil, true)
	})

	t.Run("Nullable(Time) and Nullable(Time64) with out-of-range placeholder on NULL row", func(t *testing.T) {
		ct := col(t, "Nullable(Time)")
		var wire bytes.Buffer
		wire.Write([]byte{1, 0})
		_ = binary.Write(&wire, binary.LittleEndian, int32(math.MaxInt32))
		_ = binary.Write(&wire, binary.LittleEndian, int32(65))
		ok(t, ct.DecodeColumn(reader(wire.Bytes()), 2))
		assertRows(t, ct, nil, cktype.Time(65))

		ct64 := col(t, "Nullable(Time64(3))")
		wire.Reset()
		wire.Write([]byte{1, 0})
		_ = binary.Write(&wire, binary.LittleEndian, int64(math.MaxInt64))
		_ = binary.Write(&wire, binary.LittleEndian, int64(1234))
		ok(t, ct64.DecodeColumn(reader(wire.Bytes()), 2))
		assertRows(t, ct64, nil, cktype.MustParseTime64("00:00:01.234", 3))
	})

	t.Run("Nullable(Decimal32) with overflow placeholder on NULL row", func(t *testing.T) {
		cd := col(t, "Nullable(Decimal(4, 2))")
		var wire bytes.Buffer
		wire.Write([]byte{1, 0})
		_ = binary.Write(&wire, binary.LittleEndian, int32(math.MaxInt32))
		_ = binary.Write(&wire, binary.LittleEndian, int32(1234))
		ok(t, cd.DecodeColumn(reader(wire.Bytes()), 2))
		assertRows(t, cd, nil, cktype.MustParseDecimal("12.34"))
	})

	t.Run("Decimal(38,18) server wire arithmetic exceeding 10^38 - 1", func(t *testing.T) {
		cd := col(t, "Decimal(38, 18)")
		maxI128 := cktype.MustParseInt128("170141183460469231731687303715884105727")
		raw, err := maxI128.AppendBinary(nil)
		ok(t, err)
		ok(t, cd.DecodeColumn(reader(raw), 1))
		got := cd.RowAny(0).(cktype.Decimal)
		if got.String() != "170141183460469231731.687303715884105727" {
			t.Fatalf("Decimal(38,18) wire max = %s", got.String())
		}
	})

	t.Run("LowCardinality(Nullable(Enum8)) dictionary placeholder 0", func(t *testing.T) {
		c := col(t, "LowCardinality(Nullable(Enum8('active' = 1)))")
		var wire bytes.Buffer
		_ = binary.Write(&wire, binary.LittleEndian, uint64(lcAdditional|lcUpdate|0)) // flags (uint8 index)
		_ = binary.Write(&wire, binary.LittleEndian, uint64(2))                      // dict size = 2
		wire.Write([]byte{0, 1})                                                     // dict[0]=0 (NULL placeholder), dict[1]=1 ('active')
		_ = binary.Write(&wire, binary.LittleEndian, uint64(2))                      // key count = 2
		wire.Write([]byte{0, 1})                                                     // row 0=NULL, row 1='active'
		ok(t, c.DecodeColumn(reader(wire.Bytes()), 2))
		assertRows(t, c, nil, "active")
	})
}

func TestAppendJSONAndAppendZero(t *testing.T) {
	u64 := col(t, "UInt64")
	ok(t, AppendJSON(u64, jsontext.Value(`"9007199254740993"`)))
	ok(t, AppendJSON(u64, jsontext.Value(`9007199254740993`)))
	ok(t, AppendJSON(u64, jsontext.Value(`"18446744073709551615"`)))
	ok(t, AppendZero(u64))
	assertRows(t, u64, uint64(9007199254740993), uint64(9007199254740993), uint64(math.MaxUint64), uint64(0))

	i64 := col(t, "Int64")
	ok(t, AppendJSON(i64, jsontext.Value(`"-9223372036854775808"`)))
	ok(t, AppendJSON(i64, jsontext.Value(`-9007199254740993`)))
	assertRows(t, i64, int64(math.MinInt64), int64(-9007199254740993))

	nul := col(t, "Nullable(String)")
	ok(t, AppendJSON(nul, jsontext.Value(`"hi"`)))
	ok(t, AppendJSON(nul, jsontext.Value(`null`)))
	ok(t, AppendJSON(nul, nil))
	ok(t, AppendZero(nul))
	assertRows(t, nul, "hi", nil, nil, nil)

	en := col(t, "Enum8('a' = 1, 'b' = 2)")
	ok(t, AppendJSON(en, jsontext.Value(`"a"`)))
	ok(t, AppendJSON(en, jsontext.Value(`2`)))
	ok(t, AppendZero(en))
	assertRows(t, en, "a", "b", "a")

	v := col(t, "Variant(Int64, String)")
	ok(t, AppendJSON(v, jsontext.Value(`"42"`)))
	ok(t, AppendJSON(v, jsontext.Value(`42`)))
	ok(t, AppendJSON(v, jsontext.Value(`{"type":"Int64","value":"9007199254740993"}`)))
	ok(t, AppendJSON(v, jsontext.Value(`null`)))
	wantS, _ := cktype.NewVariant("String", "42")
	wantI, _ := cktype.NewVariant("Int64", int64(42))
	wantBig, _ := cktype.NewVariant("Int64", int64(9007199254740993))
	assertRows(t, v, wantS, wantI, wantBig, cktype.NullVariant())

	mustFail(t, AppendJSON(nil, jsontext.Value(`1`)))
	mustFail(t, AppendZero(nil))
	mustFail(t, AppendJSON(u64, nil))
}
