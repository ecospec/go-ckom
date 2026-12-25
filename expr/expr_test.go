package expr_test

import (
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/schema"
)

var testSrc = &ast.ColSource{ID: 1, Name: "t"}

func col[T any](name string, typ cktype.Type[T]) expr.Expr[T] {
	td := chtype.MustParse(typ.SQL())
	return expr.FromAST[T](ast.ColNode(testSrc, name, td, 0), td)
}
func renderRaw(e expr.AnyExpr, mode ast.AliasMode, declared ...string) (string, error) {
	rc, b := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_"), strings.Builder{}
	rc.AliasMode = mode
	for _, a := range declared {
		rc.DeclareAlias(a)
	}
	e.ExprAST().Render(rc, &b)
	return b.String(), rc.Err
}

func TestExprCoreFunctionsAggsAndWindows(t *testing.T) {
	a, f := col("a", schema.Int64()), col("f", schema.Float64())
	status, ts, dt := col("status", schema.LowCardinality(schema.String())), col("ts", schema.DateTime64(6, "UTC")), col("dt", schema.DateTime("UTC"))
	price, qty, decSmall := col("price", schema.Decimal128(18)), col("qty", schema.Decimal128(18)), col("ds", schema.Decimal(18, 4))
	numOpt, strOpt, lcStrOpt := col("no", schema.Nullable(schema.Int64())), col("so", schema.Nullable(schema.String())), col("lcso", schema.LowCardinality(schema.Nullable(schema.String())))
	payload, dyn, s, m := col("payload", schema.JSON()), col("dyn", schema.Dynamic()), col("s", schema.String()), col("m", schema.Map(schema.String(), schema.Int64()))
	arrI64, vec32 := col("ai", schema.Array(schema.Int64())), col("v32", schema.Array(schema.Float32()))
	qbitCol := col("qb", schema.QBit(schema.BFloat16(), 3))
	decOpt, uidOpt := col("do", schema.Nullable(schema.Decimal(38, 18))), col("uo", schema.Nullable(schema.UUID()))
	arrStr, arrRegLists := col("regs", schema.Array(schema.String())), col("reg_lists", schema.Array(schema.Array(schema.String())))
	zeroUID := cktype.MustParseUUID("00000000-0000-0000-0000-000000000000")
	regParam := expr.Param(schema.Array(schema.String()), []string{"AU"})
	createdSec := expr.Call("toInt64", schema.Int64(), dt)
	lam3 := expr.Lambda3("lo", schema.Int64(), "hi", schema.Int64(), "rg", schema.Array(schema.String()), func(lo, hi expr.Expr[int64], rg expr.Expr[[]string]) expr.Bool {
		return createdSec.GteExpr(lo).And(createdSec.LteExpr(hi), expr.HasAny(rg, regParam))
	})

	for _, tc := range []struct {
		e    expr.AnyExpr
		want string
	}{
		{a.Eq(10), "`t`.`a` = {ckp_1:Int64}"}, {a.EqExpr(a), "`t`.`a` = `t`.`a`"},
		{status.In("a", "b"), "`t`.`status` IN {ckp_1:Array(String)}"}, {status.In(), "0 = 1"}, {status.NotIn(), "1 = 1"},
		{a.IsNull(), "`t`.`a` IS NULL"}, {a.Cast(schema.Float64()), "CAST(`t`.`a` AS Float64)"},
		{expr.Add(a, a), "(`t`.`a` + `t`.`a`)"}, {expr.Round(f, 2), "round(`t`.`f`, 2)"},
		{expr.Empty(s), "empty(`t`.`s`)"}, {expr.NotEmpty(arrI64), "notEmpty(`t`.`ai`)"}, {expr.ToString(a), "toString(`t`.`a`)"},
		{expr.If(a.Gt(0), a, expr.Lit(schema.Int64(), 0)), "if(`t`.`a` > {ckp_1:Int64}, `t`.`a`, 0)"},
		{expr.SubDecimal(price, decSmall, 8), "CAST((`t`.`price` - `t`.`ds`) AS Decimal(38, 8))"},
		{expr.MultiplyDecimal(price, qty, 18), "multiplyDecimal(`t`.`price`, `t`.`qty`, 18)"},
		{expr.SafeDivideDecimal(price, qty, 18), "if(ifNull(`t`.`qty` = 0, 1), NULL, divideDecimal(`t`.`price`, if(ifNull(`t`.`qty` = 0, 1), 1, assumeNotNull(`t`.`qty`)), 18))"},
		{expr.ToDecimal128(a, 6), "toDecimal128(`t`.`a`, 6)"},
		{expr.JSONPath(payload, schema.Int64(), "attrs", "http.status"), "`t`.`payload`.`attrs`.`http.status`.:Int64"},
		{expr.ExtractType(dyn, schema.Array(schema.Int64())), "`t`.`dyn`.`Array(Int64)`"},
		{expr.AddInterval(ts, cktype.MustNewInterval(5, cktype.Minute)), "(`t`.`ts` + INTERVAL 5 Minute)"},
		{expr.ToYYYYMM(ts), "toYYYYMM(`t`.`ts`)"},
		{expr.AvgOpt(expr.JSONPath(payload, schema.Int64(), "latency_ms")), "avg(`t`.`payload`.`latency_ms`.:Int64)"},
		{expr.Sum(numOpt), "sum(`t`.`no`)"},
		{expr.Min(strOpt), "min(`t`.`so`)"},
		{expr.Max(numOpt), "max(`t`.`no`)"},
		{expr.CosineDistanceQBit(qbitCol, []float32{1, 0, -1}, 16), "cosineDistanceTransposed(`t`.`qb`, {ckp_1:Array(Float32)}, 16)"},
		{expr.IfNull(s, "x"), "ifNull(`t`.`s`, {ckp_1:String})"},
		{expr.IfNullOpt(uidOpt, zeroUID), "ifNull(`t`.`uo`, {ckp_1:UUID})"},
		{expr.IfNullOptExpr(uidOpt, expr.Lit(schema.UUID(), zeroUID)), "ifNull(`t`.`uo`, toUUID('00000000-0000-0000-0000-000000000000'))"},
		{expr.Sum(expr.CoalesceOpt(decOpt, expr.ToDecimal128(expr.Lit(schema.String(), "0"), 18))), "sum(coalesce(`t`.`do`, toDecimal128('0', 18)))"},
		{expr.HasAny(arrStr, regParam), "hasAny(`t`.`regs`, {ckp_1:Array(String)})"},
		{expr.ArrayAt(arrStr, expr.Lit(schema.Int64(), int64(1))), "arrayElement(`t`.`regs`, 1)"},
		{expr.CallBool("hasAll", arrStr, regParam), "hasAll(`t`.`regs`, {ckp_1:Array(String)})"},
		{expr.ArrayExists(expr.Lambda1("x", schema.Int64(), func(x expr.Expr[int64]) expr.Bool { return x.Gt(0) }), arrI64), "arrayExists(x -> x > {ckp_1:Int64}, `t`.`ai`)"},
		{expr.ArrayExists(lam3, arrI64, arrI64, arrRegLists), "arrayExists((lo, hi, rg) -> (toInt64(`t`.`dt`) >= lo AND toInt64(`t`.`dt`) <= hi AND hasAny(rg, {ckp_1:Array(String)})), `t`.`ai`, `t`.`ai`, `t`.`reg_lists`)"},
		{expr.Like(s, "%a%"), "`t`.`s` LIKE {ckp_1:String}"}, {expr.ILike(strOpt, "%a%"), "`t`.`so` ILIKE {ckp_1:String}"},
		{expr.Upper(s), "upper(`t`.`s`)"}, {expr.Lower(strOpt), "lower(`t`.`so`)"}, {expr.Contains(s, "e"), "position(`t`.`s`, {ckp_1:String}) > 0"},
		{expr.MapAt(m, "k"), "`t`.`m`[{ckp_1:String}]"}, {expr.CosineDistance(vec32, []float32{1, 2}), "cosineDistance(`t`.`v32`, {ckp_1:Array(Float32)})"},
		{expr.Count().If(a.Gt(0)), "countIf(`t`.`a` > {ckp_1:Int64})"}, {expr.Sum(decSmall).OrDefault().Filter(a.Gt(0)), "sumOrDefault(`t`.`ds`) FILTER (WHERE `t`.`a` > {ckp_1:Int64})"},
		{expr.Sum(decSmall).OrNull().Over(expr.WindowDef().Ref("bw").PartitionBy(s).OrderBy(dt.Asc()).RowsBetween(expr.Preceding(5), expr.CurrentRow())), "sumOrNull(`t`.`ds`) OVER (`bw` PARTITION BY `t`.`s` ORDER BY `t`.`dt` ASC ROWS BETWEEN 5 PRECEDING AND CURRENT ROW)"},
		{expr.WindowFromAST[int64](ast.FragmentNode([]ast.FragmentChunk{{Raw: "leadInFrame(`t`.`a`, 1)"}}, chtype.MustParse("Int64")), chtype.MustParse("Int64")).IgnoreNulls().OverNamed("w"), "leadInFrame(`t`.`a`, 1) IGNORE NULLS OVER `w`"},
	} {
		if got, err := renderRaw(tc.e, ast.AliasEmitInner); err != nil || got != tc.want {
			t.Fatalf("got (%s, %v)\nwant %s", got, err, tc.want)
		}
	}

	al := a.As("a1").As("a2")
	var nilStr *string
	v := "ok"
	pNil, pVal := expr.Opt(nilStr, status.Eq), expr.Opt(&v, status.Eq)
	gotAl, _ := renderRaw(al, ast.AliasEmitRefIfDeclared, "a2")
	if al.ResultName() != "a2" || expr.Nullable(a).ResultName() != "a" || gotAl != "`a2`" ||
		!pNil.IsTainted() || pVal.IsTainted() || !pVal.And(pNil).IsTainted() ||
		expr.If(a.Gt(0), expr.FromAST[cktype.Nullable[string]](status.ExprAST(), status.TypeDesc()), lcStrOpt).TypeDesc().Format() != "LowCardinality(Nullable(String))" ||
		expr.Lower(strOpt).TypeDesc().Format() != "Nullable(String)" || expr.Sum(decSmall).State().TypeDesc().Format() != "AggregateFunction(sum, Decimal(18, 4))" ||
		expr.Merge(expr.Sum(decSmall).State()).TypeDesc().Format() != "Decimal(38, 4)" {
		t.Fatal("metadata / taint / nullable / state-merge assertion failed")
	}

	badTyp := cktype.NewType[int]("")
	for _, bad := range []expr.AnyExpr{
		expr.SumMerge(expr.Sum(price).If(a.Gt(0)).State()), a.Cast(badTyp), expr.Call("bad!", schema.Int64()),
		expr.ToString(numOpt), expr.ToString(dyn), expr.ToString(nil), expr.If[int64](expr.Omitted(), a, a),
		expr.Round(f, 1, 2), expr.Empty(nil), expr.AddDecimal(price, qty, 1, 2), expr.MultiplyDecimal(price, qty, 77), expr.ToDateTime64(ts, 10),
		expr.IfNullOpt[string](nil, "x"), expr.IfNullOptExpr[string](nil, s), expr.CoalesceOpt[string](nil, s),
		expr.HasAny[string](nil, arrStr), expr.ArrayAt[string, int64](nil, a), expr.CallBool("bad!", s), expr.CallBool("has", nil),
		expr.ArrayExists(lam3, arrI64, arrI64),
		expr.ArrayExists(expr.Lambda2("x", schema.Int64(), "x", schema.Int64(), func(x, y expr.Expr[int64]) expr.Bool { return x.EqExpr(y) }), arrI64, arrI64),
		expr.ArrayExists(expr.Lambda1("bad!", schema.Int64(), func(x expr.Expr[int64]) expr.Bool { return x.Gt(0) }), arrI64),
	} {
		if _, err := renderRaw(bad, ast.AliasEmitInner); err == nil {
			t.Fatalf("expected error for %T", bad)
		}
	}
}
