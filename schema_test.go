package ckom

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func requireValidation(t *testing.T, err error, contains string) {
	t.Helper()
	e, ok := AsClickHouseError(err)
	if !ok || e.Kind != ErrorKindClientValidation || e.ExecutionState != ExecutionStateNotSent ||
		!strings.HasPrefix(e.Error(), "[ckom] ") || !strings.Contains(e.Error(), contains) {
		t.Fatalf("expected client validation containing %q, got %v", contains, err)
	}
}

func TestNilTableBuilder(t *testing.T) {
	var builder *TableBuilder[Memory]
	col := AddColumn(builder, Column("id", UInt64()))
	runtimeWant(t, col.Name(), "id")
	_, err := CompileCreateTable(builder.Build())
	requireValidation(t, err, "missing table builder")
}

func TestEngineFamilies(t *testing.T) {
	cases := []struct {
		engine                   Engine
		sql                      string
		merge, final, replicated bool
	}{
		{NewMergeTree(), "MergeTree", true, false, false},
		{NewReplacingMergeTree("v", "deleted"), "ReplacingMergeTree(`v`, `deleted`)", true, true, false},
		{NewAggregatingMergeTree(), "AggregatingMergeTree", true, true, false},
		{NewSummingMergeTree("v"), "SummingMergeTree((`v`))", true, true, false},
		{NewCollapsingMergeTree("sign"), "CollapsingMergeTree(`sign`)", true, true, false},
		{NewVersionedCollapsingMergeTree("sign", "v"), "VersionedCollapsingMergeTree(`sign`, `v`)", true, true, false},
		{NewGraphiteMergeTree("config"), "GraphiteMergeTree('config')", true, false, false},
		{NewCoalescingMergeTree("v"), "CoalescingMergeTree((`v`))", true, false, false},
		{NewReplicatedMergeTree("/ch/t", "{replica}"), "ReplicatedMergeTree('/ch/t', '{replica}')", true, false, true},
		{NewReplicatedReplacingMergeTree("/ch/t", "r", "v", "deleted"), "ReplicatedReplacingMergeTree('/ch/t', 'r', `v`, `deleted`)", true, true, true},
		{NewReplicatedAggregatingMergeTree("/ch/t", "r"), "ReplicatedAggregatingMergeTree('/ch/t', 'r')", true, true, true},
		{NewReplicatedSummingMergeTree("/ch/t", "r", "v"), "ReplicatedSummingMergeTree('/ch/t', 'r', (`v`))", true, true, true},
		{NewReplicatedCollapsingMergeTree("/ch/t", "r", "sign"), "ReplicatedCollapsingMergeTree('/ch/t', 'r', `sign`)", true, true, true},
		{NewReplicatedVersionedCollapsingMergeTree("/ch/t", "r", "sign", "v"), "ReplicatedVersionedCollapsingMergeTree('/ch/t', 'r', `sign`, `v`)", true, true, true},
		{NewReplicatedGraphiteMergeTree("/ch/t", "r", "cfg"), "ReplicatedGraphiteMergeTree('/ch/t', 'r', 'cfg')", true, false, true},
		{NewReplicatedCoalescingMergeTree("/ch/t", "r", "v"), "ReplicatedCoalescingMergeTree('/ch/t', 'r', (`v`))", true, false, true},
		{NewMemory(), "Memory", false, false, false}, {NewLog(), "Log", false, false, false},
		{NewTinyLog(), "TinyLog", false, false, false}, {NewStripeLog(), "StripeLog", false, false, false},
		{NewNullEngine(), "Null", false, false, false},
		{NewBuffer("db", "target", 1, 2, 3, 4, 5, 6, 7), "Buffer(`db`, `target`, 1, 2, 3, 4, 5, 6, 7)", false, false, false},
		{NewDistributed("cluster", "db", "target", LiteralAny(1), "policy"), "Distributed('cluster', 'db', 'target', 1, 'policy')", false, false, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%T", tc.engine), func(t *testing.T) {
			_, mt := tc.engine.(MergeTreeFamily)
			_, alt := tc.engine.(AlterableEngine)
			_, final := tc.engine.(FinalizableEngine)
			_, replicated := tc.engine.(ReplicatedEngine)
			if mt != tc.merge || alt != tc.merge || final != tc.final || replicated != tc.replicated {
				t.Fatalf("wrong capabilities for %T", tc.engine)
			}
			tbl := NewTable("t", tc.engine, TableOptions{Columns: []AnyColumn{Column("v", UInt64())}})
			q, err := CompileCreateTable(tbl)
			if err != nil || !strings.Contains(q.Statement, "ENGINE = "+tc.sql) {
				t.Fatalf("%s, %v", q.Statement, err)
			}
		})
	}
}

func TestTableBindingAndOptions(t *testing.T) {
	tb := NewTableBuilderIn("analytics", "events", ReplacingMergeTree{VersionColumn: "id"})
	id := AddColumn(tb, Column("id", UInt64()))
	ephemeral := AddColumn(tb, Column("input", String()).Ephemeral())
	computed := AddColumn(tb, Column("derived", UInt64()).Alias(id))
	extra := Column("extra", UInt8())
	order := []AnyExpr{id}
	columns := []AnyColumn{extra}
	index := Index("ix", id, "minmax", 1, LiteralAny(2))
	settings := []Setting{SettingKV("index_granularity", 1024), SettingExpr("min_bytes_for_wide_part", LiteralAny(10))}
	tbl := tb.Build(TableOptions{
		Columns: columns, OrderBy: order, PartitionBy: []AnyExpr{id}, PrimaryKey: []AnyExpr{id}, SampleBy: id,
		TTL: []AnyExpr{LiteralAny(5)}, Settings: settings, OnCluster: "primary", Indices: []IndexDef{index},
		Projections: []ProjectionDef{{Name: "p", Select: Select(id).OrderBy(Desc(id))}}, Comment: "table note",
	})
	columns[0], order[0], settings[0] = nil, nil, Setting{}
	AddColumn(tb, Column("after_build", String()))
	d, err := CompileCreateTable(tbl, ExportOptions{IfNotExists: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{
		"IF NOT EXISTS `analytics`.`events` ON CLUSTER `primary`", "PARTITION BY `id`", "PRIMARY KEY `id`",
		"SAMPLE BY `id`", "ORDER BY `id`", "TTL 5", "INDEX `ix` `id` TYPE minmax(2) GRANULARITY 1",
		"PROJECTION `p` (SELECT `id` ORDER BY `id` DESC)", "COMMENT 'table note'", "`extra` UInt8",
		"index_granularity = 1024", "min_bytes_for_wide_part = 10",
	} {
		if !strings.Contains(d.Statement, needle) {
			t.Errorf("missing %q in %s", needle, d.Statement)
		}
	}
	if d.TableName != "events" || strings.Contains(d.Statement, "after_build") {
		t.Fatal(d)
	}
	if tbl.Name() != "events" || tbl.Database() != "analytics" || tbl.Ref().qualified() != "analytics.events" || tbl.tableEngineType().VersionColumn != "id" {
		t.Fatal("missing table identity")
	}
	update := tbl.WithOptions(TableOptions{OrderBy: []AnyExpr{id}, Comment: "update"})
	alias := Alias(update, "e")
	if alias.Name() != "e" || alias.Ref() != tbl.Ref() || alias.tableEngineType() != tbl.tableEngineType() {
		t.Fatal("invalid alias identity")
	}
	ai, ac, ae := BindWritable(alias, id), BindComputed(alias, computed), BindEphemeral(alias, ephemeral)
	newID := ai.columnRef().SourceID
	if newID == id.columnRef().SourceID || newID != ac.columnRef().SourceID || newID != ae.col.columnRef().SourceID || alias.bindingOwner() != tbl.bindingOwner() {
		t.Fatal("alias columns do not bind consistently")
	}
	query := compileSQL(t, From(alias).Select(ai, ac, ColFrom(alias, extra)))
	if !strings.Contains(query.Statement, "SELECT `e`.`id`, `e`.`derived`, `e`.`extra` FROM `analytics`.`events` AS `e`") {
		t.Fatal(query.Statement)
	}
	if d, err := CompileCreateTable(update); err != nil || !strings.Contains(d.Statement, "COMMENT 'update'") {
		t.Fatal(d, err)
	}
	if got := ColFrom[ReplacingMergeTree](nil, id); got.columnRef().SourceID != 0 {
		t.Fatal("nil source was bound")
	}
	if got := ColFrom(update, (*nilBindable)(nil)); got != nil {
		t.Fatal("nil bindable changed")
	}
}

type nilBindable struct{ WritableCol[uint64] }

func (n *nilBindable) bindColumn(uint64, uint64, string, string) *nilBindable { return n }

func TestTableValidation(t *testing.T) {
	tb := NewTableBuilder("original", MergeTree{})
	original := AddColumn(tb, Column("id", UInt64()))
	good := tb.Build()
	aliased := ColFrom(good.As("other"), original)
	dotted := Column("items.val", UInt64())
	nested := Column("items", Nested(Field("val", UInt64())))
	unbound := Column("unknown", UInt64())
	for _, tc := range []struct {
		q    Table[MergeTree]
		want string
	}{
		{Table[MergeTree]{}, "missing table"},
		{NewTableIn("bad-db", "t", MergeTree{}), "database"},
		{NewTable("bad-table", MergeTree{}), "identifier"},
		{NewTable("t", MergeTree{}, TableOptions{}, TableOptions{}), "at most one"},
		{NewTable("t", MergeTree{}, TableOptions{Columns: []AnyColumn{nil}}), "missing table column"},
		{NewTable("t", MergeTree{}, TableOptions{Columns: []AnyColumn{original}}), "different table"},
		{NewTable("t", MergeTree{}, TableOptions{Columns: []AnyColumn{dotted, nested}}), "duplicate physical"},
		{NewTable("t", MergeTree{}, TableOptions{Columns: []AnyColumn{nested, dotted}}), "duplicate physical"},
		{good.WithOptions(TableOptions{Columns: []AnyColumn{aliased}}), "different table"},
		{good.WithOptions(TableOptions{Columns: []AnyColumn{original, original}}), "duplicate physical"},
		{good.WithOptions(TableOptions{OrderBy: []AnyExpr{aliased}}), "different source"},
		{good.WithOptions(TableOptions{TTL: []AnyExpr{unbound}}), "unknown DDL"},
		{good.WithOptions(TableOptions{Projections: []ProjectionDef{{Name: "bad", Select: Select(unbound)}}}), "unknown DDL"},
		{good.WithOptions(TableOptions{OnCluster: "bad-cluster"}), "identifier"},
		{good.WithOptions(TableOptions{DependsOn: []TableRef{{Name: "bad-table"}}}), "identifier"},
		{good.WithOptions(TableOptions{Settings: []Setting{{Key: "x", Expr: RawExpr[int](Fragment{})}}}), "missing expression"},
	} {
		_, err := CompileCreateTable(tc.q)
		// The identifier validator includes the offending name.
		requireValidation(t, err, strings.ReplaceAll(tc.want, "database", "bad-db"))
	}
	if got := ColFrom(good, original); got.columnRef().SourceID != original.columnRef().SourceID {
		t.Fatal("base identity changed")
	}
	var e Engine
	nilEngine := NewTable("nil", e)
	_, err := CompileCreateTable(nilEngine)
	requireValidation(t, err, "missing table engine")
	if got := ColFrom(NewTable("foreign", MergeTree{}), original); got.columnRef().SourceID != 0 || got.owner != original.owner {
		t.Fatal("foreign owner was rebound")
	}
	_, err = CompileCreateTable(NewTable("dist", Distributed{ShardingKey: RawExpr[int](Fragment{})}))
	requireValidation(t, err, "missing expression")
}

func TestSchemaRegistrationAndSnapshot(t *testing.T) {
	var empty Schema
	table := NewTable("dest", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
	view := NewMaterializedView("view", MaterializedViewOptions{To: table, Select: From(table)})
	empty.MustRegisterTable(table)
	empty.MustRegisterMaterializedView(view)
	requireValidation(t, empty.RegisterTable(table), "duplicate schema object")
	requireValidation(t, empty.RegisterTable(table.As("d")), "aliased")
	requireValidation(t, empty.RegisterTable(table.As("bad-alias")), "identifier")
	requireValidation(t, empty.RegisterTable(nil), "missing table")
	requireValidation(t, empty.RegisterMaterializedView(NewMaterializedView("dest", MaterializedViewOptions{To: TableRef{Name: "dest"}, Select: From(table)})), "duplicate schema object")
	requireValidation(t, empty.RegisterMaterializedView(NewMaterializedView("bad", MaterializedViewOptions{To: table.As("d"), Select: From(table)})), "aliased")
	requireValidation(t, empty.RegisterMaterializedView(MaterializedView{}), "identifier")

	for _, f := range []func(){func() { empty.MustRegisterTable(table) }, func() { empty.MustRegisterMaterializedView(view) }} {
		func() {
			defer func() {
				e, ok := recover().(error)
				if !ok || !IsClickHouseError(e) {
					t.Error("must register should panic on duplicate")
				}
			}()
			f()
		}()
	}
	s := NewSchema()
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			tab := NewTable(fmt.Sprintf("t%d", i), Memory{}, TableOptions{Columns: []AnyColumn{Column("a", UInt8())}})
			if err := s.RegisterTable(tab); err != nil {
				t.Error(err)
			}
			if _, err := ExportDDL(s, ExportOptions{}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(s.irSchema().Tables) != 32 || len((Schema{}).irSchema().Tables) != 0 {
		t.Fatal("invalid snapshot")
	}
	_, err := CompileCreateMaterializedView(NewMaterializedView("bad", MaterializedViewOptions{To: table, Select: nil}))
	requireValidation(t, err, "missing SELECT")
}
