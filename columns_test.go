package ckom

import (
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestDataTypeBuilders(t *testing.T) {
	type word string
	cases := []struct {
		typ  AnyDataType
		want string
	}{
		{Int8(), "Int8"},
		{Int16(), "Int16"},
		{Int32(), "Int32"},
		{Int64(), "Int64"},
		{Int128(), "Int128"},
		{Int256(), "Int256"},
		{UInt8(), "UInt8"},
		{UInt16(), "UInt16"},
		{UInt32(), "UInt32"},
		{UInt64(), "UInt64"},
		{UInt128(), "UInt128"},
		{UInt256(), "UInt256"},
		{Float32(), "Float32"},
		{Float64(), "Float64"},
		{BFloat16(), "BFloat16"},
		{Bool(), "Bool"},
		{String(), "String"},
		{UUID(), "UUID"},
		{IPv4(), "IPv4"},
		{IPv6(), "IPv6"},
		{Date(), "Date"},
		{Date32(), "Date32"},
		{Time(), "Time"},
		{Point(), "Point"},
		{Ring(), "Ring"},
		{LineString(), "LineString"},
		{MultiLineString(), "MultiLineString"},
		{Polygon(), "Polygon"},
		{MultiPolygon(), "MultiPolygon"},
		{MultiPoint(), "MultiPoint"},
		{Geometry(), "Geometry"},
		{DateTime32(), "DateTime32"},
		{DateTime32("UTC"), "DateTime32('UTC')"},
		{IntervalNanosecond(), "IntervalNanosecond"},
		{IntervalMicrosecond(), "IntervalMicrosecond"},
		{IntervalMillisecond(), "IntervalMillisecond"},
		{IntervalSecond(), "IntervalSecond"},
		{IntervalMinute(), "IntervalMinute"},
		{IntervalHour(), "IntervalHour"},
		{IntervalDay(), "IntervalDay"},
		{IntervalWeek(), "IntervalWeek"},
		{IntervalMonth(), "IntervalMonth"},
		{IntervalQuarter(), "IntervalQuarter"},
		{IntervalYear(), "IntervalYear"},
		{FixedString(7), "FixedString(7)"},
		{DateTime(), "DateTime"}, {DateTime("UTC"), "DateTime('UTC')"},
		{DateTime64(6), "DateTime64(6)"}, {DateTime64(9, "Asia/Singapore"), "DateTime64(9, 'Asia/Singapore')"},
		{Time64(3), "Time64(3)"},
		{Decimal(20, 3), "Decimal(20, 3)"}, {Decimal32(2), "Decimal32(2)"}, {Decimal64(3), "Decimal64(3)"},
		{Decimal128(4), "Decimal128(4)"}, {Decimal256(5), "Decimal256(5)"},
		{Enum8(EnumMember{"red", -128}, EnumMember{"blue", 127}), "Enum8('red' = -128, 'blue' = 127)"},
		{Enum16(EnumMember{"red", -32768}, EnumMember{"blue", 32767}), "Enum16('red' = -32768, 'blue' = 32767)"},
		{Enum8As[word](EnumMember{"red", 1}), "Enum8('red' = 1)"},
		{Enum16As[word](EnumMember{"blue", 1}), "Enum16('blue' = 1)"},
		{Nullable(String()), "Nullable(String)"}, {LowCardinality(String()), "LowCardinality(String)"},
		{Array(Int16()), "Array(Int16)"}, {Tuple2(Int8(), String()), "Tuple(Int8, String)"},
		{Tuple3(Int8(), String(), UInt16()), "Tuple(Int8, String, UInt16)"},
		{Tuple4(Int8(), String(), UInt16(), Bool()), "Tuple(Int8, String, UInt16, Bool)"},
		{Tuple5(Int8(), String(), UInt16(), Bool(), IPv4()), "Tuple(Int8, String, UInt16, Bool, IPv4)"},
		{Map(String(), Int32()), "Map(String, Int32)"},
		{Variant(String(), UInt64()), "Variant(String, UInt64)"},
		{Dynamic(), "Dynamic"}, {Dynamic(4), "Dynamic(max_types=4)"},
		{QBit(Float32(), 2), "QBit(Float32, 2)"}, {QBit(BFloat16(), 3), "QBit(BFloat16, 3)"},
		{Nested(Field("name", String()), Field("value", UInt64())), "Nested(name String, value UInt64)"},
		{JSON(), "JSON"},
		{JSON(MaxDynamicTypes(8), JSONHintPath("a.b", String()), SkipPath("old.x"), MaxDynamicPaths(0), SkipRegexp("^log[.]")),
			"JSON(max_dynamic_paths=0, max_dynamic_types=8, a.b String, SKIP old.x, SKIP REGEXP '^log[.]')"},
		{AggregateFunction[float64]("quantile(0.5)", Float64()), "AggregateFunction(quantile(0.5), Float64)"},
		{AggregateFunction[uint64]("count", UInt64()), "AggregateFunction(count, UInt64)"},
		{SimpleAggregateFunction("sum", UInt64()), "SimpleAggregateFunction(sum, UInt64)"},
	}
	for _, tc := range cases {
		if err := tc.typ.typeError(); err != nil || tc.typ.TypeInfo().String() != tc.want {
			t.Errorf("%v: got %q, want %q", err, tc.typ.TypeInfo(), tc.want)
		}
	}
	for _, typ := range []AnyDataType{
		DataType[int]{}, FixedString(0), Decimal(3, 4), Time64(10), DateTime64(10), DateTime("GMT", "UTC"),
		DateTime("Mars/Base"), DateTime(""), Dynamic(256), Dynamic(1, 2), Array(DataType[int]{}), Nullable(Array(String())),
		Nullable(Nullable(String())), LowCardinality(Array(String())), QBit(DataType[float32]{}, 1), QBit(Float32(), 0), Variant(nil),
		Nested(), Nested(NestedField{}), Nested(Field("v", DataType[int]{})), Nested(Field("v", String()), Field("v", String())),
		JSON(JSONOption{}), JSON(MaxDynamicTypes(0)), JSON(MaxDynamicPaths(-1)), JSON(MaxDynamicPaths(1), MaxDynamicPaths(2)),
		JSON(SkipPath("a.b,")), JSON(JSONHintPath("a.b", DataType[int]{})), JSON(JSONHintPath("a", String()), SkipPath("a")),
		AggregateFunction[int]("sum)/*"), AggregateFunction[int]("max", nil), SimpleAggregateFunction("sum", DataType[int]{}),
		Enum8(), Enum16(), Enum8(EnumMember{"", 1}), Enum8(EnumMember{"a", 1}, EnumMember{"a", 2}),
		Enum8(EnumMember{"a", 1}, EnumMember{"b", 1}), Enum8(EnumMember{"a", 128}), Enum8(EnumMember{"a", -129}),
		Enum16(EnumMember{"a", 32768}), Enum16(EnumMember{"a", -32769}),
	} {
		if typ.typeError() == nil {
			t.Errorf("invalid type succeeded: %s", typ.TypeInfo())
		}
	}
	label := "can't\\match\n%_\x00\a\x7f"
	typ := Enum8(EnumMember{label, -1})
	if err := typ.typeError(); err != nil || typ.desc.EnumMembers()[0].Name != label {
		t.Fatalf("enum label failed round trip: %s, %v", typ, err)
	}
}

func TestTypeInfoBridge(t *testing.T) {
	info, err := ParseTypeInfo("Map(String, Array(LowCardinality(Nullable(Decimal32(2)))))")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Valid() || info.Kind() != "Map" || info.Key().Kind() != "String" || info.Value().Kind() != "Array" || info.Elem().Valid() {
		t.Fatalf("unexpected shape: %s", info)
	}
	d := info.Value().Elem()
	canonical := Decimal(9, 2).TypeInfo()
	if !d.IsNumeric() || !d.IsNullable() || d.UnwrapStorage().Kind() != "Nullable" ||
		d.UnwrapValue().Kind() != "Decimal" || !d.UnwrapValue().Equal(canonical) ||
		canonical.Precision() != 9 || canonical.Scale() != 2 {
		t.Fatalf("unexpected wrapper metadata %s", d)
	}
	if DateTime64(6, "Asia/Singapore").TypeInfo().Timezone() != "Asia/Singapore" || FixedString(3).TypeInfo().FixedLen() != 3 ||
		QBit(Float64(), 4).TypeInfo().QBitDim() != 4 {
		t.Fatal("invalid fixed/time/vector metadata")
	}
	typ, err := DataTypeFromInfo[cktype.Decimal](canonical)
	if err != nil || !typ.TypeInfo().Equal(canonical) {
		t.Fatal(typ, err)
	}
	if _, err := DataTypeFromInfo[int](TypeInfo{}); err == nil {
		t.Fatal("accepted invalid TypeInfo")
	}
	if _, err := ParseTypeInfo("UInt8)"); err == nil {
		t.Fatal("accepted malformed type")
	}
	if sig, err := NormalizeAggregateSignature("quantile( 0.5 )"); err != nil || sig != "quantile(0.5)" {
		t.Fatal(sig, err)
	}
	if s, err := ValidateSingleStatement(" SELECT ';'; "); err != nil || s != "SELECT ';'" {
		t.Fatal(s, err)
	}
	if _, err := ValidateSingleStatement("SELECT 1; SELECT 2"); err == nil {
		t.Fatal("accepted multiple statements")
	}
	if ValidateIdentifier("snake_1") != nil || ValidateIdentifier("db.table") == nil {
		t.Fatal("invalid identifier validation")
	}
}

func TestTypeInfoTupleFields(t *testing.T) {
	tuple, err := ParseTypeInfo("Tuple(label String, Array(UInt8))")
	if err != nil {
		t.Fatal(err)
	}
	fields := tuple.TupleFields()
	if len(fields) != 2 || fields[0].Name != "label" || !fields[0].Type.Equal(String().TypeInfo()) ||
		fields[1].Name != "" || !fields[1].Type.Equal(Array(UInt8()).TypeInfo()) {
		t.Fatalf("unexpected tuple fields: %v", fields)
	}
	fields[0] = TypeField{}
	if got := tuple.TupleFields()[0]; got.Name != "label" || !got.Type.Equal(String().TypeInfo()) {
		t.Fatalf("mutating returned fields changed the tuple: %v", got)
	}
}

func TestTypeInfoVariants(t *testing.T) {
	variant := Variant(UInt8(), String()).TypeInfo()
	want := []TypeInfo{String().TypeInfo(), UInt8().TypeInfo()}
	members := variant.Variants()
	if !slices.EqualFunc(members, want, TypeInfo.Equal) {
		t.Fatalf("variants = %v, want %v", members, want)
	}
	members[0] = TypeInfo{}
	if got := variant.Variants(); !slices.EqualFunc(got, want, TypeInfo.Equal) {
		t.Fatalf("mutating returned members changed the variant: %v", got)
	}
}

func TestTypeInfoAggregate(t *testing.T) {
	for _, tc := range []struct {
		info TypeInfo
		fn   string
		args []TypeInfo
	}{
		{AggregateFunction[float64]("quantileWeighted( 0.5 )", Float64(), UInt64()).TypeInfo(),
			"quantileWeighted(0.5)", []TypeInfo{Float64().TypeInfo(), UInt64().TypeInfo()}},
		{SimpleAggregateFunction("sum", UInt64()).TypeInfo(), "sum", []TypeInfo{UInt64().TypeInfo()}},
	} {
		args := tc.info.AggArgs()
		if got := tc.info.AggFunc(); got != tc.fn || !slices.EqualFunc(args, tc.args, TypeInfo.Equal) {
			t.Fatalf("aggregate = %q %v, want %q %v", got, args, tc.fn, tc.args)
		}
		args[0] = TypeInfo{}
		if got := tc.info.AggArgs(); !slices.EqualFunc(got, tc.args, TypeInfo.Equal) {
			t.Fatalf("mutating returned arguments changed the aggregate: %v", got)
		}
	}
}

func TestTypeInfoAbsentMetadata(t *testing.T) {
	for _, typ := range []TypeInfo{{}, String().TypeInfo()} {
		if typ.TupleFields() != nil || typ.Variants() != nil || typ.AggFunc() != "" || typ.AggArgs() != nil {
			t.Errorf("unexpected tuple, variant, or aggregate metadata for %q", typ)
		}
	}
}

func TestColumnRolesAndModifiers(t *testing.T) {
	raw := Column("raw", String()).Ephemeral().RequiredOnInsert().Codec(CodecNone()).TTL(LiteralAny(12)).Key("Raw").Comment("input")
	stored := Column("stored", String()).Default("ignored").DefaultExpr(raw.Ref()).Codec(CodecDelta(), CodecZSTD(3)).TTL(LiteralAny(14)).Key("Stored").Comment("payload").RequiredOnInsert()
	n := Column("n", UInt64()).Materialized(Literal(UInt64(), 7)).Codec(CodecLZ4()).TTL(LiteralAny(15)).Key("Number").Comment("")
	a := Column("a", UInt64()).Alias(n).Codec(CodecLZ4HC(4), CodecDoubleDelta(), CodecGorilla(), CodecT64(), NewCodec("Custom", LiteralAny(1)))
	signed := Column("signed", Int32()).Default(2)
	d := NewTable("columns", NewMergeTree(), TableOptions{Columns: []AnyColumn{raw, stored, n, a, signed}})
	q, err := CompileCreateTable(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"EPHEMERAL COMMENT 'input' CODEC(NONE) TTL 12",
		"DEFAULT " + "`raw`" + " COMMENT 'payload' CODEC(Delta, ZSTD(3)) TTL 14",
		"MATERIALIZED 7 COMMENT '' CODEC(LZ4) TTL 15",
		"ALIAS " + "`n`" + " CODEC(LZ4HC(4), DoubleDelta, Gorilla, T64, Custom(1))",
		"`signed` Int32 DEFAULT 2",
	} {
		if !strings.Contains(q.Statement, needle) {
			t.Errorf("missing %q in %s", needle, q.Statement)
		}
	}
	if raw.Name() != "raw" || raw.TypeInfo().Kind() != "String" || stored.TypeInfo().Kind() != "String" ||
		!raw.irWriteColumn().RequiredOnInsert || !stored.irWriteColumn().RequiredOnInsert ||
		n.irColumnDef().Key != "Number" || raw.irColumnDef().Key != "Raw" || stored.irColumnDef().Key != "Stored" {
		t.Fatal("column metadata lost")
	}
	raw = Column("raw", String()).Ephemeral(Literal(String(), "fallback"))
	if got, err := CompileCreateTable(NewTable("ephemeral", Memory{}, TableOptions{Columns: []AnyColumn{raw}})); err != nil || !strings.Contains(got.Statement, "EPHEMERAL 'fallback'") {
		t.Fatal(got, err)
	}
	for _, bad := range []AnyColumn{
		Column("bad-name", UInt32()), Column("c", DataType[int]{}), Column("k", UInt32()).Key("bad key"),
		Column("c", String()).Ephemeral(Literal(String(), "a"), Literal(String(), "b")),
		Column("a", UInt64()).DefaultExpr(nil), Column("a", UInt64()).Codec(NewCodec("X", nil)), Column("a", UInt64()).TTL(nil),
	} {
		_, err := CompileCreateTable(NewTable("bad", MergeTree{}, TableOptions{Columns: []AnyColumn{bad}}))
		requireValidation(t, err, "")
	}
}

func TestTupleParameterNormalization(t *testing.T) {
	p := Pair[int32, string]{7, "hello"}
	par := Param(Tuple2(Int32(), String()), p)
	triple := Param(Tuple3(Int32(), Int32(), Int32()), Triple[int32, int32, int32]{1, 2, 3})
	quad := Literal(Tuple4(Int32(), Int32(), Int32(), Int32()), Quad[int32, int32, int32, int32]{1, 2, 3, 4})
	quint := Literal(Tuple5(Int32(), Int32(), Int32(), Int32(), Int32()), Quint[int32, int32, int32, int32, int32]{1, 2, 3, 4, 5})
	a := []Pair[int32, string]{p}
	arr := Param(Array(Tuple2(Int32(), String())), a)
	a[0].V2 = "changed"
	entries := []cktype.MapEntry[string, Pair[int32, string]]{{Key: "k", Value: p}, {Key: "k", Value: Pair[int32, string]{8, "two"}}}
	m := Param(Map(String(), Tuple2(Int32(), String())), entries)
	byName := ParamAny(map[string]int32{"b": 2, "a": 1})
	out := compileSQL(t, Select(par, triple, quad, quint, arr, m, byName))
	if out.HTTPParams["orm_param1"] != "(7,'hello')" || out.HTTPParams["orm_param2"] != "(1,2,3)" ||
		out.HTTPParams["orm_param3"] != "[(7,'hello')]" || out.HTTPParams["orm_param4"] != "{'k':(7,'hello'),'k':(8,'two')}" ||
		out.HTTPParams["orm_param5"] != "{'a':1,'b':2}" || !strings.Contains(out.Statement, "(1,2,3,4), (1,2,3,4,5)") {
		t.Fatalf("unexpected tuple encoding: %+v", out)
	}
}

func TestIntervalAndGeoColumns(t *testing.T) {
	day := cktype.MustNewInterval(3, cktype.Day)
	hour := cktype.MustNewInterval(2, cktype.Hour)
	mp := cktype.MultiPoint{{1, 2}, {3, 4}}
	geom, err := cktype.NewGeometry(cktype.Point{5, 6})
	if err != nil {
		t.Fatal(err)
	}

	out := compileSQL(t, Select(
		Param(IntervalDay(), day),
		Literal(IntervalHour(), hour),
		Param(MultiPoint(), mp),
		Param(Geometry(), geom),
	))
	if out.HTTPParams["orm_param1"] != "3" || out.HTTPParams["orm_param2"] != "[(1,2),(3,4)]" ||
		out.HTTPParams["orm_param3"] != "(5,6)" || !strings.Contains(out.Statement, "INTERVAL 2 HOUR") {
		t.Fatalf("unexpected interval/geo encoding: %+v", out)
	}

	if _, err := IntervalDay().TypeInfo().ConvertNativeParameter(day); err != nil {
		t.Fatal(err)
	}
	if _, err := IntervalDay().TypeInfo().ConvertNativeParameter(hour); err == nil {
		t.Fatal("expected unit mismatch error")
	}
	if _, err := Select(Param(IntervalDay(), hour)).ToSQL(); err == nil {
		t.Fatal("expected Param unit mismatch error")
	}
	if _, err := Select(Literal(IntervalDay(), hour)).ToSQL(); err == nil {
		t.Fatal("expected Literal unit mismatch error")
	}
}
