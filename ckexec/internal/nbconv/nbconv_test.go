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
		t.Fatal("expected nil")
	}
	u1 := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	ts := time.Date(2026, 3, 15, 12, 30, 45, 0, time.UTC)
	dt64, _ := cktype.DateTime64FromTicks(1_773_577_845_123, 3, cktype.WithWideRange(), cktype.WithLocation(time.UTC))
	dec, d1, d32 := cktype.MustParseDecimal("12.34"), func() cktype.Date { d, _ := cktype.NewDate(2026, 3, 15); return d }(), func() cktype.Date32 { d, _ := cktype.NewDate32(2026, 3, 15); return d }()
	cLC, _ := nativeblock.InferColumn("LowCardinality(String)")
	specs := []struct {
		name string
		col  nativeblock.Column
		val  any
		any1 bool
	}{
		{"i8", &nativeblock.ColInt8{}, []int8{-1}, false}, {"i16", &nativeblock.ColInt16{}, []int16{-2}, false},
		{"i32", &nativeblock.ColInt32{}, []int32{-3}, false}, {"i64", &nativeblock.ColInt64{}, []int64{-4}, false},
		{"u8", &nativeblock.ColUInt8{}, []uint8{1}, false}, {"u16", &nativeblock.ColUInt16{}, []uint16{2}, false},
		{"u32", &nativeblock.ColUInt32{}, []uint32{3}, false}, {"u64", &nativeblock.ColUInt64{}, []uint64{4}, false},
		{"f32", &nativeblock.ColFloat32{}, []float32{1.5}, false}, {"f64", &nativeblock.ColFloat64{}, []float64{2.5}, false},
		{"b", &nativeblock.ColBool{}, []bool{true}, false}, {"s", &nativeblock.ColString{}, []string{"hello"}, false},
		{"fix", &nativeblock.ColFixedString{Size: 4}, []string{"abcd"}, false}, {"uuid", &nativeblock.ColUUID{}, []cktype.UUID{u1}, false},
		{"date", &nativeblock.ColDate{}, []cktype.Date{d1}, false}, {"date32", &nativeblock.ColDate32{}, []cktype.Date32{d32}, false},
		{"dt", &nativeblock.ColDateTime{Location: time.UTC}, []time.Time{ts}, false},
		{"dt64", &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}, []time.Time{dt64.Time()}, false},
		{"dec32", &nativeblock.ColDecimal32{Precision: 9, Scale: 2}, []cktype.Decimal{dec}, false},
		{"dec64", &nativeblock.ColDecimal64{Precision: 18, Scale: 2}, []cktype.Decimal{dec}, false},
		{"dec128", &nativeblock.ColDecimal128{Precision: 38, Scale: 2}, []cktype.Decimal{dec}, false},
		{"dec256", &nativeblock.ColDecimal256{Precision: 76, Scale: 2}, []cktype.Decimal{dec}, false},
		{"i128", &nativeblock.ColInt128{}, []cktype.Int128{cktype.Int128FromInt64(128)}, false},
		{"u128", &nativeblock.ColUInt128{}, []cktype.UInt128{cktype.UInt128FromUint64(128)}, false},
		{"i256", &nativeblock.ColInt256{}, []cktype.Int256{cktype.Int256FromInt64(256)}, false},
		{"u256", &nativeblock.ColUInt256{}, []cktype.UInt256{cktype.UInt256FromUint64(256)}, false},
		{"bf16", &nativeblock.ColBFloat16{}, []cktype.BFloat16{cktype.BFloat16FromFloat32(3.5)}, false},
		{"ip4", &nativeblock.ColIPv4{}, netip.MustParseAddr("192.0.2.1"), true},
		{"ip6", &nativeblock.ColIPv6{}, netip.MustParseAddr("2001:db8::1"), true}, {"lc", cLC, "lc-val", true},
	}
	named := make([]nativeblock.NamedColumn, len(specs))
	for i, sp := range specs {
		var err error
		if sp.any1 {
			err = sp.col.AppendAny(sp.val)
		} else {
			err = nbconv.AppendSlice(sp.col, sp.val)
		}
		if err != nil {
			t.Fatalf("append %s: %v", sp.name, err)
		}
		named[i] = nativeblock.NamedColumn{Name: sp.name, Column: sp.col}
	}
	rawBlk, err := nativeblock.NewBlock(named...)
	if err != nil {
		t.Fatal(err)
	}
	blk := nbconv.WrapBlock(rawBlk)
	if _, e1 := blk.Column(-1); blk.Rows() != 1 || len(blk.Columns()) != len(specs) || e1 == nil {
		t.Fatal("meta/range mismatch")
	}
	if _, e2 := blk.Column(len(specs)); e2 == nil {
		t.Fatal("expected out-of-range")
	}
	for i := range specs {
		cd, err := blk.Column(i)
		_, e0 := cd.Cell(0)
		_, e1 := cd.Cell(1)
		if err != nil || cd.Len() != 1 || cd.RawSlice() == nil || e0 != nil || e1 == nil {
			t.Fatalf("col %d (%s): %v %v %v", i, specs[i].name, err, e0, e1)
		}
	}
	dt64Col, _ := blk.Column(17)
	i64Col, _ := blk.Column(3)
	if ticks, ok := dt64Col.RawTicks(); !ok || ticks[0] != 1_773_577_845_123 {
		t.Fatalf("RawTicks: %v %v", ticks, ok)
	}
	if _, ok := i64Col.RawTicks(); ok {
		t.Fatal("expected RawTicks=false")
	}
	for _, idx := range []int{11, 12, 29} {
		col, _ := blk.Column(idx)
		d, o, ok := col.RawBytes()
		d2, o2, ok2 := col.RawBytes()
		if !ok || !ok2 || len(o) != 1 || len(d) == 0 || len(d2) != len(d) || len(o2) != 1 {
			t.Fatalf("RawBytes col %d failed", idx)
		}
	}
	if _, _, ok := i64Col.RawBytes(); ok {
		t.Fatal("expected RawBytes=false")
	}
}

func TestAppendExternalAndMaterialize(t *testing.T) {
	nulI64, _ := nativeblock.InferColumn("Nullable(Int64)")
	nulStr, _ := nativeblock.InferColumn("Nullable(String)")
	nulDT, _ := nativeblock.InferColumn("Nullable(DateTime64(3, 'UTC'))")
	dtCol, strCol, i32Col := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}, &nativeblock.ColString{}, &nativeblock.ColInt32{}
	data, offs := ckexec.PackStrings([]string{"alpha", "beta"})
	if nbconv.AppendSlice(nil, []int64{1}) == nil || nbconv.AppendSlice(&nativeblock.ColInt64{}, nil) != nil || nbconv.AppendSlice(&nativeblock.ColInt64{}, 42) == nil ||
		nbconv.AppendSlice(nulI64, []cktype.Nullable[int64]{cktype.SomeNullable(int64(7)), cktype.NullValue[int64]()}) != nil || nulI64.Rows() != 2 || nulI64.RowAny(1) != nil ||
		nbconv.AppendSlice(nulStr, []cktype.Option[string]{cktype.Some("ok"), cktype.Null[string]()}) != nil || nbconv.AppendSlice(nulStr, []cktype.Option[string]{cktype.Some("rb"), {}}) == nil || nulStr.Rows() != 2 ||
		nbconv.AppendSlice(dtCol, []cktype.Ticks64{{Ticks: 1000, Precision: 6, TZ: "UTC"}}) == nil || nbconv.AppendValue(dtCol, cktype.Ticks64{Ticks: 1000, Precision: 6, TZ: "UTC"}) == nil || dtCol.Rows() != 0 ||
		nbconv.AppendSlice(dtCol, []cktype.Ticks64{{Ticks: 1000, Precision: 3, TZ: "UTC"}}) != nil || nbconv.AppendTicks(dtCol, []int64{2000, 3000}) != nil || dtCol.Values()[2].Ticks() != 3000 ||
		nbconv.AppendTicks(nulDT, []int64{4000, 5000}) != nil || nulDT.Rows() != 2 || nbconv.AppendTicks(&nativeblock.ColInt64{}, []int64{1}) == nil ||
		nbconv.AppendBytes(strCol, data, offs) != nil || nbconv.AppendBytes(strCol, data, []uint32{5, 3}) == nil || strCol.Rows() != 2 ||
		nbconv.AppendValue(i32Col, int64(42)) != nil || i32Col.RowAny(0) != int32(42) || nbconv.AppendValue(i32Col, int64(1)<<40) == nil {
		t.Fatal("AppendSlice/Ticks/Bytes/Value check failed")
	}
	if blk, err := nbconv.BuildInsertBlock(query.InsertSpec{Table: "events", Columns: []query.InsertColSpec{{Name: "id", Type: chtype.MustParse("Int64")}, {Name: "name", TypeSQL: "String"}}}); err != nil || len(blk.Columns) != 2 {
		t.Fatalf("BuildInsertBlock: %v", err)
	}
	u := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	for _, tc := range []struct {
		name    string
		ext     query.ExternalTableSpec
		wantErr bool
		check   func(*nativeblock.Block) bool
	}{
		{"json", query.ExternalTableSpec{Name: "j", Format: "JSONEachRow", Columns: []query.ExternalTableColumn{{Name: "id", Type: chtype.MustParse("Int64")}, {Name: "tag", TypeSQL: "Nullable(String)"}}, Data: []byte("{\"id\":10,\"tag\":\"a\"}\n{\"id\":20,\"tag\":null}\n")}, false, func(b *nativeblock.Block) bool {
			return b.Rows == 2 && b.Columns[0].Column.RowAny(0) == int64(10) && b.Columns[1].Column.RowAny(1) == nil
		}},
		{"big_json", query.ExternalTableSpec{Name: "bj", Format: "JSONEachRow", Columns: []query.ExternalTableColumn{{Name: "u", TypeSQL: "UInt64"}, {Name: "d", TypeSQL: "Decimal(18, 4)"}, {Name: "day", TypeSQL: "Date32"}}, Data: []byte("{\"u\":\"18446744073709551615\",\"d\":\"12.3400\",\"day\":\"2026-03-15\"}\n")}, false, func(b *nativeblock.Block) bool {
			return b.Columns[0].Column.RowAny(0) == ^uint64(0) && b.Columns[1].Column.RowAny(0).(cktype.Decimal).String() == "12.3400"
		}},
		{"tsv_rich", query.ExternalTableSpec{Name: "t", Format: "TabSeparated", Columns: []query.ExternalTableColumn{
			{Name: "dec", TypeSQL: "Decimal(18, 2)"}, {Name: "d32", TypeSQL: "Date32"}, {Name: "dt64", TypeSQL: "DateTime64(3, 'UTC')"},
			{Name: "tm64", TypeSQL: "Time64(3)"}, {Name: "ip4", TypeSQL: "IPv4"}, {Name: "ip6", TypeSQL: "IPv6"},
			{Name: "i128", TypeSQL: "Int128"}, {Name: "lc", TypeSQL: "LowCardinality(Nullable(String))"}, {Name: "flag", TypeSQL: "Bool"}, {Name: "uid", TypeSQL: "UUID"},
		}, Data: []byte("99.50\t2026-03-15\t2026-03-15 12:30:45.123\t01:02:03.456\t192.0.2.1\t2001:db8::1\t170141183460469231731687303715884105727\t\\N\t1\t" + u.String() + "\n")}, false, func(b *nativeblock.Block) bool {
			var wire bytes.Buffer
			if b.Rows != 1 || b.Columns[7].Column.RowAny(0) != nil || b.Columns[8].Column.RowAny(0) != true || b.Columns[4].Column.RowAny(0) != netip.MustParseAddr("192.0.2.1") || b.EncodeTo(&wire, nativeblock.RevisionTCP) != nil {
				return false
			}
			nb, err := nbconv.ExternalTableBlock(query.ExternalTableSpec{Name: "n", Format: "Native", Data: wire.Bytes()})
			return err == nil && nb.Rows == 1
		}},
		{"tsv_esc", query.NewExternalTable("e", "TabSeparated", []query.ExternalTableColumn{query.ExternalCol("s", schema.String()), query.ExternalCol("ns", schema.Nullable(schema.String()))}, []byte(`line1\nline2\tcol\\end\'q\r\0\x41`+"\t"+`\N`+"\n"+`plain`+"\t"+`\\N`+"\n")), false, func(b *nativeblock.Block) bool {
			return b.Columns[0].Column.RowAny(0) == "line1\nline2\tcol\\end'q\r\x00A" && b.Columns[1].Column.RowAny(0) == nil && b.Columns[1].Column.RowAny(1) == `\N`
		}},
		{"bad_fmt", query.ExternalTableSpec{Name: "bad", Format: "Parquet", Columns: []query.ExternalTableColumn{{Name: "id", TypeSQL: "Int64"}}, Data: []byte("x")}, true, nil},
	} {
		if b, err := nbconv.ExternalTableBlock(tc.ext); (err != nil) != tc.wantErr || (tc.check != nil && !tc.check(b)) {
			t.Fatalf("%s failed: err=%v", tc.name, err)
		}
	}
	col := func(typ string, vals ...any) nativeblock.Column {
		c, _ := nativeblock.InferColumn(typ)
		for _, v := range vals {
			_ = c.AppendAny(v)
		}
		return c
	}
	tsCol := &nativeblock.ColDateTime64{Precision: 3, Location: time.UTC}
	_ = nbconv.AppendSlice(tsCol, []cktype.Ticks64{{Ticks: 1_700_000_000_123, Precision: 3, TZ: "UTC"}, {Ticks: 1_700_000_001_123, Precision: 3, TZ: "UTC"}})
	saCol, _ := nativeblock.InferColumn("SimpleAggregateFunction(sum, UInt64)")
	_ = nbconv.AppendSlice(saCol, []uint64{10, 20})
	rawBlk, _ := nativeblock.NewBlock(
		nativeblock.NamedColumn{Name: "ts", Column: tsCol}, nativeblock.NamedColumn{Name: "nul", Column: col("Nullable(Int64)", int64(7), nil)},
		nativeblock.NamedColumn{Name: "sa", Column: saCol}, nativeblock.NamedColumn{Name: "en", Column: col("Enum8('ok' = 1, 'fail' = 2)", "ok", "fail")},
		nativeblock.NamedColumn{Name: "arr", Column: col("Array(String)", []string{"x", "y"}, []string{"z"})},
		nativeblock.NamedColumn{Name: "lc", Column: col("LowCardinality(Nullable(String))", "lc1", nil)},
	)
	wb := nbconv.WrapBlock(rawBlk)
	s0, ok0 := ckexec.ColSliceAt[time.Time](wb, 0)
	s1, ok1 := ckexec.ColSliceAt[cktype.Ticks64](wb, 0)
	s2, ok2 := ckexec.ColSliceAt[cktype.Nullable[int64]](wb, 1)
	s3, ok3 := ckexec.ColSliceAt[uint64](wb, 2)
	s4, ok4 := ckexec.ColSliceAt[string](wb, 3)
	s5, ok5 := ckexec.ColSliceAt[[]string](wb, 4)
	s6, ok6 := ckexec.ColSliceAt[cktype.Nullable[string]](wb, 5)
	if !ok0 || s0[0].UnixMilli() != 1_700_000_000_123 || !ok1 || s1[0].Ticks != 1_700_000_000_123 ||
		!ok2 || !s2[0].Valid || s2[0].Val != 7 || s2[1].Valid || !ok3 || s3[1] != 20 ||
		!ok4 || s4[1] != "fail" || !ok5 || s5[1][0] != "z" || !ok6 || s6[0].Val != "lc1" || s6[1].Valid {
		t.Fatal("MaterializeSlice checks failed")
	}
}
