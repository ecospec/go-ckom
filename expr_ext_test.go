package ckom

import (
	"strings"
	"sync"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestExtendedExpressions(t *testing.T) {
	tb := NewTableBuilder("items", MergeTree{})
	id := AddColumn(tb, Column("id", Int64()))
	name := AddColumn(tb, Column("name", String()))
	fixed := AddColumn(tb, Column("code", FixedString(4)))
	arr := AddColumn(tb, Column("tags", Array(String())))
	mp := AddColumn(tb, Column("attrs", Map(String(), Int64())))
	dt := AddColumn(tb, Column("created_at", DateTime()))
	opt := AddColumn(tb, Column("opt", Nullable(Int64())))
	tbl := tb.Build()
	q := From(tbl)

	searchedCase := Case[string]().
		When(Gt(id, 10)).Then(Literal(String(), "big")).
		When(Gt(id, 0)).Then(Literal(String(), "small")).
		Else(Literal(String(), "nonpos")).
		End()
	simpleCase := CaseValue[string](id).
		When(Literal(Int64(), 1)).Then(Literal(String(), "one")).
		Else(Literal(String(), "other")).
		End()
	if info, ok := ExprTypeInfo(searchedCase); !ok || info.Kind() != "String" {
		t.Fatalf("unexpected CASE type: %v, %v", info, ok)
	}

	sub := From(tbl).Select(id)
	out := compileSQL(t, q.Select(
		As(searchedCase, "c1"),
		As(simpleCase, "c2"),
		As(IntervalExpr(id, cktype.Day), "iv_expr"),
		As(IntervalLit(7, cktype.Hour), "iv_lit"),
		As(Extract[uint16]("year", dt), "yr"),
		As(NotBetween(id, 1, 5), "nb"),
		As(NotBetweenExpr(id, Literal(Int64(), 1), Literal(Int64(), 5)), "nbe"),
		As(GlobalIn(id, []int64{1, 2}), "gin"),
		As(GlobalNotIn(id, []int64{3, 4}), "gnin"),
		As(GlobalInExprs(id, Literal(Int64(), 1), Literal(Int64(), 2)), "gine"),
		As(GlobalNotInExprs(id, Literal(Int64(), 3)), "gnine"),
		As(GlobalInSubquery(id, sub), "gins"),
		As(GlobalNotInSubquery(id, sub), "gnins"),
		As(IsDistinctFrom(opt, cktype.Null[int64]()), "idf"),
		As(IsNotDistinctFromExpr(opt, NullLiteral[int64]()), "indf"),
		As(IsTrue(Gt(id, 0)), "it"),
		As(IsFalse(Gt(id, 0)), "if"),
		As(IsUnknown(EqExpr(opt, Cast(Literal(Int64(), 1), Nullable(Int64())))), "iu"),
		As(IsNotTrue(Gt(id, 0)), "int"),
		As(IsNotFalse(Gt(id, 0)), "inf"),
		As(IsNotUnknown(Gt(id, 0)), "inu"),
		As(Regexp(fixed, "^abc.*def$"), "rx"),
		As(NotRegexp(name, "bad"), "nrx"),
		As(SimilarTo(name, "a%"), "sim"),
		As(NotSimilarTo(name, "b%"), "nsim"),
		As(Div[int64](id, Literal(Int64(), 2)), "dv"),
		As(Mod[int64](id, Literal(Int64(), 3)), "md"),
		As(EqAny(id, sub), "ea"),
		As(NeqAny(id, sub), "nea"),
		As(LtAny(id, sub), "la"),
		As(LteAny(id, sub), "lea"),
		As(GtAny(id, sub), "ga"),
		As(GteAny(id, sub), "gea"),
		As(EqAll(id, sub), "eall"),
		As(NeqAll(id, sub), "neall"),
		As(LtAll(id, sub), "lall"),
		As(LteAll(id, sub), "leall"),
		As(GtAll(id, sub), "gall"),
		As(GteAll(id, sub), "geall"),
		As(IndexExpr[string](arr, LiteralAny(1)), "idx_arr"),
		As(IndexExpr[int64](mp, Literal(String(), "k")), "idx_map"),
		As(ArrayLiteral(Literal(Int64(), 1), Literal(Int64(), 2)), "arr_lit"),
		As(ArrayLiteralAny(LiteralAny(1), LiteralAny("x")), "arr_any"),
		As(FuncExpr[[]string]("arrayFilter", Lambda([]string{"x"}, GtExpr(FuncExpr[int64]("length", Column("x", String())), Literal(Int64(), 0))), arr), "lam"),
		As(TryCast(name, Int32()), "tc"),
		As(CurrentDate(), "cd"),
		As(CurrentTimestamp(), "ct"),
		As(CurrentUser(), "cu"),
	).Where(GlobalInOpt(id, []int64{}), GlobalNotInOpt(id, nil)))

	requireFragments(t, out.Statement,
		"CASE WHEN (`items`.`id` > {orm_param1:Int64}) THEN 'big' WHEN (`items`.`id` > {orm_param2:Int64}) THEN 'small' ELSE 'nonpos' END",
		"CASE `items`.`id` WHEN 1 THEN 'one' ELSE 'other' END",
		"INTERVAL (`items`.`id`) DAY",
		"INTERVAL 7 HOUR",
		"EXTRACT(YEAR FROM `items`.`created_at`)",
		"(`items`.`id` NOT BETWEEN {orm_param3:Int64} AND {orm_param4:Int64})",
		"(`items`.`id` NOT BETWEEN 1 AND 5)",
		"(`items`.`id` GLOBAL IN {orm_param5:Array(Int64)})",
		"(`items`.`id` GLOBAL NOT IN {orm_param6:Array(Int64)})",
		"(`items`.`id` GLOBAL IN (1, 2))",
		"(`items`.`id` GLOBAL NOT IN (3))",
		"(`items`.`id` GLOBAL IN (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` GLOBAL NOT IN (SELECT `items`.`id` FROM `items`))",
		"(`items`.`opt` IS DISTINCT FROM NULL)",
		"(`items`.`opt` IS NOT DISTINCT FROM NULL)",
		"((`items`.`id` > {orm_param7:Int64}) IS TRUE)",
		"((`items`.`id` > {orm_param8:Int64}) IS FALSE)",
		"((`items`.`opt` = CAST(1 AS Nullable(Int64))) IS UNKNOWN)",
		"((`items`.`id` > {orm_param9:Int64}) IS NOT TRUE)",
		"((`items`.`id` > {orm_param10:Int64}) IS NOT FALSE)",
		"((`items`.`id` > {orm_param11:Int64}) IS NOT UNKNOWN)",
		"(`items`.`code` REGEXP {orm_param12:String})",
		"NOT (`items`.`name` REGEXP {orm_param13:String})",
		"(`items`.`name` SIMILAR TO {orm_param14:String})",
		"(`items`.`name` NOT SIMILAR TO {orm_param15:String})",
		"(`items`.`id` DIV 2)",
		"(`items`.`id` MOD 3)",
		"(`items`.`id` = ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` != ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` < ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` <= ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` > ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` >= ANY (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` = ALL (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` != ALL (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` < ALL (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` <= ALL (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` > ALL (SELECT `items`.`id` FROM `items`))",
		"(`items`.`id` >= ALL (SELECT `items`.`id` FROM `items`))",
		"`items`.`tags`[1]",
		"`items`.`attrs`['k']",
		"[1, 2]",
		"[1, 'x']",
		"arrayFilter((x) -> (length(`x`) > 0), `items`.`tags`)",
		"accurateCastOrNull(`items`.`name`, 'Int32')",
		"CURRENT_DATE",
		"CURRENT_TIMESTAMP",
		"CURRENT_USER",
	)

	// IndexExpr type inference
	if info, ok := ExprTypeInfo(IndexExpr[string](arr, LiteralAny(1))); !ok || info.Kind() != "String" {
		t.Fatalf("expected Array element type String, got %v, %v", info, ok)
	}
	if info, ok := ExprTypeInfo(IndexExpr[int64](mp, Literal(String(), "k"))); !ok || info.Kind() != "Int64" {
		t.Fatalf("expected Map value type Int64, got %v, %v", info, ok)
	}
	if info, ok := ExprTypeInfo(TryCast(name, Int32())); !ok || info.String() != "Nullable(Int32)" {
		t.Fatalf("expected Nullable(Int32), got %v, %v", info, ok)
	}
	if !isOmitted(RegexpOpt(name, nil)) || !isOmitted(NotRegexpOpt(name, nil)) ||
		!isOmitted(SimilarToOpt(name, nil)) || !isOmitted(NotSimilarToOpt(name, nil)) ||
		!isOmitted(GlobalNotInOpt(id, nil)) {
		t.Fatal("expected omitted predicate for nil optional value")
	}

	// Column transformers
	txSQL := compileSQL(t, q.Select(
		AllExcept("opt").Replace(As(Literal(Int64(), 0), "id")).Apply("toString"),
		ColumnsMatch("^a").Except("attrs").Replace(As(Literal(Int64(), 1), "x")).Apply("length"),
		Star().From("items").Except("name"),
	), PrettySQL())
	requireFragments(t, txSQL.Statement,
		"* EXCEPT(`opt`) REPLACE(0 AS `id`) APPLY(toString)",
		"COLUMNS('^a') EXCEPT(`attrs`) REPLACE(1 AS `x`) APPLY(length)",
		"`items`.* EXCEPT(`name`)",
	)
	if strings.Contains(txSQL.Statement, "\nEXCEPT(") {
		t.Fatalf("PrettySQL must not split column transformer EXCEPT(: %s", txSQL.Statement)
	}
}

func TestWindowFilterNullsAndCastInvariant(t *testing.T) {
	tb := NewTableBuilder("ledger", MergeTree{})
	acct := AddColumn(tb, Column("acct", String()))
	amt := AddColumn(tb, Column("amt", Decimal(18, 2)))
	seq := AddColumn(tb, Column("seq", UInt64()))
	q := From(tb.Build())

	sumCall := CastWindow(FuncWindowExpr[cktype.Decimal]("sum", amt), Decimal(38, 2).TypeInfo())
	filtered := Filter(sumCall, Gt(seq, uint64(0)))
	filteredOmitted := Filter(sumCall, EqOpt(seq, nil))
	withNulls := IgnoreNulls(Filter(FuncWindowExpr[cktype.Decimal]("any", amt), Gt(seq, uint64(0))))
	withRespect := RespectNulls(FuncWindowExpr[cktype.Decimal]("any", amt))
	namedOver := WindowOver(withNulls, WindowSpec{WindowName: "w"})
	groupedOver := WindowOver(withRespect, WindowSpec{
		PartitionBy: []AnyExpr{acct},
		OrderBy:     []Order{AscNullsFirst(seq)},
		Frame:       GroupsBetween(Preceding(1), CurrentRow()),
	})
	groupsOnly := WindowOver(FuncWindowExpr[uint64]("count"), WindowSpec{
		OrderBy: []Order{DescNullsLast(seq)},
		Frame:   Groups(UnboundedPreceding()),
	})

	out := compileSQL(t, q.Select(
		As(filtered, "no_over"),
		As(filteredOmitted, "omitted_filter"),
		As(WindowOver(filtered, WindowSpec{PartitionBy: []AnyExpr{acct}}), "over_cast_inside"),
		As(CastWindow(Filter(FuncWindowExpr[cktype.Decimal]("sum", amt), Gt(seq, uint64(1))), Decimal(38, 2).TypeInfo()), "cast_after_filter"),
		As(namedOver, "named"),
		As(groupedOver, "grouped"),
		As(groupsOnly, "groups_only"),
	).Window("w", WindowSpec{PartitionBy: []AnyExpr{acct}, OrderBy: []Order{Asc(seq)}}))

	requireFragments(t, out.Statement,
		"CAST(sum(`ledger`.`amt`) FILTER (WHERE (`ledger`.`seq` > {orm_param1:UInt64})) AS Decimal(38, 2)) AS `no_over`",
		"CAST(sum(`ledger`.`amt`) AS Decimal(38, 2)) AS `omitted_filter`",
		"CAST(sum(`ledger`.`amt`) FILTER (WHERE (`ledger`.`seq` > {orm_param2:UInt64})) OVER (PARTITION BY `ledger`.`acct`) AS Decimal(38, 2)) AS `over_cast_inside`",
		"CAST(sum(`ledger`.`amt`) FILTER (WHERE (`ledger`.`seq` > {orm_param3:UInt64})) AS Decimal(38, 2)) AS `cast_after_filter`",
		"any(`ledger`.`amt`) FILTER (WHERE (`ledger`.`seq` > {orm_param4:UInt64})) IGNORE NULLS OVER `w` AS `named`",
		"any(`ledger`.`amt`) RESPECT NULLS OVER (PARTITION BY `ledger`.`acct` ORDER BY `ledger`.`seq` ASC NULLS FIRST GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW) AS `grouped`",
		"count() OVER (ORDER BY `ledger`.`seq` DESC NULLS LAST GROUPS UNBOUNDED PRECEDING) AS `groups_only`",
	)
}

func TestExtendedExpressionValidationAndConcurrency(t *testing.T) {
	tb := NewTableBuilder("t", Memory{})
	id := AddColumn(tb, Column("id", Int64()))
	opt := AddColumn(tb, Column("opt", Nullable(Int64())))
	tbl := tb.Build()
	subMulti := From(tbl).Select(id, As(id, "id2"))

	badExprs := []AnyExpr{
		Case[int64]().End(),
		Case[int64]().When(Gt(id, 0)).Then(Literal(Int64(), 1)).Else(Literal(Int64(), 2)).Else(Literal(Int64(), 3)).End(),
		CaseValue[int64](nil).When(LiteralAny(1)).Then(Literal(Int64(), 1)).End(),
		IntervalExpr(LiteralAny(1), cktype.IntervalUnit(99)),
		IntervalLit(1, cktype.IntervalUnit(99)),
		Extract[int64]("bad part", id),
		NotBetweenExpr(opt, NullLiteral[int64](), Cast(Literal(Int64(), 2), Nullable(Int64()))),
		EqAny(id, subMulti),
		EqAll(id, nil),
		Lambda(nil, id),
		Lambda([]string{"x", "x"}, id),
		Lambda([]string{"bad name"}, id),
		Filter[int](nil, Gt(id, 0)),
		IgnoreNulls[int](nil),
		RespectNulls[int](nil),
		AllExcept(),
		AllExcept("bad col"),
		AllReplace(LiteralAny(1)), // missing alias
		AllApply("bad fn"),
		ColumnsMatch("a").Except(),
		TryCast(id, DataType[int]{}),
	}
	for _, bad := range badExprs {
		if _, err := From(tbl).Select(bad).ToSQL(); err == nil {
			t.Fatalf("expected validation error for %T", bad)
		}
	}

	// Unbound ref inside Filter / Case / Order.WithFill must be rejected.
	unbound := Column("missing", Int64())
	for _, q := range []Query[Memory]{
		From(tbl).Select(Filter(FuncWindowExpr[int64]("sum", id), Gt(unbound, 0))),
		From(tbl).Select(Case[int64]().When(Gt(unbound, 0)).Then(id).End()),
		From(tbl).Select(id).OrderBy(Asc(id).WithFill(FillFrom(unbound))),
	} {
		_, err := q.ToSQL()
		requireValidation(t, err, "unbound column")
	}

	// Concurrent derivation from shared CaseBuilder and StarExpr must be race-free.
	baseCase := Case[int64]().When(Gt(id, 0)).Then(id)
	baseStar := AllExcept("a")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 16 {
				c := baseCase.When(Lt(id, int64(j))).Then(Literal(Int64(), int64(i))).Else(Literal(Int64(), 0)).End()
				s := baseStar.Except("b").Replace(As(Literal(Int64(), int64(j)), "id"))
				if _, err := From(tbl).Select(c, s).ToSQL(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}
