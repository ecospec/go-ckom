package ckom

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/ir"
)

func compileSQL[E Engine](t *testing.T, q Query[E], opts ...ToSQLOption) CompiledQuery {
	t.Helper()
	c, err := q.ToSQL(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func requireFragments(t *testing.T, sql string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(sql, fragment) {
			t.Errorf("missing %q in %s", fragment, sql)
		}
	}
}

func TestBFloat16IsNumeric(t *testing.T) {
	requireNumericType[cktype.BFloat16](t, BFloat16())
}

func requireNumericType[T Numeric](t *testing.T, typ DataType[T]) {
	t.Helper()
	if !typ.TypeInfo().IsNumeric() {
		t.Fatalf("%s is not a numeric ClickHouse type", typ)
	}
}

func TestExpressionBridgesAndRawFragments(t *testing.T) {
	n, txt := UInt64(), String()
	param := Param(n, 42)
	untyped := FuncExpr[uint64]("identity", param)
	typed := TypedFuncExpr[uint64]("identity", n.TypeInfo(), param)
	withType := WithExprType(untyped, n.TypeInfo())
	if typ, ok := ExprTypeInfo(withType); !ok || !typ.Equal(n.TypeInfo()) {
		t.Fatal(typ, ok)
	}
	if _, ok := ExprTypeInfo(untyped); ok {
		t.Fatal("untyped call has metadata")
	}
	if _, ok := ExprTypeInfo(nil); ok {
		t.Fatal("nil expression has metadata")
	}
	raw := JoinFragments("", RawFragment("("), IdentifierFragment("x"), RawFragment(" + "),
		TypedParamFragment(n, 50), RawFragment(" + "), SubqueryFragment(Select(Literal(n, 8))), RawFragment(")"))
	expr := RawExpr(raw, n)
	opts := []AnyExpr{
		expr, RawExprWithTypeInfo[string](QualifiedIdentifierFragment("db", "t"), txt.TypeInfo()),
		JoinFragments(", ", ExprFragment(LiteralAny(11)), ParamFragment("abc")),
		UnaryExpr[uint64]("-", Literal(n, 4)), BinaryExpr[uint64]("+", Literal(n, 1), Literal(n, 2)),
		As(typed, "typed"), AsAny(DistinctFuncExpr[uint64]("uniq", Literal(n, 3)), "d"),
		ParametricFuncExpr[uint64]("quantile", []AnyExpr{LiteralAny(0.5)}, Literal(n, 4)),
		Cast(Literal(n, 2), String()), CastToTypeInfo[uint64](Literal(txt, "2"), n.TypeInfo()),
		SubqueryExpr[uint64](Select(Literal(n, 3))), SubqueryExpr[uint64](Select(Literal(n, 4)), n.TypeInfo()),
		TupleExpr[Pair[uint64, string]](Tuple2(n, txt).TypeInfo(), Literal(n, 1), Literal(txt, "2")),
		TupleExpr[uint64](TypeInfo{}, Literal(n, 5)), NullLiteral[int](),
	}
	out := compileSQL(t, Select(opts...))
	requireFragments(t, out.Statement,
		"(`x` + {orm_param1:UInt64} + (SELECT 8))", "`db`.`t`", "11, {orm_param2:String}", "-(4)", "(1 + 2)",
		"identity({orm_param3:UInt64}) AS `typed`", "uniq(DISTINCT 3) AS `d`", "quantile(0.5)(4)",
		"CAST(2 AS String)", "CAST('2' AS UInt64)", "(SELECT 3), (SELECT 4), (1, '2'), tuple(5), NULL")
	if out.HTTPParams["orm_param2"] != "abc" || out.Params["orm_param3"] != uint64(42) {
		t.Fatal(out)
	}
	for _, tc := range []struct {
		e    AnyExpr
		want string
	}{
		{RawExpr[int](Fragment{}), "missing expression"}, {RawExpr[int](RawFragment("")), "empty SQL fragment"},
		{RawExpr[int](RawFragment("1; SELECT 2")), "multiple statements"},
		{IdentifierFragment("bad-name"), "identifier"}, {QualifiedIdentifierFragment(), "at least one"},
		{JoinFragments(";", RawFragment("1"), RawFragment("2")), "separator"}, {JoinFragments("", Fragment{}), "missing expression"},
		{SubqueryFragment(nil), "missing SELECT"}, {ExprFragment(nil), "missing expression"}, {SubqueryExpr[int](nil), "missing SELECT"},
		{SubqueryExpr[int](Select(ParamAny(1)), n.TypeInfo(), n.TypeInfo()), "at most one"},
		{RawExpr(RawFragment("1"), Int8(), Int8()), "at most one"}, {RawExpr(RawFragment("1"), DataType[int]{}), "missing ClickHouse"},
		{Cast(LiteralAny(1), DataType[int]{}), "missing ClickHouse"}, {CastToTypeInfo[int](LiteralAny(1), TypeInfo{}), "missing ClickHouse"},
		{UnaryExpr[int]("DROP", LiteralAny(1)), "unary"}, {BinaryExpr[int]("?", LiteralAny(1), LiteralAny(2)), "binary"},
		{TypedFuncExpr[uint64]("bad name", n.TypeInfo(), param), "function"}, {FuncExpr[int]("identity", nil), "missing expression"},
		{DistinctFuncExpr[uint64]("uniq"), "DISTINCT requires"},
		{AsAny(param, "bad alias"), "identifier"}, {AsAny(nil, "ok"), "missing expression"},
		{Param(DataType[int]{}, 3), "missing ClickHouse"}, {Literal(DataType[int]{}, 3), "missing ClickHouse"},
		{ParamAny(struct{}{}), "cannot infer"}, {LiteralAny(nil), "non-null"},
	} {
		_, err := Select(tc.e).ToSQL()
		requireValidation(t, err, tc.want)
	}
}

func TestJSONExpressions(t *testing.T) {
	tb := NewTableBuilder("docs", Memory{})
	doc := AddColumn(tb, Column("doc", JSON(JSONHintPath("a.b", UInt64()))))
	q := From(tb.Build())
	implicit := JSONPathExpr[uint64](doc, "a.b")
	typ, ok := ExprTypeInfo(implicit)
	if !ok || typ.Kind() != "UInt64" {
		t.Fatal(typ, ok)
	}
	out := compileSQL(t, q.Select(
		implicit, JSONPathExpr(doc, "d", String()), JSONMergedExpr[string](doc, "a.b"), JSONArrayExpr(doc, "a", UInt8()),
		JSONArrayExpr[any](doc, "raw"), JSONHintCastExpr(doc, "e", UInt64()), JSONDynamicCastExpr(doc, "f", String()), JSONSubobjectExpr(doc, "g"),
	))
	requireFragments(t, out.Statement, "`docs`.`doc`.a.b", "`doc`.d", "`doc`.@a.b", "`doc`.a[]", "`doc`.raw[]",
		"CAST(`docs`.`doc`.e AS UInt64)", "`doc`.f.:String", "`doc`.^g")
	for _, x := range []AnyExpr{
		JSONPathExpr[int](doc, "a;SELECT"), JSONMergedExpr[int](doc, "x", DataType[int]{}), JSONArrayExpr(doc, "a", UInt8(), UInt8()),
		JSONHintCastExpr(doc, "x", DataType[int]{}), JSONDynamicCastExpr(doc, "x", DataType[int]{}), JSONSubobjectExpr(nil, "x"),
	} {
		_, err := q.Select(x).ToSQL()
		requireValidation(t, err, "")
	}
}

func TestWindowEnumParity(t *testing.T) {
	runtimeWant(t, WindowRows, WindowFrameMode(ir.FrameRows))
	runtimeWant(t, WindowRange, WindowFrameMode(ir.FrameRange))
	runtimeWant(t, WindowUnboundedPreceding, WindowBoundKind(ir.BoundUnboundedPreceding))
	runtimeWant(t, WindowPreceding, WindowBoundKind(ir.BoundPreceding))
	runtimeWant(t, WindowCurrentRow, WindowBoundKind(ir.BoundCurrentRow))
	runtimeWant(t, WindowFollowing, WindowBoundKind(ir.BoundFollowing))
	runtimeWant(t, WindowUnboundedFollowing, WindowBoundKind(ir.BoundUnboundedFollowing))
}

func TestWindowsApplyOverBeforeCasts(t *testing.T) {
	u := UInt64()
	row := Param(u, 7)
	window := WithWindowType(FuncWindowExpr[uint64]("count"), u.TypeInfo())
	w := CastWindow(CastWindow(window, u.TypeInfo()), Int64().TypeInfo())
	framed := WindowOver(w, WindowSpec{
		PartitionBy: []AnyExpr{row}, OrderBy: []Order{Desc(Literal(u, 8))},
		Frame: RowsBetween(UnboundedPreceding(), CurrentRow()),
	})
	ranged := WindowOver(ParametricWindowExpr[uint64]("quantile", []AnyExpr{LiteralAny(0.5)}, row),
		WindowSpec{OrderBy: []Order{Asc(row)}, Frame: RangeBetween(Preceding(2), Following(3))})
	distinct := WindowOver(DistinctWindowExpr[uint64]("count", row), WindowSpec{})
	rowOnly := WindowOver(window, WindowSpec{Frame: Rows(UnboundedPreceding())})
	rangeOnly := WindowOver(window, WindowSpec{Frame: Range(CurrentRow())})
	toEnd := WindowOver(window, WindowSpec{Frame: RowsBetween(CurrentRow(), UnboundedFollowing())})
	out := compileSQL(t, Select(framed, ranged, distinct, rowOnly, rangeOnly, toEnd, w))
	if info, ok := ExprTypeInfo(framed); !ok || info.Kind() != "Int64" {
		t.Fatal(info, ok)
	}
	requireFragments(t, out.Statement,
		"CAST(CAST(count() OVER (PARTITION BY {orm_param1:UInt64} ORDER BY 8 DESC ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS UInt64) AS Int64)",
		"quantile(0.5)({orm_param2:UInt64}) OVER (ORDER BY {orm_param3:UInt64} ASC RANGE BETWEEN 2 PRECEDING AND 3 FOLLOWING)",
		"count(DISTINCT {orm_param4:UInt64}) OVER ()", "ROWS UNBOUNDED PRECEDING", "RANGE CURRENT ROW",
		"ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING", "CAST(CAST(count() AS UInt64) AS Int64)")
	for _, bad := range []AnyExpr{
		CastWindow[uint64](nil, u.TypeInfo()), WithWindowType[uint64](nil, u.TypeInfo()),
		WindowOver[uint64](nil, WindowSpec{}),
		WindowOver(window, WindowSpec{Frame: RowsBetween(Following(1), Preceding(1))}),
		WindowOver(window, WindowSpec{OrderBy: []Order{{}}}),
	} {
		_, err := Select(bad).ToSQL()
		requireValidation(t, err, "")
	}
}

func TestComparisonAndOptionalPredicates(t *testing.T) {
	u := UInt64()
	tb := NewTableBuilder("t", Memory{})
	id := AddColumn(tb, Column("id", u))
	n := AddColumn(tb, Column("n", Nullable(u)))
	ptrType, _ := DataTypeFromInfo[*uint64](u.TypeInfo())
	p := AddColumn(tb, Column("p", ptrType))
	q := From(tb.Build()).Select(id)
	one := uint64(1)
	other := Literal(u, 2)
	notNull := cktype.Some(uint64(2))
	predicates := []BoolExpr{
		Eq(id, 1), Neq(id, 1), Gt(id, 1), Gte(id, 1), Lt(id, 1), Lte(id, 1),
		EqExpr(id, other), NeqExpr(id, other), GtExpr(id, other), GteExpr(id, other), LtExpr(id, other), LteExpr(id, other),
		EqOpt(id, &one), NeqOpt(id, &one), GtOpt(id, &one), GteOpt(id, &one), LtOpt(id, &one), LteOpt(id, &one),
		NullSafeEq(n, cktype.Null[uint64]()), NullSafeEqExpr(n, NullLiteral[uint64]()), NullSafeEq(n, notNull),
		Between(id, 1, 2), BetweenExpr(id, other, other), IsNull(n), IsNotNull(n), NullSafeEq(p, nil),
		Not(Or(And(Eq(id, 1), EqOpt(id, nil)), Eq(id, 2))),
	}
	sql := compileSQL(t, q.Where(predicates...))
	requireFragments(t, sql.Statement, "WHERE", " != ", " > ", " >= ", " < ", " <= ", " <=> NULL", " <=> {", " BETWEEN ",
		" IS NULL", " IS NOT NULL", "NOT (", " OR ")
	omits := []BoolExpr{
		EqOpt(id, nil), NeqOpt(id, nil), GtOpt(id, nil), GteOpt(id, nil), LtOpt(id, nil), LteOpt(id, nil),
		Not(Or()), And(), Or(Not(And())), InOpt(id, nil), NotInOpt(id, []uint64{}),
	}
	if strings.Contains(compileSQL(t, q.Where(omits...).Having(omits...)).Statement, "WHERE") {
		t.Fatal("omitted predicates rendered")
	}
	for _, predicate := range []BoolExpr{
		Eq(p, nil), Neq(n, cktype.Null[uint64]()), Gt(n, cktype.Null[uint64]()), Gte(n, cktype.Null[uint64]()),
		Lt(n, cktype.None[uint64]()), Lte(n, cktype.Null[uint64]()), EqExpr(n, NullLiteral[uint64]()),
		EqExpr(n, Literal(Nullable(u), cktype.Null[uint64]())), EqExpr(n, As(NullLiteral[uint64](), "null")),
		EqExpr(n, Cast(NullLiteral[uint64](), Nullable(u))), EqExpr(n, CastToTypeInfo[cktype.Option[uint64]](NullLiteral[uint64](), Nullable(u).TypeInfo())),
		NullSafeEq(n, cktype.None[uint64]()), Between(n, cktype.Null[uint64](), notNull), nil,
	} {
		_, err := q.Where(predicate).ToSQL()
		requireValidation(t, err, "")
	}
	lifted := LiftNullable(id)
	if typ, ok := ExprTypeInfo(PassNullable(lifted)); !ok || !typ.IsNullable() {
		t.Fatal(typ, ok)
	}
}

func TestPatternsPreserveEscaping(t *testing.T) {
	s := String()
	tb := NewTableBuilder("t", Memory{})
	x := AddColumn(tb, Column("x", s))
	q := From(tb.Build())
	p := "%_\\"
	expr := Literal(s, p)
	patterns := []BoolExpr{
		Like(x, p), ILike(x, p), NotLike(x, p), NotILike(x, p),
		LikeExpr(x, expr), ILikeExpr(x, expr), NotLikeExpr(x, expr), NotILikeExpr(x, expr),
		LikeOpt(x, &p), ILikeOpt(x, &p), NotLikeOpt(x, &p), NotILikeOpt(x, &p),
		Contains(x, p), StartsWith(x, p), EndsWith(x, p), ContainsIgnoreCase(x, p), StartsWithIgnoreCase(x, p), EndsWithIgnoreCase(x, p),
		ContainsOpt(x, &p), StartsWithOpt(x, &p), EndsWithOpt(x, &p), ContainsIgnoreCaseOpt(x, &p), StartsWithIgnoreCaseOpt(x, &p), EndsWithIgnoreCaseOpt(x, &p),
	}
	out := compileSQL(t, q.Where(patterns...))
	requireFragments(t, out.Statement, " LIKE ", " ILIKE ", " NOT LIKE ", " NOT ILIKE ")
	escaped := "\\%\\_\\\\"
	for n, want := range map[string]string{
		"orm_param1": p, "orm_param9": "%" + escaped + "%", "orm_param10": escaped + "%", "orm_param11": "%" + escaped,
		"orm_param12": "%" + escaped + "%", "orm_param13": escaped + "%", "orm_param14": "%" + escaped,
		"orm_param15": "%" + escaped + "%", "orm_param16": escaped + "%", "orm_param17": "%" + escaped,
		"orm_param18": "%" + escaped + "%", "orm_param19": escaped + "%", "orm_param20": "%" + escaped,
	} {
		if out.Params[n] != want || out.HTTPParams[n] != strings.ReplaceAll(want, "\\", "\\\\") {
			t.Errorf("%s = %q, want %q. HTTP: %q", n, out.Params[n], want, out.HTTPParams[n])
		}
	}
	empty := ""
	if sql := compileSQL(t, q.Where(LikeOpt(x, nil), ILikeOpt(x, nil), NotLikeOpt(x, nil), NotILikeOpt(x, nil),
		ContainsOpt(x, nil), StartsWithOpt(x, nil), EndsWithOpt(x, nil), ContainsIgnoreCaseOpt(x, nil), StartsWithIgnoreCaseOpt(x, nil), EndsWithIgnoreCaseOpt(x, nil),
		ContainsOpt(x, &empty))); strings.Count(sql.Statement, " LIKE ") != 1 || sql.Params["orm_param1"] != "%%" {
		t.Fatal(sql)
	}
}

func TestMembershipAndArrayPredicates(t *testing.T) {
	tb := NewTableBuilder("t", Memory{})
	x := AddColumn(tb, Column("x", String()))
	arr := AddColumn(tb, Column("arr", Array(String())))
	q := From(tb.Build())
	sub := Select(Literal(String(), "other"))
	large := []string{strings.Repeat("😊", 10000), strings.Repeat("a", 20000), "last"}
	out := compileSQL(t, q.Where(
		In(x, large), NotIn(x, large), In(x, nil), NotIn(x, nil), InOpt(x, []string{"foo"}), NotInOpt(x, []string{"bar"}),
		InExprs(x, Literal(String(), "foo")), NotInExprs(x, Literal(String(), "bar")), InSubquery(x, sub), NotInSubquery(x, sub), Exists(sub), NotExists(sub),
		Has(arr, "foo"), HasExpr(arr, x), HasAll(arr, []string{"foo"}), HasAny(arr, []string{"foo"}), HasSubstr(arr, []string{"foo"}),
		HasAllExpr(arr, arr), HasAnyExpr(arr, arr), HasSubstrExpr(arr, arr),
	))
	requireFragments(t, out.Statement, " IN arrayConcat(", " NOT IN arrayConcat(", "(0 = 1)", "(1 = 1)",
		" IN ('foo')", " NOT IN ('bar')", " IN (SELECT 'other')", " NOT IN (SELECT 'other')", "EXISTS (SELECT 'other')", "NOT EXISTS (SELECT 'other')",
		"has(", "hasAll(", "hasAny(", "hasSubstr(")
	got := append(slices.Clone(out.Params["orm_param1"].([]any)), out.Params["orm_param2"].([]any)...)
	largeAny := []any{large[0], large[1], large[2]}
	if !reflect.DeepEqual(got, largeAny) {
		t.Fatal("IN chunk order changed")
	}
	for _, pred := range []BoolExpr{InSubquery(x, nil), NotInSubquery(x, Select(LiteralAny(1), LiteralAny(2))), Exists(nil)} {
		_, err := q.Where(pred).ToSQL()
		requireValidation(t, err, "")
	}
}

func TestExpressionValueBoundaries(t *testing.T) {
	str, _ := DataTypeFromInfo[[]byte](String().TypeInfo())
	raw := []byte("text")
	e := Param(str, raw)
	raw[0] = 'x'
	type unsigned uint64
	a, _ := DataTypeFromInfo[*unsigned](UInt64().TypeInfo())
	p := unsigned(5)
	pointer := Param(a, &p)
	p = 6
	option := Param(Nullable(UInt64()), cktype.Some(uint64(9)))
	null := Param(Nullable(UInt64()), cktype.Null[uint64]())
	out := compileSQL(t, Select(e, pointer, option, null, ParamAny([]int{1, 2})))
	if out.HTTPParams["orm_param1"] != "text" || out.HTTPParams["orm_param2"] != "5" || out.HTTPParams["orm_param3"] != "9" ||
		out.HTTPParams["orm_param4"] != "\\N" || out.HTTPParams["orm_param5"] != "[1,2]" {
		t.Fatal(out)
	}
	_, err := Select(Param(Nullable(UInt64()), cktype.None[uint64]())).ToSQL()
	requireValidation(t, err, "unset")
	if normalizeValue(UInt64().desc, p, 0) != p {
		t.Fatal("depth guard changed scalar")
	}
	if normalizeIRValue(Array(Int32()).desc, 10) != 10 || normalizeIRValue(String().desc, map[string]int{"a": 1}) == nil {
		t.Fatal("invalid literal normalization")
	}
	if node(NullLiteral[uint64]()) != (ir.Literal{IsNull: true}) {
		t.Fatal("typed null as a parameter")
	}
}
