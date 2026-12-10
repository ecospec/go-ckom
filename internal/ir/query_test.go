package ir

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

func tableSource(name string, id uint64) TableSource {
	return TableSource{TableRef: TableRef{Name: name}, SourceID: id}
}

func outerPlan(kind JoinKind) *SelectPlan {
	root := tableSource("base", 1)
	p := selectOf(Param{Value: "joined"})
	p.From = &root
	p.Joins = []JoinClause{{Kind: kind, Source: tableSource("other", 2), On: one}}
	return p
}

func TestSharedCollectorAcrossSQLBoundaries(t *testing.T) {
	t.Parallel()
	cte := CTE{SourceID: 4, Anonymous: true, Query: outerPlan(JoinLeft)}
	base := &SelectPlan{
		With:        []CTE{cte},
		Projections: []Projection{{Key: "v", Expr: Param{Value: "projection"}}},
		From:        &TableSource{CTE: &cte},
		Joins:       []JoinClause{{Kind: JoinInner, Source: TableSource{Subquery: selectOf(Param{Value: "derived"})}, On: Param{Value: true}}},
		Where:       []ExprNode{Exists{Query: selectOf(Param{Value: "exists"})}},
		Unions:      []UnionBranch{{Kind: UnionAll, Query: selectOf(Param{Value: "union"})}},
	}
	raw := RawFragment{Parts: []FragmentPart{RawText("SELECT "), RawExpr(Param{Value: "before"}), RawText(", "), RawSubquery(base), RawText(", "), RawExpr(Param{Value: "after"})}}
	q, err := compiler.CompileRaw(&raw, map[string]any{"user": "manual"})
	q = requireQuery(t, q, err)
	want := []any{"before", "joined", "projection", "derived", true, "exists", "union", "after"}
	if len(q.Params) != len(want)+1 || len(q.ParamTypes) != len(q.Params) || len(q.HTTPParams) != len(q.Params) || q.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatal(q)
	}
	previous := -1
	for i, value := range want {
		key := fmt.Sprintf("orm_param%d", i+1)
		idx := strings.Index(q.Statement, "{"+key+":")
		if q.Params[key] != value || idx <= previous {
			t.Fatalf("out-of-order parameter %s in %q (%v)", key, q.Statement, q.Params)
		}
		previous = idx
	}
	requireSQL(t, q.Statement, "WITH `__cte_1` AS ", "FROM `__cte_1`", "AS `__sub_1`", "UNION ALL")

	q, err = compiler.CompileInsertFromSelect(&InsertFromSelectPlan{TableName: "dst", TargetColumns: []string{"out"}, Select: base})
	q = requireQuery(t, q, err)
	if q.Mode != ModeInsert || q.ForcedSettings["join_use_nulls"] != 1 || len(q.Params) != 6 || q.Params["orm_param6"] != "union" {
		t.Fatal(q)
	}
	requireSQL(t, q.Statement, "INSERT INTO `dst` (`out`)", "WITH `__cte_1` AS")
	q, err = compiler.CompileCount(base)
	requireSQL(t, requireQuery(t, q, err).Statement, "SELECT count() AS `__orm_count` FROM (")
}

func TestForcedJoinSettingsThroughScopes(t *testing.T) {
	t.Parallel()
	for _, kind := range []JoinKind{JoinLeft, JoinRight, JoinFull, JoinAsofLeft} {
		p := outerPlan(kind)
		q, err := compiler.CompileSelect(p)
		if requireQuery(t, q, err).ForcedSettings["join_use_nulls"] != 1 {
			t.Fatal(q)
		}
	}
	for _, kind := range []JoinKind{JoinInner, JoinAsof} {
		q, err := compiler.CompileSelect(outerPlan(kind))
		if len(requireQuery(t, q, err).ForcedSettings) != 0 {
			t.Fatal(q)
		}
	}
	for _, wrap := range []func(*SelectPlan) *SelectPlan{
		func(p *SelectPlan) *SelectPlan { return selectOf(SubqueryExpr{p}) },
		func(p *SelectPlan) *SelectPlan { return selectOf(RawFragment{[]FragmentPart{RawSubquery(p)}}) },
		func(p *SelectPlan) *SelectPlan {
			q := selectOf(one)
			q.From = &TableSource{Subquery: p}
			return q
		},
		func(p *SelectPlan) *SelectPlan {
			q := selectOf(one)
			q.Unions = []UnionBranch{{Kind: UnionDistinct, Query: p}}
			return q
		},
		func(p *SelectPlan) *SelectPlan {
			cte := CTE{Name: "named", Query: p}
			q := selectOf(one)
			q.With, q.From = []CTE{cte}, &TableSource{CTE: &cte}
			return q
		},
	} {
		nested := outerPlan(JoinLeft)
		p := wrap(nested)
		_, err := NewCompiler(CompilerConfig{CallerSettings: []Setting{{Key: "join_use_nulls", Value: false}}}).CompileSelect(p)
		requireError(t, err, "join_use_nulls conflicts")
		nested.Settings = []Setting{{Key: "join_use_nulls", Value: 0}}
		_, err = compiler.CompileSelect(p)
		requireError(t, err, "join_use_nulls conflicts")
		_, err = compiler.CompileInsertFromSelect(&InsertFromSelectPlan{TableName: "dst", Select: p})
		requireError(t, err, "join_use_nulls conflicts")
		nested.Settings = []Setting{{Key: "join_use_nulls", Expr: one}}
		q, err := NewCompiler(CompilerConfig{CallerSettings: []Setting{{Key: "join_use_nulls", Value: true}}}).CompileSelect(p)
		if requireQuery(t, q, err).ForcedSettings["join_use_nulls"] != 1 {
			t.Fatal(q)
		}
	}
}

func TestAnonymousSources(t *testing.T) {
	t.Parallel()
	definition := selectOf(Param{Value: 1})
	cte := CTE{Anonymous: true, Query: definition}
	p := &SelectPlan{With: []CTE{cte}, From: &TableSource{CTE: &cte}}
	q, err := compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "SELECT * FROM `__cte_1`")
	p.Joins = []JoinClause{{Kind: JoinCross, Source: TableSource{CTE: &cte}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "anonymous CTE")
	p.Joins[0].Source.Alias = "second"
	q, err = compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "CROSS JOIN `__cte_1` AS `second`")
	p.Joins[0].Source = TableSource{Subquery: &SelectPlan{From: &TableSource{CTE: &cte}}}
	q, err = compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "CROSS JOIN (SELECT * FROM `__cte_1`) AS `__sub_1`")
	p.With = nil
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "undefined CTE")

	p = &SelectPlan{From: &TableSource{Subquery: definition}, Joins: []JoinClause{{Kind: JoinCross, Source: TableSource{Subquery: definition}}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "anonymous subquery")
	p.Joins[0].Source.Alias = "__sub_1"
	q, err = compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "AS `__sub_2` CROSS JOIN", "AS `__sub_1`")
	p.Joins[0].Source = TableSource{Subquery: &SelectPlan{From: &TableSource{Subquery: definition}}}
	q, err = compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "AS `__sub_1` CROSS JOIN", "AS `__sub_3`) AS `__sub_2`")

	for _, ctes := range [][]CTE{
		{{Name: "same"}, {Name: "same"}},
		{{Name: "a", SourceID: 6}, {Name: "b", SourceID: 6}},
	} {
		_, err := compiler.CompileSelect(&SelectPlan{With: ctes, Projections: []Projection{{Expr: one}}})
		requireError(t, err, "duplicate CTE")
	}
}

func TestColumnOriginAndJoinMarker(t *testing.T) {
	t.Parallel()
	p := outerPlan(JoinLeft)
	p.Joins[0].Source.Alias = "joined"
	p.Joins[0].MatchMarker = "__present"
	origin := ColumnRef{SourceID: 2, SourceName: "other", Name: "value", Key: "logical", Type: intType, Computed: true, Ephemeral: true}
	rebound := origin.WithAlias("wide_alias").LiftNullable()
	if rebound.SourceID != origin.SourceID || rebound.SourceName != "other" || rebound.Name != "value" || rebound.Key != "logical" || !rebound.Computed || !rebound.Ephemeral || !rebound.Nullable || origin.Nullable {
		t.Fatal(rebound, origin)
	}
	p.Projections = []Projection{{Expr: Alias{Expr: origin, Alias: "out"}}, {Expr: ColumnRef{SourceAlias: "joined", Name: "__present"}}}
	q, err := compiler.CompileSelect(p)
	q = requireQuery(t, q, err)
	requireSQL(t, q.Statement, "`joined`.`value` AS `out`", "SELECT *, toUInt8(1) AS `__present` FROM `other` AS `joined`")
	if m := q.Metadata.Joins[0]; m.SourceID != 2 || m.MatchMarker != "__present" || m.SourceAlias != "joined" {
		t.Fatal(m)
	}
	projected := q.Metadata.Projections[0].Column
	if projected == nil || !projected.Nullable || projected.SourceID != 2 || projected.SourceName != "other" || projected.SourceAlias != "joined" || q.Metadata.Projections[1].Column.SourceID != 2 {
		t.Fatal(q.Metadata)
	}
	p.Joins[0].Source = TableSource{Table: &TableDef{Name: "other", Columns: []ColumnDef{{Name: "__present"}}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "duplicates a source column")
	p.Joins[0].Source = TableSource{Subquery: &SelectPlan{Projections: []Projection{{Expr: one, Alias: "__present"}}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "duplicates a source projection")
	p.Joins[0].Source = TableSource{TableFunc: &FuncCall{Name: "numbers", Args: []ExprNode{one}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "addressable source")
}

func TestSelectClauseOrderAndOmission(t *testing.T) {
	t.Parallel()
	n := OmittedSentinel{}
	p := outerPlan(JoinInner)
	p.Distinct, p.WithTotals = true, true
	p.Joins[0].Global, p.Joins[0].Strictness = true, StrictnessAny
	p.ArrayJoins = []ArrayJoinClause{{Left: true, Items: []ExprNode{Alias{Expr: column, Alias: "item"}}}, {Items: []ExprNode{column}}}
	p.Prewhere = []ExprNode{Not{Expr: n}, n}
	p.Where = []ExprNode{And{[]ExprNode{n, one}}, Or{[]ExprNode{n, Not{Expr: n}}}, two}
	p.GroupBy = []ExprNode{one}
	p.Having = []ExprNode{Or{[]ExprNode{n, one, two}}}
	p.OrderBy = []OrderExpr{{Expr: one}}
	p.LimitBy = &LimitByClause{Limit: two, Offset: one, By: []ExprNode{column}}
	p.Limit, p.Offset = Literal{Type: intType, Value: uint64(10)}, Literal{Type: intType, Value: "3"}
	p.Settings = []Setting{{Key: "z", Value: uint(1)}, {Key: "a", Value: 0.25}, {Key: "b", Value: "text"}}
	q, err := compiler.CompileSelect(p)
	q = requireQuery(t, q, err)
	requireSQL(t, q.Statement, "SELECT DISTINCT", "GLOBAL INNER ANY JOIN", "LEFT ARRAY JOIN", " ARRAY JOIN ", "WHERE (1 AND 2) GROUP BY 1 WITH TOTALS HAVING (1 OR 2) ORDER BY 1 ASC LIMIT 2 OFFSET 1 BY `value` LIMIT 10 OFFSET 3 SETTINGS a = 0.25, b = 'text', z = 1")
	if strings.Contains(q.Statement, "PREWHERE") || !q.Metadata.WithTotals {
		t.Fatal(q)
	}
	p.Where, p.Having = []ExprNode{n}, []ExprNode{Not{Expr: n}}
	p.Prewhere = []ExprNode{n, one}
	q, err = compiler.CompileSelect(p)
	requireSQL(t, requireQuery(t, q, err).Statement, "PREWHERE 1 GROUP BY")
	if strings.Contains(q.Statement, " WHERE ") || strings.Contains(q.Statement, " HAVING ") {
		t.Fatal(q)
	}
	p.Joins[0].On = Not{Expr: Or{[]ExprNode{n}}}
	_, err = compiler.CompileSelect(p)
	requireError(t, err, "non-omitted ON")
}

func TestTableSourceCapabilities(t *testing.T) {
	t.Parallel()
	ref := ColumnRef{Name: "id"}
	table := &TableDef{
		Name: "alias_def", OriginalName: "original", Alias: "alias_def", Database: "db", SourceID: 6,
		Columns: []ColumnDef{{Name: "id"}, {Name: "write_only", Role: ColumnEphemeral}, {Name: "v", Role: ColumnMaterialized}},
		Engine:  EngineDef{Kind: EngineReplacingMergeTree}, SampleBy: ref,
	}
	src := &TableSource{Table: table, Final: true, Sample: &SampleClause{Ratio: Literal{Value: 0.5}, Offset: Literal{Value: 0.2}}}
	q, err := compiler.CompileSelect(&SelectPlan{From: src, Prewhere: []ExprNode{one}})
	q = requireQuery(t, q, err)
	requireSQL(t, q.Statement, "`alias_def`.`id`, `alias_def`.`v` FROM `db`.`original` AS `alias_def` FINAL SAMPLE 0.5 OFFSET 0.2 PREWHERE 1")
	if len(q.Metadata.Projections) != 2 || !q.Metadata.Projections[1].Column.Computed || q.Metadata.TableName != "original" {
		t.Fatal(q.Metadata)
	}
	src = &TableSource{TableFunc: &FuncCall{Name: "numbers", Args: []ExprNode{two}}, Alias: "rows"}
	q, err = compiler.CompileSelect(&SelectPlan{From: src})
	requireSQL(t, requireQuery(t, q, err).Statement, "SELECT * FROM numbers(2) AS `rows`")
}

func TestSelectFailures(t *testing.T) {
	t.Parallel()
	n := TableSource{TableRef: TableRef{Name: "base"}}
	for _, tc := range []struct {
		q   *SelectPlan
		err string
	}{
		{nil, "missing SELECT"},
		{&SelectPlan{}, "requires projections"},
		{&SelectPlan{Joins: []JoinClause{{}}}, "require a FROM"},
		{&SelectPlan{From: &TableSource{}}, "exactly one relation"},
		{&SelectPlan{From: &TableSource{TableRef: TableRef{Database: "db"}}}, "missing table name"},
		{&SelectPlan{From: &TableSource{TableRef: n.TableRef, Table: &TableDef{Name: "b"}}}, "exactly one relation"},
		{&SelectPlan{From: &TableSource{TableFunc: &FuncCall{Name: "numbers"}, Final: true}}, "FINAL and SAMPLE"},
		{&SelectPlan{From: &TableSource{Table: &TableDef{Name: "b"}, Final: true}}, "support FINAL"},
		{&SelectPlan{From: &TableSource{Table: &TableDef{Name: "b"}, Sample: &SampleClause{Ratio: one}}}, "sampling key"},
		{&SelectPlan{From: &TableSource{Table: &TableDef{Name: "b", Engine: EngineDef{Kind: EngineMemory}}}, Prewhere: []ExprNode{one}}, "PREWHERE"},
		{&SelectPlan{From: &n, Joins: []JoinClause{{Source: n}}}, "duplicate source name"},
		{&SelectPlan{From: &n, Joins: []JoinClause{{Source: tableSource("b", 1), Kind: 99}}}, "invalid JOIN"},
		{&SelectPlan{From: &n, Joins: []JoinClause{{Source: tableSource("b", 1), Kind: JoinFull, Strictness: StrictnessAny}}}, "incompatible"},
		{&SelectPlan{From: &n, Joins: []JoinClause{{Source: tableSource("b", 1), Kind: JoinCross, On: one}}}, "forbids ON"},
		{&SelectPlan{From: &n, ArrayJoins: []ArrayJoinClause{{}}}, "ARRAY JOIN requires"},
		{&SelectPlan{From: &n, WithTotals: true}, "requires GROUP BY"},
		{&SelectPlan{From: &n, LimitBy: &LimitByClause{}}, "LIMIT BY requires"},
		{&SelectPlan{From: &n, Limit: Literal{Value: -1}}, "nonnegative integer"},
		{&SelectPlan{From: &n, OrderBy: []OrderExpr{{Expr: one, Direction: 99}}}, "invalid order"},
		{&SelectPlan{From: &n, Projections: []Projection{{Expr: one, Key: "a"}, {Expr: two, Key: "a"}}}, "duplicate projection"},
		{&SelectPlan{From: &n, Unions: []UnionBranch{{Kind: 99, Query: selectOf(one)}}}, "invalid UNION"},
		{&SelectPlan{From: &n, Unions: []UnionBranch{{}}}, "missing UNION branch"},
		{&SelectPlan{From: &n, Projections: []Projection{{Expr: one}, {Expr: two}}, Unions: []UnionBranch{{Query: selectOf(one)}}}, "projection count mismatch"},
	} {
		_, err := compiler.CompileSelect(tc.q)
		requireError(t, err, tc.err)
	}
}

func TestConcurrentCompilation(t *testing.T) {
	t.Parallel()
	config := []Setting{{Key: "join_use_nulls", Value: 1}}
	c := NewCompiler(CompilerConfig{CallerSettings: config})
	config[0].Value = 0
	p := outerPlan(JoinFull)
	p.Settings = []Setting{{Key: "join_use_nulls", Value: 1}}
	p.Projections = append(p.Projections, Projection{Type: chtype.MustParse("Int64"), Expr: one, Key: "second"})
	want, err := c.CompileSelect(p)
	want = requireQuery(t, want, err)
	for i := range 20 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			q, err := c.CompileSelect(p)
			q = requireQuery(t, q, err)
			if q.Statement != want.Statement || !maps.Equal(q.Params, want.Params) || p.Settings[0].Value != 1 || len(p.Projections) != 2 {
				t.Fatal(q)
			}
		})
	}
}

func TestExtendedSelectClauses(t *testing.T) {
	t.Parallel()
	base := tableSource("base", 1)
	colA := ColumnRef{Name: "a", SourceID: 1, Type: intType}
	colB := ColumnRef{Name: "b", SourceID: 1, Type: chtype.MustParse("String")}

	t.Run("CTEScalarAndRecursive", func(t *testing.T) {
		t.Parallel()
		recSub := selectOf(one)
		p := selectOf(ColumnRef{Name: "k"})
		p.With = []CTE{
			{Name: "k", Scalar: true, Expr: one},
			{Name: "r", Recursive: true, Query: recSub},
		}
		p.From = &TableSource{CTE: &CTE{Name: "r"}}
		q, err := compiler.CompileSelect(p)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "WITH RECURSIVE 1 AS `k`, `r` AS (SELECT 1)")
	})

	t.Run("DistinctOnAndStarColumns", func(t *testing.T) {
		t.Parallel()
		p := &SelectPlan{
			Projections: []Projection{
				{Expr: StarExpr{SourceAlias: "t", Except: []string{"secret"}, Replace: []Alias{{Alias: "a", Expr: two}}}},
				{Expr: ColumnsExpr{Pattern: "^b", Except: []string{"b2"}}},
			},
		}
		p.DistinctOn = []ExprNode{colA}
		src := base
		src.Alias = "t"
		p.From = &src
		q, err := compiler.CompileSelect(p)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "SELECT DISTINCT ON (`t`.`a`)", "`t`.* EXCEPT(`secret`) REPLACE(2 AS `a`)", "COLUMNS('^b') EXCEPT(`b2`)")
	})

	t.Run("JoinModesAndStrictness", func(t *testing.T) {
		t.Parallel()
		other := tableSource("other", 2)
		cases := []struct {
			name string
			join JoinClause
			want string
		}{
			{"Semi", JoinClause{Kind: JoinLeft, Strictness: StrictnessSemi, Source: other, Using: []string{"id"}}, "LEFT SEMI JOIN `other` USING (`id`)"},
			{"Anti", JoinClause{Kind: JoinRight, Strictness: StrictnessAnti, Source: other, Using: []string{"id"}}, "RIGHT ANTI JOIN `other` USING (`id`)"},
			{"Natural", JoinClause{Kind: JoinLeft, Natural: true, Source: other}, "NATURAL LEFT JOIN `other`"},
			{"Paste", JoinClause{Kind: JoinPaste, Source: other}, "PASTE JOIN `other`"},
		}
		for _, tc := range cases {
			p := selectOf(one)
			p.From = &base
			p.Joins = []JoinClause{tc.join}
			q, err := compiler.CompileSelect(p)
			q = requireQuery(t, q, err)
			requireSQL(t, q.Statement, tc.want)
			if strings.Contains(q.Statement, "join_use_nulls") {
				t.Fatalf("%s unexpectedly forced join_use_nulls: %s", tc.name, q.Statement)
			}
		}
	})

	t.Run("GroupByModes", func(t *testing.T) {
		t.Parallel()
		pAll := selectOf(one)
		pAll.From = &base
		pAll.GroupByMode = GroupByAll
		q, err := compiler.CompileSelect(pAll)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY ALL")

		pRollup := selectOf(colA)
		pRollup.From = &base
		pRollup.GroupBy = []ExprNode{colA}
		pRollup.GroupByMode = GroupByRollup
		pRollup.WithTotals = true
		q, err = compiler.CompileSelect(pRollup)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY ROLLUP(`base`.`a`) WITH TOTALS")

		pCube := selectOf(colA)
		pCube.From = &base
		pCube.GroupBy = []ExprNode{colA}
		pCube.GroupByMode = GroupByCube
		q, err = compiler.CompileSelect(pCube)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY CUBE(`base`.`a`)")

		pSets := selectOf(colA)
		pSets.From = &base
		pSets.GroupByMode = GroupByGroupingSets
		pSets.GroupingSets = [][]ExprNode{{colA}, {}}
		q, err = compiler.CompileSelect(pSets)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY GROUPING SETS ((`base`.`a`), ())")

		pWithRollup := selectOf(colA)
		pWithRollup.From = &base
		pWithRollup.GroupBy = []ExprNode{colA}
		pWithRollup.WithRollup = true
		q, err = compiler.CompileSelect(pWithRollup)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY `base`.`a` WITH ROLLUP")

		pWithCube := selectOf(colA)
		pWithCube.From = &base
		pWithCube.GroupBy = []ExprNode{colA}
		pWithCube.WithCube = true
		q, err = compiler.CompileSelect(pWithCube)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "GROUP BY `base`.`a` WITH CUBE")
	})

	t.Run("WindowQualifyOrderFillInterpolateLimits", func(t *testing.T) {
		t.Parallel()
		desc := OrderDesc
		p := selectOf(colA)
		p.From = &base
		p.Windows = []NamedWindow{{Name: "w", Spec: WindowSpec{PartitionBy: []ExprNode{colB}, OrderBy: []OrderExpr{{Expr: colA}}}}}
		p.Qualify = []ExprNode{Binary{Op: BinaryGt, Left: colA, Right: one}}
		p.OrderBy = []OrderExpr{{
			Expr:      colB,
			Direction: OrderAsc,
			Nulls:     OrderNullsFirst,
			Collate:   "utf8",
			WithFill:  &WithFillClause{From: one, To: two, Step: one, Staleness: one},
		}}
		p.Interpolate = &InterpolateClause{Items: []InterpolateExpr{{Column: "a", Expr: one}}}
		p.Limit = Literal{Value: 10}
		p.Offset = Literal{Value: 5}
		p.LimitWithTies = true
		q, err := compiler.CompileSelect(p)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement,
			"WINDOW `w` AS (PARTITION BY `base`.`b` ORDER BY `base`.`a` ASC)",
			"QUALIFY (`base`.`a` > 1)",
			"ORDER BY `base`.`b` ASC NULLS FIRST COLLATE 'utf8' WITH FILL FROM 1 TO 2 STEP 1 STALENESS 1",
			"INTERPOLATE (`a` AS 1)",
			"LIMIT 10 OFFSET 5 WITH TIES",
		)

		pOrderAll := selectOf(colA)
		pOrderAll.From = &base
		pOrderAll.OrderByAll = true
		pOrderAll.OrderByAllDir = &desc
		pOrderAll.OrderByAllNulls = OrderNullsLast
		pOrderAll.Fetch = &FetchClause{Count: Literal{Value: 3}, WithTies: true, Next: true}
		q, err = compiler.CompileSelect(pOrderAll)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "ORDER BY ALL DESC NULLS LAST", "FETCH NEXT 3 ROWS WITH TIES")
	})

	t.Run("UnionsAndFormat", func(t *testing.T) {
		t.Parallel()
		p := selectOf(one)
		p.Unions = []UnionBranch{
			{Kind: UnionBare, Query: selectOf(two)},
			{Kind: UnionExceptAll, Query: selectOf(one)},
			{Kind: UnionExceptDistinct, Query: selectOf(two)},
			{Kind: UnionExceptBare, Query: selectOf(one)},
			{Kind: UnionIntersectAll, Query: selectOf(two)},
			{Kind: UnionIntersectDistinct, Query: selectOf(one)},
			{Kind: UnionIntersectBare, Query: selectOf(two)},
		}
		p.Format = "JSONEachRow"
		q, err := compiler.CompileSelect(p)
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement,
			"UNION (SELECT 2)",
			"EXCEPT ALL (SELECT 1)",
			"EXCEPT DISTINCT (SELECT 2)",
			"EXCEPT (SELECT 1)",
			"INTERSECT ALL (SELECT 2)",
			"INTERSECT DISTINCT (SELECT 1)",
			"INTERSECT (SELECT 2)",
			"FORMAT JSONEachRow",
		)

		badCTE := selectOf(one)
		badCTE.With = []CTE{{Name: "c", Query: &SelectPlan{Projections: []Projection{{Expr: one}}, Format: "CSV"}}}
		_, err = compiler.CompileSelect(badCTE)
		requireError(t, err, "FORMAT")

		badSub := selectOf(one)
		badSub.From = &TableSource{Subquery: &SelectPlan{Projections: []Projection{{Expr: one}}, Format: "CSV"}}
		_, err = compiler.CompileSelect(badSub)
		requireError(t, err, "FORMAT")

		badUnion := selectOf(one)
		badUnion.Unions = []UnionBranch{{Kind: UnionAll, Query: &SelectPlan{Projections: []Projection{{Expr: two}}, Format: "CSV"}}}
		_, err = compiler.CompileSelect(badUnion)
		requireError(t, err, "FORMAT")

		_, err = compiler.CompileCount(p)
		requireError(t, err, "FORMAT")
	})
}
