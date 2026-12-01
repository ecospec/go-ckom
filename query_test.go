package ckom

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestQueryModifiersAndMetadata(t *testing.T) {
	tb := NewTableBuilderIn("db", "records", ReplacingMergeTree{})
	id := AddColumn(tb, Column("id", UInt64()).Key("ID"))
	n := AddColumn(tb, Column("n", Int32()))
	src := tb.Build(TableOptions{SampleBy: id, OrderBy: []AnyExpr{id}})
	base := From(src)
	q := Prewhere(Sample(Final(base), 0.1, 0.2), Gt(n, 1), EqOpt(n, nil)).
		Select(id, As(n, "val")).Distinct().Where(Gt(n, 2)).GroupBy(id, n).WithTotals().
		Having(Gt(n, 3)).OrderBy(Asc(id), Desc(n)).LimitByOffset(4, 2, id).Limit(10).Offset(1).
		Settings(SettingKV("max_threads", 4), SettingExpr("max_block_size", LiteralAny(200)))
	c := compileSQL(t, q)
	want := "SELECT DISTINCT `records`.`id` AS `ID`, `records`.`n` AS `val` FROM `db`.`records` FINAL SAMPLE 0.1 OFFSET 0.2 PREWHERE (`records`.`n` > {orm_param1:Int32}) WHERE (`records`.`n` > {orm_param2:Int32}) GROUP BY `records`.`id`, `records`.`n` WITH TOTALS HAVING (`records`.`n` > {orm_param3:Int32}) ORDER BY `records`.`id` ASC, `records`.`n` DESC LIMIT 4 OFFSET 2 BY `records`.`id` LIMIT 10 OFFSET 1 SETTINGS max_block_size = 200, max_threads = 4"
	if c.Statement != want {
		t.Fatalf("got %s\nwant %s", c.Statement, want)
	}
	m := c.Metadata
	if m.RootSourceName != "records" || m.TableName != "records" || !m.WithTotals || m.JoinCount != 0 ||
		m.Projections[0].Key != "ID" || m.Projections[0].Type.Kind() != "UInt64" || m.Projections[1].Column.Name != "n" {
		t.Fatalf("bad metadata: %+v", m)
	}
	if c.ParamTypes["orm_param3"].Kind() != "Int32" || c.HTTPParams["orm_param3"] != "3" || c.Params["orm_param3"] != int32(3) {
		t.Fatal(c)
	}
	if copy := wrapCompiledQuery(c.irCompiledQuery()); !reflect.DeepEqual(c, copy) {
		t.Fatalf("bridge changed compiled query\n%+v\n%+v", c, copy)
	}
	pretty := compileSQL(t, q, PrettySQL())
	if strings.ReplaceAll(pretty.Statement, "\n", " ") != c.Statement {
		t.Fatal(pretty.Statement)
	}
	requireFragments(t, pretty.Statement, "\nFROM", "\nWHERE", "\nORDER BY", "\nLIMIT")
	if raw := compileSQL(t, base.Select(RawFragment("' FROM inner \\' ORDER BY 42'")), PrettySQL()); !strings.Contains(raw.Statement, "' FROM inner \\' ORDER BY 42'\nFROM") {
		t.Fatal(raw.Statement)
	}
	if raw := compileSQL(t, base.Select(RawFragment("1 /* ORDER BY nested */")), PrettySQL()); strings.Contains(raw.Statement, "\n") {
		t.Fatal(raw.Statement)
	}
	if untouched := compileSQL(t, base); untouched.Statement != "SELECT `records`.`id` AS `ID`, `records`.`n` FROM `db`.`records`" {
		t.Fatal(untouched.Statement)
	}
	lim := compileSQL(t, base.LimitBy(3, id).LimitExpr(Param(UInt64(), 4)).OffsetExpr(Param(UInt64(), 1)))
	requireFragments(t, lim.Statement, "LIMIT 3 BY", "LIMIT {orm_param1:UInt64} OFFSET {orm_param2:UInt64}")
	x := compileSQL(t, SampleExpr(base, LiteralAny(0.5)))
	requireFragments(t, x.Statement, "SAMPLE 0.5")
	if q := compileSQL(t, From(FinalSource(SampleSource(src, 0.5)))); !strings.Contains(q.Statement, "FINAL SAMPLE 0.5") {
		t.Fatal(q.Statement)
	}
	for _, bad := range []Query[ReplacingMergeTree]{
		Sample(base, 0), Sample(base, math.NaN()), Sample(base, math.Inf(1)), Sample(base, 0.1, -0.1),
		Sample(base, 0.1, 0, 0), SampleExpr(base, nil), SampleExpr(base, LiteralAny(0.1), nil), SampleExpr(Query[ReplacingMergeTree]{}, LiteralAny(0.1)),
		SampleExpr(base, Column("unbound", Float64())), Final(Query[ReplacingMergeTree]{}),
		Sample(From(src.WithOptions(TableOptions{})), 0.1),
		From(SampleSourceExpr(src, Column("unbound", Float64()))), From(SampleSource(src, 0.1, -1)),
	} {
		_, err := bad.ToSQL()
		requireValidation(t, err, "")
	}
}

func TestQueryValidationAndOptions(t *testing.T) {
	for _, tc := range []struct {
		q        Query[Engine]
		opts     []ToSQLOption
		contains string
	}{
		{Select(), nil, "requires projections"},
		{Select(nil), nil, "missing expression"},
		{Select(LiteralAny(1)).Where(nil), nil, "missing expression"},
		{Select(LiteralAny(1)).WithTotals(), nil, "requires GROUP BY"},
		{Select(LiteralAny(1)).LimitBy(2), nil, "requires expressions"},
		{Select(LiteralAny(1)).LimitExpr(LiteralAny(-2)), nil, "nonnegative"},
		{Select(LiteralAny(1)).OffsetExpr(nil), nil, "missing expression"},
		{Select(LiteralAny(1)).OrderBy(Order{}), nil, "missing expression"},
		{Select(LiteralAny(1)).UnionAll(nil), nil, "missing SELECT"},
		{Select(LiteralAny(1)).UnionDistinct(Select(LiteralAny(1), LiteralAny(1))), nil, "count mismatch"},
		{Select(LiteralAny(1)).With(CTE{}), nil, "missing CTE"},
		{Select(LiteralAny(1)).Settings(SettingKV("bad-name", 2)), nil, "invalid setting"},
		{Select(LiteralAny(1)), []ToSQLOption{WithCompilerSettings(SettingKV("bad-name", 2))}, "invalid setting"},
		{Select(FuncExpr[uint64]("foo", Literal(UInt64(), 1))), []ToSQLOption{WithMaxASTDepth(1)}, "AST depth"},
		{Select(ParamAny(1), ParamAny(2)), []ToSQLOption{WithMaxParams(1)}, "parameter count"},
		{Select(ParamAny("long")), []ToSQLOption{WithMaxParamBytes(1)}, "parameter bytes"},
		{Select(RawFragment("{orm_param9:UInt32}")), nil, "reserved or colliding"},
		{Select(LiteralAny(1)).CrossJoin(nil), nil, "missing relation"},
		{Select(Column("unbound", UInt8())), nil, "unbound column"},
		{Select(Column("unbound", UInt8())).Select(LiteralAny(1)).OffsetExpr(nil).Offset(1).LimitExpr(nil).Limit(2), nil, ""},
		{FromSubquery(nil), nil, "missing SELECT"},
		{FromSubquery(Select(LiteralAny(1)), "a", "b"), nil, "at most one"},
		{FromSubquery(Select(LiteralAny(1)), ""), nil, "identifier"},
		{FromSubquery(Subquery{}), nil, "missing subquery"},
		{FromCTE(CTE{}), nil, "missing CTE"},
		{FromCTE(NewCTE("x", Select(LiteralAny(1))), "a", "b"), nil, "at most one"},
		{FromCTE(NewCTE("bad-name", Select(LiteralAny(1)))), nil, "identifier"},
		{FromTableFn(TableFunction{}), nil, "missing table function"},
		{FromTableFn(NewTableFn("bad-name")), nil, "identifier"},
		{FromTableFn(NewTableFn("numbers", Column("unbound", UInt8()))), nil, "invalid table function column"},
	} {
		out, err := tc.q.ToSQL(tc.opts...)
		if tc.contains == "" {
			if err != nil || out.Statement != "SELECT 1 LIMIT 2 OFFSET 1" {
				t.Fatal(out, err)
			}
			continue
		}
		requireValidation(t, err, tc.contains)
	}
	tab := NewTable("t", Memory{})
	if _, err := From[Memory](nil).ToSQL(); !IsClickHouseError(err) {
		t.Fatal(err)
	}
	for _, expr := range []AnyExpr{Column("x", Int32()), ExprFragment(Column("x", Int32())), FuncExpr[int]("f", Column("x", Int32()))} {
		_, err := From(tab).Select(expr).ToSQL()
		requireValidation(t, err, "unbound column")
	}
	tb := NewTableBuilder("ephemeral", Memory{})
	raw := AddColumn(tb, Column("raw", String()).Ephemeral())
	_, err := From(tb.Build()).Select(raw.Ref()).ToSQL()
	requireValidation(t, err, "only available in DDL")
}

func TestJoinsAndFinalNullabilityGraph(t *testing.T) {
	b := NewTableBuilder("events", ReplacingMergeTree{})
	id := AddColumn(b, Column("id", UInt64()))
	n := AddColumn(b, Column("n", Nullable(String())))
	arr := AddColumn(b, Column("a", Array(UInt8())))
	tab := b.Build(TableOptions{SampleBy: id})
	a, bAlias, cAlias := tab.As("a"), tab.As("b"), tab.As("c")
	ai, bi, ci := ColFrom(a, id), ColFrom(bAlias, id), ColFrom(cAlias, id)
	bn, ba := ColFrom(bAlias, n), ColFrom(bAlias, arr)
	root := From(a).Select(As(ai, "root_id"))
	on := EqExpr(ai, bi)
	asofOn := And(on, GteExpr(ai, bi))
	inner, innerScope := InnerJoinScoped(root, FinalSource(bAlias), on, Global(), Any())
	sql := compileSQL(t, inner.Select(bi))
	requireFragments(t, sql.Statement, "GLOBAL INNER ANY JOIN `events` AS `b` FINAL ON")
	if len(sql.ForcedSettings) != 0 {
		t.Fatal(sql.ForcedSettings)
	}
	left, s := LeftJoinScoped(root, SampleSource(bAlias, 0.25), on, All(), WithMatchMarker("present"))
	_, err := left.Select(bi).ToSQL()
	requireValidation(t, err, "nullable join source")
	_, err = left.Select(As(bi, "wrapped")).ToSQL()
	requireValidation(t, err, "nullable join source")
	_, err = left.Select(JoinedNullable(innerScope, ai)).ToSQL()
	requireValidation(t, err, "join scope")
	_, err = left.Select(JoinedNullable(JoinScope{}, bi)).ToSQL()
	requireValidation(t, err, "join scope")
	_, err = left.Select(innerScope.MatchMarker()).ToSQL()
	requireValidation(t, err, "no match marker")
	lift := JoinedNullable(s, bi)
	out := compileSQL(t, left.Select(As(lift, "other"), As(JoinedPtr(s, bi), "ptr"), JoinedNullablePass(s, bn), ba, s.MatchMarker(), As(s.IsMatched(), "matched")))
	requireFragments(t, out.Statement, "LEFT ALL JOIN (SELECT *, toUInt8(1) AS `present` FROM `events` AS `b` SAMPLE 0.25) AS `b` ON", "`b`.`present` IS NOT NULL")
	if out.ForcedSettings["join_use_nulls"] != 1 || out.Metadata.Joins[0].MatchMarker != "present" ||
		out.Metadata.Joins[0].SourceID != bi.columnRef().SourceID || out.Metadata.Projections[0].Type.String() != "Nullable(UInt64)" ||
		!out.Metadata.Projections[0].Column.Nullable || !out.Metadata.Projections[2].Type.IsNullable() || out.Metadata.Projections[3].Type.IsNullable() {
		t.Fatalf("metadata or setting lost: %+v", out)
	}
	if roundTrip := wrapCompiledQuery(out.irCompiledQuery()); !reflect.DeepEqual(roundTrip, out) {
		t.Fatal(roundTrip)
	}

	right, sr := RightJoinScoped(root, bAlias, on)
	_, err = right.ToSQL()
	requireValidation(t, err, "nullable join source")
	_, err = From(a).RightJoin(bAlias, on).ToSQL()
	requireValidation(t, err, "nullable join source")
	compileSQL(t, right.Select(As(JoinedPtr(Scope(a), ai), "left_id"), As(bi, "right_id")))
	if sr.id != bi.columnRef().SourceID {
		t.Fatal("RIGHT scope should address the joined table")
	}
	full, sf := FullJoinScoped(root, bAlias, on, All())
	compileSQL(t, full.Select(As(JoinedNullable(Scope(a), ai), "left_id"), As(JoinedNullable(sf, bi), "right_id")))
	last := root.InnerJoin(bAlias, on).RightJoin(cAlias, EqExpr(ai, ci))
	_, err = last.Select(bi).ToSQL()
	requireValidation(t, err, "nullable join source")
	compileSQL(t, last.Select(JoinedNullable(Scope(bAlias), bi)))
	_, err = root.FullJoin(bAlias, on).Select(ai).ToSQL()
	requireValidation(t, err, "nullable join source")
	cross, sc := CrossJoinScoped(root, bAlias, Global())
	au, as := AsofJoinScoped(root, bAlias, asofOn)
	al, sa := AsofLeftJoinScoped(root, bAlias, asofOn)
	for _, s := range []JoinScope{sc, as, sa} {
		if s.id != bi.columnRef().SourceID {
			t.Fatal(s)
		}
	}
	requireFragments(t, compileSQL(t, cross).Statement, "GLOBAL CROSS JOIN")
	requireFragments(t, compileSQL(t, au).Statement, "ASOF JOIN")
	requireFragments(t, compileSQL(t, al.Select(JoinedNullable(sa, bi))).Statement, "LEFT ASOF JOIN")
	for _, tc := range []struct {
		sql   Query[ReplacingMergeTree]
		token string
	}{
		{InnerJoin(root, bAlias, on), "INNER JOIN"}, {LeftJoin(root, bAlias, on), "LEFT JOIN"},
		{RightJoin(root, bAlias, on).Select(bi), "RIGHT JOIN"}, {FullJoin(root, bAlias, on).Select(JoinedNullable(Scope(a), ai)), "FULL JOIN"},
		{CrossJoin(root, bAlias), "CROSS JOIN"}, {AsofJoin(root, bAlias, asofOn), "ASOF JOIN"}, {AsofLeftJoin(root, bAlias, asofOn), "LEFT ASOF JOIN"},
	} {
		requireFragments(t, compileSQL(t, tc.sql).Statement, tc.token)
	}
	for _, bad := range []Query[ReplacingMergeTree]{
		root.InnerJoin(bAlias, on, Any(), All()), root.FullJoin(bAlias, on, Any()).Select(JoinedNullable(Scope(a), ai)), root.InnerJoin(bAlias, And()),
		root.InnerJoin(a, on), root.InnerJoin(bAlias, on, WithMatchMarker("id")), root.InnerJoin(bAlias, on, WithMatchMarker("")),
		root.InnerJoin(bAlias, on, WithMatchMarker("a"), WithMatchMarker("p")), root.CrossJoin(bAlias, All()),
		root.InnerJoin(nil, on), root.LeftJoin(bAlias, on).Settings(SettingKV("join_use_nulls", 0)),
		root.LeftJoin(bAlias, on).Settings(SettingExpr("join_use_nulls", LiteralAny(0))),
	} {
		_, err := bad.ToSQL()
		requireValidation(t, err, "")
	}
	_, err = left.ToSQL(WithCompilerSettings(SettingKV("join_use_nulls", 0)))
	requireValidation(t, err, "join_use_nulls")
	compileSQL(t, left, WithCompilerSettings(SettingKV("join_use_nulls", 1)), nil)
	match := left.Select(bn, ba)
	if c := compileSQL(t, match); !c.Metadata.Projections[0].Type.IsNullable() {
		t.Fatal(c)
	}
	if v := JoinedNullablePass(s, bn); v.valueType() != (cktype.Option[string]{}) {
		t.Fatal("wrong nullable phantom type")
	}
}

func TestDerivedRelationsCTEsTableFunctionsAndUnion(t *testing.T) {
	base := NewTableBuilder("src", Memory{})
	id := AddColumn(base, Column("id", UInt64()))
	tab := base.Build()
	other := tab.As("other")
	oid := ColFrom(other, id)
	outer, s := From(tab).LeftJoinScoped(other, EqExpr(id, oid))
	projected := As(JoinedNullable(s, oid), "borrowed")
	first := AsSubquery(outer.Select(projected))
	reference := DerivedCol(first, projected)
	second := AsSubquery(FromSubquery(first).Select(As(reference, "next")), "second")
	ref2 := DerivedCol(second, As(reference, "next"))
	if info, ok := ExprTypeInfo(ref2); !ok || !info.IsNullable() {
		t.Fatal(info, ok)
	}
	level2 := compileSQL(t, FromSubquery(second, "second").Select(ref2))
	requireFragments(t, level2.Statement, "`second`.`next`", "`__sub_1`.`borrowed` AS `next`", "LEFT JOIN")
	if level2.ForcedSettings["join_use_nulls"] != 1 || !level2.Metadata.Projections[0].Column.Nullable ||
		level2.Metadata.Projections[0].Column.SourceID != second.src.SourceID ||
		level2.Metadata.Projections[0].Type.String() != "Nullable(UInt64)" {
		t.Fatal(level2)
	}

	ct := NewCTE("rows", outer.Select(projected))
	cr := ct.As("x")
	col := DerivedColByName(cr, "borrowed", Nullable(UInt64()))
	c := compileSQL(t, FromCTE(cr).With(ct).Select(col))
	requireFragments(t, c.Statement, "WITH `rows` AS (SELECT", "SELECT `x`.`borrowed` FROM `rows` AS `x`")
	if c.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatal(c)
	}
	_, err := FromCTE(ct).Select(DerivedColByName(ct, "missing", UInt64())).ToSQL()
	requireValidation(t, err, "does not project")
	_, err = FromCTE(ct).Select(DerivedCol(ct, Param(UInt64(), 1))).ToSQL()
	requireValidation(t, err, "identifier")
	_, err = FromCTE(ct).With(ct, ct).ToSQL()
	requireValidation(t, err, "duplicate CTE")
	_, err = FromCTE(ct).With(NewCTE("rows", Select(LiteralAny(1))), ct).ToSQL()
	requireValidation(t, err, "duplicate CTE")
	anon := NewAnonymousCTE(Select(As(Param(UInt64(), 1), "n")))
	refs := DerivedColByName(anon, "n", UInt64())
	_, err = FromCTE(anon).InnerJoin(anon, EqExpr(refs, refs)).ToSQL()
	requireValidation(t, err, "anonymous CTE")
	newAlias := anon.As("again")
	again := DerivedColByName(newAlias, "n", UInt64())
	good := compileSQL(t, FromCTE(anon).InnerJoin(newAlias, EqExpr(refs, again)).Select(refs))
	requireFragments(t, good.Statement, "WITH `__cte_1` AS (SELECT {orm_param1:UInt64} AS `n`)", "`__cte_1` AS `again`")
	_, err = FromSubquery(first).CrossJoin(first).ToSQL()
	requireValidation(t, err, "anonymous subquery")
	_, err = FromSubquery(first).CrossJoin(ct).ToSQL()
	requireValidation(t, err, "undefined CTE")
	_, err = FromCTE(cr).Select(DerivedColByName(cr, "borrowed", DataType[int]{})).ToSQL()
	requireValidation(t, err, "missing ClickHouse")
	_, err = FromCTE(ct, "").ToSQL()
	requireValidation(t, err, "identifier")
	e := NewTableFn("numbers", Param(UInt64(), 3)).As("f")
	number := DerivedColByName(e, "number", UInt64())
	fn := compileSQL(t, FromTableFn(e).Select(number))
	requireFragments(t, fn.Statement, "SELECT `f`.`number` FROM numbers({orm_param1:UInt64}) AS `f`")
	compileSQL(t, FromTableFn(NewTableFn("numbers", LiteralAny(1))))
	_, err = FromTableFn(NewTableFn("numbers", LiteralAny(1)).As("bad alias")).ToSQL()
	requireValidation(t, err, "identifier")
	_, err = FromSubquery(first.As("bad alias")).ToSQL()
	requireValidation(t, err, "identifier")
	combined := compileSQL(t, Select(Param(UInt64(), 1)).Limit(1).
		UnionAll(Select(Param(UInt64(), 2)).Limit(1)).
		UnionDistinct(Select(Param(UInt64(), 3)).Limit(1)))
	requireFragments(t, combined.Statement,
		"(SELECT {orm_param1:UInt64} LIMIT 1) UNION ALL (SELECT {orm_param2:UInt64} LIMIT 1) UNION DISTINCT (SELECT {orm_param3:UInt64} LIMIT 1)")
	for i := range 3 {
		if combined.Params[fmt.Sprintf("orm_param%d", i+1)] != uint64(i+1) {
			t.Fatal(combined.Params)
		}
	}
	out := compileSQL(t, Select(As(SubqueryExpr[cktype.Option[uint64]](outer.Select(projected)), "sub")))
	if out.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatal(out)
	}
}

func TestArrayJoinAndConcurrentBranching(t *testing.T) {
	tb := NewTableBuilder("t", Memory{})
	id := AddColumn(tb, Column("id", UInt64()))
	values := AddColumn(tb, Column("values", Array(UInt64())))
	q := From(tb.Build()).Where(Eq(id, 0)).OrderBy(Asc(id))
	item, alias := ArrayJoinElem(values, "v")
	proj := q.Select(id, alias).Where(Gte(alias, 2)).ArrayJoin(item)
	standard := compileSQL(t, proj)
	requireFragments(t, standard.Statement, "SELECT `t`.`id`, `v` FROM `t` ARRAY JOIN `t`.`values` AS `v`")
	if info, ok := ExprTypeInfo(alias); !ok || info.Kind() != "UInt64" {
		t.Fatal(info, ok)
	}
	requireFragments(t, compileSQL(t, q.LeftArrayJoin(item).Select(alias)).Statement, " LEFT ARRAY JOIN ")
	_, err := q.Select(alias).ToSQL()
	requireValidation(t, err, "requires its ARRAY JOIN alias")
	_, err = q.ArrayJoin().ToSQL()
	requireValidation(t, err, "requires expressions")
	bad, _ := ArrayJoinElem(values, "bad alias")
	_, err = q.ArrayJoin(bad).ToSQL()
	requireValidation(t, err, "identifier")

	var wg sync.WaitGroup
	for i := range 48 {
		wg.Go(func() {
			v := uint64(i)
			branch := proj.Where(Lt(alias, v)).GroupBy(id, alias).OrderBy(Desc(alias)).Limit(v).Settings(SettingKV("max_threads", v+1))
			result, err := branch.ToSQL()
			if err != nil {
				t.Error(err)
				return
			}
			if result.Params["orm_param3"] != v || !strings.Contains(result.Statement, fmt.Sprintf("LIMIT %d ", v)) {
				t.Errorf("wrong branch %d: %+v", i, result)
			}
		})
	}
	wg.Wait()
	if base := compileSQL(t, proj); base.Statement != standard.Statement || !slices.Equal([]any{base.Params["orm_param1"], base.Params["orm_param2"]}, []any{uint64(0), uint64(2)}) {
		t.Fatalf("base was mutated: %+v", base)
	}
}

func TestQueryOwnsParameterSnapshots(t *testing.T) {
	values := []string{"original"}
	q := Select(Param(Array(String()), values))
	values[0] = "changed input"
	first := compileSQL(t, q)
	first.Params["orm_param1"].([]any)[0] = "changed output"
	second := compileSQL(t, q)
	if second.HTTPParams["orm_param1"] != "['original']" || second.Params["orm_param1"].([]any)[0] != "original" {
		t.Fatalf("parameter changed after plan creation: %+v", second)
	}
}

func TestPrettySQLPreservesParameterDeclarations(t *testing.T) {
	type color string
	e := Enum8As[color](EnumMember{"} FROM with # $ -- and ORDER BY", 1})
	q := From(NewTable("t", Memory{})).Select(Param(e, color("} FROM with # $ -- and ORDER BY")))
	ordinary := compileSQL(t, q)
	pretty := compileSQL(t, q, PrettySQL())
	if expected := strings.Replace(ordinary.Statement, " FROM `t`", "\nFROM `t`", 1); pretty.Statement != expected {
		t.Fatalf("pretty SQL changed a parameter declaration: %s", pretty.Statement)
	}
}
