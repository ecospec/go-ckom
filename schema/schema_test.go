package schema_test

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/schema"
)

func TestTypeConstructorsAndStaticCarriers(t *testing.T) {
	tf := []schema.TupleFieldSpec{{Name: "k", Type: schema.String()}, {Name: "v", Type: schema.Int64()}}
	for _, tc := range []struct {
		typ  cktype.AnyType
		want string
	}{
		{schema.String(), "String"}, {schema.FixedString(16), "FixedString(16)"}, {schema.Bool(), "Bool"},
		{schema.Int8(), "Int8"}, {schema.Int16(), "Int16"}, {schema.Int32(), "Int32"}, {schema.Int64(), "Int64"}, {schema.Int128(), "Int128"}, {schema.Int256(), "Int256"},
		{schema.UInt8(), "UInt8"}, {schema.UInt16(), "UInt16"}, {schema.UInt32(), "UInt32"}, {schema.UInt64(), "UInt64"}, {schema.UInt128(), "UInt128"}, {schema.UInt256(), "UInt256"},
		{schema.Float32(), "Float32"}, {schema.Float64(), "Float64"}, {schema.BFloat16(), "BFloat16"},
		{schema.Decimal(20, 5), "Decimal(20, 5)"}, {schema.Decimal32(4), "Decimal32(4)"}, {schema.Decimal64(8), "Decimal64(8)"}, {schema.Decimal128(18), "Decimal128(18)"}, {schema.Decimal256(30), "Decimal256(30)"},
		{schema.Date(), "Date"}, {schema.Date32(), "Date32"}, {schema.DateTime(), "DateTime"}, {schema.DateTime("UTC"), "DateTime('UTC')"},
		{schema.DateTime64(3), "DateTime64(3)"}, {schema.DateTime64(6, "UTC"), "DateTime64(6, 'UTC')"}, {schema.DateTime64Ticks(3, "UTC"), "DateTime64(3, 'UTC')"},
		{schema.UUID(), "UUID"}, {schema.IPv4(), "IPv4"}, {schema.IPv6(), "IPv6"},
		{schema.Enum8(schema.EnumMember{Name: "open", Value: 1}, schema.EnumMember{Name: "closed", Value: 2}), "Enum8('open' = 1, 'closed' = 2)"}, {schema.Enum16(schema.EnumMember{Name: "ok", Value: 200}), "Enum16('ok' = 200)"},
		{schema.Nullable(schema.String()), "Nullable(String)"}, {schema.LowCardinality(schema.String()), "LowCardinality(String)"},
		{schema.Array(schema.Int64()), "Array(Int64)"}, {schema.Map(schema.String(), schema.Int64()), "Map(String, Int64)"},
		{schema.JSON(), "JSON"}, {schema.JSON("max_dynamic_paths=256"), "JSON(max_dynamic_paths=256)"}, {schema.Variant(schema.String(), schema.Int64()), "Variant(Int64, String)"},
		{schema.Dynamic(), "Dynamic"}, {schema.Dynamic(64), "Dynamic(max_types=64)"}, {schema.QBit(schema.Float32(), 768), "QBit(Float32, 768)"}, {schema.QBit(schema.BFloat16(), 768), "QBit(BFloat16, 768)"},
		{schema.Point(), "Point"}, {schema.Ring(), "Ring"}, {schema.LineString(), "LineString"}, {schema.MultiPoint(), "MultiPoint"},
		{schema.MultiLineString(), "MultiLineString"}, {schema.Polygon(), "Polygon"}, {schema.MultiPolygon(), "MultiPolygon"}, {schema.Geometry(), "Geometry"},
		{schema.Tuple(schema.String(), schema.Int64()), "Tuple(String, Int64)"}, {schema.NamedTuple(tf...), "Tuple(k String, v Int64)"}, {schema.Nested(tf...), "Nested(k String, v Int64)"},
		{schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal128(6)), "AggregateFunction(sum, Decimal128(6))"},
		{schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()), "AggregateFunction(quantileTDigest(0.99), Float64)"},
		{schema.SimpleAggregateFunction("sum", schema.UInt64()), "SimpleAggregateFunction(sum, UInt64)"},
	} {
		if d, err := chtype.Parse(tc.typ.SQL()); err != nil || d.Format() != tc.want {
			t.Fatalf("Parse(%q) = (%q, %v), want %q", tc.typ.SQL(), d.Format(), err, tc.want)
		}
	}
	type kv struct {
		K string
		V int64
	}
	func(cktype.Type[netip.Addr], cktype.Type[time.Time], cktype.Type[cktype.Ticks64], cktype.Type[cktype.Nullable[string]], cktype.Type[cktype.QBit[float32]],
		cktype.Type[cktype.AggState[float64]], cktype.Type[kv], cktype.Type[kv], cktype.Type[[]kv]) {
	}(schema.IPv4(), schema.DateTime64(3, "UTC"), schema.DateTime64Ticks(3, "UTC"), schema.Nullable(schema.String()), schema.QBit(schema.Float32(), 128),
		schema.AggregateFunction[float64]("avg", nil, schema.Float64()), schema.TupleType[kv](schema.String(), schema.Int64()), schema.NamedTupleType[kv](tf...), schema.NestedType[kv](tf...))
	for _, bad := range []cktype.AnyType{
		schema.FixedString(0), schema.DateTime("UTC", "Asia/Tokyo"), schema.DateTime64(10), schema.Enum8(), schema.Dynamic(10, 20),
		schema.QBit(schema.Float32(), 0), schema.Tuple(), schema.NamedTuple(schema.TupleFieldSpec{Name: "", Type: schema.String()}), schema.Nested(),
	} {
		if _, err := chtype.Parse(bad.SQL()); err == nil {
			t.Fatalf("expected error for %q", bad.SQL())
		}
	}
}

type FullTable struct {
	schema.Table[FullTable, schema.CapFinalizable]
	ID, Body schema.Col[string]
	Sign     schema.Col[int8]
	Ver      schema.Col[uint64]
	Deleted  schema.Col[uint8]
	TS       schema.Col[time.Time]
	Vec      schema.Col[cktype.QBit[cktype.BFloat16]]
	Day      schema.ComputedCol[cktype.Date]
	UpperID  schema.ComputedCol[string]
	RawInput schema.EphemeralCol[string]
}

func TestDefineDDLEnginesAndValidation(t *testing.T) {
	days := func(n int64) cktype.Interval { return cktype.MustNewInterval(n, cktype.Day) }
	tbl := schema.DefineIn("analytics", "events", func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.LowCardinality(schema.String()), schema.Default(expr.Lit(schema.String(), "")))
		t.Sign, t.Ver, t.Deleted = d.Col("sign", schema.Int8()), d.Col("ver", schema.UInt64()), d.Col("is_deleted", schema.UInt8())
		t.TS, t.Body = d.Col("ts", schema.DateTime64(3, "UTC"), schema.Codec(schema.DoubleDelta, schema.ZSTD(1))), d.Col("body", schema.String(), schema.Codec(schema.LZ4))
		t.Vec, t.Day = d.Col("vec", schema.QBit(schema.BFloat16(), 768)), d.Materialized("day", schema.Date(), expr.ToDate(t.TS))
		t.RawInput = d.Ephemeral("raw_input", schema.String())
		t.UpperID = d.Alias("upper_id", schema.String(), expr.Upper(d.EphemeralRef(t.RawInput)))
		d.Engine(schema.ReplacingMergeTree(t.Ver, t.Deleted))
		d.PartitionBy(t.Day)
		d.PrimaryKey(t.ID)
		d.OrderBy(t.ID, t.TS)
		d.SampleBy(t.ID)
		d.Index(schema.TextIndex("idx_body", t.Body, schema.TextIndexConfig{Tokenizer: "splitByNonAlpha", Preprocessor: expr.Lower(t.Body)}))
		d.Index(schema.VectorIndex("idx_vec", t.Vec, schema.VectorIndexConfig{Dim: 768, Quantization: "bf16", M: 16, EfConstruction: 200}))
		d.Index(schema.SkipIndex("idx_id", t.ID, "bloom_filter", 4, "0.01"))
		d.Projection(schema.Projection("p_off", schema.PartOffset()).GroupBy(t.ID).OrderBy(t.ID))
		d.TTL(schema.TTLToVolume(expr.AddInterval(t.TS, days(30)), "cold"), schema.TTLToDisk(expr.AddInterval(t.TS, days(60)), "s3"),
			schema.TTLRecompress(expr.AddInterval(t.TS, days(14)), schema.ZSTD(3)), schema.TTLDelete(expr.AddInterval(t.TS, days(90))))
		d.Settings(schema.Setting("index_granularity", 8192), schema.Setting("allow_nullable_key", false), schema.Setting("storage_policy", "tiered"))
	})
	ddl, err := tbl.CreateDDL(true)
	if err != nil || tbl.Validate() != nil || tbl.Database() != "analytics" || len(tbl.Columns()) != 10 {
		t.Fatalf("CreateDDL/meta: err=%v val=%v db=%q cols=%d", err, tbl.Validate(), tbl.Database(), len(tbl.Columns()))
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS `analytics`.`events`", "`id` LowCardinality(String) DEFAULT ''", "`ts` DateTime64(3, 'UTC') CODEC(DoubleDelta, ZSTD(1))",
		"`day` Date MATERIALIZED toDate(`ts`)", "`upper_id` String ALIAS upper(`raw_input`)", "`raw_input` String EPHEMERAL",
		"INDEX `idx_body` `body` TYPE text(tokenizer = 'splitByNonAlpha', preprocessor = lower(`body`))", "INDEX `idx_vec` `vec` TYPE vector_similarity('hnsw', 'cosineDistance', 768, 'bf16', 16, 200)",
		"INDEX `idx_id` `id` TYPE bloom_filter(0.01) GRANULARITY 4", "PROJECTION `p_off` (SELECT _part_offset GROUP BY `id` ORDER BY `id`)", "ENGINE = ReplacingMergeTree(`ver`, `is_deleted`)",
		"ORDER BY (`id`, `ts`)", "TO VOLUME 'cold'", "TO DISK 's3'", "RECOMPRESS CODEC(ZSTD(3))", "SETTINGS index_granularity = 8192, allow_nullable_key = 0, storage_policy = 'tiered'",
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("DDL missing %q:\n%s", want, ddl)
		}
	}
	type Tmp struct {
		schema.Table[Tmp, schema.CapPlain]
		K schema.Col[string]
	}
	tmp := schema.DefineTemporary("scratch", func(t *Tmp, d *schema.Def[schema.CapPlain]) { t.K = d.Col("k", schema.String()) })
	drop, err1 := tbl.DropDDL(true)
	_, errTemp := tbl.CreateTemporaryDDL(true)
	tmpDDL, err2 := tmp.CreateDDL(true)
	tmpDrop, err3 := tmp.DropDDL(true)
	if err1 != nil || drop != "DROP TABLE IF EXISTS `analytics`.`events`" || errTemp == nil ||
		err2 != nil || !strings.Contains(tmpDDL, "CREATE TEMPORARY TABLE IF NOT EXISTS `scratch`") ||
		err3 != nil || tmpDrop != "DROP TEMPORARY TABLE IF EXISTS `scratch`" {
		t.Fatalf("DDL checks failed: drop=%q(%v) errTemp=%v tmp=%q(%v) tmpDrop=%q(%v)", drop, err1, errTemp, tmpDDL, err2, tmpDrop, err3)
	}
	if a := tbl.As("e2"); a.SourceID() == tbl.SourceID() || a.AliasName() != "e2" ||
		!tbl.ID.SetDefault().Default || !tbl.ID.SetOptional(cktype.None[string]()).Default || tbl.ID.SetOptional(cktype.Null[string]()).Value != nil ||
		tbl.ID.SetOptional(cktype.Some("v")).Value != "v" || tbl.Ver.SetExpr(expr.Add(tbl.Ver, expr.Lit(schema.UInt64(), 1))).Expr == nil ||
		tbl.RawInput.SetOptional(cktype.Some("r")).Value != "r" || schema.SampleFactor().ResultName() != "_sample_factor" ||
		schema.Final(tbl).Validate() != nil || schema.Sample(tbl, 0).Validate() == nil || schema.Sample(tbl, math.NaN()).Validate() == nil || schema.Sample(tbl, 0.1, -1).Validate() == nil {
		t.Fatal("As / assignment / virtual col / Final / Sample check failed")
	}
	for _, tc := range []struct{ got, want string }{
		{schema.Memory().EngineSQL(), "Memory"}, {schema.MergeTree().EngineSQL(), "MergeTree()"}, {schema.ReplicatedMergeTree("/p", "{r}").EngineSQL(), "ReplicatedMergeTree('/p', '{r}')"},
		{schema.ReplacingMergeTree(tbl.Ver, tbl.Deleted).EngineSQL(), "ReplacingMergeTree(`ver`, `is_deleted`)"}, {schema.SharedReplacingMergeTree(tbl.Ver).EngineSQL(), "SharedReplacingMergeTree(`ver`)"},
		{schema.ReplicatedReplacingMergeTree("/p", "{r}", tbl.Ver).EngineSQL(), "ReplicatedReplacingMergeTree('/p', '{r}', `ver`)"}, {schema.AggregatingMergeTree().EngineSQL(), "AggregatingMergeTree()"},
		{schema.CollapsingMergeTree(tbl.Sign).EngineSQL(), "CollapsingMergeTree(`sign`)"}, {schema.VersionedCollapsingMergeTree(tbl.Sign, tbl.Ver).EngineSQL(), "VersionedCollapsingMergeTree(`sign`, `ver`)"},
		{schema.SummingMergeTree(tbl.ID, tbl.Ver).EngineSQL(), "SummingMergeTree((`id`, `ver`))"}, {schema.CoalescingMergeTree(tbl.ID).EngineSQL(), "CoalescingMergeTree(`id`)"},
		{schema.Distributed(schema.SharedReplacingMergeTree(tbl.Ver), schema.DistConfig{Cluster: "c", Database: "db", Table: "local", ShardingKey: tbl.ID, PolicyName: "p"}).EngineSQL(), "Distributed('c', 'db', 'local', `id`, 'p')"},
		{schema.CustomCodec("Delta", "4").SQL, "Delta(4)"}, {schema.ZSTD().SQL, "ZSTD"},
	} {
		if tc.got != tc.want {
			t.Fatalf("got %q, want %q", tc.got, tc.want)
		}
	}
	assertBad := func(fn func(*FullTable, *schema.Def[schema.CapFinalizable])) {
		if schema.Define("bad", fn).Validate() == nil {
			t.Fatal("expected table validation error")
		}
	}
	for _, bad := range []schema.Engine[schema.CapFinalizable]{
		schema.ReplacingMergeTree(tbl.ID), schema.ReplacingMergeTree(tbl.Ver, tbl.Sign), schema.ReplacingMergeTree(tbl.Ver, tbl.Deleted, tbl.ID),
		schema.CollapsingMergeTree(tbl.ID), schema.VersionedCollapsingMergeTree(tbl.Sign, tbl.ID), schema.SummingMergeTree(nil),
		schema.Distributed(schema.AggregatingMergeTree(), schema.DistConfig{}), schema.CustomEngine[schema.CapFinalizable]("  "),
	} {
		assertBad(func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.String())
			d.Engine(bad)
		})
	}
	assertBad(func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
		t.ID, t.ID = d.Col("id", schema.String()), d.Col("id", schema.String())
		d.Engine(schema.AggregatingMergeTree())
	})
	assertBad(func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
		t.ID, t.RawInput = d.Col("id", schema.String()), d.Ephemeral("raw", schema.String())
		d.Engine(schema.ReplacingMergeTree())
		d.Projection(schema.Projection("p", d.EphemeralRef(t.RawInput)))
	})
}
