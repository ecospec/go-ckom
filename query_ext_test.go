package ckom

import (
	"strings"
	"sync"
	"testing"
)

func TestExtendedQueryClausesAndPrettySQL(t *testing.T) {
	tb := NewTableBuilder("events", MergeTree{})
	id := AddColumn(tb, Column("id", UInt64()))
	grp := AddColumn(tb, Column("grp", String()))
	ts := AddColumn(tb, Column("ts", Int64()))
	val := AddColumn(tb, Column("val", Int64()))
	tbl := tb.Build()

	// Scalar CTE + Recursive CTE + DISTINCT ON + WINDOW + QUALIFY + GROUP BY ROLLUP/CUBE/GROUPING SETS + WITH FILL + INTERPOLATE + FETCH + FORMAT
	q1 := From(tbl).
		WithExpr("scale", Literal(Int64(), 10)).
		DistinctOn(grp).
		Select(
			grp,
			As(WindowOver(FuncWindowExpr[uint64]("row_number"), WindowSpec{WindowName: "w"}), "rn"),
			ts,
			val,
		).
		Window("w", WindowSpec{PartitionBy: []AnyExpr{grp}, OrderBy: []Order{Asc(ts)}}).
		Qualify(Gt(WindowOver(FuncWindowExpr[uint64]("row_number"), WindowSpec{WindowName: "w"}), uint64(0))).
		OrderBy(
			Asc(grp).NullsFirst().Collate("en_US"),
			Desc(ts).NullsLast().WithFill(FillFrom(Literal(Int64(), 0)), FillTo(Literal(Int64(), 10)), FillStep(Literal(Int64(), 1)), FillStaleness(Literal(Int64(), 2))),
		).
		Interpolate(InterpolateAs("val", Literal(Int64(), 0))).
		FetchFirst(5, FetchWithTies()).
		Format("JSON")

	c1 := compileSQL(t, q1, PrettySQL())
	if strings.ReplaceAll(c1.Statement, "\n", " ") != compileSQL(t, q1).Statement {
		t.Fatalf("PrettySQL altered tokens:\n%s", c1.Statement)
	}
	requireFragments(t, c1.Statement,
		"WITH 10 AS `scale`",
		"SELECT DISTINCT ON (`events`.`grp`)",
		"\nWINDOW `w` AS (PARTITION BY `events`.`grp`\nORDER BY `events`.`ts` ASC)",
		"\nQUALIFY (row_number() OVER `w` > {orm_param1:UInt64})",
		"\nORDER BY `events`.`grp` ASC NULLS FIRST COLLATE 'en_US', `events`.`ts` DESC NULLS LAST\nWITH FILL\nFROM 0 TO 10 STEP 1 STALENESS 2",
		"\nINTERPOLATE (`val` AS 0)",
		"\nFETCH FIRST 5 ROWS WITH TIES",
		"\nFORMAT JSON",
	)

	// Recursive CTE + UNION/EXCEPT/INTERSECT + GROUP BY modes + LIMIT WITH TIES + LIMIT BY expr
	rec := NewRecursiveCTE("rec", Select(As(Literal(Int64(), 1), "n")).UnionAll(Select(Literal(Int64(), 2))))
	b1 := From(tbl).Select(grp, val).GroupByAll()
	b2 := From(tbl).Select(grp, val).GroupByRollup(grp, val)
	b3 := From(tbl).Select(grp, val).GroupByCube(grp, val)
	b4 := From(tbl).Select(grp, val).GroupByGroupingSets([]AnyExpr{grp}, []AnyExpr{val}, []AnyExpr{}).WithTotals()
	b5 := From(tbl).Select(grp, val).GroupBy(grp, val).WithRollup().WithTotals()
	b6 := From(tbl).Select(grp, val).GroupBy(grp, val).WithCube()
	b7 := From(tbl).Select(grp, val).OrderByAll(OrderAllDesc(), OrderAllNullsLast()).Interpolate().LimitByExpr(Param(UInt64(), 2), grp).LimitWithTies(10)

	for _, tc := range []struct {
		q    Query[MergeTree]
		want []string
	}{
		{b1, []string{"GROUP BY ALL"}},
		{b2, []string{"GROUP BY ROLLUP(`events`.`grp`, `events`.`val`)"}},
		{b3, []string{"GROUP BY CUBE(`events`.`grp`, `events`.`val`)"}},
		{b4, []string{"GROUP BY GROUPING SETS ((`events`.`grp`), (`events`.`val`), ())", "WITH TOTALS"}},
		{b5, []string{"GROUP BY `events`.`grp`, `events`.`val`", "WITH ROLLUP", "WITH TOTALS"}},
		{b6, []string{"GROUP BY `events`.`grp`, `events`.`val`", "WITH CUBE"}},
		{b7, []string{"ORDER BY ALL DESC NULLS LAST", "INTERPOLATE", "LIMIT {orm_param1:UInt64} BY `events`.`grp`", "LIMIT 10 WITH TIES"}},
	} {
		out := compileSQL(t, tc.q, PrettySQL())
		requireFragments(t, out.Statement, tc.want...)
	}

	recQ := Select(Literal(Int64(), 1)).WithRecursive(rec)
	requireFragments(t, compileSQL(t, recQ).Statement, "WITH RECURSIVE `rec` AS ((SELECT 1 AS `n`) UNION ALL (SELECT 2))")

	// Set operations
	s1 := From(tbl).Select(id)
	s2 := From(tbl).Select(id)
	setQ := s1.Union(s2).Except(s2).ExceptAll(s2).ExceptDistinct(s2).Intersect(s2).IntersectAll(s2).IntersectDistinct(s2)
	setPretty := compileSQL(t, setQ, PrettySQL())
	requireFragments(t, setPretty.Statement, "\nUNION (", "\nEXCEPT (", "\nEXCEPT ALL (", "\nEXCEPT DISTINCT (", "\nINTERSECT (", "\nINTERSECT ALL (", "\nINTERSECT DISTINCT (")

	// FETCH NEXT & LIMIT BY OFFSET expr
	fnQ := From(tbl).Select(id).OrderBy(Asc(id)).LimitByOffsetExpr(Param(UInt64(), 3), Param(UInt64(), 1), grp).Offset(2).FetchNextExpr(Param(UInt64(), 5))
	requireFragments(t, compileSQL(t, fnQ).Statement, "LIMIT {orm_param1:UInt64} OFFSET {orm_param2:UInt64} BY `events`.`grp` OFFSET 2 ROWS FETCH NEXT {orm_param3:UInt64} ROWS ONLY")
}

func TestExtendedJoinsAndNullabilityInvariant(t *testing.T) {
	tLeft := NewTableBuilder("left_t", Memory{})
	lid := AddColumn(tLeft, Column("id", UInt64()))
	lval := AddColumn(tLeft, Column("lval", String()))
	left := tLeft.Build()

	tRight := NewTableBuilder("right_t", Memory{})
	rid := AddColumn(tRight, Column("id", UInt64()))
	rval := AddColumn(tRight, Column("rval", String()))
	right := tRight.Build()

	// SEMI and ANTI joins MUST NOT require JoinedNullable on surviving side.
	for _, q := range []Query[Memory]{
		LeftSemiJoin(From(left), right, EqExpr(lid, rid)).Select(lid, lval),
		RightSemiJoin(From(left), right, EqExpr(lid, rid)).Select(rid, rval),
		LeftAntiJoin(From(left), right, EqExpr(lid, rid)).Select(lid, lval),
		RightAntiJoin(From(left), right, EqExpr(lid, rid)).Select(rid, rval),
		PasteJoin(From(left), right).Select(lid, As(rid, "rid")),
	} {
		c := compileSQL(t, q, PrettySQL())
		if c.ForcedSettings["join_use_nulls"] != nil {
			t.Fatalf("unexpected join_use_nulls on %s", c.Statement)
		}
	}

	// NATURAL and USING do not require ON.
	nat := From(left).InnerJoin(right, nil, Natural()).Select(lid)
	requireFragments(t, compileSQL(t, nat, PrettySQL()).Statement, "\nNATURAL INNER JOIN `right_t`")

	usg := From(left).LeftJoinUsing(right, []string{"id"}).Select(lid, JoinedNullable(Scope(right), rval))
	requireFragments(t, compileSQL(t, usg, PrettySQL()).Statement, "\nLEFT JOIN `right_t` USING (`id`)")

	// LeftJoinUsing STILL forces JoinedNullable on the nullable right side!
	if _, err := From(left).LeftJoinUsing(right, []string{"id"}).Select(lid, rval).ToSQL(); err == nil {
		t.Fatal("expected JoinedNullable error for LeftJoinUsing right-side projection")
	}

	// Scoped variants
	qSemi, sSemi := From(left).LeftSemiJoinScoped(right, EqExpr(lid, rid), WithMatchMarker("_m"))
	requireFragments(t, compileSQL(t, qSemi.Select(lid, sSemi.IsMatched())).Statement, "LEFT SEMI JOIN (SELECT *, toUInt8(1) AS `_m` FROM `right_t`)")
	_, _ = RightSemiJoinScoped(From(left), right, EqExpr(lid, rid))
	_, _ = LeftAntiJoinScoped(From(left), right, EqExpr(lid, rid))
	_, _ = RightAntiJoinScoped(From(left), right, EqExpr(lid, rid))
	_, _ = PasteJoinScoped(From(left), right)
}

func TestExtendedQueryValidationAndConcurrency(t *testing.T) {
	tb := NewTableBuilder("items", Memory{})
	id := AddColumn(tb, Column("id", UInt64()))
	tbl := tb.Build()
	unbound := Column("unbound", UInt64())

	// columnRefs & buildError must catch unbound columns / errors in all new clauses.
	badQueries := []struct {
		q    Query[Memory]
		want string
	}{
		{From(tbl).Select(id).WithExpr("x", unbound), "unbound column"},
		{From(tbl).Select(id).WithExpr("bad-cte", LiteralAny(1)), "identifier"},
		{From(tbl).Select(id).DistinctOn(), "at least one"},
		{From(tbl).Select(id).DistinctOn(unbound), "unbound column"},
		{From(tbl).Select(id).GroupByRollup(), "requires expressions"},
		{From(tbl).Select(id).GroupByRollup(unbound), "unbound column"},
		{From(tbl).Select(id).GroupByCube(), "requires expressions"},
		{From(tbl).Select(id).GroupByCube(unbound), "unbound column"},
		{From(tbl).Select(id).GroupByGroupingSets(), "requires sets"},
		{From(tbl).Select(id).GroupByGroupingSets([]AnyExpr{unbound}), "unbound column"},
		{From(tbl).Select(id).Window("bad-w", WindowSpec{}), "identifier"},
		{From(tbl).Select(id).Window("w", WindowSpec{PartitionBy: []AnyExpr{unbound}}), "unbound column"},
		{From(tbl).Select(id).Window("w", WindowSpec{OrderBy: []Order{Asc(id).WithFill(FillTo(unbound))}}), "unbound column"},
		{From(tbl).Select(id).Qualify(Gt(unbound, uint64(0))), "unbound column"},
		{From(tbl).Select(id).OrderBy(Asc(id).WithFill(FillStep(unbound))), "unbound column"},
		{From(tbl).Select(id).OrderBy(Asc(id).WithFill(FillStaleness(unbound))), "unbound column"},
		{From(tbl).Select(id).OrderBy(Asc(id).Collate("bad\x00loc")), "COLLATE"},
		{From(tbl).Select(id).OrderBy(Asc(id)).Interpolate(InterpolateAs("id", unbound)), "unbound column"},
		{From(tbl).Select(id).OrderBy(Asc(id)).Interpolate(InterpolateAs("bad-col", LiteralAny(1))), "identifier"},
		{From(tbl).Select(id).LimitByExpr(unbound, id), "unbound column"},
		{From(tbl).Select(id).LimitByOffsetExpr(LiteralAny(1), unbound, id), "unbound column"},
		{From(tbl).Select(id).LimitByOffsetExpr(LiteralAny(1), nil, id), "missing expression"},
		{From(tbl).Select(id).FetchFirstExpr(unbound), "unbound column"},
		{From(tbl).Select(id).Format("bad fmt"), "format"},
		{From(tbl).Select(id).InnerJoin(tbl.As("b"), nil, JoinUsing()), "at least one column"},
		{From(tbl).Select(id).InnerJoin(tbl.As("b"), nil, JoinUsing("bad col")), "identifier"},
		// FORMAT rejected in non-root contexts:
		{From(tbl).Select(SubqueryExpr[uint64](From(tbl).Select(id).Format("JSON"))), "FORMAT is only allowed"},
	}
	for i, tc := range badQueries {
		if _, err := tc.q.ToSQL(); err == nil {
			t.Fatalf("case %d: expected error containing %q", i, tc.want)
		} else {
			requireValidation(t, err, tc.want)
		}
	}

	// CountQuery rejects Format
	if _, err := From(tbl).Select(id).Format("JSON").CountQuery().ToSQL(); err == nil {
		t.Fatal("expected CountQuery to reject Format")
	}

	// Concurrent derivation of shared base query must be race-free.
	base := From(tbl).Select(id).WithExpr("x", LiteralAny(1)).Window("w", WindowSpec{PartitionBy: []AnyExpr{id}}).Qualify(Gt(id, uint64(0)))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 16 {
				q := base.WithExpr("y", LiteralAny(i)).Qualify(Lt(id, uint64(100))).OrderBy(Asc(id).WithFill(FillStep(LiteralAny(1)))).Format("JSON")
				if _, err := q.ToSQL(PrettySQL()); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}
