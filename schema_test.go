package ckom

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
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

func TestExtendedSchemaFeatures(t *testing.T) {
	tb := NewTableBuilder("orders", NewCustomEngine("MergeTree"))
	id := AddColumn(tb, Column("id", UInt64()))
	amt := AddColumn(tb, Column("amt", Int64()))
	tbl := tb.Build(TableOptions{
		OrReplace: true,
		Constraints: []Constraint{
			CheckConstraint("chk_pos", GtExpr(amt, Literal(Int64(), 0))),
			AssumeConstraint("assume_id", GtExpr(id, Literal(UInt64(), 0))),
		},
		OrderBy: []AnyExpr{id},
	})
	q, err := CompileCreateTable(tbl)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CREATE OR REPLACE TABLE `orders`",
		"CONSTRAINT `chk_pos` CHECK (`amt` > 0)",
		"CONSTRAINT `assume_id` ASSUME (`id` > 0)",
		"ENGINE = MergeTree",
	} {
		if !strings.Contains(q.Statement, want) {
			t.Fatalf("missing %q in %s", want, q.Statement)
		}
	}

	// CustomEngine with arguments
	ce := NewTable("ext", NewCustomEngine("GenerateRandom", Literal(UInt64(), 1)), TableOptions{
		Columns: []AnyColumn{Column("id", UInt64())},
	})
	cq, err := CompileCreateTable(ce)
	if err != nil || !strings.Contains(cq.Statement, "ENGINE = GenerateRandom(1)") {
		t.Fatalf("unexpected custom engine SQL: %s, %v", cq.Statement, err)
	}

	// CLONE AS / EMPTY AS / AS table / AS table_fn / AS SELECT
	ref := TableRef{Database: "prod", Name: "src"}
	tf := NewTableFn("numbers", Literal(UInt64(), 5))
	for _, tc := range []struct {
		tbl  Table[Engine]
		want string
	}{
		{NewTable[Engine]("c1", nil, TableOptions{CloneAs: &ref}), "CREATE TABLE `c1` CLONE AS `prod`.`src`"},
		{NewTable[Engine]("c2", nil, TableOptions{EmptyAs: &ref}), "CREATE TABLE `c2` EMPTY AS `prod`.`src`"},
		{NewTable[Engine]("c3", nil, TableOptions{AsTable: &ref}), "CREATE TABLE `c3` AS `prod`.`src`"},
		{NewTable[Engine]("c4", nil, TableOptions{AsTableFn: &tf}), "CREATE TABLE `c4` AS numbers(5)"},
		{NewTable[Engine]("c5", Memory{}, TableOptions{AsSelect: From(tbl).Select(id)}), "CREATE TABLE `c5`\nENGINE = Memory\nAS SELECT `orders`.`id` FROM `orders`"},
	} {
		got, err := CompileCreateTable(tc.tbl)
		if err != nil || !strings.Contains(got.Statement, tc.want) {
			t.Fatalf("got %q (err=%v), want substring %q", got.Statement, err, tc.want)
		}
	}

	// CustomEngine{Name: ""} allowed when CloneAs/EmptyAs/AsTable/AsTableFn omits ENGINE,
	// and still rejected when ENGINE is required or Args are provided without a Name.
	for _, tc := range []struct {
		tbl  Table[CustomEngine]
		want string
	}{
		{NewTable("ce1", CustomEngine{}, TableOptions{CloneAs: &ref}), "CREATE TABLE `ce1` CLONE AS `prod`.`src`"},
		{NewTable("ce2", CustomEngine{}, TableOptions{EmptyAs: &ref}), "CREATE TABLE `ce2` EMPTY AS `prod`.`src`"},
		{NewTable("ce3", CustomEngine{}, TableOptions{AsTable: &ref}), "CREATE TABLE `ce3` AS `prod`.`src`"},
		{NewTable("ce4", CustomEngine{}, TableOptions{AsTableFn: &tf}), "CREATE TABLE `ce4` AS numbers(5)"},
	} {
		got, err := CompileCreateTable(tc.tbl)
		if err != nil || got.Statement != tc.want {
			t.Fatalf("got %q (err=%v), want %q", got.Statement, err, tc.want)
		}
	}
	_, err = CompileCreateTable(NewTable("ce_no_src", CustomEngine{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}}))
	requireValidation(t, err, "engine")
	_, err = CompileCreateTable(NewTable("ce_args_no_name", CustomEngine{Args: []AnyExpr{LiteralAny(1)}}, TableOptions{CloneAs: &ref}))
	requireValidation(t, err, "engine")

	// Refreshable MV
	iv := cktype.MustNewInterval(5, cktype.Minute)
	offset := cktype.MustNewInterval(1, cktype.Minute)
	randIv := cktype.MustNewInterval(10, cktype.Second)
	mv := NewMaterializedView("mv_ref", MaterializedViewOptions{
		OrReplace: true,
		To:        tbl.Ref(),
		Select:    From(tbl).Select(id, amt),
		Refresh: &RefreshOptions{
			Mode:      RefreshEvery,
			Interval:  iv,
			Offset:    &offset,
			Randomize: &randIv,
			DependsOn: []TableRef{tbl.Ref()},
			Settings:  []Setting{SettingKV("refresh_retries", 2)},
			Append:    true,
		},
	})
	mq, err := CompileCreateMaterializedView(mv)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CREATE OR REPLACE MATERIALIZED VIEW `mv_ref`",
		"REFRESH EVERY 5 MINUTE OFFSET 1 MINUTE RANDOMIZE FOR 10 SECOND DEPENDS ON `orders` SETTINGS refresh_retries = 2 APPEND",
		"TO `orders`",
	} {
		if !strings.Contains(mq.Statement, want) {
			t.Fatalf("missing %q in %s", want, mq.Statement)
		}
	}

	// Validation: bound param / unbound col in constraint, Format in AsSelect, invalid CustomEngine name
	_, err = CompileCreateTable(NewTable("bad_con", Memory{}, TableOptions{
		Columns:     []AnyColumn{Column("id", UInt64())},
		Constraints: []Constraint{CheckConstraint("c", Gt(Column("missing", UInt64()), uint64(0)))},
	}))
	requireValidation(t, err, "unknown DDL column")

	_, err = CompileCreateTable(NewTable("bad_sel", Memory{}, TableOptions{
		AsSelect: From(tbl).Select(id).Format("JSON"),
	}))
	requireValidation(t, err, "FORMAT is only allowed")

	_, err = CompileCreateTable(NewTable("bad_eng", NewCustomEngine("bad engine"), TableOptions{
		Columns: []AnyColumn{Column("id", UInt64())},
	}))
	requireValidation(t, err, "engine")
}

func TestMaterializedViewProjectionMatchesTarget(t *testing.T) {
	src := NewTableBuilder("raw_usage", NewMergeTree())
	tenant := AddColumn(src, Column("tenant_id", String()).Key("tenantId"))
	units := AddColumn(src, Column("units", UInt64()))
	events := AddColumn(src, Column("events", Nested(Field("name", String()))))
	source := src.Build(TableOptions{OrderBy: []AnyExpr{tenant}})
	dst := NewTableBuilder("usage", NewMergeTree())
	target := AddColumn(dst, Column("tenant_id", String()).Key("tenantId"))
	AddColumn(dst, Column("units", UInt64()))
	AddColumn(dst, Column("note", String()).Default("none"))
	AddColumn(dst, Column("events", Nested(Field("name", String()))))
	dest := dst.Build(TableOptions{OrderBy: []AnyExpr{target}})
	compile := func(to MaterializedViewTarget, q AnyQuery) (string, error) {
		c, err := CompileCreateMaterializedView(NewMaterializedView("usage_mv", MaterializedViewOptions{To: to, Select: q}))
		return c.Statement, err
	}

	for _, tc := range []struct {
		name string
		q    AnyQuery
		want string
	}{
		{"unknown", From(source).Select(As(tenant, "tenant_id"), As(units, "unitz")), `unknown insert column "unitz"`},
		{"missing", From(source).Select(As(tenant, "tenant_id")), `missing required column "units"`},
		{"unnamed", From(source).Select(tenant, FuncExpr[uint64]("count")), "alias"},
		{"computed nested", From(source).Select(tenant, units, As(RawExpr[[]map[string]any](RawFragment("[]")), "events")), "direct Nested reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compile(dest, tc.q)
			requireValidation(t, err, tc.want)
			// A bare reference has no columns to check against.
			_, err = compile(dest.Ref(), tc.q)
			if err != nil {
				t.Fatal(err)
			}
		})
	}

	for _, tc := range []struct {
		name string
		q    AnyQuery
		want string
	}{
		{"names already match", From(source).Select(As(tenant, "tenant_id"), units),
			"CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT `raw_usage`.`tenant_id`, `raw_usage`.`units` FROM `raw_usage`"},
		{"logical key", From(source).Select(tenant, units),
			"CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT `__ck_inner`.`tenantId` AS `tenant_id`, `__ck_inner`.`units` AS `units` FROM (SELECT `raw_usage`.`tenant_id` AS `tenantId`, `raw_usage`.`units` FROM `raw_usage`) AS `__ck_inner`"},
		{"nested fan-out", From(source).Select(As(tenant, "tenant_id"), units, events),
			"CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT `__ck_inner`.`tenant_id` AS `tenant_id`, `__ck_inner`.`units` AS `units`, `__ck_inner`.`events`.`name` AS `events.name` FROM (SELECT `raw_usage`.`tenant_id`, `raw_usage`.`units`, `raw_usage`.`events` FROM `raw_usage`) AS `__ck_inner`"},
		{"star is not resolvable", From(source).Select(Star()),
			"CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT * FROM `raw_usage`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compile(dest, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	withSettings, err := CompileCreateMaterializedView(NewMaterializedView("usage_mv", MaterializedViewOptions{
		To: dest, Select: From(source).Select(tenant, units), Settings: []Setting{SettingKV("max_threads", 1)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT `__ck_inner`.`tenantId` AS `tenant_id`, `__ck_inner`.`units` AS `units` FROM (SELECT `raw_usage`.`tenant_id` AS `tenantId`, `raw_usage`.`units` FROM `raw_usage`) AS `__ck_inner` SETTINGS max_threads = 1"
	if withSettings.Statement != want {
		t.Fatalf("got  %s\nwant %s", withSettings.Statement, want)
	}

	// ClickHouse returns a joined column as `dims.tenant_id` when the root table
	// has the same name. Only that column needs an explicit alias.
	dim := NewTableBuilder("dims", NewMergeTree())
	dimTenant := AddColumn(dim, Column("tenant_id", String()))
	dimNote := AddColumn(dim, Column("note", String()))
	dims := dim.Build(TableOptions{OrderBy: []AnyExpr{dimTenant}})
	join := From(source).InnerJoin(dims, EqExpr(tenant, dimTenant))
	from := " FROM `raw_usage` INNER JOIN `dims` ON (`raw_usage`.`tenant_id` = `dims`.`tenant_id`)"
	for _, tc := range []struct{ q, want string }{
		{"ambiguous", "`dims`.`tenant_id` AS `tenant_id`, `raw_usage`.`units`, `dims`.`note`"},
		{"root", "`raw_usage`.`tenant_id`, `raw_usage`.`units`, `dims`.`note`"},
	} {
		first := AnyExpr(dimTenant)
		if tc.q == "root" {
			first = As(tenant, "tenant_id")
		}
		got, err := compile(dest, join.Select(first, units, dimNote))
		if err != nil {
			t.Fatal(err)
		}
		if want := "CREATE MATERIALIZED VIEW `usage_mv` TO `usage`\nAS SELECT " + tc.want + from; got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	}

	// Other shapes that worked before the check must keep working.
	flat := NewTableBuilder("flat", NewMergeTree())
	flatTenant := AddColumn(flat, Column("tenant_id", String()))
	flatUnits := AddColumn(flat, Column("units", UInt64()))
	flatNames := AddColumn(flat, Column("events.name", Array(String())))
	arrays := flat.Build(TableOptions{OrderBy: []AnyExpr{flatTenant}})
	third := NewTableBuilder("third", NewMergeTree())
	thirdTenant := AddColumn(third, Column("tenant_id", String()))
	thirds := third.Build(TableOptions{OrderBy: []AnyExpr{thirdTenant}})
	on := EqExpr(flatTenant, dimTenant)
	for _, tc := range []struct {
		name string
		to   MaterializedViewTarget
		q    AnyQuery
		want string
	}{
		{"physical Nested array", dest, From(arrays).Select(flatTenant, flatUnits, flatNames),
			"SELECT `flat`.`tenant_id`, `flat`.`units`, `flat`.`events.name` FROM `flat`"},
		{"raw projection with its own alias", dest, From(arrays).Select(flatTenant, RawExpr[uint64](RawFragment("1 AS units"))),
			"SELECT `flat`.`tenant_id`, 1 AS units FROM `flat`"},
		{"explicit alias on an ambiguous column", dest.Ref(), From(arrays).InnerJoin(dims, on).Select(As(dimTenant, "tenant_id"), flatUnits),
			"SELECT `dims`.`tenant_id` AS `tenant_id`, `flat`.`units` FROM"},
		{"root column in a wider join", dest, From(arrays).InnerJoin(dims, on).InnerJoin(thirds, EqExpr(flatTenant, thirdTenant)).Select(flatTenant, flatUnits),
			"SELECT `flat`.`tenant_id` AS `tenant_id`, `flat`.`units` FROM"},
	} {
		got, err := compile(tc.to, tc.q)
		if err != nil || !strings.Contains(got, "AS "+tc.want) {
			t.Fatalf("%s: got %s, %v", tc.name, got, err)
		}
	}
	_, err = compile(dest, From(source).Select(tenant, As(units, "tenant_id"), units))
	requireValidation(t, err, `duplicate insert column "tenant_id"`)

	backfill, err := InsertFromSelect(dest, From(source).InnerJoin(dims, EqExpr(tenant, dimTenant)).Select(dimTenant, units, events)).ToSQL()
	if err != nil || !strings.Contains(backfill.Statement, "FROM (SELECT `dims`.`tenant_id` AS `tenant_id`, `raw_usage`.`units`, `raw_usage`.`events` FROM") {
		t.Fatalf("backfill = %s, %v", backfill.Statement, err)
	}
}
