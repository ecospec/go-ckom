package schema_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/schema"
)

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

func TestTypesDefineDDLEnginesAndValidation(t *testing.T) {
	for _, tc := range []struct {
		typ  cktype.AnyType
		want string
	}{
		{schema.String(), "String"}, {schema.FixedString(16), "FixedString(16)"}, {schema.Bool(), "Bool"},
		{schema.Int64(), "Int64"}, {schema.Int256(), "Int256"}, {schema.UInt256(), "UInt256"}, {schema.BFloat16(), "BFloat16"},
		{schema.Decimal(20, 5), "Decimal(20, 5)"}, {schema.Decimal128(18), "Decimal128(18)"}, {schema.Decimal256(30), "Decimal256(30)"},
		{schema.Date(), "Date"}, {schema.Date32(), "Date32"}, {schema.DateTime("UTC"), "DateTime('UTC')"},
		{schema.DateTime64(6, "UTC"), "DateTime64(6, 'UTC')"}, {schema.Ticks64(9, "UTC"), "DateTime64(9, 'UTC')"},
		{schema.UUID(), "UUID"}, {schema.IPv4(), "IPv4"}, {schema.IPv6(), "IPv6"},
		{schema.Enum8(schema.EnumMember{Name: "open", Value: 1}), "Enum8('open' = 1)"},
		{schema.Nullable(schema.String()), "Nullable(String)"}, {schema.LowCardinality(schema.String()), "LowCardinality(String)"},
		{schema.Array(schema.Int64()), "Array(Int64)"}, {schema.Map(schema.String(), schema.Int64()), "Map(String, Int64)"},
		{schema.JSON("max_dynamic_paths=256"), "JSON(max_dynamic_paths=256)"}, {schema.Variant(schema.String(), schema.Int64()), "Variant(Int64, String)"},
		{schema.Dynamic(64), "Dynamic(max_types=64)"}, {schema.QBit(schema.BFloat16(), 768), "QBit(BFloat16, 768)"},
		{schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()), "AggregateFunction(quantileTDigest(0.99), Float64)"},
	} {
		if d, err := chtype.Parse(tc.typ.SQL()); err != nil || d.Format() != tc.want {
			t.Fatalf("Parse(%q) = (%q, %v), want %q", tc.typ.SQL(), d.Format(), err, tc.want)
		}
	}
	for _, bad := range []cktype.AnyType{schema.FixedString(0), schema.DateTime("UTC", "Asia/Tokyo"), schema.DateTime64(10), schema.Enum8(), schema.Dynamic(10, 20), schema.QBit(schema.Float32(), 0)} {
		if _, err := chtype.Parse(bad.SQL()); err == nil {
			t.Fatalf("expected error for %q", bad.SQL())
		}
	}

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
		d.Settings(schema.Setting("index_granularity", 8192), schema.Setting("allow_nullable_key", false), schema.Setting("storage_policy", "tiered"))
	})
	ddl, err := tbl.CreateDDL(true)
	if err != nil || tbl.Validate() != nil || len(tbl.Columns()) != 10 {
		t.Fatalf("CreateDDL: err=%v val=%v cols=%d", err, tbl.Validate(), len(tbl.Columns()))
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS `analytics`.`events`", "`ts` DateTime64(3, 'UTC') CODEC(DoubleDelta, ZSTD(1))",
		"`day` Date MATERIALIZED toDate(`ts`)", "`upper_id` String ALIAS upper(`raw_input`)", "`raw_input` String EPHEMERAL",
		"ENGINE = ReplacingMergeTree(`ver`, `is_deleted`)", "SETTINGS index_granularity = 8192, allow_nullable_key = 0",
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
	if err1 != nil || drop != "DROP TABLE IF EXISTS `analytics`.`events`" || errTemp == nil || err2 != nil || err3 != nil ||
		!strings.Contains(tmpDDL, "CREATE TEMPORARY TABLE") || tmpDrop != "DROP TEMPORARY TABLE IF EXISTS `scratch`" ||
		tbl.As("e2").SourceID() == tbl.SourceID() || schema.Final(tbl).Validate() != nil ||
		schema.Distributed(schema.SharedReplacingMergeTree(tbl.Ver), schema.DistConfig{Cluster: "c", Database: "db", Table: "local", ShardingKey: tbl.ID, PolicyName: "p"}).EngineSQL() != "Distributed('c', 'db', 'local', `id`, 'p')" ||
		schema.SummingMergeTree(tbl.ID, tbl.Ver).EngineSQL() != "SummingMergeTree((`id`, `ver`))" {
		t.Fatal("DDL / temporary / As / Engine check failed")
	}
	for _, bad := range []schema.Engine[schema.CapFinalizable]{
		schema.ReplacingMergeTree(tbl.ID), schema.ReplacingMergeTree(tbl.Ver, tbl.Sign), schema.CollapsingMergeTree(tbl.ID),
		schema.VersionedCollapsingMergeTree(tbl.Sign, tbl.ID), schema.SummingMergeTree(nil), schema.Distributed(schema.AggregatingMergeTree(), schema.DistConfig{}),
		schema.CustomEngine[schema.CapFinalizable](" "),
	} {
		if schema.Define("bad", func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.String())
			d.Engine(bad)
		}).Validate() == nil {
			t.Fatal("expected engine validation error")
		}
	}
}
