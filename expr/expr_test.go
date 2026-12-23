package expr_test

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/schema"
)

func renderRaw(e expr.AnyExpr, mode ast.AliasMode, declared ...string) (string, error) {
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	rc.AliasMode = mode
	for _, a := range declared {
		rc.DeclareAlias(a)
	}
	var b strings.Builder
	e.ExprAST().Render(rc, &b)
	return b.String(), rc.Err
}
func renderExpr(t *testing.T, e expr.AnyExpr, mode ast.AliasMode, declared ...string) string {
	t.Helper()
	got, err := renderRaw(e, mode, declared...)
	if err != nil {
		t.Fatalf("render err: %v", err)
	}
	return got
}

type fakeSubquery struct {
	sql   string
	projs int
}

func (f fakeSubquery) RenderQuery(_ *ast.RenderContext, b *strings.Builder) { b.WriteString(f.sql) }
func (f fakeSubquery) ProjectionCount() int                                 { return f.projs }
func col[T any](name string, typ cktype.Type[T]) expr.Expr[T] {
	td := chtype.MustParse(typ.SQL())
	return expr.FromAST[T](ast.ColRef{SourceID: 1, Source: "t", Name: name, Type: td}, td)
}

func renderOrder(o expr.Order) (string, error) {
	rc, b := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_"), strings.Builder{}
	o.OrderAST().Render(rc, &b)
	return b.String(), rc.Err
}

func TestExprComparisonsLogicOrderAndCasts(t *testing.T) {
	id, other := col("id", schema.Int64()), col("other", schema.Int64())
	status, ts := col("status", schema.LowCardinality(schema.String())), col("ts", schema.DateTime64(3, "UTC"))
	for _, tc := range []struct {
		e    expr.AnyExpr
		want string
	}{
		{id.Eq(10), "`t`.`id` = {ckp_1:Int64}"}, {id.Neq(10), "`t`.`id` != {ckp_1:Int64}"}, {id.Gt(10), "`t`.`id` > {ckp_1:Int64}"},
		{id.Gte(10), "`t`.`id` >= {ckp_1:Int64}"}, {id.Lt(10), "`t`.`id` < {ckp_1:Int64}"}, {id.Lte(10), "`t`.`id` <= {ckp_1:Int64}"},
		{id.Between(1, 5), "`t`.`id` BETWEEN {ckp_1:Int64} AND {ckp_2:Int64}"}, {id.EqExpr(other), "`t`.`id` = `t`.`other`"},
		{id.BetweenExpr(id, other), "`t`.`id` BETWEEN `t`.`id` AND `t`.`other`"}, {status.In("a", "b"), "`t`.`status` IN {ckp_1:Array(String)}"},
		{status.In(), "0 = 1"}, {status.NotIn(), "1 = 1"}, {status.GlobalIn("a"), "`t`.`status` GLOBAL IN {ckp_1:Array(String)}"},
		{status.GlobalNotIn("a"), "`t`.`status` GLOBAL NOT IN {ckp_1:Array(String)}"}, {id.IsNull(), "`t`.`id` IS NULL"}, {id.IsNotNull(), "`t`.`id` IS NOT NULL"},
		{id.InSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` IN (SELECT 1)"}, {id.NotInSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` NOT IN (SELECT 1)"},
		{id.GlobalInSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` GLOBAL IN (SELECT 1)"}, {expr.Tuple(id, status).InSubquery(fakeSubquery{"SELECT 1, 'a'", 2}), "(`t`.`id`, `t`.`status`) IN (SELECT 1, 'a')"},
		{id.Cast(schema.Float64()), "CAST(`t`.`id` AS Float64)"}, {status.TryCast(schema.Int64()), "accurateCastOrNull(`t`.`status`, 'Int64')"},
	} {
		if got := renderExpr(t, tc.e, ast.AliasEmitInner); got != tc.want {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
	if _, err := renderRaw(expr.Tuple(id, status).InSubquery(fakeSubquery{"SELECT 1", 1}), ast.AliasEmitInner); status.TryCast(schema.Int64()).TypeDesc().Format() != "Nullable(Int64)" || err == nil {
		t.Fatal("TryCast / tuple arity mismatch")
	}
	al := id.As("a1").As("a2")
	if al.AliasName() != "a2" || al.ResultName() != "a2" || id.ResultName() != "id" || expr.Nullable(id).ResultName() != "id" || expr.Add(id, other).ResultName() != "" ||
		renderExpr(t, al, ast.AliasEmitDefinition, "a2") != "`t`.`id` AS `a2`" || renderExpr(t, al, ast.AliasEmitRefIfDeclared, "a2") != "`a2`" {
		t.Fatal("ResultName / AliasMode mismatch")
	}
	t0, t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	ord, err := renderOrder(ts.Asc().NullsFirst().Collate("utf8").WithFill(expr.FillFrom(expr.Param(schema.DateTime64(3, "UTC"), t0)), expr.FillTo(expr.Param(schema.DateTime64(3, "UTC"), t1)), expr.FillStep(expr.Interval(5, cktype.Minute))))
	_, errFill := renderOrder(ts.Asc().WithFill(expr.FillFrom(ts), expr.FillStaleness(expr.Interval(1, cktype.Minute))))
	if err != nil || ord != "`t`.`ts` ASC NULLS FIRST COLLATE 'utf8' WITH FILL FROM {ckp_1:DateTime64(3, 'UTC')} TO {ckp_2:DateTime64(3, 'UTC')} STEP INTERVAL 5 Minute" || errFill == nil {
		t.Fatalf("Order: %q err=%v errFill=%v", ord, err, errFill)
	}
	var nilStr *string
	v := "ok"
	pNil, pVal := expr.Opt(nilStr, status.Eq), expr.Opt(&v, status.Eq)
	cur := &expr.Cursor2[time.Time, string]{First: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Second: "s1"}
	if !pNil.IsOmitted() || !pNil.IsTainted() || pVal.IsTainted() || !pVal.And(pNil).IsTainted() || !pNil.Not().IsOmitted() ||
		!expr.OptSlice([]string(nil), status.In).IsOmitted() || renderExpr(t, expr.RequiredSlice([]string(nil), status.In), ast.AliasEmitInner) != "0 = 1" ||
		!expr.When(nilStr != nil, func() expr.Bool { return status.Eq(*nilStr) }).IsOmitted() || !expr.KeysetCursor(ts, status, nil, true).IsOmitted() ||
		!strings.Contains(renderExpr(t, expr.KeysetCursor(ts, status, cur, true), ast.AliasEmitInner), "`t`.`ts` < {ckp_1:DateTime64(3, 'UTC')} OR (`t`.`ts` = {ckp_2:DateTime64(3, 'UTC')} AND `t`.`status` < {ckp_3:String})") {
		t.Fatal("taint / optional filter / keyset check failed")
	}
}

func TestExprDomainFunctionsAggsAndWindows(t *testing.T) {
	a, u, f := col("a", schema.Int64()), col("u", schema.UInt32()), col("f", schema.Float64())
	price, qty := col("price", schema.Decimal128(18)), col("qty", schema.Decimal128(18))
	decSmall, decOpt := col("ds", schema.Decimal(18, 4)), col("do", schema.Nullable(schema.Decimal(18, 4)))
	numOpt, strOpt := col("no", schema.Nullable(schema.Int64())), col("so", schema.Nullable(schema.String()))
	payload, dyn := col("payload", schema.JSON()), col("dyn", schema.Dynamic())
	ts, dt := col("ts", schema.DateTime64(6, "UTC")), col("dt", schema.DateTime("UTC"))
	s, m := col("s", schema.String()), col("m", schema.Map(schema.String(), schema.Int64()))
	arrStr, arrI64 := col("arr", schema.Array(schema.String())), col("ai", schema.Array(schema.Int64()))
	vec32, qb := col("v32", schema.Array(schema.Float32())), col("qb", schema.QBit(schema.BFloat16(), 128))
	ip4, ip6, pt, poly := col("ip4", schema.IPv4()), col("ip6", schema.IPv6()), col("pt", schema.Point()), col("poly", schema.Polygon())
	tup := col("tup", schema.NamedTuple(schema.TupleFieldSpec{Name: "k", Type: schema.String()}, schema.TupleFieldSpec{Name: "v", Type: schema.Int64()}))
	lp := expr.LambdaParam("x", schema.Int64())
	fnGt0, fnAdd1 := expr.Lambda1(lp, lp.Gt(0)), expr.Lambda1(lp, expr.Add(lp, expr.Lit(schema.Int64(), 1)))

	for _, tc := range []struct {
		e    expr.AnyExpr
		want string
	}{
		{expr.Add(a, a), "(`t`.`a` + `t`.`a`)"}, {expr.SafeDiv(a, a), "(`t`.`a` / nullIf(`t`.`a`, 0))"},
		{expr.Abs(a), "abs(`t`.`a`)"}, {expr.AbsDecimal(decSmall), "abs(`t`.`ds`)"}, {expr.Sqrt(f), "sqrt(`t`.`f`)"},
		{expr.SubDecimal(price, decSmall, 8), "CAST((`t`.`price` - `t`.`ds`) AS Decimal(38, 8))"},
		{expr.AddDecimalOpt(decSmall, decOpt, 6), "CAST((`t`.`ds` + `t`.`do`) AS Nullable(Decimal(18, 6)))"},
		{expr.MultiplyDecimal(price, qty, 18), "multiplyDecimal(`t`.`price`, `t`.`qty`, 18)"},
		{expr.SafeDivideDecimal(price, qty, 18), "if(ifNull(`t`.`qty` = 0, 1), NULL, divideDecimal(`t`.`price`, if(ifNull(`t`.`qty` = 0, 1), 1, assumeNotNull(`t`.`qty`)), 18))"},
		{expr.ToDecimal128(a, 6), "toDecimal128(`t`.`a`, 6)"}, {expr.ToDecimal256(a, 18), "toDecimal256(`t`.`a`, 18)"},
		{expr.NullIf(a, 0), "nullIf(`t`.`a`, {ckp_1:Int64})"}, {expr.NullIfExpr(a, a), "nullIf(`t`.`a`, `t`.`a`)"},
		{expr.JSONPath(payload, schema.Int64(), "attributes", "http.status"), "`t`.`payload`.`attributes`.`http.status`.:Int64"},
		{expr.JSONPath(payload, schema.DateTime64(3), "@timestamp"), "`t`.`payload`.`@timestamp`.:`DateTime64(3)`"},
		{expr.JSONSubobject(payload, "attributes"), "`t`.`payload`.^`attributes`"}, {expr.ExtractType(dyn, schema.Array(schema.Int64())), "`t`.`dyn`.`Array(Int64)`"},
		{expr.AddInterval(ts, cktype.MustNewInterval(5, cktype.Minute)), "(`t`.`ts` + INTERVAL 5 Minute)"}, {expr.SubInterval(ts, cktype.MustNewInterval(1, cktype.Hour)), "(`t`.`ts` - INTERVAL 1 Hour)"},
		{expr.ToDate(ts), "toDate(`t`.`ts`)"}, {expr.ToDateTime(ts, "UTC"), "toDateTime(`t`.`ts`, 'UTC')"}, {expr.ToDateTime64(ts, 6, "UTC"), "toDateTime64(`t`.`ts`, 6, 'UTC')"},
		{expr.ToYYYYMM(ts), "toYYYYMM(`t`.`ts`)"}, {expr.Now("UTC"), "now('UTC')"}, {expr.Now64(3, "UTC"), "now64(3, 'UTC')"},
		{expr.ToStartOfInterval(ts, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)), expr.IntervalTZ("UTC")), "toStartOfInterval(`t`.`ts`, INTERVAL 5 Minute, {ckp_1:DateTime64(6, 'UTC')}, 'UTC')"},
		{expr.ToStartOfFiveMinutes(ts), "toStartOfFiveMinutes(`t`.`ts`)"}, {expr.DateDiff("second", dt, ts, "UTC"), "dateDiff('second', `t`.`dt`, `t`.`ts`, 'UTC')"},
		{expr.IfNull(s, "x"), "ifNull(`t`.`s`, {ckp_1:String})"}, {expr.IfNullOpt(expr.Nullable(s), "x"), "ifNull(`t`.`s`, {ckp_1:String})"},
		{expr.Coalesce(s, s), "coalesce(`t`.`s`, `t`.`s`)"}, {expr.CoalesceOpt(expr.Nullable(s), s), "coalesce(`t`.`s`, `t`.`s`)"},
		{expr.Like(s, "%a%"), "`t`.`s` LIKE {ckp_1:String}"}, {expr.ILikeOpt(strOpt, "%a%"), "`t`.`so` ILIKE {ckp_1:String}"},
		{expr.StartsWith(s, "p"), "startsWith(`t`.`s`, {ckp_1:String})"}, {expr.EndsWith(s, "q"), "endsWith(`t`.`s`, {ckp_1:String})"},
		{expr.Contains(s, "e"), "position(`t`.`s`, {ckp_1:String}) > 0"}, {expr.Regexp(s, "^a"), "match(`t`.`s`, {ckp_1:String})"},
		{expr.Upper(s), "upper(`t`.`s`)"}, {expr.LowerOpt(strOpt), "lower(`t`.`so`)"}, {expr.HasToken(s, "tok"), "hasToken(`t`.`s`, {ckp_1:String})"},
		{expr.HasAnyTokens(s, "a", "b"), "hasAnyTokens(`t`.`s`, {ckp_1:Array(String)})"}, {expr.MapAt(m, "k"), "`t`.`m`[{ckp_1:String}]"},
		{expr.MapContains(m, "k"), "mapContains(`t`.`m`, {ckp_1:String})"}, {expr.Has(arrStr, "x"), "has(`t`.`arr`, {ckp_1:String})"},
		{expr.ArrayMap(fnAdd1, schema.Int64(), arrI64), "arrayMap(x -> (x + 1), `t`.`ai`)"}, {expr.ArrayFilter(fnGt0, arrI64), "arrayFilter(x -> x > {ckp_1:Int64}, `t`.`ai`)"},
		{expr.ArrayFold(expr.Lambda2(expr.LambdaParam("acc", schema.Int64()), lp, expr.Add(expr.LambdaParam("acc", schema.Int64()), lp)), expr.Lit(schema.Int64(), 0), arrI64), "arrayFold((acc, x) -> (acc + x), `t`.`ai`, CAST(0 AS Int64))"},
		{expr.ArrayIntersect(arrStr, arrStr), "arrayIntersect(`t`.`arr`, `t`.`arr`)"}, {expr.ArrayDistinct(arrStr), "arrayDistinct(`t`.`arr`)"}, {expr.ArrayAt(arrStr, expr.Lit(schema.UInt64(), 1)), "arrayElement(`t`.`arr`, 1)"},
		{expr.TupleElement(tup, 1, schema.String()), "tupleElement(`t`.`tup`, 1)"}, {expr.TupleField(tup, "v", schema.Int64()), "tupleElement(`t`.`tup`, 'v')"},
		{expr.PointInPolygon(pt, poly), "pointInPolygon(`t`.`pt`, `t`.`poly`)"}, {expr.GeoDistance(f, f, f, f), "geoDistance(`t`.`f`, `t`.`f`, `t`.`f`, `t`.`f`)"},
		{expr.IsIPAddressInRange(ip4, "10.0.0.0/8"), "isIPAddressInRange(IPv4NumToString(`t`.`ip4`), {ckp_1:String})"}, {expr.IsIPAddressInRange(ip6, "2001:db8::/32"), "isIPAddressInRange(IPv6NumToString(`t`.`ip6`), {ckp_1:String})"},
		{expr.CosineDistance(vec32, []float32{1, 2}), "cosineDistance(`t`.`v32`, {ckp_1:Array(Float32)})"},
		{expr.CosineDistanceTransposed(qb, []float32{1, 2}, 16), "cosineDistanceTransposed(`t`.`qb`, {ckp_1:Array(Float32)}, 16)"}, {expr.L2DistanceTransposed(qb, []float64{1, 2}, 16), "L2DistanceTransposed(`t`.`qb`, {ckp_1:Array(Float64)}, 16)"},
		{expr.TypedLit(schema.UInt64(), 0), "CAST(0 AS UInt64)"}, {expr.TypedLit(schema.Int128(), cktype.MustParseInt128("42")), "CAST('42' AS Int128)"},
		{expr.Case[string]().When(expr.Omitted(), expr.Lit(schema.String(), "skip")).When(a.Gt(0), expr.Lit(schema.String(), "pos")).Else(expr.Lit(schema.String(), "neg")).End(), "CASE WHEN `t`.`a` > {ckp_1:Int64} THEN 'pos' ELSE 'neg' END"},
		{expr.CallBool("arrayExists", fnGt0, arrI64), "arrayExists(x -> x > {ckp_1:Int64}, `t`.`ai`)"}, {expr.AggCall("uniqHLL12", schema.UInt64(), s).If(a.Gt(0)), "uniqHLL12If(`t`.`s`, `t`.`a` > {ckp_1:Int64})"},
		{expr.ParametricAgg("quantileTiming", schema.Float32(), []expr.AnyExpr{expr.Lit(schema.Float64(), 0.95)}, a), "quantileTiming(0.95)(`t`.`a`)"},
		{expr.Count().If(a.Gt(0)), "countIf(`t`.`a` > {ckp_1:Int64})"}, {expr.Sum(decSmall).OrDefault().Filter(a.Gt(0)), "sumOrDefault(`t`.`ds`) FILTER (WHERE `t`.`a` > {ckp_1:Int64})"},
		{expr.SumOpt(numOpt), "sum(`t`.`no`)"}, {expr.SumArray(arrI64), "sumArray(`t`.`ai`)"}, {expr.AvgDecimal(decSmall), "avg(`t`.`ds`)"}, {expr.StddevSamp(f), "stddevSamp(`t`.`f`)"},
		{expr.QuantileTDigest(0.99, f), "quantileTDigest(0.99)(`t`.`f`)"}, {expr.QuantilesTDigest([]float64{0.5, 0.99}, f), "quantilesTDigest(0.5, 0.99)(`t`.`f`)"},
		{expr.QuantileExactWeighted(0.5, f, u), "quantileExactWeighted(0.5)(`t`.`f`, `t`.`u`)"}, {expr.Retention(a.Gt(0), a.Gt(1)), "retention(`t`.`a` > {ckp_1:Int64}, `t`.`a` > {ckp_2:Int64})"},
		{expr.TopKWeighted(5, s, u), "topKWeighted(5)(`t`.`s`, `t`.`u`)"}, {expr.WindowFunnel(3600, dt, a.Gt(0)).Modes(expr.FunnelStrictOrder, expr.FunnelStrictOnce), "windowFunnel(3600, 'strict_order', 'strict_once')(`t`.`dt`, `t`.`a` > {ckp_1:Int64})"},
		{expr.Sum(decSmall).OrNull().Over(expr.WindowDef().Ref("bw").PartitionBy(s).OrderBy(dt.Asc()).RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())), "sumOrNull(`t`.`ds`) OVER (`bw` PARTITION BY `t`.`s` ORDER BY `t`.`dt` ASC RANGE BETWEEN 300 PRECEDING AND CURRENT ROW)"},
		{expr.RowNumber().OverNamed("w"), "row_number() OVER `w`"}, {expr.LagInFrameDefault(a, 1, expr.Lit(schema.Int64(), 0)).IgnoreNulls().OverNamed("w"), "lagInFrame(`t`.`a`, 1, 0) IGNORE NULLS OVER `w`"},
		{expr.NthValue(a, 2).OverNamed("w"), "nth_value(`t`.`a`, 2) OVER `w`"}, {expr.Ntile(4).OverNamed("w"), "ntile(4) OVER `w`"},
		{expr.WindowFromAST[int64](ast.FragmentExpr{Chunks: []ast.FragmentChunk{{Raw: "leadInFrame(`t`.`a`, 1)"}}, Type: chtype.MustParse("Int64")}, chtype.MustParse("Int64")).IgnoreNulls().OverNamed("w"), "leadInFrame(`t`.`a`, 1) IGNORE NULLS OVER `w`"},
	} {
		if got := renderExpr(t, tc.e, ast.AliasEmitInner); got != tc.want {
			t.Fatalf("got  %s\nwant %s", got, tc.want)
		}
	}

	var _ expr.Expr[netip.Addr] = expr.ToIPv4(s)
	if sumDec := expr.Sum(decSmall); sumDec.TypeDesc().Format() != "Decimal(38, 4)" || sumDec.State().TypeDesc().Format() != "AggregateFunction(sum, Decimal(18, 4))" || expr.Merge(sumDec.State()).TypeDesc().Format() != "Decimal(38, 4)" ||
		expr.Merge(expr.WindowFunnel(60, dt, a.Gt(0)).State()).TypeDesc().Format() != "UInt8" || expr.Merge(expr.Retention(a.Gt(0)).State()).TypeDesc().Format() != "Array(UInt8)" ||
		renderExpr(t, expr.QuantileTDigestMerge(expr.QuantileTDigest(0.99, f).State()), ast.AliasEmitInner) != "quantileTDigestMerge(0.99)(quantileTDigestState(0.99)(`t`.`f`))" {
		t.Fatal("Sum decimal widening / State / Merge mismatch")
	}
	badTyp := cktype.NewType[int]("")
	for _, bad := range []expr.AnyExpr{
		expr.SumMerge(expr.Sum(price).If(a.Gt(0)).State()), expr.SumIfMerge(expr.Sum(price).StateIf(a.Gt(0))),
		a.Cast(badTyp), expr.Lit(badTyp, 1), expr.Call("bad name!", schema.Int64()), expr.Call("abs", schema.Int64(), expr.Omitted()),
		expr.AddDecimal(price, qty, 1, 2), expr.MultiplyDecimal(price, qty, 77), expr.ToDecimal128(a, 39),
		expr.ToDateTime64(ts, 10), expr.AddInterval(ts, cktype.Interval{}), expr.DateDiff("century", dt, ts),
		expr.CosineDistanceTransposed(qb, []float32{1}, 17), expr.QuantileTDigest(math.NaN(), f), expr.QuantilesTDigest(nil, f),
		expr.Retention(), expr.TopK(0, s), expr.NthValue(a, 0), expr.Ntile(0), expr.Case[string]().End(),
		expr.Sum(price).Over(expr.WindowDef().OrderBy(ts.Asc()).RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())),
	} {
		if _, err := renderRaw(bad, ast.AliasEmitInner); err == nil {
			t.Fatalf("expected error for %T", bad)
		}
	}
}
