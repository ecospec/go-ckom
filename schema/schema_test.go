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

func TestAllTypeDescriptorConstructorsParseCleanly(t *testing.T) {
	validTypes := []struct {
		typ  cktype.AnyType
		want string
	}{
		{schema.String(), "String"},
		{schema.FixedString(16), "FixedString(16)"},
		{schema.Bool(), "Bool"},
		{schema.Int8(), "Int8"},
		{schema.Int16(), "Int16"},
		{schema.Int32(), "Int32"},
		{schema.Int64(), "Int64"},
		{schema.Int128(), "Int128"},
		{schema.Int256(), "Int256"},
		{schema.UInt8(), "UInt8"},
		{schema.UInt16(), "UInt16"},
		{schema.UInt32(), "UInt32"},
		{schema.UInt64(), "UInt64"},
		{schema.UInt128(), "UInt128"},
		{schema.UInt256(), "UInt256"},
		{schema.Float32(), "Float32"},
		{schema.Float64(), "Float64"},
		{schema.BFloat16(), "BFloat16"},
		{schema.Decimal(20, 5), "Decimal(20, 5)"},
		{schema.Decimal32(4), "Decimal32(4)"},
		{schema.Decimal64(8), "Decimal64(8)"},
		{schema.Decimal128(18), "Decimal128(18)"},
		{schema.Decimal256(30), "Decimal256(30)"},
		{schema.Date(), "Date"},
		{schema.Date32(), "Date32"},
		{schema.DateTime(), "DateTime"},
		{schema.DateTime("UTC"), "DateTime('UTC')"},
		{schema.DateTime64(3), "DateTime64(3)"},
		{schema.DateTime64(6, "UTC"), "DateTime64(6, 'UTC')"},
		{schema.DateTime64Ticks(3, "UTC"), "DateTime64(3, 'UTC')"},
		{schema.UUID(), "UUID"},
		{schema.IPv4(), "IPv4"},
		{schema.IPv6(), "IPv6"},
		{schema.Enum8(schema.EnumMember{Name: "open", Value: 1}, schema.EnumMember{Name: "closed", Value: 2}), "Enum8('open' = 1, 'closed' = 2)"},
		{schema.Enum16(schema.EnumMember{Name: "ok", Value: 200}), "Enum16('ok' = 200)"},
		{schema.Nullable(schema.String()), "Nullable(String)"},
		{schema.LowCardinality(schema.String()), "LowCardinality(String)"},
		{schema.Array(schema.Int64()), "Array(Int64)"},
		{schema.Map(schema.String(), schema.Int64()), "Map(String, Int64)"},
		{schema.JSON(), "JSON"},
		{schema.JSON("max_dynamic_paths=256"), "JSON(max_dynamic_paths=256)"},
		{schema.Variant(schema.String(), schema.Int64()), "Variant(Int64, String)"},
		{schema.Dynamic(), "Dynamic"},
		{schema.Dynamic(64), "Dynamic(max_types=64)"},
		{schema.QBit(schema.Float32(), 768), "QBit(Float32, 768)"},
		{schema.QBit(schema.BFloat16(), 768), "QBit(BFloat16, 768)"},
		{schema.Point(), "Point"},
		{schema.Ring(), "Ring"},
		{schema.LineString(), "LineString"},
		{schema.MultiPoint(), "MultiPoint"},
		{schema.MultiLineString(), "MultiLineString"},
		{schema.Polygon(), "Polygon"},
		{schema.MultiPolygon(), "MultiPolygon"},
		{schema.Geometry(), "Geometry"},
		{schema.Tuple(schema.String(), schema.Int64()), "Tuple(String, Int64)"},
		{schema.NamedTuple(schema.TupleFieldSpec{Name: "k", Type: schema.String()}, schema.TupleFieldSpec{Name: "v", Type: schema.Int64()}), "Tuple(k String, v Int64)"},
		{schema.Nested(schema.TupleFieldSpec{Name: "k", Type: schema.String()}, schema.TupleFieldSpec{Name: "v", Type: schema.Int64()}), "Nested(k String, v Int64)"},
		{schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal128(6)), "AggregateFunction(sum, Decimal128(6))"},
		{schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()), "AggregateFunction(quantileTDigest(0.99), Float64)"},
		{schema.SimpleAggregateFunction("sum", schema.UInt64()), "SimpleAggregateFunction(sum, UInt64)"},
	}

	for _, tc := range validTypes {
		d, err := chtype.Parse(tc.typ.SQL())
		if err != nil {
			t.Fatalf("chtype.Parse(%q) failed: %v", tc.typ.SQL(), err)
		}
		if d.Format() != tc.want {
			t.Fatalf("type %q formatted as %q, want %q", tc.typ.SQL(), d.Format(), tc.want)
		}
	}

	// Verify static Go carrier types for IPv4/IPv6/DateTime64/Nullable.
	type kvRec struct {
		K string
		V int64
	}
	var (
		_ cktype.Type[netip.Addr]               = schema.IPv4()
		_ cktype.Type[netip.Addr]               = schema.IPv6()
		_ cktype.Type[time.Time]                = schema.DateTime64(3, "UTC")
		_ cktype.Type[cktype.Ticks64]           = schema.DateTime64Ticks(3, "UTC")
		_ cktype.Type[cktype.Nullable[string]]  = schema.Nullable(schema.String())
		_ cktype.Type[cktype.QBit[float32]]     = schema.QBit(schema.Float32(), 128)
		_ cktype.Type[cktype.AggState[float64]] = schema.AggregateFunction[float64]("avg", nil, schema.Float64())
		_ cktype.Type[kvRec]                    = schema.TupleType[kvRec](schema.String(), schema.Int64())
		_ cktype.Type[kvRec]                    = schema.NamedTupleType[kvRec](schema.TupleFieldSpec{Name: "k", Type: schema.String()}, schema.TupleFieldSpec{Name: "v", Type: schema.Int64()})
		_ cktype.Type[[]kvRec]                  = schema.NestedType[kvRec](schema.TupleFieldSpec{Name: "k", Type: schema.String()}, schema.TupleFieldSpec{Name: "v", Type: schema.Int64()})
		_ cktype.Type[cktype.Point]             = schema.Point()
		_ cktype.Type[cktype.Geometry]          = schema.Geometry()
	)

	// Invalid constructors fail chtype.Parse cleanly.
	for _, bad := range []cktype.AnyType{
		schema.FixedString(0),
		schema.DateTime("UTC", "America/New_York"),
		schema.DateTime64(3, "UTC", "America/New_York"),
		schema.DateTime64(10),
		schema.Enum8(),
		schema.Dynamic(10, 20),
		schema.QBit(schema.Float32(), 0),
		schema.Tuple(),
		schema.NamedTuple(),
		schema.NamedTuple(schema.TupleFieldSpec{Name: "", Type: schema.String()}),
		schema.Nested(),
	} {
		if _, err := chtype.Parse(bad.SQL()); err == nil {
			t.Fatalf("expected chtype.Parse error for %q", bad.SQL())
		}
	}
}

type FullTable struct {
	schema.Table[FullTable, schema.CapFinalizable]
	ID       schema.Col[string]
	Sign     schema.Col[int8]
	Ver      schema.Col[uint64]
	Deleted  schema.Col[uint8]
	TS       schema.Col[time.Time]
	Body     schema.Col[string]
	Vec      schema.Col[cktype.QBit[cktype.BFloat16]]
	Day      schema.ComputedCol[cktype.Date]
	UpperID  schema.ComputedCol[string]
	RawInput schema.EphemeralCol[string]
}

func TestDefineDDLTemporaryAndColumnRoles(t *testing.T) {
	tbl := schema.DefineIn("analytics", "events", func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.LowCardinality(schema.String()), schema.Default(expr.Lit(schema.String(), "")))
		t.Sign = d.Col("sign", schema.Int8())
		t.Ver = d.Col("ver", schema.UInt64())
		t.Deleted = d.Col("is_deleted", schema.UInt8())
		t.TS = d.Col("ts", schema.DateTime64(3, "UTC"), schema.Codec(schema.DoubleDelta, schema.ZSTD(1)))
		t.Body = d.Col("body", schema.String(), schema.Codec(schema.LZ4))
		t.Vec = d.Col("vec", schema.QBit(schema.BFloat16(), 768))
		t.Day = d.Materialized("day", schema.Date(), expr.ToDate(t.TS))
		t.RawInput = d.Ephemeral("raw_input", schema.String())
		t.UpperID = d.Alias("upper_id", schema.String(), expr.Upper(d.EphemeralRef(t.RawInput)))

		d.Engine(schema.ReplacingMergeTree(t.Ver, t.Deleted))
		d.PartitionBy(t.Day)
		d.PrimaryKey(t.ID)
		d.OrderBy(t.ID, t.TS)
		d.SampleBy(t.ID)
		d.Index(schema.TextIndex("idx_body", t.Body, schema.TextIndexConfig{
			Tokenizer:    "splitByNonAlpha",
			Preprocessor: expr.Lower(t.Body),
		}))
		d.Index(schema.VectorIndex("idx_vec", t.Vec, schema.VectorIndexConfig{
			Dim: 768, Quantization: "bf16", M: 16, EfConstruction: 200,
		}))
		d.Index(schema.SkipIndex("idx_id", t.ID, "bloom_filter", 4, "0.01"))
		d.Projection(schema.Projection("p_off", schema.PartOffset()).GroupBy(t.ID).OrderBy(t.ID))
		d.TTL(
			schema.TTLToVolume(expr.AddInterval(t.TS, cktype.MustNewInterval(30, cktype.Day)), "cold"),
			schema.TTLToDisk(expr.AddInterval(t.TS, cktype.MustNewInterval(60, cktype.Day)), "s3"),
			schema.TTLRecompress(expr.AddInterval(t.TS, cktype.MustNewInterval(14, cktype.Day)), schema.ZSTD(3)),
			schema.TTLDelete(expr.AddInterval(t.TS, cktype.MustNewInterval(90, cktype.Day))),
		)
		d.Settings(
			schema.Setting("index_granularity", 8192),
			schema.Setting("allow_nullable_key", false),
			schema.Setting("storage_policy", "tiered"),
		)
	})

	if err := tbl.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if tbl.Database() != "analytics" || tbl.TableName() != "events" || tbl.Temporary() {
		t.Fatalf("unexpected metadata: db=%q name=%q temp=%v", tbl.Database(), tbl.TableName(), tbl.Temporary())
	}
	if len(tbl.Columns()) != 10 {
		t.Fatalf("expected 10 columns, got %d", len(tbl.Columns()))
	}

	ddl, err := tbl.CreateDDL(true)
	if err != nil {
		t.Fatalf("CreateDDL failed: %v", err)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS `analytics`.`events`",
		"`id` LowCardinality(String) DEFAULT ''",
		"`ts` DateTime64(3, 'UTC') CODEC(DoubleDelta, ZSTD(1))",
		"`day` Date MATERIALIZED toDate(`ts`)",
		"`upper_id` String ALIAS upper(`raw_input`)",
		"`raw_input` String EPHEMERAL",
		"INDEX `idx_body` `body` TYPE text(tokenizer = 'splitByNonAlpha', preprocessor = lower(`body`))",
		"INDEX `idx_vec` `vec` TYPE vector_similarity('hnsw', 'cosineDistance', 768, 'bf16', 16, 200)",
		"INDEX `idx_id` `id` TYPE bloom_filter(0.01) GRANULARITY 4",
		"PROJECTION `p_off` (SELECT _part_offset GROUP BY `id` ORDER BY `id`)",
		"ENGINE = ReplacingMergeTree(`ver`, `is_deleted`)",
		"PARTITION BY `day`",
		"PRIMARY KEY `id`",
		"ORDER BY (`id`, `ts`)",
		"SAMPLE BY `id`",
		"TO VOLUME 'cold'",
		"TO DISK 's3'",
		"RECOMPRESS CODEC(ZSTD(3))",
		"DELETE",
		"SETTINGS index_granularity = 8192, allow_nullable_key = 0, storage_policy = 'tiered'",
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("DDL missing %q:\n%s", want, ddl)
		}
	}

	dropSQL, err := tbl.DropDDL(true)
	if err != nil || dropSQL != "DROP TABLE IF EXISTS `analytics`.`events`" {
		t.Fatalf("unexpected DropDDL: %q err=%v", dropSQL, err)
	}
	// CreateTemporaryDDL rejects database-qualified table.
	if _, err := tbl.CreateTemporaryDDL(true); err == nil {
		t.Fatalf("expected CreateTemporaryDDL to reject database-qualified table")
	}

	// Aliasing produces distinct SourceID and rebound column refs.
	aliased := tbl.As("e2")
	if aliased.SourceID() == tbl.SourceID() || aliased.AliasName() != "e2" {
		t.Fatalf("As() failed to rebind SourceID/Alias")
	}

	// Assignments: Set, SetDefault, SetOptional (3-state).
	if a := tbl.ID.Set("x"); a.Column != "id" || a.Value != "x" || a.Default {
		t.Fatalf("unexpected Set: %+v", a)
	}
	if a := tbl.ID.SetDefault(); !a.Default {
		t.Fatalf("unexpected SetDefault: %+v", a)
	}
	if a := tbl.ID.SetOptional(cktype.None[string]()); !a.Default {
		t.Fatalf("SetOptional(None) must emit DEFAULT")
	}
	if a := tbl.ID.SetOptional(cktype.Null[string]()); a.Default || a.Value != nil {
		t.Fatalf("SetOptional(Null) must emit NULL")
	}
	if a := tbl.ID.SetOptional(cktype.Some("v")); a.Default || a.Value != "v" {
		t.Fatalf("SetOptional(Some) must emit value")
	}
	if a := tbl.RawInput.SetOptional(cktype.Some("raw")); a.Value != "raw" {
		t.Fatalf("EphemeralCol.SetOptional failed: %+v", a)
	}
	if a := tbl.Ver.SetExpr(expr.Add(tbl.Ver, expr.Lit(schema.UInt64(), 1))); a.Expr == nil || a.Column != "ver" {
		t.Fatalf("Col.SetExpr failed: %+v", a)
	}
	if sf := schema.SampleFactor(); sf.TypeDesc().Format() != "Float64" || sf.ResultName() != "_sample_factor" {
		t.Fatalf("SampleFactor mismatch: %s %q", sf.TypeDesc().Format(), sf.ResultName())
	}
	// EphemeralRef rejected in PROJECTION.
	badProj := schema.Define("bad_ephem_proj", func(t *FullTable, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		t.RawInput = d.Ephemeral("raw_input", schema.String())
		d.Engine(schema.ReplacingMergeTree())
		d.Projection(schema.Projection("p_bad", d.EphemeralRef(t.RawInput)))
	})
	if err := badProj.Validate(); err == nil || !strings.Contains(err.Error(), "EPHEMERAL") {
		t.Fatalf("expected EPHEMERAL projection error, got %v", err)
	}

	// Temporary table DDL + DropDDL.
	type TmpTbl struct {
		schema.Table[TmpTbl, schema.CapPlain]
		K schema.Col[string]
	}
	tmp := schema.DefineTemporary("scratch_keys", func(t *TmpTbl, d *schema.Def[schema.CapPlain]) {
		t.K = d.Col("k", schema.String())
	})
	tmpDDL, err := tmp.CreateDDL(true)
	if err != nil || !strings.Contains(tmpDDL, "CREATE TEMPORARY TABLE IF NOT EXISTS `scratch_keys`") {
		t.Fatalf("unexpected temporary CreateDDL: %q err=%v", tmpDDL, err)
	}
	tmpDrop, err := tmp.DropDDL(true)
	if err != nil || tmpDrop != "DROP TEMPORARY TABLE IF EXISTS `scratch_keys`" {
		t.Fatalf("unexpected temporary DropDDL: %q err=%v", tmpDrop, err)
	}
}

func TestAllEnginesAndValidationErrors(t *testing.T) {
	type T struct {
		schema.Table[T, schema.CapFinalizable]
		ID   schema.Col[string]
		Sign schema.Col[int8]
		Ver  schema.Col[uint64]
		Del  schema.Col[uint8]
	}
	base := schema.Define("t", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		t.Sign = d.Col("sign", schema.Int8())
		t.Ver = d.Col("ver", schema.UInt64())
		t.Del = d.Col("del", schema.UInt8())
		d.Engine(schema.AggregatingMergeTree())
	})

	// Spot-check all engine constructors render expected SQL.
	engines := []struct {
		got  string
		want string
	}{
		{schema.Memory().EngineSQL(), "Memory"},
		{schema.View().EngineSQL(), "View"},
		{schema.NullEngine().EngineSQL(), "Null"},
		{schema.TinyLog().EngineSQL(), "TinyLog"},
		{schema.LogEngine().EngineSQL(), "Log"},
		{schema.StripeLog().EngineSQL(), "StripeLog"},
		{schema.MergeTree().EngineSQL(), "MergeTree()"},
		{schema.SharedMergeTree().EngineSQL(), "SharedMergeTree()"},
		{schema.ReplicatedMergeTree("/p", "{r}").EngineSQL(), "ReplicatedMergeTree('/p', '{r}')"},
		{schema.ReplacingMergeTree(base.Ver, base.Del).EngineSQL(), "ReplacingMergeTree(`ver`, `del`)"},
		{schema.SharedReplacingMergeTree(base.Ver).EngineSQL(), "SharedReplacingMergeTree(`ver`)"},
		{schema.ReplicatedReplacingMergeTree("/p", "{r}", base.Ver).EngineSQL(), "ReplicatedReplacingMergeTree('/p', '{r}', `ver`)"},
		{schema.AggregatingMergeTree().EngineSQL(), "AggregatingMergeTree()"},
		{schema.SharedAggregatingMergeTree().EngineSQL(), "SharedAggregatingMergeTree()"},
		{schema.ReplicatedAggregatingMergeTree("/p", "{r}").EngineSQL(), "ReplicatedAggregatingMergeTree('/p', '{r}')"},
		{schema.CollapsingMergeTree(base.Sign).EngineSQL(), "CollapsingMergeTree(`sign`)"},
		{schema.SharedCollapsingMergeTree(base.Sign).EngineSQL(), "SharedCollapsingMergeTree(`sign`)"},
		{schema.ReplicatedCollapsingMergeTree("/p", "{r}", base.Sign).EngineSQL(), "ReplicatedCollapsingMergeTree('/p', '{r}', `sign`)"},
		{schema.VersionedCollapsingMergeTree(base.Sign, base.Ver).EngineSQL(), "VersionedCollapsingMergeTree(`sign`, `ver`)"},
		{schema.SharedVersionedCollapsingMergeTree(base.Sign, base.Ver).EngineSQL(), "SharedVersionedCollapsingMergeTree(`sign`, `ver`)"},
		{schema.ReplicatedVersionedCollapsingMergeTree("/p", "{r}", base.Sign, base.Ver).EngineSQL(), "ReplicatedVersionedCollapsingMergeTree('/p', '{r}', `sign`, `ver`)"},
		{schema.SummingMergeTree(base.Ver).EngineSQL(), "SummingMergeTree(`ver`)"},
		{schema.SummingMergeTree(base.ID, base.Ver).EngineSQL(), "SummingMergeTree((`id`, `ver`))"},
		{schema.SharedSummingMergeTree(base.Ver).EngineSQL(), "SharedSummingMergeTree(`ver`)"},
		{schema.ReplicatedSummingMergeTree("/p", "{r}", base.Ver).EngineSQL(), "ReplicatedSummingMergeTree('/p', '{r}', `ver`)"},
		{schema.ReplicatedSummingMergeTree("/p", "{r}", base.ID, base.Ver).EngineSQL(), "ReplicatedSummingMergeTree('/p', '{r}', (`id`, `ver`))"},
		{schema.CoalescingMergeTree(base.ID).EngineSQL(), "CoalescingMergeTree(`id`)"},
		{schema.CoalescingMergeTree(base.ID, base.Ver).EngineSQL(), "CoalescingMergeTree((`id`, `ver`))"},
		{schema.SharedCoalescingMergeTree(base.ID).EngineSQL(), "SharedCoalescingMergeTree(`id`)"},
		{schema.ReplicatedCoalescingMergeTree("/p", "{r}", base.ID).EngineSQL(), "ReplicatedCoalescingMergeTree('/p', '{r}', `id`)"},
		{schema.ReplicatedCoalescingMergeTree("/p", "{r}", base.ID, base.Ver).EngineSQL(), "ReplicatedCoalescingMergeTree('/p', '{r}', (`id`, `ver`))"},
		{schema.Distributed(schema.SharedReplacingMergeTree(base.Ver), schema.DistConfig{Cluster: "c", Database: "db", Table: "local", ShardingKey: base.ID, PolicyName: "p"}).EngineSQL(), "Distributed('c', 'db', 'local', `id`, 'p')"},
		{schema.CustomEngine[schema.CapPlain]("Buffer(db, t, 16, 10, 100, 10000, 1000000, 10000000, 100000000)").EngineSQL(), "Buffer(db, t, 16, 10, 100, 10000, 1000000, 10000000, 100000000)"},
	}
	for _, tc := range engines {
		if tc.got != tc.want {
			t.Fatalf("engine SQL mismatch: got %q, want %q", tc.got, tc.want)
		}
	}

	// Engine column type and ownership validation errors.
	badVer := schema.Define("bad_ver", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		d.Engine(schema.ReplacingMergeTree(t.ID)) // String is invalid version column!
	})
	if badVer.Validate() == nil {
		t.Fatalf("expected error for String version column in ReplacingMergeTree")
	}

	badSign := schema.Define("bad_sign", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		d.Engine(schema.CollapsingMergeTree(t.ID)) // String is invalid sign column (must be Int8)!
	})
	if badSign.Validate() == nil {
		t.Fatalf("expected error for String sign column in CollapsingMergeTree")
	}

	badDel := schema.Define("bad_del", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.Ver = d.Col("ver", schema.UInt64())
		t.Sign = d.Col("sign", schema.Int8())
		d.Engine(schema.ReplacingMergeTree(t.Ver, t.Sign)) // Int8 is invalid is_deleted (must be UInt8)!
	})
	if badDel.Validate() == nil {
		t.Fatalf("expected error for non-UInt8 is_deleted in ReplacingMergeTree")
	}

	foreign := schema.Define("foreign", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		d.Engine(schema.ReplacingMergeTree(base.Ver)) // belongs to another table!
	})
	if err := foreign.Validate(); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("expected foreign column error, got: %v", err)
	}

	dupCol := schema.Define("dup", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", schema.String())
		t.ID = d.Col("id", schema.String())
		d.Engine(schema.AggregatingMergeTree())
	})
	if err := dupCol.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate column") {
		t.Fatalf("expected duplicate column error, got: %v", err)
	}

	// Sample validation.
	if err := schema.Sample(base, 0).Validate(); err == nil {
		t.Fatalf("expected error for Sample ratio=0")
	}
	if err := schema.Sample(base, math.NaN()).Validate(); err == nil {
		t.Fatalf("expected error for Sample ratio=NaN")
	}
	if err := schema.Sample(base, 0.1, -1).Validate(); err == nil {
		t.Fatalf("expected error for Sample negative offset")
	}
	if err := schema.Final(base).Validate(); err != nil {
		t.Fatalf("Final(base) should be valid: %v", err)
	}
	if m := schema.Final(base); m.TableMetaInfo().Name != "t" || !m.RelationAST().Final {
		t.Fatalf("ModifiedTable metadata mismatch")
	}
	if c := schema.CustomCodec("Delta", "4"); c.SQL != "Delta(4)" {
		t.Fatalf("unexpected CustomCodec: %+v", c)
	}
	if c := schema.CustomCodec("LZ4"); c.SQL != "LZ4" {
		t.Fatalf("unexpected 0-arg CustomCodec: %+v", c)
	}
	if c := schema.ZSTD(); c.SQL != "ZSTD" {
		t.Fatalf("unexpected 0-arg ZSTD: %+v", c)
	}

	// Column role metadata + EphemeralCol SetDefault/SetOptional + AggregateFunction param types.
	type RoleTbl struct {
		schema.Table[RoleTbl, schema.CapPlain]
		A   schema.Col[string]
		B   schema.ComputedCol[string]
		C   schema.EphemeralCol[string]
		Agg schema.Col[cktype.AggState[uint64]]
	}
	rt := schema.Define("role_tbl", func(t *RoleTbl, d *schema.Def[schema.CapPlain]) {
		t.A = d.Col("a", schema.String())
		t.B = d.Materialized("b", schema.String(), expr.Upper(t.A))
		t.C = d.Ephemeral("c", schema.String())
		t.Agg = d.Col("agg", schema.AggregateFunction[uint64]("windowFunnel", []any{3600, "strict_order", float32(0.5)}, schema.DateTime(), schema.UInt8()))
		d.Engine(schema.Memory())
	})
	if rt.A.Type().SQL() != "String" || rt.A.Role() != schema.RoleWritable {
		t.Fatalf("Col metadata mismatch")
	}
	if rt.B.ColumnName() != "b" || rt.B.Type().SQL() != "String" || rt.B.TypeDesc().Format() != "String" || rt.B.Role() != schema.RoleMaterialized {
		t.Fatalf("ComputedCol metadata mismatch")
	}
	if rt.C.ColumnName() != "c" || rt.C.Type().SQL() != "String" || rt.C.TypeDesc().Format() != "String" || rt.C.Role() != schema.RoleEphemeral {
		t.Fatalf("EphemeralCol metadata mismatch")
	}
	if !rt.C.SetDefault().Default || !rt.C.SetOptional(cktype.None[string]()).Default || rt.C.SetOptional(cktype.Null[string]()).Value != nil {
		t.Fatalf("EphemeralCol SetDefault/SetOptional mismatch")
	}
	if ddl, err := rt.CreateTemporaryDDL(false); err != nil || !strings.Contains(ddl, "CREATE TEMPORARY TABLE `role_tbl`") {
		t.Fatalf("CreateTemporaryDDL failed: %q err=%v", ddl, err)
	}

	// Additional engine/schema validation errors.
	for _, bad := range []schema.Engine[schema.CapFinalizable]{
		schema.ReplacingMergeTree(base.Ver, base.Del, base.ID),
		schema.CollapsingMergeTree(nil),
		schema.VersionedCollapsingMergeTree(nil, base.Ver),
		schema.VersionedCollapsingMergeTree(base.Sign, base.ID),
		schema.ReplicatedCollapsingMergeTree("/p", "{r}", base.ID),
		schema.ReplicatedVersionedCollapsingMergeTree("/p", "{r}", base.ID, base.Ver),
		schema.ReplicatedReplacingMergeTree("/p", "{r}", base.ID),
		schema.SummingMergeTree(nil),
		schema.ReplicatedSummingMergeTree("/p", "{r}", nil),
		schema.Distributed(schema.AggregatingMergeTree(), schema.DistConfig{}),
		schema.CustomEngine[schema.CapFinalizable]("  "),
	} {
		tbl := schema.Define("bad", func(t *T, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.String())
			d.Engine(bad)
		})
		if tbl.Validate() == nil {
			t.Fatalf("expected validation error for engine %q", bad.EngineSQL())
		}
	}
	badTypeTbl := schema.Define("bad_type", func(t *T, d *schema.Def[schema.CapFinalizable]) {
		t.ID = d.Col("id", cktype.NewType[string](""))
		d.Engine(schema.AggregatingMergeTree())
	})
	if badTypeTbl.Validate() == nil {
		t.Fatal("expected error for empty column type")
	}
}
