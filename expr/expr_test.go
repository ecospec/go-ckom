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

func renderExpr(t *testing.T, e expr.AnyExpr, mode ast.AliasMode, declared ...string) (string, []ast.BoundParam) {
	t.Helper()
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	rc.AliasMode = mode
	for _, a := range declared {
		rc.DeclareAlias(a)
	}
	var b strings.Builder
	e.ExprAST().Render(rc, &b)
	if rc.Err != nil {
		t.Fatalf("unexpected render error: %v", rc.Err)
	}
	return b.String(), rc.Params
}

func renderExprErr(e expr.AnyExpr) error {
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	var b strings.Builder
	e.ExprAST().Render(rc, &b)
	return rc.Err
}

type fakeSubquery struct {
	sql   string
	projs int
}

func (f fakeSubquery) RenderQuery(_ *ast.RenderContext, b *strings.Builder) { b.WriteString(f.sql) }
func (f fakeSubquery) ProjectionCount() int                                 { return f.projs }

func col[T any](tbl, name string, typ cktype.Type[T]) expr.Expr[T] {
	td := chtype.MustParse(typ.SQL())
	return expr.FromAST[T](ast.ColRef{SourceID: 1, Source: tbl, Name: name, Type: td}, td)
}

func TestUniversalComparisonsMembershipSubqueriesAndCasts(t *testing.T) {
	id := col("t", "id", schema.Int64())
	otherID := col("t", "other_id", schema.Int64())
	status := col("t", "status", schema.LowCardinality(schema.String()))

	for _, tc := range []struct {
		name string
		e    expr.AnyExpr
		want string
	}{
		{"Eq", id.Eq(10), "`t`.`id` = {ckp_1:Int64}"},
		{"Neq", id.Neq(10), "`t`.`id` != {ckp_1:Int64}"},
		{"Gt", id.Gt(10), "`t`.`id` > {ckp_1:Int64}"},
		{"Gte", id.Gte(10), "`t`.`id` >= {ckp_1:Int64}"},
		{"Lt", id.Lt(10), "`t`.`id` < {ckp_1:Int64}"},
		{"Lte", id.Lte(10), "`t`.`id` <= {ckp_1:Int64}"},
		{"Between", id.Between(1, 5), "`t`.`id` BETWEEN {ckp_1:Int64} AND {ckp_2:Int64}"},
		{"EqExpr", id.EqExpr(otherID), "`t`.`id` = `t`.`other_id`"},
		{"NeqExpr", id.NeqExpr(otherID), "`t`.`id` != `t`.`other_id`"},
		{"GtExpr", id.GtExpr(otherID), "`t`.`id` > `t`.`other_id`"},
		{"GteExpr", id.GteExpr(otherID), "`t`.`id` >= `t`.`other_id`"},
		{"LtExpr", id.LtExpr(otherID), "`t`.`id` < `t`.`other_id`"},
		{"LteExpr", id.LteExpr(otherID), "`t`.`id` <= `t`.`other_id`"},
		{"BetweenExpr", id.BetweenExpr(id, otherID), "`t`.`id` BETWEEN `t`.`id` AND `t`.`other_id`"},
		{"In", status.In("a", "b"), "`t`.`status` IN {ckp_1:Array(String)}"},
		{"InEmpty", status.In(), "0 = 1"},
		{"NotIn", status.NotIn("a"), "`t`.`status` NOT IN {ckp_1:Array(String)}"},
		{"NotInEmpty", status.NotIn(), "1 = 1"},
		{"GlobalIn", status.GlobalIn("a"), "`t`.`status` GLOBAL IN {ckp_1:Array(String)}"},
		{"GlobalNotIn", status.GlobalNotIn("a"), "`t`.`status` GLOBAL NOT IN {ckp_1:Array(String)}"},
		{"IsNull", id.IsNull(), "`t`.`id` IS NULL"},
		{"IsNotNull", id.IsNotNull(), "`t`.`id` IS NOT NULL"},
		{"InSubquery", id.InSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` IN (SELECT 1)"},
		{"NotInSubquery", id.NotInSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` NOT IN (SELECT 1)"},
		{"GlobalInSubquery", id.GlobalInSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` GLOBAL IN (SELECT 1)"},
		{"GlobalNotInSubquery", id.GlobalNotInSubquery(fakeSubquery{"SELECT 1", 1}), "`t`.`id` GLOBAL NOT IN (SELECT 1)"},
		{"TupleInSubquery", expr.Tuple(id, status).InSubquery(fakeSubquery{"SELECT 1, 'a'", 2}), "(`t`.`id`, `t`.`status`) IN (SELECT 1, 'a')"},
		{"Cast", id.Cast(schema.Float64()), "CAST(`t`.`id` AS Float64)"},
		{"TryCast", status.TryCast(schema.Int64()), "accurateCastOrNull(`t`.`status`, 'Int64')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := renderExpr(t, tc.e, ast.AliasEmitInner)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	// TryCast produces 2-state Expr[cktype.Nullable[int64]].
	var tcTyped expr.Expr[cktype.Nullable[int64]] = status.TryCast(schema.Int64())
	if tcTyped.TypeDesc().Format() != "Nullable(Int64)" {
		t.Fatalf("unexpected TryCast TypeDesc: %s", tcTyped.TypeDesc().Format())
	}

	// Tuple arity mismatch fails cleanly.
	if err := renderExprErr(expr.Tuple(id, status).InSubquery(fakeSubquery{"SELECT 1", 1})); err == nil {
		t.Fatal("expected subquery arity mismatch error")
	}

	// Invalid type descriptor in Cast/TryCast/Lit/Param/Call/LambdaParam defers error cleanly.
	badTyp := cktype.NewType[int]("")
	for _, bad := range []expr.AnyExpr{
		id.Cast(badTyp),
		id.TryCast(badTyp),
		expr.Lit(badTyp, 1),
		expr.Param(badTyp, 1),
		expr.Call("foo", badTyp),
		expr.Call("bad name!", schema.Int64()),
		expr.LambdaParam("x", badTyp),
	} {
		if err := renderExprErr(bad); err == nil {
			t.Fatalf("expected deferred render error for invalid expr %T", bad)
		}
	}

	// Context-aware .As(alias) + ResultName + re-aliasing idempotency.
	aliased := id.As("a1").As("a2")
	if aliased.AliasName() != "a2" || aliased.ResultName() != "a2" {
		t.Fatalf("unexpected alias/ResultName: %q / %q", aliased.AliasName(), aliased.ResultName())
	}
	if id.ResultName() != "id" {
		t.Fatalf("unexpected col ResultName: %q", id.ResultName())
	}
	if expr.Nullable(id).ResultName() != "id" {
		t.Fatalf("unexpected lifted ResultName: %q", expr.Nullable(id).ResultName())
	}
	if expr.FromAST[int64](ast.AliasRef{Name: "ev", Type: chtype.MustParse("Int64")}, chtype.MustParse("Int64")).ResultName() != "ev" {
		t.Fatalf("unexpected AliasRef ResultName")
	}
	if expr.Add(id, otherID).ResultName() != "" {
		t.Fatalf("expected empty ResultName for compound expr")
	}
	selSQL, _ := renderExpr(t, aliased, ast.AliasEmitDefinition, "a2")
	if selSQL != "`t`.`id` AS `a2`" {
		t.Fatalf("unexpected AliasEmitDefinition: %s", selSQL)
	}
	refSQL, _ := renderExpr(t, aliased, ast.AliasEmitRefIfDeclared, "a2")
	if refSQL != "`a2`" {
		t.Fatalf("unexpected AliasEmitRefIfDeclared: %s", refSQL)
	}
}

func TestOrderWithFillAndLogicTaintAndKeyset(t *testing.T) {
	ts := col("t", "ts", schema.DateTime64(3, "UTC"))
	id := col("t", "id", schema.String())

	ord := ts.Asc().NullsFirst().Collate("utf8").WithFill(
		expr.FillFrom(expr.Param(schema.DateTime64(3, "UTC"), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))),
		expr.FillTo(expr.Param(schema.DateTime64(3, "UTC"), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))),
		expr.FillStep(expr.Interval(5, cktype.Minute)),
	)
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	var b strings.Builder
	ord.OrderAST().Render(rc, &b)
	if rc.Err != nil {
		t.Fatalf("Order render err: %v", rc.Err)
	}
	wantOrd := "`t`.`ts` ASC NULLS FIRST COLLATE 'utf8' WITH FILL FROM {ckp_1:DateTime64(3, 'UTC')} TO {ckp_2:DateTime64(3, 'UTC')} STEP INTERVAL 5 Minute"
	if b.String() != wantOrd {
		t.Fatalf("Order mismatch:\ngot:  %s\nwant: %s", b.String(), wantOrd)
	}

	// STALENESS without FROM succeeds; combining FROM + STALENESS fails fast.
	ordStale := ts.Asc().WithFill(
		expr.FillStep(expr.Interval(5, cktype.Minute)),
		expr.FillStaleness(expr.Interval(15, cktype.Minute)),
	)
	rcStale := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	var bStale strings.Builder
	ordStale.OrderAST().Render(rcStale, &bStale)
	if rcStale.Err != nil || bStale.String() != "`t`.`ts` ASC WITH FILL STEP INTERVAL 5 Minute STALENESS INTERVAL 15 Minute" {
		t.Fatalf("STALENESS order = (%q, %v)", bStale.String(), rcStale.Err)
	}
	ordBad := ts.Asc().WithFill(
		expr.FillFrom(expr.Param(schema.DateTime64(3, "UTC"), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))),
		expr.FillStaleness(expr.Interval(15, cktype.Minute)),
	)
	rcBad := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	var bBad strings.Builder
	ordBad.OrderAST().Render(rcBad, &bBad)
	if rcBad.Err == nil {
		t.Fatal("expected error combining WITH FILL FROM and STALENESS")
	}

	if d := ts.Desc().NullsLast().OrderAST(); !d.Desc || d.Nulls != "LAST" {
		t.Fatalf("unexpected Desc().NullsLast(): %+v", d)
	}

	// Bool composition, taint propagation, lazy When, Opt, OptSlice, RequiredSlice.
	var nilStr *string
	valStr := "ok"
	pOptNil := expr.Opt(nilStr, id.Eq)
	if !pOptNil.IsOmitted() || !pOptNil.IsTainted() {
		t.Fatalf("Opt(nil) must be omitted and tainted")
	}
	pOptVal := expr.Opt(&valStr, id.Eq)
	if pOptVal.IsOmitted() || pOptVal.IsTainted() {
		t.Fatalf("Opt(non-nil) must be active and untainted")
	}
	composed := pOptVal.And(pOptNil)
	if composed.IsOmitted() || !composed.IsTainted() {
		t.Fatalf("And with omitted branch must stay active but tainted")
	}
	if !pOptNil.Not().IsOmitted() || !pOptNil.Not().IsTainted() {
		t.Fatalf("Not(omitted) must remain omitted and tainted")
	}
	negSQL, _ := renderExpr(t, pOptVal.Not().As("not_ok"), ast.AliasEmitDefinition)
	if negSQL != "NOT(`t`.`id` = {ckp_1:String}) AS `not_ok`" {
		t.Fatalf("unexpected Not SQL: %s", negSQL)
	}
	// OptSlice & RequiredSlice accept method value id.In directly!
	if !expr.OptSlice([]string(nil), id.In).IsOmitted() {
		t.Fatalf("OptSlice(empty) must omit")
	}
	optSliceSQL, _ := renderExpr(t, expr.OptSlice([]string{"a", "b"}, id.In), ast.AliasEmitInner)
	if optSliceSQL != "`t`.`id` IN {ckp_1:Array(String)}" {
		t.Fatalf("unexpected OptSlice SQL: %s", optSliceSQL)
	}
	reqEmptySQL, _ := renderExpr(t, expr.RequiredSlice([]string(nil), id.In), ast.AliasEmitInner)
	if reqEmptySQL != "0 = 1" {
		t.Fatalf("RequiredSlice(empty) must fail-closed to 0 = 1, got %s", reqEmptySQL)
	}
	reqValSQL, _ := renderExpr(t, expr.RequiredSlice([]string{"t1"}, id.In), ast.AliasEmitInner)
	if reqValSQL != "`t`.`id` IN {ckp_1:Array(String)}" {
		t.Fatalf("unexpected RequiredSlice SQL: %s", reqValSQL)
	}
	// Lazy When never panics when condition is false!
	lazy := expr.When(nilStr != nil, func() expr.Bool { return id.Eq(*nilStr) })
	if !lazy.IsOmitted() {
		t.Fatalf("When(false) must omit")
	}
	lazyTrue := expr.When(true, func() expr.Bool { return id.Eq("yes") })
	if lazyTrue.IsOmitted() {
		t.Fatalf("When(true) must evaluate")
	}

	// Keyset cursor (desc, asc, nil).
	if !expr.KeysetCursor(ts, id, nil, true).IsOmitted() {
		t.Fatalf("KeysetCursor(nil) must omit")
	}
	cur := &expr.Cursor2[time.Time, string]{First: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Second: "s1"}
	descSQL, _ := renderExpr(t, expr.KeysetCursor(ts, id, cur, true), ast.AliasEmitInner)
	if !strings.Contains(descSQL, "`t`.`ts` < {ckp_1:DateTime64(3, 'UTC')} OR (`t`.`ts` = {ckp_2:DateTime64(3, 'UTC')} AND `t`.`id` < {ckp_3:String})") {
		t.Fatalf("unexpected KeysetLt2 SQL: %s", descSQL)
	}
	ascSQL, _ := renderExpr(t, expr.KeysetCursor(ts, id, cur, false), ast.AliasEmitInner)
	if !strings.Contains(ascSQL, "`t`.`ts` > {ckp_1:DateTime64(3, 'UTC')} OR (`t`.`ts` = {ckp_2:DateTime64(3, 'UTC')} AND `t`.`id` > {ckp_3:String})") {
		t.Fatalf("unexpected KeysetGt2 SQL: %s", ascSQL)
	}
}

func TestArithmeticDecimalJSONTemporalAndDomainFuncs(t *testing.T) {
	a := col("t", "a", schema.Int64())
	b := col("t", "b", schema.Int64())
	price := col("t", "price", schema.Decimal128(18))
	qty := col("t", "qty", schema.Decimal128(18))
	fee := col("t", "fee", schema.Decimal128(6))
	payload := col("t", "payload", schema.JSON())
	dyn := col("t", "dyn", schema.Dynamic())
	ts := col("t", "ts", schema.DateTime64(6, "UTC"))
	s := col("t", "s", schema.String())
	m := col("t", "m", schema.Map(schema.String(), schema.Int64()))
	arr := col("t", "arr", schema.Array(schema.String()))
	vec := col("t", "vec", schema.Array(schema.Float32()))
	qb := col("t", "qb", schema.QBit(schema.BFloat16(), 768))

	// Number math + SafeDiv.
	var safeDivExpr expr.Expr[cktype.Nullable[float64]] = expr.SafeDiv(a, b)
	for _, tc := range []struct {
		name string
		e    expr.AnyExpr
		want string
	}{
		{"Add", expr.Add(a, b), "(`t`.`a` + `t`.`b`)"},
		{"Sub", expr.Sub(a, b), "(`t`.`a` - `t`.`b`)"},
		{"Mul", expr.Mul(a, b), "(`t`.`a` * `t`.`b`)"},
		{"Div", expr.Div(a, b), "(`t`.`a` / `t`.`b`)"},
		{"SafeDiv", safeDivExpr, "(`t`.`a` / nullIf(`t`.`b`, 0))"},
		{"AddDecimalSameScale", expr.AddDecimal(price, qty), "(`t`.`price` + `t`.`qty`)"},
		{"SubDecimalSameScale", expr.SubDecimal(price, qty, 18), "(`t`.`price` - `t`.`qty`)"},
		{"SubDecimalRescale", expr.SubDecimal(price, fee, 8), "CAST((`t`.`price` - `t`.`fee`) AS Decimal(38, 8))"},
		{"MultiplyDecimal", expr.MultiplyDecimal(price, qty, 18), "multiplyDecimal(`t`.`price`, `t`.`qty`, 18)"},
		{"DivideDecimal", expr.DivideDecimal(price, qty, 18), "divideDecimal(`t`.`price`, `t`.`qty`, 18)"},
		{"SafeDivideDecimal", expr.SafeDivideDecimal(price, qty, 18), "if(ifNull(`t`.`qty` = 0, 1), NULL, divideDecimal(`t`.`price`, if(ifNull(`t`.`qty` = 0, 1), 1, assumeNotNull(`t`.`qty`)), 18))"},
		{"DivideDecimalOpt", expr.DivideDecimalOpt(price, expr.NullIfExpr(qty, fee), 18), "if(ifNull(nullIf(`t`.`qty`, `t`.`fee`) = 0, 1), NULL, divideDecimal(`t`.`price`, if(ifNull(nullIf(`t`.`qty`, `t`.`fee`) = 0, 1), 1, assumeNotNull(nullIf(`t`.`qty`, `t`.`fee`))), 18))"},
		{"ToDecimal128", expr.ToDecimal128(a, 6), "toDecimal128(`t`.`a`, 6)"},
		{"ToDecimal256", expr.ToDecimal256(a, 18), "toDecimal256(`t`.`a`, 18)"},
		{"JSONPathOTel", expr.JSONPath(payload, schema.Int64(), "attributes", "http.response.status_code"), "`t`.`payload`.`attributes`.`http.response.status_code`.:Int64"},
		{"JSONPathCompound", expr.JSONPath(payload, schema.DateTime64(3), "@timestamp"), "`t`.`payload`.`@timestamp`.:`DateTime64(3)`"},
		{"JSONSubobject", expr.JSONSubobject(payload, "attributes"), "`t`.`payload`.^`attributes`"},
		{"ExtractType", expr.ExtractType(dyn, schema.Array(schema.Int64())), "`t`.`dyn`.`Array(Int64)`"},
		{"AddInterval", expr.AddInterval(ts, cktype.MustNewInterval(5, cktype.Minute)), "(`t`.`ts` + INTERVAL 5 Minute)"},
		{"SubInterval", expr.SubInterval(ts, cktype.MustNewInterval(1, cktype.Hour)), "(`t`.`ts` - INTERVAL 1 Hour)"},
		{"ToDate", expr.ToDate(ts), "toDate(`t`.`ts`)"},
		{"ToDateTime", expr.ToDateTime(ts, "UTC"), "toDateTime(`t`.`ts`, 'UTC')"},
		{"ToDateTime64", expr.ToDateTime64(ts, 6, "UTC"), "toDateTime64(`t`.`ts`, 6, 'UTC')"},
		{"Now", expr.Now("UTC"), "now('UTC')"},
		{"Now64", expr.Now64(3, "UTC"), "now64(3, 'UTC')"},
		{"ToYYYYMM", expr.ToYYYYMM(ts), "toYYYYMM(`t`.`ts`)"},
		{"ToStartOfInterval", expr.ToStartOfInterval(ts, cktype.MustNewInterval(5, cktype.Minute), expr.Origin(ts), expr.IntervalTZ("UTC")), "toStartOfInterval(`t`.`ts`, INTERVAL 5 Minute, `t`.`ts`, 'UTC')"},
		{"IfNull", expr.IfNull(s, "x"), "ifNull(`t`.`s`, {ckp_1:String})"},
		{"IfNullExpr", expr.IfNullExpr(s, s), "ifNull(`t`.`s`, `t`.`s`)"},
		{"IfNullOpt", expr.IfNullOpt(expr.Nullable(s), "x"), "ifNull(`t`.`s`, {ckp_1:String})"},
		{"IfNullOptExpr", expr.IfNullOptExpr(expr.Nullable(s), s), "ifNull(`t`.`s`, `t`.`s`)"},
		{"Coalesce", expr.Coalesce(s, s), "coalesce(`t`.`s`, `t`.`s`)"},
		{"CoalesceOpt", expr.CoalesceOpt(expr.Nullable(s), s), "coalesce(`t`.`s`, `t`.`s`)"},
		{"Like", expr.Like(s, "%a%"), "`t`.`s` LIKE {ckp_1:String}"},
		{"ILike", expr.ILike(s, "%a%"), "`t`.`s` ILIKE {ckp_1:String}"},
		{"Contains", expr.Contains(s, "err"), "position(`t`.`s`, {ckp_1:String}) > 0"},
		{"Regexp", expr.Regexp(s, "^a"), "match(`t`.`s`, {ckp_1:String})"},
		{"Upper", expr.Upper(s), "upper(`t`.`s`)"},
		{"Lower", expr.Lower(s), "lower(`t`.`s`)"},
		{"HasToken", expr.HasToken(s, "tok"), "hasToken(`t`.`s`, {ckp_1:String})"},
		{"HasAnyTokens", expr.HasAnyTokens(s, "a", "b"), "hasAnyTokens(`t`.`s`, {ckp_1:Array(String)})"},
		{"HasAllTokens", expr.HasAllTokens(s, "a", "b"), "hasAllTokens(`t`.`s`, {ckp_1:Array(String)})"},
		{"HasTokenCI", expr.HasTokenCaseInsensitive(s, "tok"), "hasTokenCaseInsensitive(`t`.`s`, {ckp_1:String})"},
		{"MultiSearchCI", expr.MultiSearchAnyCaseInsensitive(s, "a", "b"), "multiSearchAnyCaseInsensitive(`t`.`s`, {ckp_1:Array(String)})"},
		{"MapAt", expr.MapAt(m, "k"), "`t`.`m`[{ckp_1:String}]"},
		{"MapContains", expr.MapContains(m, "k"), "mapContains(`t`.`m`, {ckp_1:String})"},
		{"Has", expr.Has(arr, "x"), "has(`t`.`arr`, {ckp_1:String})"},
		{"ArrayConcat", expr.ArrayConcat(arr, arr), "arrayConcat(`t`.`arr`, `t`.`arr`)"},
		{"CosineDistance", expr.CosineDistance(vec, []float32{1, 2}), "cosineDistance(`t`.`vec`, {ckp_1:Array(Float32)})"},
		{"CosineDistanceTransposed", expr.CosineDistanceTransposed(qb, []float32{1, 2}, 16), "cosineDistanceTransposed(`t`.`qb`, {ckp_1:Array(Float32)}, 16)"},
		{"Grouping", expr.Grouping(a, b), "grouping(`t`.`a`, `t`.`b`)"},
		{"Case", expr.Case[string]().When(a.Gt(0), expr.Lit(schema.String(), "pos")).Else(expr.Lit(schema.String(), "nonpos")).End(), "CASE WHEN `t`.`a` > {ckp_1:Int64} THEN 'pos' ELSE 'nonpos' END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := renderExpr(t, tc.e, ast.AliasEmitInner)
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	// ArraySort + ArrayFold + Lambda1/Lambda2.
	p1 := expr.LambdaParam("x", schema.String())
	p2 := expr.LambdaParam("acc", schema.Int64())
	sortSQL, _ := renderExpr(t, expr.ArraySort(expr.Lambda1(p1, p1), arr), ast.AliasEmitInner)
	if sortSQL != "arraySort(x -> x, `t`.`arr`)" {
		t.Fatalf("unexpected ArraySort: %s", sortSQL)
	}
	foldSQL, _ := renderExpr(t, expr.ArrayFold(expr.Lambda2(p2, p1, expr.Add(p2, expr.Lit(schema.Int64(), 1))), expr.Lit(schema.Int64(), 0), arr), ast.AliasEmitInner)
	if foldSQL != "arrayFold((acc, x) -> (acc + 1), `t`.`arr`, CAST(0 AS Int64))" {
		t.Fatalf("unexpected ArrayFold: %s", foldSQL)
	}

	// Error validations: bad decimal scale, bad DateTime64 prec, bad interval, QBit bits > element width (BFloat16 max 16).
	for _, bad := range []expr.AnyExpr{
		expr.AddDecimal(price, qty, 1, 2),
		expr.MultiplyDecimal(price, qty, 77),
		expr.DivideDecimal(price, qty, 77),
		expr.DivideDecimalOpt(price, qty, 77),
		expr.SafeDivideDecimal(price, qty, 77),
		expr.ToDecimal128(a, 39),
		expr.ToDecimal256(a, 77),
		expr.ToDateTime64(ts, 10),
		expr.Now64(10),
		expr.Now("UTC", "Asia/Tokyo"),
		expr.ToDateTime(ts, "UTC", "Asia/Tokyo"),
		expr.AddInterval(ts, cktype.Interval{}),
		expr.SubInterval(ts, cktype.Interval{}),
		expr.ToStartOfInterval(ts, cktype.Interval{}),
		expr.CosineDistanceTransposed(qb, []float32{1}, 17),
		expr.CosineDistanceTransposed(qb, []float32{1}, 0),
	} {
		if err := renderExprErr(bad); err == nil {
			t.Fatalf("expected error for invalid expr")
		}
	}
}

func TestAggregatesCombinatorsCode43AndWindows(t *testing.T) {
	amt := col("t", "amt", schema.Decimal128(6))
	nums := col("t", "nums", schema.Array(schema.Int64()))
	lat := col("t", "lat", schema.Float64())
	status := col("t", "status", schema.String())
	ver := col("t", "ver", schema.UInt64())
	ts := col("t", "ts", schema.DateTime64(3, "UTC"))
	dt := col("t", "dt", schema.DateTime("UTC"))
	cond := status.Eq("ok")

	// SumArray + Count().If(cond) + OrNull returning Window[Nullable[T]] + Filter + Distinct + OrDefault.
	var orNullWin expr.Window[cktype.Nullable[cktype.Decimal]] = expr.Sum(amt).OrNull()
	winSpec := expr.WindowDef().
		Ref("base_w").
		PartitionBy(status).
		OrderBy(dt.Asc()).
		RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.FollowingInterval(1, cktype.Minute))

	for _, tc := range []struct {
		name string
		e    expr.AnyExpr
		want string
	}{
		{"SumArray", expr.SumArray(nums), "sumArray(`t`.`nums`)"},
		{"CountIfViaComb", expr.Count().If(cond), "countIf(`t`.`status` = {ckp_1:String})"},
		{"CountColDistinct", expr.CountCol(status).Distinct(), "countDistinct(`t`.`status`)"},
		{"SumOrDefaultFilter", expr.Sum(amt).OrDefault().Filter(cond), "sumOrDefault(`t`.`amt`) FILTER (WHERE `t`.`status` = {ckp_1:String})"},
		{"SumOrNullOver", orNullWin.Over(winSpec), "sumOrNull(`t`.`amt`) OVER (`base_w` PARTITION BY `t`.`status` ORDER BY `t`.`dt` ASC RANGE BETWEEN 300 PRECEDING AND 60 FOLLOWING)"},
		{"Avg", expr.Avg(lat), "avg(`t`.`lat`)"},
		{"Min", expr.Min(ver), "min(`t`.`ver`)"},
		{"Max", expr.Max(ver), "max(`t`.`ver`)"},
		{"ArgMax", expr.ArgMax(status, ver), "argMax(`t`.`status`, `t`.`ver`)"},
		{"ArgMin", expr.ArgMin(status, ver), "argMin(`t`.`status`, `t`.`ver`)"},
		{"UniqExact", expr.UniqExact(status), "uniqExact(`t`.`status`)"},
		{"UniqCombined", expr.UniqCombined(status), "uniqCombined(`t`.`status`)"},
		{"QuantileTDigest", expr.QuantileTDigest(0.99, lat), "quantileTDigest(0.99)(`t`.`lat`)"},
		{"QuantilesTDigest", expr.QuantilesTDigest([]float64{0.5, 0.99}, lat), "quantilesTDigest(0.5, 0.99)(`t`.`lat`)"},
		{"WindowFunnel", expr.WindowFunnel(3600, ts, cond).Modes(expr.FunnelStrictOrder, expr.FunnelStrictOnce), "windowFunnel(3600, 'strict_order', 'strict_once')(`t`.`ts`, `t`.`status` = {ckp_1:String})"},
		{"RowNumber", expr.RowNumber().OverNamed("w"), "row_number() OVER `w`"},
		{"Rank", expr.Rank().Over(expr.WindowDef().OrderBy(ver.Desc()).RowsBetween(expr.UnboundedPreceding(), expr.UnboundedFollowing())), "rank() OVER (ORDER BY `t`.`ver` DESC ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING)"},
		{"DenseRank", expr.DenseRank().Over(expr.WindowDef().OrderBy(ver.Asc()).GroupsBetween(expr.Preceding(2), expr.Following(1))), "dense_rank() OVER (ORDER BY `t`.`ver` ASC GROUPS BETWEEN 2 PRECEDING AND 1 FOLLOWING)"},
		{"LagInFrame", expr.LagInFrame(status, 1).IgnoreNulls().RespectNulls().OverNamed("w"), "lagInFrame(`t`.`status`, 1) RESPECT NULLS OVER `w`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := renderExpr(t, tc.e, ast.AliasEmitInner)
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	// Code 43 validation on Merge / SumMerge / SumIfMerge / ArgMaxMerge / QuantileTDigestMerge.
	stSumIf := expr.Sum(amt).If(cond).State()
	stStateIf := expr.Sum(amt).StateIf(cond)
	stP99 := expr.QuantileTDigest(0.99, lat).State()
	stArgMax := expr.ArgMax(status, ver).State()

	if err := renderExprErr(expr.SumMerge(stSumIf)); err == nil || !strings.Contains(err.Error(), "Code 43") {
		t.Fatalf("expected Code 43 mismatch for SumMerge(sumIfState), got: %v", err)
	}
	if err := renderExprErr(expr.SumIfMerge(stStateIf)); err == nil || !strings.Contains(err.Error(), "Code 43") {
		t.Fatalf("expected Code 43 mismatch for SumIfMerge(sumStateIf), got: %v", err)
	}
	if err := renderExprErr(expr.Merge(expr.FromAST[cktype.AggState[int64]](ast.ColRef{Name: "x", Type: chtype.MustParse("Int64")}, chtype.MustParse("Int64")))); err == nil {
		t.Fatalf("expected error when non-AggregateFunction passed to Merge")
	}

	gotMerge, _ := renderExpr(t, expr.Merge(stSumIf), ast.AliasEmitInner)
	if !strings.HasPrefix(gotMerge, "sumIfMerge(sumIfState(") {
		t.Fatalf("unexpected Merge(sumIfState): %s", gotMerge)
	}
	gotSumMerge, _ := renderExpr(t, expr.SumMerge(stStateIf), ast.AliasEmitInner)
	if !strings.HasPrefix(gotSumMerge, "sumMerge(sumStateIf(") {
		t.Fatalf("unexpected SumMerge(sumStateIf): %s", gotSumMerge)
	}
	gotP99Merge, _ := renderExpr(t, expr.QuantileTDigestMerge(stP99), ast.AliasEmitInner)
	if gotP99Merge != "quantileTDigestMerge(0.99)(quantileTDigestState(0.99)(`t`.`lat`))" {
		t.Fatalf("unexpected QuantileTDigestMerge: %s", gotP99Merge)
	}
	gotArgMaxMerge, _ := renderExpr(t, expr.ArgMaxMerge(stArgMax), ast.AliasEmitInner)
	if gotArgMaxMerge != "argMaxMerge(argMaxState(`t`.`status`, `t`.`ver`))" {
		t.Fatalf("unexpected ArgMaxMerge: %s", gotArgMaxMerge)
	}

	// Invalid quantile levels caught cleanly.
	for _, bad := range []expr.AnyExpr{
		expr.QuantileTDigest(1.5, lat),
		expr.QuantileTDigest(math.NaN(), lat),
		expr.QuantileTDigest(-0.1, lat).State(),
		expr.QuantileTDigest(-0.1, lat).OrNull(),
		expr.QuantilesTDigest(nil, lat),
		expr.QuantilesTDigest([]float64{0.5, 2.0}, lat),
	} {
		if err := renderExprErr(bad); err == nil {
			t.Fatalf("expected invalid quantile error")
		}
	}

	// Additional edge cases: Agg.Over/OverNamed, CurrentRow, NullIf, Call, OriginTime, BoolFromAST, NewGroupItem, Merge variants.
	overSQL, _ := renderExpr(t, expr.Sum(amt).Over(expr.WindowDef().PartitionBy(status).RowsBetween(expr.Preceding(1), expr.CurrentRow())), ast.AliasEmitInner)
	if !strings.Contains(overSQL, "ROWS BETWEEN 1 PRECEDING AND CURRENT ROW") {
		t.Fatalf("unexpected Agg.Over SQL: %s", overSQL)
	}
	overNamedSQL, _ := renderExpr(t, expr.Sum(amt).OverNamed("w1"), ast.AliasEmitInner)
	if overNamedSQL != "sum(`t`.`amt`) OVER `w1`" {
		t.Fatalf("unexpected Agg.OverNamed SQL: %s", overNamedSQL)
	}
	nullIfSQL, _ := renderExpr(t, expr.NullIf(amt, cktype.MustDecimalStrict("0.000000", 38, 6)), ast.AliasEmitInner)
	if nullIfSQL != "nullIf(`t`.`amt`, {ckp_1:Decimal128(6)})" {
		t.Fatalf("unexpected NullIf SQL: %s", nullIfSQL)
	}
	callSQL, _ := renderExpr(t, expr.Call("abs", schema.Float64(), lat), ast.AliasEmitInner)
	if callSQL != "abs(`t`.`lat`)" {
		t.Fatalf("unexpected Call SQL: %s", callSQL)
	}
	otSQL, _ := renderExpr(t, expr.ToStartOfInterval(ts, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))), ast.AliasEmitInner)
	if !strings.Contains(otSQL, "toStartOfInterval(`t`.`ts`, INTERVAL 5 Minute, {ckp_1:DateTime64(3, 'UTC')})") {
		t.Fatalf("unexpected OriginTime SQL: %s", otSQL)
	}
	// Omitted combinators are no-ops.
	if s, _ := renderExpr(t, expr.Sum(amt).If(expr.Omitted()).Filter(expr.Omitted()).StateIf(expr.Omitted()), ast.AliasEmitInner); s != "sumState(`t`.`amt`)" {
		t.Fatalf("omitted combinators should be no-ops, got %s", s)
	}
	// SumArray.State + Count.State + QuantilesTDigest.State merges.
	if s, _ := renderExpr(t, expr.Merge(expr.SumArray(nums).State()), ast.AliasEmitInner); s != "sumArrayMerge(sumArrayState(`t`.`nums`))" {
		t.Fatalf("unexpected SumArray merge: %s", s)
	}
	if s, _ := renderExpr(t, expr.Merge(expr.Count().State()), ast.AliasEmitInner); s != "countMerge(countState())" {
		t.Fatalf("unexpected Count merge: %s", s)
	}
	if s, _ := renderExpr(t, expr.Merge(expr.QuantilesTDigest([]float64{0.5, 0.9}, lat).State()), ast.AliasEmitInner); s != "quantilesTDigestMerge(0.5, 0.9)(quantilesTDigestState(0.5, 0.9)(`t`.`lat`))" {
		t.Fatalf("unexpected QuantilesTDigest merge: %s", s)
	}
	// BoolFromAST + NewGroupItem.
	bf := expr.BoolFromAST(ast.RawTokenExpr{Token: "1", Type: chtype.MustParse("Bool")})
	if bf.TypeDesc().Format() != "Bool" || bf.AliasName() != "" {
		t.Fatalf("unexpected BoolFromAST metadata")
	}
	gi := expr.NewGroupItem(ast.RawTokenExpr{Token: "ROLLUP(`a`)", Type: chtype.MustParse("String")})
	if gi.ExprAST() == nil || gi.TypeDesc().Format() != "String" || gi.AliasName() != "" {
		t.Fatalf("unexpected NewGroupItem metadata")
	}

	// RANGE BETWEEN INTERVAL on DateTime64 errors cleanly.
	badRange := expr.Sum(amt).Over(expr.WindowDef().OrderBy(ts.Asc()).RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow()))
	if err := renderExprErr(badRange); err == nil || !strings.Contains(err.Error(), "DateTime64") {
		t.Fatalf("expected DateTime64 RANGE INTERVAL error, got: %v", err)
	}
}

func TestWave2AExprFixesAndNewFunctions(t *testing.T) {
	a := col("t", "a", schema.Int64())
	u := col("t", "u", schema.UInt32())
	f := col("t", "f", schema.Float64())
	decSmall := col("t", "dec_small", schema.Decimal(18, 4))
	decOpt := col("t", "dec_opt", schema.Nullable(schema.Decimal(18, 4)))
	numOpt := col("t", "num_opt", schema.Nullable(schema.Int64()))
	strCol := col("t", "s", schema.String())
	strOpt := col("t", "s_opt", schema.Nullable(schema.String()))
	arrStr := col("t", "arr", schema.Array(schema.String()))
	arrI64 := col("t", "arr_i", schema.Array(schema.Int64()))
	vec32 := col("t", "v32", schema.Array(schema.Float32()))
	vec64 := col("t", "v64", schema.Array(schema.Float64()))
	qb := col("t", "qb", schema.QBit(schema.BFloat16(), 128))
	dt := col("t", "dt", schema.DateTime("UTC"))
	dt6 := col("t", "dt6", schema.DateTime64(6, "UTC"))
	dCol := col("t", "d", schema.Date())
	ip4 := col("t", "ip4", schema.IPv4())
	ip6 := col("t", "ip6", schema.IPv6())
	pt := col("t", "pt", schema.Point())
	poly := col("t", "poly", schema.Polygon())
	lon1 := col("t", "lon1", schema.Float64())
	lat1 := col("t", "lat1", schema.Float64())
	lon2 := col("t", "lon2", schema.Float64())
	lat2 := col("t", "lat2", schema.Float64())
	tup := col("t", "tup", schema.NamedTuple(
		schema.TupleFieldSpec{Name: "k", Type: schema.String()},
		schema.TupleFieldSpec{Name: "v", Type: schema.Int64()},
	))
	i128 := col("t", "i128", schema.Int128())
	uid := col("t", "uid", schema.UUID())

	// 1. WindowFromAST with FragmentExpr preserves inner SQL across Over/OverNamed/IgnoreNulls/RespectNulls.
	fragWin := expr.WindowFromAST[int64](
		ast.FragmentExpr{Chunks: []ast.FragmentChunk{{Raw: "leadInFrame(`t`.`a`, 1)"}}, Type: chtype.MustParse("Int64")},
		chtype.MustParse("Int64"),
	)
	if got, _ := renderExpr(t, fragWin.IgnoreNulls().OverNamed("w"), ast.AliasEmitInner); got != "leadInFrame(`t`.`a`, 1) IGNORE NULLS OVER `w`" {
		t.Fatalf("WindowFromAST OverNamed mismatch: %s", got)
	}
	if got, _ := renderExpr(t, fragWin.RespectNulls().Over(expr.WindowDef().OrderBy(a.Asc())), ast.AliasEmitInner); got != "leadInFrame(`t`.`a`, 1) RESPECT NULLS OVER (ORDER BY `t`.`a` ASC)" {
		t.Fatalf("WindowFromAST Over mismatch: %s", got)
	}

	// 2. Vector distance return types and functions.
	var (
		_ expr.Expr[float32] = expr.CosineDistance(vec32, []float32{1, 2})
		_ expr.Expr[float64] = expr.CosineDistance(vec64, []float64{1, 2})
		_ expr.Expr[float64] = expr.CosineDistanceTransposed(qb, []float32{1, 2}, 16)
		_ expr.Expr[float64] = expr.CosineDistanceTransposed(qb, []float64{1, 2}, 16)
		_ expr.Expr[float32] = expr.L2Distance(vec32, []float32{1, 2})
		_ expr.Expr[float64] = expr.L2Distance(vec64, []float64{1, 2})
		_ expr.Expr[float64] = expr.L2DistanceTransposed(qb, []float32{1, 2}, 16)
		_ expr.Expr[float32] = expr.L1Distance(vec32, []float32{1, 2})
		_ expr.Expr[float64] = expr.L2SquaredDistance(vec64, []float64{1, 2})
		_ expr.Expr[float32] = expr.DotProduct(vec32, []float32{1, 2})
		_ expr.Agg[uint8]    = expr.WindowFunnel(60, dt, a.Gt(0)).Agg
		_ expr.Agg[float32]  = expr.QuantileTDigest(0.99, f)
		_ expr.Agg[[]float32] = expr.QuantilesTDigest([]float64{0.5, 0.99}, f)
		_ expr.Agg[[]uint8]  = expr.Retention(a.Gt(0), a.Gt(1))
	)
	if expr.CosineDistanceTransposed(qb, []float32{1}, 16).TypeDesc().Format() != "Float64" {
		t.Fatal("CosineDistanceTransposed must have Float64 TypeDesc")
	}
	if expr.QuantileTDigest(0.99, f).TypeDesc().Format() != "Float32" {
		t.Fatal("QuantileTDigest must have Float32 TypeDesc")
	}
	if expr.QuantilesTDigest([]float64{0.5, 0.99}, f).TypeDesc().Format() != "Array(Float32)" {
		t.Fatal("QuantilesTDigest must have Array(Float32) TypeDesc")
	}
	if expr.WindowFunnel(60, dt, a.Gt(0)).TypeDesc().Format() != "UInt8" {
		t.Fatal("WindowFunnel must have UInt8 TypeDesc")
	}

	// 3. Sum decimal widening preserves arg type in State() while widening return TypeDesc to Decimal(38, s).
	sumDec := expr.Sum(decSmall)
	if sumDec.TypeDesc().Format() != "Decimal(38, 4)" {
		t.Fatalf("Sum(Decimal(18, 4)) TypeDesc = %s, want Decimal(38, 4)", sumDec.TypeDesc().Format())
	}
	if sumDec.State().TypeDesc().Format() != "AggregateFunction(sum, Decimal(18, 4))" {
		t.Fatalf("Sum(Decimal(18, 4)).State() TypeDesc = %s", sumDec.State().TypeDesc().Format())
	}
	if expr.Merge(sumDec.State()).TypeDesc().Format() != "Decimal(38, 4)" {
		t.Fatalf("Merge(Sum.State()) TypeDesc = %s, want Decimal(38, 4)", expr.Merge(sumDec.State()).TypeDesc().Format())
	}

	// 4. Wide integers & UUID in Integer/Ordered constraints + ResultName for ScalarCTERef.
	_ = expr.Add(i128, i128)
	_ = expr.Sum(i128)
	_ = expr.Min(uid)
	_ = expr.Max(uid)
	_ = expr.KeysetLt2(uid, cktype.UUID{}, a, int64(1))
	if sc := expr.FromAST[int64](ast.ScalarCTERef{Name: "cut", Type: chtype.MustParse("Int64")}, chtype.MustParse("Int64")); sc.ResultName() != "cut" {
		t.Fatalf("ScalarCTERef ResultName = %q, want cut", sc.ResultName())
	}

	// 5. Grouping emits declared SELECT alias.
	bookDay := expr.ToDate(dt).As("book_day")
	grpSQL, _ := renderExpr(t, expr.Grouping(bookDay, strCol).As("grp"), ast.AliasEmitDefinition, "book_day", "grp")
	if grpSQL != "grouping(`book_day`, `t`.`s`) AS `grp`" {
		t.Fatalf("Grouping with declared alias mismatch: %s", grpSQL)
	}

	// 6. OriginTime binds with ts.TypeDesc() across DateTime, DateTime64(6), and Date.
	orig := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if s, _ := renderExpr(t, expr.ToStartOfInterval(dt, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(orig)), ast.AliasEmitInner); s != "toStartOfInterval(`t`.`dt`, INTERVAL 5 Minute, {ckp_1:DateTime('UTC')})" {
		t.Fatalf("OriginTime DateTime mismatch: %s", s)
	}
	if s, _ := renderExpr(t, expr.ToStartOfInterval(dt6, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(orig)), ast.AliasEmitInner); s != "toStartOfInterval(`t`.`dt6`, INTERVAL 5 Minute, {ckp_1:DateTime64(6, 'UTC')})" {
		t.Fatalf("OriginTime DateTime64(6) mismatch: %s", s)
	}
	if s, _ := renderExpr(t, expr.ToStartOfInterval(dCol, cktype.MustNewInterval(1, cktype.Day), expr.OriginTime(orig)), ast.AliasEmitInner); s != "toStartOfInterval(`t`.`d`, INTERVAL 1 Day, {ckp_1:Date})" {
		t.Fatalf("OriginTime Date mismatch: %s", s)
	}

	// 7. CaseBuilder skips omitted When, handles End() without Else as Nullable, and EndNullable().
	caseNoElse := expr.Case[string]().
		When(expr.Omitted(), expr.Lit(schema.String(), "skip")).
		When(a.Gt(0), expr.Lit(schema.String(), "pos")).
		End()
	if caseNoElse.TypeDesc().Format() != "Nullable(String)" {
		t.Fatalf("Case without Else TypeDesc = %s, want Nullable(String)", caseNoElse.TypeDesc().Format())
	}
	if got, _ := renderExpr(t, caseNoElse, ast.AliasEmitInner); got != "CASE WHEN `t`.`a` > {ckp_1:Int64} THEN 'pos' END" {
		t.Fatalf("Case skipped omitted mismatch: %s", got)
	}
	var caseNull expr.Expr[cktype.Nullable[string]] = expr.Case[string]().When(a.Gt(0), expr.Lit(schema.String(), "pos")).EndNullable()
	if caseNull.TypeDesc().Format() != "Nullable(String)" {
		t.Fatalf("EndNullable TypeDesc = %s", caseNull.TypeDesc().Format())
	}
	if got, _ := renderExpr(t, expr.Case[string]().When(expr.Omitted(), expr.Lit(schema.String(), "x")).Else(expr.Lit(schema.String(), "fallback")).End(), ast.AliasEmitInner); got != "'fallback'" {
		t.Fatalf("Case all omitted with Else mismatch: %s", got)
	}

	// 8. Lambda as AnyExpr in Call / AggCall + new scalar/agg/window/geo/ip/tuple/array functions.
	lp := expr.LambdaParam("x", schema.Int64())
	fnGt0 := expr.Lambda1(lp, lp.Gt(0))
	fnAdd1 := expr.Lambda1(lp, expr.Add(lp, expr.Lit(schema.Int64(), 1)))

	for _, tc := range []struct {
		name string
		e    expr.AnyExpr
		want string
	}{
		{"AddDecimalOptRescale", expr.AddDecimalOpt(decSmall, decOpt, 6), "CAST((`t`.`dec_small` + `t`.`dec_opt`) AS Nullable(Decimal(18, 6)))"},
		{"SubDecimalOpt", expr.SubDecimalOpt(decOpt, decSmall), "(`t`.`dec_opt` - `t`.`dec_small`)"},
		{"MultiplyDecimalOpt", expr.MultiplyDecimalOpt(decSmall, decOpt, 6), "multiplyDecimal(`t`.`dec_small`, `t`.`dec_opt`, 6)"},
		{"SumInt64", expr.SumInt64(a), "sum(`t`.`a`)"},
		{"SumUInt64", expr.SumUInt64(u), "sum(`t`.`u`)"},
		{"SumFloat64", expr.SumFloat64(f), "sum(`t`.`f`)"},
		{"SumOpt", expr.SumOpt(numOpt), "sum(`t`.`num_opt`)"},
		{"AvgDecimal", expr.AvgDecimal(decSmall), "avg(`t`.`dec_small`)"},
		{"AvgOpt", expr.AvgOpt(numOpt), "avg(`t`.`num_opt`)"},
		{"MinOpt", expr.MinOpt(numOpt), "min(`t`.`num_opt`)"},
		{"MaxOpt", expr.MaxOpt(numOpt), "max(`t`.`num_opt`)"},
		{"LikeOpt", expr.LikeOpt(strOpt, "%x%"), "`t`.`s_opt` LIKE {ckp_1:String}"},
		{"ILikeOpt", expr.ILikeOpt(strOpt, "%x%"), "`t`.`s_opt` ILIKE {ckp_1:String}"},
		{"LowerOpt", expr.LowerOpt(strOpt), "lower(`t`.`s_opt`)"},
		{"UpperOpt", expr.UpperOpt(strOpt), "upper(`t`.`s_opt`)"},
		{"StartsWith", expr.StartsWith(strCol, "pre"), "startsWith(`t`.`s`, {ckp_1:String})"},
		{"EndsWith", expr.EndsWith(strCol, "suf"), "endsWith(`t`.`s`, {ckp_1:String})"},
		{"Abs", expr.Abs(a), "abs(`t`.`a`)"},
		{"AbsDecimal", expr.AbsDecimal(decSmall), "abs(`t`.`dec_small`)"},
		{"Sqrt", expr.Sqrt(f), "sqrt(`t`.`f`)"},
		{"Quantile", expr.Quantile(0.5, f), "quantile(0.5)(`t`.`f`)"},
		{"Quantiles", expr.Quantiles([]float64{0.5, 0.9}, f), "quantiles(0.5, 0.9)(`t`.`f`)"},
		{"QuantileExact", expr.QuantileExact(0.95, f), "quantileExact(0.95)(`t`.`f`)"},
		{"QuantilesExact", expr.QuantilesExact([]float64{0.5, 0.95}, f), "quantilesExact(0.5, 0.95)(`t`.`f`)"},
		{"QuantileExactInclusive", expr.QuantileExactInclusive(0.9, f), "quantileExactInclusive(0.9)(`t`.`f`)"},
		{"QuantileExactExclusive", expr.QuantileExactExclusive(0.9, f), "quantileExactExclusive(0.9)(`t`.`f`)"},
		{"QuantileExactWeighted", expr.QuantileExactWeighted(0.5, f, u), "quantileExactWeighted(0.5)(`t`.`f`, `t`.`u`)"},
		{"Retention", expr.Retention(a.Gt(0), a.Gt(10)), "retention(`t`.`a` > {ckp_1:Int64}, `t`.`a` > {ckp_2:Int64})"},
		{"TopK", expr.TopK(5, strCol), "topK(5)(`t`.`s`)"},
		{"TopKWeighted", expr.TopKWeighted(5, strCol, u), "topKWeighted(5)(`t`.`s`, `t`.`u`)"},
		{"StddevPop", expr.StddevPop(f), "stddevPop(`t`.`f`)"},
		{"StddevSamp", expr.StddevSamp(f), "stddevSamp(`t`.`f`)"},
		{"VarPop", expr.VarPop(f), "varPop(`t`.`f`)"},
		{"VarSamp", expr.VarSamp(f), "varSamp(`t`.`f`)"},
		{"CallBool", expr.CallBool("arrayExists", fnGt0, arrI64), "arrayExists(x -> x > {ckp_1:Int64}, `t`.`arr_i`)"},
		{"AggCall", expr.AggCall("uniqHLL12", schema.UInt64(), strCol).If(a.Gt(0)), "uniqHLL12If(`t`.`s`, `t`.`a` > {ckp_1:Int64})"},
		{"ParametricAgg", expr.ParametricAgg("quantileTiming", schema.Float32(), []expr.AnyExpr{expr.Lit(schema.Float64(), 0.95)}, a), "quantileTiming(0.95)(`t`.`a`)"},
		{"WindowCall", expr.WindowCall("percent_rank", schema.Float64()).OverNamed("w"), "percent_rank() OVER `w`"},
		{"LeadInFrame", expr.LeadInFrame(a, 2).OverNamed("w"), "leadInFrame(`t`.`a`, 2) OVER `w`"},
		{"LagInFrameDefault", expr.LagInFrameDefault(a, 1, expr.Lit(schema.Int64(), 0)).OverNamed("w"), "lagInFrame(`t`.`a`, 1, 0) OVER `w`"},
		{"LeadInFrameDefault", expr.LeadInFrameDefault(a, 1, expr.Lit(schema.Int64(), 0)).OverNamed("w"), "leadInFrame(`t`.`a`, 1, 0) OVER `w`"},
		{"FirstValue", expr.FirstValue(a).IgnoreNulls().OverNamed("w"), "first_value(`t`.`a`) IGNORE NULLS OVER `w`"},
		{"LastValue", expr.LastValue(a).OverNamed("w"), "last_value(`t`.`a`) OVER `w`"},
		{"NthValue", expr.NthValue(a, 2).OverNamed("w"), "nth_value(`t`.`a`, 2) OVER `w`"},
		{"Ntile", expr.Ntile(4).OverNamed("w"), "ntile(4) OVER `w`"},
		{"ArrayReverseSort", expr.ArrayReverseSort(fnAdd1, arrI64), "arrayReverseSort(x -> (x + 1), `t`.`arr_i`)"},
		{"ArrayMap", expr.ArrayMap(fnAdd1, schema.Int64(), arrI64), "arrayMap(x -> (x + 1), `t`.`arr_i`)"},
		{"ArrayFilter", expr.ArrayFilter(fnGt0, arrI64), "arrayFilter(x -> x > {ckp_1:Int64}, `t`.`arr_i`)"},
		{"ArrayIntersect", expr.ArrayIntersect(arrStr, arrStr), "arrayIntersect(`t`.`arr`, `t`.`arr`)"},
		{"ArrayDistinct", expr.ArrayDistinct(arrStr), "arrayDistinct(`t`.`arr`)"},
		{"ArrayAt", expr.ArrayAt(arrStr, expr.Lit(schema.UInt64(), 1)), "arrayElement(`t`.`arr`, 1)"},
		{"HasExpr", expr.HasExpr(arrStr, strCol), "has(`t`.`arr`, `t`.`s`)"},
		{"HasAny", expr.HasAny(arrStr, arrStr), "hasAny(`t`.`arr`, `t`.`arr`)"},
		{"HasAll", expr.HasAll(arrStr, arrStr), "hasAll(`t`.`arr`, `t`.`arr`)"},
		{"ToStartOfFiveMinutes", expr.ToStartOfFiveMinutes(dt6), "toStartOfFiveMinutes(`t`.`dt6`)"},
		{"DateDiff", expr.DateDiff("second", dt, dt6, "UTC"), "dateDiff('second', `t`.`dt`, `t`.`dt6`, 'UTC')"},
		{"TupleElement", expr.TupleElement(tup, 1, schema.String()), "tupleElement(`t`.`tup`, 1)"},
		{"TupleField", expr.TupleField(tup, "v", schema.Int64()), "tupleElement(`t`.`tup`, 'v')"},
		{"PointInPolygon", expr.PointInPolygon(pt, poly), "pointInPolygon(`t`.`pt`, `t`.`poly`)"},
		{"GeoDistance", expr.GeoDistance(lon1, lat1, lon2, lat2), "geoDistance(`t`.`lon1`, `t`.`lat1`, `t`.`lon2`, `t`.`lat2`)"},
		{"GreatCircleDistance", expr.GreatCircleDistance(lon1, lat1, lon2, lat2), "greatCircleDistance(`t`.`lon1`, `t`.`lat1`, `t`.`lon2`, `t`.`lat2`)"},
		{"IsIPRangeV4", expr.IsIPAddressInRange(ip4, "10.0.0.0/8"), "isIPAddressInRange(IPv4NumToString(`t`.`ip4`), {ckp_1:String})"},
		{"IsIPRangeV6", expr.IsIPAddressInRange(ip6, "2001:db8::/32"), "isIPAddressInRange(IPv6NumToString(`t`.`ip6`), {ckp_1:String})"},
		{"IsIPRangeStr", expr.IsIPAddressInRange(strCol, "10.0.0.0/8"), "isIPAddressInRange(`t`.`s`, {ckp_1:String})"},
		{"IPv4NumToString", expr.IPv4NumToString(ip4), "IPv4NumToString(`t`.`ip4`)"},
		{"IPv6NumToString", expr.IPv6NumToString(ip6), "IPv6NumToString(`t`.`ip6`)"},
		{"ToIPv4", expr.ToIPv4(strCol), "toIPv4(`t`.`s`)"},
		{"ToIPv6", expr.ToIPv6(strCol), "toIPv6(`t`.`s`)"},
		{"L2Distance", expr.L2Distance(vec64, []float64{1, 2}), "L2Distance(`t`.`v64`, {ckp_1:Array(Float64)})"},
		{"L2DistanceTransposed", expr.L2DistanceTransposed(qb, []float64{1, 2}, 16), "L2DistanceTransposed(`t`.`qb`, {ckp_1:Array(Float64)}, 16)"},
		{"L1Distance", expr.L1Distance(vec32, []float32{1, 2}), "L1Distance(`t`.`v32`, {ckp_1:Array(Float32)})"},
		{"L2SquaredDistance", expr.L2SquaredDistance(vec32, []float32{1, 2}), "L2SquaredDistance(`t`.`v32`, {ckp_1:Array(Float32)})"},
		{"DotProduct", expr.DotProduct(vec32, []float32{1, 2}), "dotProduct(`t`.`v32`, {ckp_1:Array(Float32)})"},
		{"TypedLitUInt64", expr.TypedLit(schema.UInt64(), 0), "CAST(0 AS UInt64)"},
		{"TypedLitInt128", expr.TypedLit(schema.Int128(), cktype.MustParseInt128("42")), "CAST('42' AS Int128)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := renderExpr(t, tc.e, ast.AliasEmitInner)
			if got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}

	// Verify IPv4/IPv6 carrier type.
	var _ expr.Expr[netip.Addr] = expr.ToIPv4(strCol)

	// Verify Retention and WindowFunnel Merge return types.
	if m := expr.Merge(expr.WindowFunnel(60, dt, a.Gt(0)).State()); m.TypeDesc().Format() != "UInt8" {
		t.Fatalf("Merge(windowFunnelState) TypeDesc = %s, want UInt8", m.TypeDesc().Format())
	}
	if m := expr.Merge(expr.Retention(a.Gt(0), a.Gt(1)).State()); m.TypeDesc().Format() != "Array(UInt8)" {
		t.Fatalf("Merge(retentionState) TypeDesc = %s, want Array(UInt8)", m.TypeDesc().Format())
	}

	// Guardrail / non-panic error tests.
	for _, bad := range []expr.AnyExpr{
		expr.Call("abs", schema.Int64(), nil),
		expr.Call("abs", schema.Int64(), expr.Omitted()),
		expr.CallBool("bad name!", a),
		expr.CallBool("isFinite", expr.Omitted()),
		expr.AggCall("sum", schema.Int64(), expr.Omitted()),
		expr.ParametricAgg("quantile", schema.Float64(), []expr.AnyExpr{nil}, f),
		expr.WindowCall("row_number", schema.UInt64(), nil),
		expr.WindowFunnel(60, dt),
		expr.WindowFunnel(60, dt, a.Gt(0), expr.Omitted()),
		expr.Case[string]().When(expr.Omitted(), expr.Lit(schema.String(), "a")).End(),
		expr.Retention(),
		expr.Retention(a.Gt(0), expr.Omitted()),
		expr.TopK(0, strCol),
		expr.TopKWeighted(0, strCol, u),
		expr.NthValue(a, 0),
		expr.Ntile(0),
		expr.DateDiff("fortnight", dt, dt6),
		expr.TupleElement(tup, 0, schema.String()),
		expr.TupleField(tup, "", schema.String()),
		expr.IsIPAddressInRange(a, "10.0.0.0/8"),
		expr.L2DistanceTransposed(qb, []float32{1}, 17),
		expr.ArrayMap(expr.Lambda{}, schema.Int64(), arrI64),
		expr.ArrayFilter(expr.Lambda{}, arrI64),
		expr.ArrayIntersect[string](),
		expr.Grouping(expr.Omitted()),
	} {
		if err := renderExprErr(bad); err == nil {
			t.Fatalf("expected error for invalid expr %T", bad)
		}
	}

	// ArrayFold keeps integer init CAST (avoiding UInt8 inference) while leaving float literals bare
	// so Float32*Float32 -> Float64 widening does not trigger ClickHouse Code 53.
	accF32 := expr.LambdaParam("acc", schema.Float32())
	elF32 := expr.LambdaParam("x", schema.Float32())
	foldFloat := expr.ArrayFold(expr.Lambda2(accF32, elF32, expr.Add(accF32, expr.Mul(elF32, elF32))), expr.Lit(schema.Float32(), 0.0), vec32)
	gotFoldFloat, _ := renderExpr(t, foldFloat, ast.AliasEmitInner)
	if strings.Contains(gotFoldFloat, "CAST(") {
		t.Fatalf("ArrayFold Float32 init should not wrap in CAST: %s", gotFoldFloat)
	}
	accI64 := expr.LambdaParam("acc", schema.Int64())
	elI64 := expr.LambdaParam("x", schema.Int64())
	foldInt := expr.ArrayFold(expr.Lambda2(accI64, elI64, expr.Add(accI64, elI64)), expr.Lit(schema.Int64(), 0), arrI64)
	gotFoldInt, _ := renderExpr(t, foldInt, ast.AliasEmitInner)
	if !strings.Contains(gotFoldInt, "CAST(0 AS Int64)") {
		t.Fatalf("ArrayFold Int64 init should preserve CAST(0 AS Int64): %s", gotFoldInt)
	}

	// ToStartOfInterval with IntervalTZ updates the returned TypeDesc timezone.
	iv1h, _ := cktype.NewInterval(1, cktype.Hour)
	if gotTZ := expr.ToStartOfInterval(dt, iv1h, expr.IntervalTZ("America/New_York")).TypeDesc().Format(); gotTZ != "DateTime('America/New_York')" {
		t.Fatalf("ToStartOfInterval(DateTime, IntervalTZ) TypeDesc = %s, want DateTime('America/New_York')", gotTZ)
	}
	if gotTZ := expr.ToStartOfInterval(dt6, iv1h, expr.IntervalTZ("Asia/Tokyo")).TypeDesc().Format(); gotTZ != "DateTime64(6, 'Asia/Tokyo')" {
		t.Fatalf("ToStartOfInterval(DateTime64(6), IntervalTZ) TypeDesc = %s, want DateTime64(6, 'Asia/Tokyo')", gotTZ)
	}
}
