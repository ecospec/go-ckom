package ir

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

func ddlTable(name string) TableDef {
	return TableDef{Name: name, Columns: []ColumnDef{{Name: "id", Type: intType}}}
}

func ddlView(name, target, source string) MaterializedViewDef {
	return MaterializedViewDef{Name: name, ToTable: target, Select: &SelectPlan{From: &TableSource{TableRef: TableRef{Name: source}}}}
}

func TestCreateTableDDL(t *testing.T) {
	t.Parallel()
	ddl := NewDDLCompiler(CompilerConfig{})
	id := ColumnRef{SourceAlias: "ignored", Name: "id"}
	clock := ColumnRef{Name: "at"}
	table := ddlTable("events")
	table.Database = "db"
	table.Columns = append(table.Columns,
		ColumnDef{Name: "at", Type: chtype.MustParse("DateTime64(3, 'UTC')"), Codecs: []CodecSpec{{Name: "Delta"}, {Name: "ZSTD", Args: []ExprNode{one}}}},
		ColumnDef{Name: "v", Type: intType, DefaultMode: DefaultValue, DefaultValue: 0, Comment: "", HasComment: true},
		ColumnDef{Name: "d", Type: intType, DefaultMode: DefaultExpr, DefaultExpr: id},
		ColumnDef{Name: "sum", Type: intType, Role: ColumnMaterialized, DefaultExpr: Binary{Op: BinaryAdd, Left: id, Right: one}},
		ColumnDef{Name: "read", Type: intType, Role: ColumnAlias, DefaultMode: DefaultAlias, DefaultExpr: id},
		ColumnDef{Name: "input", Type: intType, Role: ColumnEphemeral},
		ColumnDef{Name: "input2", Type: intType, DefaultMode: DefaultEphemeral, DefaultExpr: id},
		ColumnDef{Name: "events", Type: chtype.MustParse("Nested(msg String)"), Nested: []ColumnDef{{Name: "msg", Type: stringType}}},
		ColumnDef{Name: "note", Type: stringType, Comment: "a'b\n", TTL: clock},
	)
	table.Engine = EngineDef{Kind: EngineReplacingMergeTree, Replicated: true, ZooKeeperPath: "/a/{shard}", ReplicaName: "{replica}", VersionColumn: "id", IsDeletedColumn: "v"}
	table.PartitionBy = []ExprNode{FuncCall{Name: "toYYYYMM", Args: []ExprNode{clock}}}
	table.PrimaryKey = []ExprNode{id}
	table.OrderBy = []ExprNode{id, clock}
	table.HasOrderBy = true
	table.SampleBy = id
	table.TTL = []ExprNode{clock, FuncCall{Name: "now"}}
	table.Settings = []Setting{{Key: "z", Value: true}, {Key: "a", Expr: two}}
	table.OnCluster, table.Comment = "table_cluster", "it's events"
	table.Indices = []IndexDef{
		{Name: "z", Type: "set", Args: []ExprNode{one}, Expr: id, Granularity: 4},
		{Name: "a", Type: "minmax", Expr: clock, Granularity: 8},
	}
	table.Projections = []ProjectionDef{{Name: "zz", Select: selectOf(one)}, {Name: "aa", Select: selectOf(id)}}
	q, err := ddl.CompileCreateTable(table, ExportOptions{IfNotExists: true, OnCluster: "fallback"})
	q = requireQuery(t, q, err)
	if q.Mode != ModeCommand || len(q.Params) != 0 || q.Metadata.TableName != "events" {
		t.Fatal(q)
	}
	requireSQL(t, q.Statement, "CREATE TABLE IF NOT EXISTS `db`.`events` ON CLUSTER `table_cluster`",
		"`at` DateTime64(3, 'UTC') CODEC(Delta, ZSTD(1))",
		"`v` Int64 DEFAULT 0 COMMENT ''", "`d` Int64 DEFAULT `id`",
		"`sum` Int64 MATERIALIZED (`id` + 1)", "`read` Int64 ALIAS `id`",
		"`input` Int64 EPHEMERAL", "`input2` Int64 EPHEMERAL `id`",
		"`events` Nested(msg String)", "`note` String COMMENT 'a\\'b\\n' TTL `at`",
		"INDEX `a` `at` TYPE minmax GRANULARITY 8,\n  INDEX `z` `id` TYPE set(1) GRANULARITY 4",
		"PROJECTION `aa` (SELECT `id`),\n  PROJECTION `zz` (SELECT 1)",
		"ENGINE = ReplicatedReplacingMergeTree('/a/{shard}', '{replica}', `id`, `v`)",
		"PARTITION BY toYYYYMM(`at`)\nPRIMARY KEY `id`\nORDER BY (`id`, `at`)\nSAMPLE BY `id`\nTTL `at`, now()\nSETTINGS a = 2, z = 1",
		"COMMENT 'it\\'s events'")
	q, err = ddl.CompileCreateTemporaryTable(ddlTable("tmp"))
	requireSQL(t, requireQuery(t, q, err).Statement, "CREATE TEMPORARY TABLE `tmp`", "ENGINE = Memory")
	q, err = ddl.CompileDropTable(TableRef{Database: "db", Name: "events"}, DropOptions{IfExists: true, Sync: true, OnCluster: "cluster"})
	if requireQuery(t, q, err).Statement != "DROP TABLE IF EXISTS `db`.`events` ON CLUSTER `cluster` SYNC" {
		t.Fatal(q)
	}
	q, err = ddl.CompileDropTable(TableRef{Name: "tmp"}, DropOptions{Temporary: true})
	requireSQL(t, requireQuery(t, q, err).Statement, "DROP TEMPORARY TABLE")
}

func TestEngines(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		engine      EngineDef
		sql         string
		final, tree bool
	}{
		{EngineDef{}, "MergeTree", false, true},
		{EngineDef{Kind: EngineAggregatingMergeTree}, "AggregatingMergeTree", true, true},
		{EngineDef{Kind: EngineSummingMergeTree, SummingColumns: []string{"id", "x"}}, "SummingMergeTree((`id`, `x`))", true, true},
		{EngineDef{Kind: EngineCoalescingMergeTree, SummingColumns: []string{"x"}}, "CoalescingMergeTree((`x`))", false, true},
		{EngineDef{Kind: EngineCollapsingMergeTree, SignColumn: "s"}, "CollapsingMergeTree(`s`)", true, true},
		{EngineDef{Kind: EngineVersionedCollapsingMergeTree, SignColumn: "s", VersionColumn: "id"}, "VersionedCollapsingMergeTree(`s`, `id`)", true, true},
		{EngineDef{Kind: EngineGraphiteMergeTree, GraphiteConfig: "graphite"}, "GraphiteMergeTree('graphite')", false, true},
		{EngineDef{Kind: EngineLog}, "Log", false, false},
		{EngineDef{Kind: EngineTinyLog}, "TinyLog", false, false},
		{EngineDef{Kind: EngineStripeLog}, "StripeLog", false, false},
		{EngineDef{Kind: EngineNull}, "Null", false, false},
		{EngineDef{Kind: EngineDistributed, DistributedCluster: "c", DistributedDatabase: "d", DistributedTable: "t", DistributedShardingKey: one, DistributedPolicy: "policy"}, "Distributed('c', 'd', 't', 1, 'policy')", false, false},
		{EngineDef{Kind: EngineBuffer, BufferDatabase: "d", BufferTable: "t", BufferNumLayers: 1, BufferMinTime: 2, BufferMaxTime: 3, BufferMinRows: 4, BufferMaxRows: 5, BufferMinBytes: 6, BufferMaxBytes: 7}, "Buffer(`d`, `t`, 1, 2, 3, 4, 5, 6, 7)", false, false},
	} {
		table := ddlTable("a")
		table.Engine = test.engine
		e := tableEngine(table)
		if e.SupportsFinal() != test.final || e.SupportsSampling() != test.tree || e.SupportsPrewhere() != test.tree || e.IsReplicated() || !e.AllowedInTemporary() {
			t.Fatal(e)
		}
		q, err := (DDLCompiler{}).CompileCreateTable(table)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "ENGINE = "+test.sql)
		if strings.Contains(q.Statement, "ORDER BY tuple()") != test.tree {
			t.Fatal(q.Statement)
		}
	}
	for e := EngineMergeTree; e <= EngineCoalescingMergeTree; e++ {
		engine := EngineDef{Kind: e, Replicated: true, ZooKeeperPath: "/x", ReplicaName: "r",
			SignColumn: "s", VersionColumn: "id", GraphiteConfig: "graphite"}
		table := ddlTable("a")
		table.Engine = engine
		q, err := (DDLCompiler{}).CompileCreateTable(table)
		requireSQL(t, requireQuery(t, q, err).Statement, "ENGINE = Replicated", "('/x', 'r'", "ORDER BY tuple()")
		if !engine.IsReplicated() || engine.AllowedInTemporary() {
			t.Fatal(engine)
		}
	}
}

func TestDDLFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, want string
		edit       func(*TableDef)
	}{
		{"name", "invalid SQL identifier", func(d *TableDef) { d.Name = "bad name" }},
		{"alias", "invalid CREATE TABLE", func(d *TableDef) { d.Alias = "other" }},
		{"temporary database", "invalid CREATE TABLE", func(d *TableDef) { d.Temporary, d.Database = true, "db" }},
		{"empty", "empty column list", func(d *TableDef) { d.Columns = nil }},
		{"replicated temporary", "temporary table", func(d *TableDef) { d.Temporary, d.Engine.Replicated = true, true }},
		{"cluster temporary", "cannot use ON CLUSTER", func(d *TableDef) { d.Temporary, d.OnCluster = true, "cluster" }},
		{"engine clause", "require a MergeTree", func(d *TableDef) { d.Engine.Kind, d.HasOrderBy = EngineLog, true }},
		{"engine kind", "invalid engine kind", func(d *TableDef) { d.Engine.Kind = 99 }},
		{"replica", "replicated engine requires", func(d *TableDef) { d.Engine.Replicated = true }},
		{"replica argument", "require a replicated engine", func(d *TableDef) { d.Engine.ReplicaName = "bad" }},
		{"missing version", "requires a version", func(d *TableDef) { d.Engine.Kind, d.Engine.IsDeletedColumn = EngineReplacingMergeTree, "deleted" }},
		{"graphite", "requires a configuration", func(d *TableDef) { d.Engine.Kind = EngineGraphiteMergeTree }},
		{"distributed", "requires cluster", func(d *TableDef) { d.Engine.Kind = EngineDistributed }},
		{"policy", "policy requires", func(d *TableDef) {
			d.Engine = EngineDef{Kind: EngineDistributed, DistributedCluster: "c", DistributedDatabase: "d", DistributedTable: "t", DistributedPolicy: "p"}
		}},
		{"buffer", "thresholds", func(d *TableDef) { d.Engine = EngineDef{Kind: EngineBuffer, BufferDatabase: "d", BufferTable: "t"} }},
		{"duplicate", "duplicate column", func(d *TableDef) { d.Columns = append(d.Columns, d.Columns[0]) }},
		{"nested duplicate", "duplicate physical column", func(d *TableDef) {
			d.Columns = append(d.Columns, ColumnDef{Name: "n", Type: chtype.MustParse("Nested(a Int64)")}, ColumnDef{Name: "n.a", Type: intType})
		}},
		{"type nested", "inconsistent Nested metadata", func(d *TableDef) { d.Columns[0].Nested = []ColumnDef{{Name: "a", Type: intType}} }},
		{"fields nested", "inconsistent Nested types", func(d *TableDef) {
			d.Columns[0].Type, d.Columns[0].Nested = chtype.MustParse("Nested(a Int64)"), []ColumnDef{{Name: "a", Type: stringType}}
		}},
		{"role", "invalid role", func(d *TableDef) { d.Columns[0].Role = 99 }},
		{"mode", "role conflicts", func(d *TableDef) { d.Columns[0].Role, d.Columns[0].DefaultMode = ColumnEphemeral, DefaultAlias }},
		{"default", "without a mode", func(d *TableDef) { d.Columns[0].DefaultExpr = one }},
		{"both defaults", "both default value and expression", func(d *TableDef) { d.Columns[0].DefaultMode, d.Columns[0].DefaultExpr = DefaultValue, one }},
		{"both directions", "both default value and expression", func(d *TableDef) {
			d.Columns[0].DefaultMode, d.Columns[0].DefaultExpr, d.Columns[0].DefaultValue = DefaultExpr, one, 1
		}},
		{"index", "invalid granularity", func(d *TableDef) { d.Indices = []IndexDef{{Name: "a"}} }},
		{"projection duplicate", "duplicate table projection", func(d *TableDef) {
			d.Projections = []ProjectionDef{{Name: "a", Select: selectOf(one)}, {Name: "a", Select: selectOf(one)}}
		}},
		{"bound default", "parameters are forbidden", func(d *TableDef) {
			d.Columns[0].DefaultMode, d.Columns[0].DefaultExpr = DefaultExpr, Param{Type: intType, Value: 1}
		}},
		{"bound sample", "parameters are forbidden", func(d *TableDef) { d.SampleBy = Param{Type: intType, Value: 1} }},
		{"manual placeholder", "forbidden raw parameter", func(d *TableDef) { d.TTL = []ExprNode{RawFragment{[]FragmentPart{RawText("{manual:Int64}")}}} }},
		{"multiple statements", "multiple statements", func(d *TableDef) { d.TTL = []ExprNode{RawFragment{[]FragmentPart{RawText("now(); SELECT 1")}}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := ddlTable("t")
			tc.edit(&table)
			_, err := (DDLCompiler{}).CompileCreateTable(table)
			requireError(t, err, tc.want)
		})
	}
	view := ddlView("mv", "target", "source")
	view.Populate = true
	_, err := (DDLCompiler{}).CompileCreateMaterializedView(view)
	requireError(t, err, "TO cannot")
	view.ToTable = ""
	_, err = (DDLCompiler{}).CompileCreateMaterializedView(view)
	requireError(t, err, "requires a TO")
	view.Engine.Kind = EngineMergeTree
	q, err := (DDLCompiler{}).CompileCreateMaterializedView(view)
	requireSQL(t, requireQuery(t, q, err).Statement, "ENGINE = MergeTree\nORDER BY tuple()\nPOPULATE\nAS SELECT")
	view.Select = selectOf(Param{Value: 1})
	_, err = (DDLCompiler{}).CompileCreateMaterializedView(view)
	requireError(t, err, "parameters are forbidden")
}

func TestExportDDLDeterminism(t *testing.T) {
	t.Parallel()
	a, b, z, tm := ddlTable("a"), ddlTable("b"), ddlTable("z"), ddlTable("temp")
	a.DependsOn = []TableRef{{Name: "z"}}
	a.Settings = []Setting{{Key: "z", Value: 1}, {Key: "a", Value: 2}}
	a.OnCluster = "local_override"
	tm.Temporary = true
	view := ddlView("vv", "a", "b")
	view.IfNotExists, view.OnCluster, view.Comment = true, "cluster", "materialized"
	view.Settings = []Setting{{Key: "max_threads", Value: 2}}
	v2 := ddlView("vv2", "z", "vv")
	init := SchemaDef{Tables: []TableDef{a, tm, z, b}, MaterializedViews: []MaterializedViewDef{v2, view}}
	plain := ExportOptions{Plain: true}
	want, err := ExportDDL(init, plain)
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		slices.Reverse(init.Tables)
		slices.Reverse(init.MaterializedViews)
		slices.Reverse(a.Settings)
		got, err := ExportDDL(init, plain)
		if err != nil || !bytes.Equal(want, got) {
			t.Fatalf("nondeterministic export: %s (%v)", got, err)
		}
	}
	s := string(want)
	if strings.Contains(s, "IF NOT EXISTS") || strings.Contains(s, "ON CLUSTER") || strings.Contains(s, "TEMPORARY") {
		t.Fatal(s)
	}
	i := -1
	for _, name := range []string{"b", "z", "a", "vv", "vv2"} {
		next := strings.Index(s, "`"+name+"`")
		if next <= i {
			t.Fatal(s)
		}
		i = next
	}
	requireSQL(t, s, "SETTINGS a = 2, z = 1", "CREATE MATERIALIZED VIEW `vv` TO `a`", "SETTINGS max_threads = 2", "COMMENT 'materialized';\n")
	var buf bytes.Buffer
	err = ExportSchemaSQL(&buf, init, ExportOptions{IncludeTemporary: true, IfNotExists: true, OnCluster: "all_nodes"})
	if err != nil {
		t.Fatal(err)
	}
	requireSQL(t, buf.String(), "CREATE TEMPORARY TABLE IF NOT EXISTS `temp`", "`z` ON CLUSTER `all_nodes`", "`a` ON CLUSTER `local_override`", "VIEW IF NOT EXISTS `vv` ON CLUSTER `cluster`")
}

func TestExportDDLMapOrderAndTerminator(t *testing.T) {
	t.Parallel()
	table := ddlTable("map_default")
	table.Columns[0].Type = chtype.MustParse("Map(String, Int64)")
	table.Columns[0].DefaultMode = DefaultValue
	table.Columns[0].DefaultValue = map[string]int{"a": 1, "z": 2}
	table.Settings = []Setting{{Key: "index_granularity", Expr: RawFragment{Parts: []FragmentPart{RawText("8192 -- comment")}}}}
	schema := SchemaDef{Tables: []TableDef{table}}
	a, err := ExportDDL(schema, ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	table.Columns[0].DefaultValue = map[string]int{"z": 2, "a": 1}
	b, err := ExportDDL(schema, ExportOptions{})
	if err != nil || !bytes.Equal(a, b) {
		t.Fatalf("export mismatch: %s (%v)", b, err)
	}
	requireSQL(t, string(a), "DEFAULT {'a':1,'z':2}", "-- comment\n;\n")
}

func TestExportDDLDependencyErrors(t *testing.T) {
	t.Parallel()
	a, b := ddlTable("a"), ddlTable("b")
	a.DependsOn, b.DependsOn = []TableRef{{Name: "b"}}, []TableRef{{Name: "a"}}
	tmp := ddlTable("b")
	tmp.Temporary = true
	for _, tc := range []struct {
		schema SchemaDef
		want   string
	}{
		{SchemaDef{Tables: []TableDef{a, b}}, "dependency cycle"},
		{SchemaDef{Tables: []TableDef{a, a}}, "duplicate schema object"},
		{SchemaDef{Tables: []TableDef{a}}, "unresolved dependency b"},
		{SchemaDef{Tables: []TableDef{a, tmp}}, "depends on temporary"},
		{SchemaDef{Tables: []TableDef{a, b}, MaterializedViews: []MaterializedViewDef{ddlView("a", "b", "b")}}, "duplicate schema object"},
		{SchemaDef{Tables: []TableDef{ddlTable("source")}, MaterializedViews: []MaterializedViewDef{ddlView("mv", "missing", "source")}}, "unresolved dependency missing"},
		{SchemaDef{Tables: []TableDef{ddlTable("target")}, MaterializedViews: []MaterializedViewDef{ddlView("mv", "target", "missing")}}, "unresolved dependency missing"},
	} {
		var buf bytes.Buffer
		err := ExportSchemaSQL(&buf, tc.schema, ExportOptions{})
		requireError(t, err, tc.want)
		if buf.Len() != 0 {
			t.Fatal(buf.String())
		}
	}
	d := ddlTable("distributed")
	d.Engine = EngineDef{Kind: EngineDistributed, DistributedCluster: "c", DistributedDatabase: "d", DistributedTable: "base"}
	buf := ddlTable("buffer")
	buf.Engine = EngineDef{Kind: EngineBuffer, BufferDatabase: "d", BufferTable: "base", BufferNumLayers: 1}
	_, err := ExportDDL(SchemaDef{Tables: []TableDef{d, buf, a}}, ExportOptions{AllowExternalDependencies: true})
	if err != nil {
		t.Fatal(err)
	}
	a.Database, b.Database, b.DependsOn = "d", "d", nil
	crossMV := MaterializedViewDef{
		Database: "d", Name: "mv_cross", ToDatabase: "d", ToTable: "b",
		Select: &SelectPlan{From: &TableSource{TableRef: TableRef{Name: "raw"}}},
	}
	crossSQL, err := ExportDDL(SchemaDef{Tables: []TableDef{ddlTable("raw"), b}, MaterializedViews: []MaterializedViewDef{crossMV}}, ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	requireSQL(t, string(crossSQL), "CREATE TABLE `raw`", "CREATE TABLE `d`.`b`", "CREATE MATERIALIZED VIEW `d`.`mv_cross` TO `d`.`b`")
	sql, err := ExportDDL(SchemaDef{Tables: []TableDef{d, buf, a, b}}, ExportOptions{AllowExternalDependencies: true})
	if err != nil {
		t.Fatal(err)
	}
	requireSQL(t, string(sql), "CREATE TABLE `d`.`b`")
}

type shortWriter struct{ err error }

func (w shortWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDDLWriterAndForcedViewSettings(t *testing.T) {
	t.Parallel()
	schema := SchemaDef{Tables: []TableDef{ddlTable("a")}}
	err := ExportSchemaSQL(shortWriter{}, schema, ExportOptions{})
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	err = ExportSchemaSQL(shortWriter{io.ErrClosedPipe}, schema, ExportOptions{})
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	p := outerPlan(JoinAsofLeft)
	p.Projections = []Projection{{Expr: one}}
	view := MaterializedViewDef{Name: "mv", ToTable: "dest", Select: p}
	q, err := (DDLCompiler{}).CompileCreateMaterializedView(view)
	q = requireQuery(t, q, err)
	requireSQL(t, q.Statement, "LEFT ASOF JOIN", "SETTINGS join_use_nulls = 1")
	view.Settings = []Setting{{Key: "join_use_nulls", Value: 0}}
	_, err = (DDLCompiler{}).CompileCreateMaterializedView(view)
	requireError(t, err, "join_use_nulls conflicts")
}

func TestExtendedTableAndMVDDL(t *testing.T) {
	t.Parallel()
	dc := DDLCompiler{}

	t.Run("ConstraintsAndCustomEngine", func(t *testing.T) {
		t.Parallel()
		tbl := TableDef{
			Name:      "events",
			OrReplace: true,
			Columns:   []ColumnDef{{Name: "id", Type: intType}},
			Constraints: []ConstraintDef{
				{Name: "pos_id", Kind: ConstraintCheck, Expr: Binary{Op: BinaryGt, Left: ColumnRef{Name: "id"}, Right: Literal{Value: 0}}},
				{Name: "ok_id", Kind: ConstraintAssume, Expr: Binary{Op: BinaryGe, Left: ColumnRef{Name: "id"}, Right: Literal{Value: 1}}},
			},
			Engine: EngineDef{Kind: EngineCustom, CustomName: "Kafka", CustomArgs: []ExprNode{Literal{Value: "localhost:9092"}}},
		}
		q, err := dc.CompileCreateTable(tbl, ExportOptions{})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement,
			"CREATE OR REPLACE TABLE `events`",
			"CONSTRAINT `pos_id` CHECK (`id` > 0)",
			"CONSTRAINT `ok_id` ASSUME (`id` >= 1)",
			"ENGINE = Kafka('localhost:9092')",
		)
	})

	t.Run("CloneEmptyAsTableFuncAsSelect", func(t *testing.T) {
		t.Parallel()
		clone := TableDef{Name: "t_clone", CloneAs: &TableRef{Database: "db", Name: "src"}}
		q, err := dc.CompileCreateTable(clone, ExportOptions{IfNotExists: true})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "CREATE TABLE IF NOT EXISTS `t_clone` CLONE AS `db`.`src`")

		empty := TableDef{Name: "t_empty", EmptyAs: &TableRef{Name: "src"}}
		q, err = dc.CompileCreateTable(empty, ExportOptions{})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "CREATE TABLE `t_empty` EMPTY AS `src`")

		asTable := TableDef{Name: "t_like", AsTable: &TableRef{Name: "src"}}
		q, err = dc.CompileCreateTable(asTable, ExportOptions{})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "CREATE TABLE `t_like` AS `src`")

		asFunc := TableDef{Name: "t_func", AsTableFunc: &FuncCall{Name: "file", Args: []ExprNode{Literal{Value: "data.parquet"}}}}
		q, err = dc.CompileCreateTable(asFunc, ExportOptions{})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "CREATE TABLE `t_func` AS file('data.parquet')")

		ctas := TableDef{
			Name:     "t_ctas",
			Engine:   EngineDef{Kind: EngineMergeTree},
			OrderBy:  []ExprNode{ColumnRef{Name: "id"}},
			AsSelect: &SelectPlan{Projections: []Projection{{Expr: Alias{Alias: "id", Expr: one}}}},
		}
		q, err = dc.CompileCreateTable(ctas, ExportOptions{})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "CREATE TABLE `t_ctas`", "ENGINE = MergeTree", "ORDER BY `id`", "AS SELECT 1 AS `id`")

		badCTAS := ctas
		badCTAS.AsSelect = &SelectPlan{Projections: []Projection{{Expr: one}}, Format: "JSON"}
		_, err = dc.CompileCreateTable(badCTAS, ExportOptions{})
		requireError(t, err, "FORMAT")
	})

	t.Run("RefreshableMaterializedView", func(t *testing.T) {
		t.Parallel()
		offset := cktype.MustNewInterval(5, cktype.Minute)
		randIv := cktype.MustNewInterval(30, cktype.Second)
		mv := MaterializedViewDef{
			Name:      "mv_ref",
			OrReplace: true,
			ToTable:   "dest",
			Refresh: &RefreshClause{
				Mode:      RefreshEvery,
				Interval:  cktype.MustNewInterval(1, cktype.Hour),
				Offset:    &offset,
				Randomize: &randIv,
				DependsOn: []TableRef{{Name: "upstream"}},
				Settings:  []Setting{{Key: "refresh_retries", Value: 3}},
				Append:    true,
			},
			Select: selectOf(one),
		}
		q, err := dc.CompileCreateMaterializedView(mv)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement,
			"CREATE OR REPLACE MATERIALIZED VIEW `mv_ref`",
			"REFRESH EVERY 1 HOUR OFFSET 5 MINUTE RANDOMIZE FOR 30 SECOND DEPENDS ON `upstream` SETTINGS refresh_retries = 3 APPEND",
			"TO `dest`",
			"AS SELECT 1",
		)

		mvAfter := MaterializedViewDef{
			Name:    "mv_after",
			ToTable: "dest",
			Refresh: &RefreshClause{Mode: RefreshAfter, Interval: cktype.MustNewInterval(10, cktype.Minute)},
			Select:  selectOf(one),
		}
		q, err = dc.CompileCreateMaterializedView(mvAfter)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "REFRESH AFTER 10 MINUTE")
	})
}
