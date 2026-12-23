package nbconv_test

import (
	"bytes"
	"net/netip"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/nbconv"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func TestWrapBlockAndSliceAccessors(t *testing.T) {
	if nbconv.WrapBlock(nil) != nil {
		t.Fatal("expected nil for nil block")
	}

	u1 := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	ts := time.Date(2026, 3, 15, 12, 30, 45, 0, time.UTC)
	dt64, err := cktype.DateTime64FromTicks(1_773_577_845_123, 3, cktype.WithWideRange(), cktype.WithLocation(time.UTC))
	if err != nil {
		t.Fatalf("DateTime64FromTicks: %v", err)
	}
	dec := cktype.MustParseDecimal("12.34")
	d1, err := cktype.NewDate(2026, 3, 15)
	if err != nil {
		t.Fatalf("NewDate: %v", err)
	}
	d32, err := cktype.NewDate32(2026, 3, 15)
	if err != nil {
		t.Fatalf("NewDate32: %v", err)
	}
	ip4 := netip.MustParseAddr("192.0.2.1")
	ip6 := netip.MustParseAddr("2001:db8::1")

	cI8 := &nativeblock.ColInt8{}
	cI16 := &nativeblock.ColInt16{}
	cI32 := &nativeblock.ColInt32{}
	cI64 := &nativeblock.ColInt64{}
	cU8 := &nativeblock.ColUInt8{}
	cU16 := &nativeblock.ColUInt16{}
	cU32 := &nativeblock.ColUInt32{}
	cU64 := &nativeblock.ColUInt64{}
	cF32 := &nativeblock.ColFloat32{}
	cF64 := &nativeblock.ColFloat64{}
	cBool := &nativeblock.ColBool{}
	cStr := &nativeblock.ColString{}
	cFix := &nativeblock.ColFixedString{Size: 4}
	cUUID := &nativeblock.ColUUID{}
	cDate := &nativeblock.ColDate{}
	cDate32 := &nativeblock.ColDate32{}
	cDT := &nativeblock.ColDateTime{Location: time.UTC}
	cDT64 := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}
	cDec32 := &nativeblock.ColDecimal32{Precision: 9, Scale: 2}
	cDec64 := &nativeblock.ColDecimal64{Precision: 18, Scale: 2}
	cDec128 := &nativeblock.ColDecimal128{Precision: 38, Scale: 2}
	cDec256 := &nativeblock.ColDecimal256{Precision: 76, Scale: 2}
	cI128 := &nativeblock.ColInt128{}
	cU128 := &nativeblock.ColUInt128{}
	cI256 := &nativeblock.ColInt256{}
	cU256 := &nativeblock.ColUInt256{}
	cBF16 := &nativeblock.ColBFloat16{}
	cIP4 := &nativeblock.ColIPv4{}
	cIP6 := &nativeblock.ColIPv6{}
	cLC, err := nativeblock.InferColumn("LowCardinality(String)")
	if err != nil {
		t.Fatalf("InferColumn LowCardinality(String): %v", err)
	}

	mustAppend := func(col nativeblock.Column, slice any) {
		t.Helper()
		if err := nbconv.AppendSlice(col, slice); err != nil {
			t.Fatalf("AppendSlice(%s): %v", col.Type(), err)
		}
	}
	mustAppend(cI8, []int8{-1})
	mustAppend(cI16, []int16{-2})
	mustAppend(cI32, []int32{-3})
	mustAppend(cI64, []int64{-4})
	mustAppend(cU8, []uint8{1})
	mustAppend(cU16, []uint16{2})
	mustAppend(cU32, []uint32{3})
	mustAppend(cU64, []uint64{4})
	mustAppend(cF32, []float32{1.5})
	mustAppend(cF64, []float64{2.5})
	mustAppend(cBool, []bool{true})
	mustAppend(cStr, []string{"hello"})
	mustAppend(cFix, []string{"abcd"})
	mustAppend(cUUID, []cktype.UUID{u1})
	mustAppend(cDate, []cktype.Date{d1})
	mustAppend(cDate32, []cktype.Date32{d32})
	mustAppend(cDT, []time.Time{ts})
	mustAppend(cDT64, []time.Time{dt64.Time()})
	mustAppend(cDec32, []cktype.Decimal{dec})
	mustAppend(cDec64, []cktype.Decimal{dec})
	mustAppend(cDec128, []cktype.Decimal{dec})
	mustAppend(cDec256, []cktype.Decimal{dec})
	mustAppend(cI128, []cktype.Int128{cktype.Int128FromInt64(128)})
	mustAppend(cU128, []cktype.UInt128{cktype.UInt128FromUint64(128)})
	mustAppend(cI256, []cktype.Int256{cktype.Int256FromInt64(256)})
	mustAppend(cU256, []cktype.UInt256{cktype.UInt256FromUint64(256)})
	mustAppend(cBF16, []cktype.BFloat16{cktype.BFloat16FromFloat32(3.5)})
	if err := cIP4.AppendAny(ip4); err != nil {
		t.Fatalf("cIP4: %v", err)
	}
	if err := cIP6.AppendAny(ip6); err != nil {
		t.Fatalf("cIP6: %v", err)
	}
	if err := cLC.AppendAny("lc-val"); err != nil {
		t.Fatalf("cLC: %v", err)
	}

	rawBlk, err := nativeblock.NewBlock(
		nativeblock.NamedColumn{Name: "i8", Column: cI8},
		nativeblock.NamedColumn{Name: "i16", Column: cI16},
		nativeblock.NamedColumn{Name: "i32", Column: cI32},
		nativeblock.NamedColumn{Name: "i64", Column: cI64},
		nativeblock.NamedColumn{Name: "u8", Column: cU8},
		nativeblock.NamedColumn{Name: "u16", Column: cU16},
		nativeblock.NamedColumn{Name: "u32", Column: cU32},
		nativeblock.NamedColumn{Name: "u64", Column: cU64},
		nativeblock.NamedColumn{Name: "f32", Column: cF32},
		nativeblock.NamedColumn{Name: "f64", Column: cF64},
		nativeblock.NamedColumn{Name: "b", Column: cBool},
		nativeblock.NamedColumn{Name: "s", Column: cStr},
		nativeblock.NamedColumn{Name: "fix", Column: cFix},
		nativeblock.NamedColumn{Name: "uuid", Column: cUUID},
		nativeblock.NamedColumn{Name: "date", Column: cDate},
		nativeblock.NamedColumn{Name: "date32", Column: cDate32},
		nativeblock.NamedColumn{Name: "dt", Column: cDT},
		nativeblock.NamedColumn{Name: "dt64", Column: cDT64},
		nativeblock.NamedColumn{Name: "dec32", Column: cDec32},
		nativeblock.NamedColumn{Name: "dec64", Column: cDec64},
		nativeblock.NamedColumn{Name: "dec128", Column: cDec128},
		nativeblock.NamedColumn{Name: "dec256", Column: cDec256},
		nativeblock.NamedColumn{Name: "i128", Column: cI128},
		nativeblock.NamedColumn{Name: "u128", Column: cU128},
		nativeblock.NamedColumn{Name: "i256", Column: cI256},
		nativeblock.NamedColumn{Name: "u256", Column: cU256},
		nativeblock.NamedColumn{Name: "bf16", Column: cBF16},
		nativeblock.NamedColumn{Name: "ip4", Column: cIP4},
		nativeblock.NamedColumn{Name: "ip6", Column: cIP6},
		nativeblock.NamedColumn{Name: "lc", Column: cLC},
	)
	if err != nil {
		t.Fatalf("NewBlock: %v", err)
	}

	blk := nbconv.WrapBlock(rawBlk)
	if blk.Rows() != 1 || len(blk.Columns()) != 30 {
		t.Fatalf("unexpected block metadata: rows=%d cols=%d", blk.Rows(), len(blk.Columns()))
	}
	if _, err := blk.Column(-1); err == nil {
		t.Fatal("expected out-of-range error for negative index")
	}
	if _, err := blk.Column(30); err == nil {
		t.Fatal("expected out-of-range error for index == len")
	}

	for idx := range 30 {
		cd, err := blk.Column(idx)
		if err != nil {
			t.Fatalf("Column(%d): %v", idx, err)
		}
		if cd.Len() != 1 || cd.Info().Name == "" {
			t.Fatalf("Column(%d) invalid meta: %+v", idx, cd.Info())
		}
		// Call RawSlice twice to exercise both uncached and cached paths.
		if cd.RawSlice() == nil || cd.RawSlice() == nil {
			t.Fatalf("Column(%d) (%s) returned nil RawSlice", idx, cd.Info().Name)
		}
		if _, err := cd.Cell(0); err != nil {
			t.Fatalf("Column(%d) Cell(0): %v", idx, err)
		}
		if _, err := cd.Cell(1); err == nil {
			t.Fatalf("Column(%d) expected out-of-range Cell error", idx)
		}
	}

	// Verify RawTicks on DateTime64 (both uncached and cached) and non-DateTime64.
	dt64Col, _ := blk.Column(17)
	ticks, ok := dt64Col.RawTicks()
	if !ok || len(ticks) != 1 || ticks[0] != 1_773_577_845_123 {
		t.Fatalf("unexpected RawTicks: ok=%v ticks=%v", ok, ticks)
	}
	if ticks2, ok2 := dt64Col.RawTicks(); !ok2 || len(ticks2) != 1 {
		t.Fatalf("unexpected cached RawTicks: ok=%v ticks=%v", ok2, ticks2)
	}
	i64Col, _ := blk.Column(3)
	if _, ok := i64Col.RawTicks(); ok {
		t.Fatal("expected RawTicks=false on Int64")
	}

	// Verify RawBytes on String, FixedString, LowCardinality(String), and Int64.
	for _, idx := range []int{11, 12, 29} {
		col, _ := blk.Column(idx)
		data, offs, ok := col.RawBytes()
		if !ok || len(offs) != 1 || len(data) == 0 {
			t.Fatalf("unexpected RawBytes for col %d: ok=%v len=%d offs=%v", idx, ok, len(data), offs)
		}
		// Second call hits cache.
		if data2, offs2, ok2 := col.RawBytes(); !ok2 || len(data2) != len(data) || len(offs2) != 1 {
			t.Fatalf("cached RawBytes mismatch for col %d", idx)
		}
	}
	if _, _, ok := i64Col.RawBytes(); ok {
		t.Fatal("expected RawBytes=false on Int64")
	}
}

func TestAppendWrappersTicksBytesAndRollback(t *testing.T) {
	if err := nbconv.AppendSlice(nil, []int64{1}); err == nil {
		t.Fatal("expected error for nil column")
	}
	if err := nbconv.AppendSlice(&nativeblock.ColInt64{}, nil); err != nil {
		t.Fatalf("nil slice should be no-op: %v", err)
	}
	if err := nbconv.AppendSlice(&nativeblock.ColInt64{}, 42); err == nil {
		t.Fatal("expected error for non-slice")
	}

	// Nullable[int64] and Option[string] unwrapping + Unset rejection + rollback on failure.
	nulI64, err := nativeblock.InferColumn("Nullable(Int64)")
	if err != nil {
		t.Fatalf("InferColumn Nullable(Int64): %v", err)
	}
	if err := nbconv.AppendSlice(nulI64, []cktype.Nullable[int64]{cktype.SomeNullable(int64(7)), cktype.NullValue[int64]()}); err != nil {
		t.Fatalf("AppendSlice Nullable: %v", err)
	}
	if nulI64.Rows() != 2 || nulI64.RowAny(0) != int64(7) || nulI64.RowAny(1) != nil {
		t.Fatalf("unexpected Nullable rows: %v %v", nulI64.RowAny(0), nulI64.RowAny(1))
	}

	nulStr, _ := nativeblock.InferColumn("Nullable(String)")
	if err := nbconv.AppendSlice(nulStr, []cktype.Option[string]{cktype.Some("ok"), cktype.Null[string]()}); err != nil {
		t.Fatalf("AppendSlice Option: %v", err)
	}
	if err := nbconv.AppendSlice(nulStr, []cktype.Option[string]{cktype.Some("rollback"), {}}); err == nil {
		t.Fatal("expected error writing Unset Option")
	}
	if nulStr.Rows() != 2 {
		t.Fatalf("expected rollback on failed AppendSlice, got %d rows", nulStr.Rows())
	}

	// Ticks64 via AppendSlice & AppendTicks (plain + Nullable + error cases).
	dtCol := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}
	if err := nbconv.AppendSlice(dtCol, []cktype.Ticks64{{Ticks: 1000, Precision: 3, TZ: "UTC"}}); err != nil {
		t.Fatalf("AppendSlice Ticks64: %v", err)
	}
	if err := nbconv.AppendTicks(dtCol, []int64{2000, 3000}); err != nil {
		t.Fatalf("AppendTicks: %v", err)
	}
	if dtCol.Rows() != 3 || dtCol.Values()[2].Ticks() != 3000 {
		t.Fatalf("unexpected dtCol rows=%d last=%d", dtCol.Rows(), dtCol.Values()[2].Ticks())
	}

	nulDT, _ := nativeblock.InferColumn("Nullable(DateTime64(3, 'UTC'))")
	if err := nbconv.AppendTicks(nulDT, []int64{4000, 5000}); err != nil {
		t.Fatalf("AppendTicks Nullable: %v", err)
	}
	if nulDT.Rows() != 2 {
		t.Fatalf("expected 2 Nullable DateTime64 rows, got %d", nulDT.Rows())
	}
	if err := nbconv.AppendTicks(&nativeblock.ColInt64{}, []int64{1}); err == nil {
		t.Fatal("expected error calling AppendTicks on Int64")
	}

	// AppendBytes valid + invalid offset rollback.
	strCol := &nativeblock.ColString{}
	data, offs := ckexec.PackStrings([]string{"alpha", "beta"})
	if err := nbconv.AppendBytes(strCol, data, offs); err != nil {
		t.Fatalf("AppendBytes: %v", err)
	}
	if err := nbconv.AppendBytes(strCol, data, []uint32{5, 3}); err == nil {
		t.Fatal("expected error on decreasing byte offsets")
	}
	if strCol.Rows() != 2 {
		t.Fatalf("expected rollback on bad AppendBytes, got %d rows", strCol.Rows())
	}
}

func TestBuildInsertBlockAndExternalTableBlock(t *testing.T) {
	spec := query.InsertSpec{
		Table: "events",
		Columns: []query.InsertColSpec{
			{Name: "id", Type: chtype.MustParse("Int64"), TypeSQL: "Int64"},
			{Name: "name", TypeSQL: "String"},
		},
	}
	blk, err := nbconv.BuildInsertBlock(spec)
	if err != nil {
		t.Fatalf("BuildInsertBlock: %v", err)
	}
	if len(blk.Columns) != 2 || blk.Rows != 0 {
		t.Fatalf("unexpected BuildInsertBlock: cols=%d rows=%d", len(blk.Columns), blk.Rows)
	}

	// JSONEachRow external table.
	extJSON := query.ExternalTableSpec{
		Name:   "ext_json",
		Format: "JSONEachRow",
		Columns: []query.ExternalTableColumn{
			{Name: "id", Type: chtype.MustParse("Int64")},
			{Name: "tag", TypeSQL: "Nullable(String)"},
		},
		Data: []byte("{\"id\":10,\"tag\":\"a\"}\n{\"id\":20,\"tag\":null}\n"),
	}
	jBlk, err := nbconv.ExternalTableBlock(extJSON)
	if err != nil {
		t.Fatalf("ExternalTableBlock JSONEachRow: %v", err)
	}
	if jBlk.Rows != 2 || jBlk.Columns[0].Column.RowAny(0) != int64(10) || jBlk.Columns[1].Column.RowAny(1) != nil {
		t.Fatalf("unexpected JSONEachRow block: rows=%d", jBlk.Rows)
	}

	// TabSeparated external table with Nullable \N and Bool/UUID/Float64.
	u := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	extTSV := query.ExternalTableSpec{
		Name:   "ext_tsv",
		Format: "TabSeparated",
		Columns: []query.ExternalTableColumn{
			{Name: "id", TypeSQL: "Int64"},
			{Name: "note", TypeSQL: "Nullable(String)"},
			{Name: "flag", TypeSQL: "Bool"},
			{Name: "score", TypeSQL: "Float64"},
			{Name: "uid", TypeSQL: "UUID"},
		},
		Data: []byte("7\t\\N\t1\t3.25\t" + u.String() + "\n8\thi\tfalse\t4.5\t" + u.String() + "\n"),
	}
	tBlk, err := nbconv.ExternalTableBlock(extTSV)
	if err != nil {
		t.Fatalf("ExternalTableBlock TSV: %v", err)
	}
	if tBlk.Rows != 2 || tBlk.Columns[1].Column.RowAny(0) != nil || tBlk.Columns[2].Column.RowAny(0) != true {
		t.Fatalf("unexpected TSV block: rows=%d", tBlk.Rows)
	}

	// Native format external table roundtrip.
	var wireBuf bytes.Buffer
	if err := tBlk.EncodeTo(&wireBuf, nativeblock.RevisionTCP); err != nil {
		t.Fatalf("EncodeTo: %v", err)
	}
	nBlk, err := nbconv.ExternalTableBlock(query.ExternalTableSpec{
		Name:   "ext_native",
		Format: "Native",
		Data:   wireBuf.Bytes(),
	})
	if err != nil {
		t.Fatalf("ExternalTableBlock Native: %v", err)
	}
	if nBlk.Rows != 2 {
		t.Fatalf("expected 2 Native external rows, got %d", nBlk.Rows)
	}

	// Unsupported external table format error.
	if _, err := nbconv.ExternalTableBlock(query.ExternalTableSpec{
		Name:    "ext_bad",
		Format:  "Parquet",
		Columns: []query.ExternalTableColumn{{Name: "id", TypeSQL: "Int64"}},
		Data:    []byte("x"),
	}); err == nil {
		t.Fatal("expected error for unsupported external format")
	}

	// Wave 2B: ExternalTable JSON >2^53 precision & TSV extended types.
	extBigJSON := query.ExternalTableSpec{
		Name:   "ext_big",
		Format: "JSONEachRow",
		Columns: []query.ExternalTableColumn{
			{Name: "u", TypeSQL: "UInt64"},
			{Name: "d", TypeSQL: "Decimal(18, 4)"},
			{Name: "day", TypeSQL: "Date32"},
		},
		Data: []byte("{\"u\":\"18446744073709551615\",\"d\":\"12.3400\",\"day\":\"2026-03-15\"}\n"),
	}
	bigBlk, err := nbconv.ExternalTableBlock(extBigJSON)
	if err != nil {
		t.Fatalf("ExternalTableBlock big JSON: %v", err)
	}
	if bigBlk.Columns[0].Column.RowAny(0) != ^uint64(0) ||
		bigBlk.Columns[1].Column.RowAny(0).(cktype.Decimal).String() != "12.3400" {
		t.Fatalf("big JSON precision/scale mismatch: %v %v", bigBlk.Columns[0].Column.RowAny(0), bigBlk.Columns[1].Column.RowAny(0))
	}

	extRichTSV := query.ExternalTableSpec{
		Name:   "ext_rich_tsv",
		Format: "TabSeparated",
		Columns: []query.ExternalTableColumn{
			{Name: "dec", TypeSQL: "Decimal(18, 2)"},
			{Name: "d32", TypeSQL: "Date32"},
			{Name: "dt64", TypeSQL: "DateTime64(3, 'UTC')"},
			{Name: "tm64", TypeSQL: "Time64(3)"},
			{Name: "ip4", TypeSQL: "IPv4"},
			{Name: "ip6", TypeSQL: "IPv6"},
			{Name: "i128", TypeSQL: "Int128"},
			{Name: "lc", TypeSQL: "LowCardinality(Nullable(String))"},
		},
		Data: []byte("99.50\t2026-03-15\t2026-03-15 12:30:45.123\t01:02:03.456\t192.0.2.1\t2001:db8::1\t170141183460469231731687303715884105727\t\\N\n"),
	}
	richTSVBlk, err := nbconv.ExternalTableBlock(extRichTSV)
	if err != nil {
		t.Fatalf("ExternalTableBlock rich TSV: %v", err)
	}
	if richTSVBlk.Rows != 1 || richTSVBlk.Columns[7].Column.RowAny(0) != nil ||
		richTSVBlk.Columns[4].Column.RowAny(0) != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("unexpected rich TSV row: rows=%d ip=%v lc=%v", richTSVBlk.Rows, richTSVBlk.Columns[4].Column.RowAny(0), richTSVBlk.Columns[7].Column.RowAny(0))
	}
}

func TestWave2BTicks64PrecisionAndColSliceMaterialize(t *testing.T) {
	// Precision mismatch rejection on Ticks64 (AppendSlice and AppendValue).
	dtCol := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}
	if err := nbconv.AppendSlice(dtCol, []cktype.Ticks64{{Ticks: 1000, Precision: 6, TZ: "UTC"}}); err == nil {
		t.Fatal("expected precision mismatch error on AppendSlice")
	}
	if err := nbconv.AppendValue(dtCol, cktype.Ticks64{Ticks: 1000, Precision: 6, TZ: "UTC"}); err == nil {
		t.Fatal("expected precision mismatch error on AppendValue")
	}
	if dtCol.Rows() != 0 {
		t.Fatalf("expected 0 rows after precision errors, got %d", dtCol.Rows())
	}

	// Range-checked scalar coercion + overflow rejection on AppendValue.
	i32Col := &nativeblock.ColInt32{}
	if err := nbconv.AppendValue(i32Col, int64(42)); err != nil || i32Col.RowAny(0) != int32(42) {
		t.Fatalf("int64 -> ColInt32 failed: %v %v", i32Col.RowAny(0), err)
	}
	if err := nbconv.AppendValue(i32Col, int64(1)<<40); err == nil {
		t.Fatal("expected overflow error on int64(1<<40) -> ColInt32")
	}

	// ColSlice / MaterializeSlice on DateTime64, Nullable, SimpleAggregateFunction, Enum8, Array, LowCardinality.
	tsCol := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}
	_ = nbconv.AppendSlice(tsCol, []cktype.Ticks64{
		{Ticks: 1_700_000_000_123, Precision: 3, TZ: "UTC"},
		{Ticks: 1_700_000_001_123, Precision: 3, TZ: "UTC"},
	})

	nulCol, _ := nativeblock.InferColumn("Nullable(Int64)")
	_ = nulCol.AppendAny(int64(7))
	_ = nulCol.AppendAny(nil)

	saCol, _ := nativeblock.InferColumn("SimpleAggregateFunction(sum, UInt64)")
	_ = nbconv.AppendSlice(saCol, []uint64{10, 20})

	enumCol, _ := nativeblock.InferColumn("Enum8('ok' = 1, 'fail' = 2)")
	_ = enumCol.AppendAny("ok")
	_ = enumCol.AppendAny("fail")

	arrCol, _ := nativeblock.InferColumn("Array(String)")
	_ = arrCol.AppendAny([]string{"x", "y"})
	_ = arrCol.AppendAny([]string{"z"})

	lcCol, _ := nativeblock.InferColumn("LowCardinality(Nullable(String))")
	_ = lcCol.AppendAny("lc1")
	_ = lcCol.AppendAny(nil)

	rawBlk, err := nativeblock.NewBlock(
		nativeblock.NamedColumn{Name: "ts", Column: tsCol},
		nativeblock.NamedColumn{Name: "nul", Column: nulCol},
		nativeblock.NamedColumn{Name: "sa", Column: saCol},
		nativeblock.NamedColumn{Name: "en", Column: enumCol},
		nativeblock.NamedColumn{Name: "arr", Column: arrCol},
		nativeblock.NamedColumn{Name: "lc", Column: lcCol},
	)
	if err != nil {
		t.Fatal(err)
	}
	blk := nbconv.WrapBlock(rawBlk)

	tsTimes, ok := ckexec.ColSliceAt[time.Time](blk, 0)
	if !ok || len(tsTimes) != 2 || tsTimes[0].UnixMilli() != 1_700_000_000_123 {
		t.Fatalf("ColSliceAt[time.Time] on DateTime64 failed: %v %v", tsTimes, ok)
	}
	tsTicks, ok := ckexec.ColSliceAt[cktype.Ticks64](blk, 0)
	if !ok || len(tsTicks) != 2 || tsTicks[0].Ticks != 1_700_000_000_123 {
		t.Fatalf("ColSliceAt[Ticks64] on DateTime64 failed: %v %v", tsTicks, ok)
	}
	nulSlice, ok := ckexec.ColSliceAt[cktype.Nullable[int64]](blk, 1)
	if !ok || len(nulSlice) != 2 || !nulSlice[0].Valid || nulSlice[0].Val != 7 || nulSlice[1].Valid {
		t.Fatalf("ColSliceAt[Nullable[int64]] failed: %+v %v", nulSlice, ok)
	}
	saSlice, ok := ckexec.ColSliceAt[uint64](blk, 2)
	if !ok || len(saSlice) != 2 || saSlice[1] != 20 {
		t.Fatalf("ColSliceAt[uint64] on SimpleAggregateFunction failed: %v %v", saSlice, ok)
	}
	enSlice, ok := ckexec.ColSliceAt[string](blk, 3)
	if !ok || len(enSlice) != 2 || enSlice[0] != "ok" || enSlice[1] != "fail" {
		t.Fatalf("ColSliceAt[string] on Enum8 failed: %v %v", enSlice, ok)
	}
	arrSlice, ok := ckexec.ColSliceAt[[]string](blk, 4)
	if !ok || len(arrSlice) != 2 || len(arrSlice[0]) != 2 || arrSlice[1][0] != "z" {
		t.Fatalf("ColSliceAt[[]string] on Array(String) failed: %v %v", arrSlice, ok)
	}
	lcSlice, ok := ckexec.ColSliceAt[cktype.Nullable[string]](blk, 5)
	if !ok || len(lcSlice) != 2 || !lcSlice[0].Valid || lcSlice[0].Val != "lc1" || lcSlice[1].Valid {
		t.Fatalf("ColSliceAt[Nullable[string]] on LowCardinality(Nullable(String)) failed: %+v %v", lcSlice, ok)
	}
}

func TestExternalTableTSVUnescape(t *testing.T) {
	ext := query.NewExternalTable(
		"ext_esc",
		"TabSeparated",
		[]query.ExternalTableColumn{
			query.ExternalCol("s", schema.String()),
			query.ExternalCol("ns", schema.Nullable(schema.String())),
		},
		[]byte(`line1\nline2\tcol\\end\'q\r\0\x41`+"\t"+`\N`+"\n"+`plain`+"\t"+`\\N`+"\n"),
	)
	blk, err := nbconv.ExternalTableBlock(ext)
	if err != nil {
		t.Fatalf("ExternalTableBlock TSV: %v", err)
	}
	if blk.Rows != 2 {
		t.Fatalf("rows = %d, want 2", blk.Rows)
	}
	want0 := "line1\nline2\tcol\\end'q\r\x00A"
	if got := blk.Columns[0].Column.RowAny(0); got != want0 {
		t.Fatalf("row 0 s = %q, want %q", got, want0)
	}
	if got := blk.Columns[1].Column.RowAny(0); got != nil {
		t.Fatalf("row 0 ns = %v, want nil (\\N)", got)
	}
	if got := blk.Columns[1].Column.RowAny(1); got != `\N` {
		t.Fatalf("row 1 ns = %q, want literal `\\N`", got)
	}
}
