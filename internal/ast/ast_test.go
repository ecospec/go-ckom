package ast_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

type stubQueryNode struct {
	sql   string
	projs int
}

func (s stubQueryNode) RenderQuery(_ *ast.RenderContext, b *strings.Builder) { b.WriteString(s.sql) }
func (s stubQueryNode) ProjectionCount() int                                 { return s.projs }
func renderSQL(rc *ast.RenderContext, e ast.Expr) string { var b strings.Builder; e.Render(rc, &b); return b.String() }
func renderWin(w ast.WindowSpecNode) (string, error) {
	rc, b := ast.NewRenderContext(ast.ParamClickHouseNative, ""), strings.Builder{}
	w.Render(rc, &b)
	return b.String(), rc.Err
}

func TestASTCoreRenderingAndValidation(t *testing.T) {
	int64T, strT := chtype.MustParse("Int64"), chtype.MustParse("String")
	valCol, grpCol := ast.ColRef{Source: "t", Name: "val", Type: int64T}, ast.ColRef{Source: "t", Name: "grp", Type: strT}
	aliased := ast.AliasedExpr{
		Inner: ast.JSONSubcolExpr{Target: ast.ColRef{Source: "spans", Name: "payload", Type: chtype.MustParse("JSON")}, Segments: []string{"attributes", "http.response.status_code"}, TargetType: chtype.MustParse("Array(Int64)")},
		Alias: "status_codes",
	}
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	rc.AliasMode = ast.AliasEmitDefinition
	rc.DeclareAlias("status_codes")
	if got, want := renderSQL(rc, aliased), "`spans`.`payload`.`attributes`.`http.response.status_code`.:`Array(Int64)` AS `status_codes`"; rc.Err != nil || got != want {
		t.Fatalf("select got %q err=%v, want %q", got, rc.Err, want)
	}
	rc.AliasMode = ast.AliasEmitRefIfDeclared
	var ord strings.Builder
	(ast.OrderNode{Expr: aliased, Desc: true}).Render(rc, &ord)
	if ord.String() != "`status_codes` DESC" {
		t.Fatalf("order got %q", ord.String())
	}
	rc = ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	for i, tc := range []struct {
		typ, wantPH, wantHTTP, wantNative string
		val                               any
	}{
		{"Identifier", "{ckp_1:Identifier}", "probe_id", "'probe_id'", "probe_id"},
		{"DateTime64(3, 'UTC')", "{ckp_2:DateTime64(3, 'UTC')}", "2280-06-15 12:00:00.123", "", time.Date(2280, 6, 15, 12, 0, 0, 123_000_000, time.UTC)},
		{"Nullable(String)", "{ckp_3:Nullable(String)}", "ok", "", cktype.SomeNullable("ok")},
	} {
		if ph := rc.AddParam(chtype.MustParse(tc.typ), tc.val); ph != tc.wantPH || rc.Params[i].HTTPText != tc.wantHTTP || (tc.wantNative != "" && rc.Params[i].NativeText != tc.wantNative) {
			t.Fatalf("param[%d]: %s %+v", i, ph, rc.Params[i])
		}
	}
	rcLit := ast.NewRenderContext(ast.ParamInlineLiteral, "ckp_")
	if dec, d32 := renderSQL(rcLit, ast.LiteralExpr{Type: chtype.MustParse("Decimal(18, 4)"), Value: cktype.MustParseDecimal("12.5")}), rcLit.AddParam(chtype.MustParse("Date32"), "1900-01-01"); rcLit.Err != nil || dec != "CAST('12.5000' AS Decimal(18, 4))" || d32 != "toDate32('1900-01-01')" {
		t.Fatalf("inline: dec=%q d32=%q err=%v", dec, d32, rcLit.Err)
	}
	rc = ast.NewRenderContext(ast.ParamClickHouseNative, "")
	rc.DeclareAlias("dept")
	rc.AliasMode = ast.AliasEmitDefinition
	for _, tc := range []struct {
		e    ast.Expr
		want string
	}{
		{ast.OverExpr{Inner: ast.FuncExpr{Name: "last_value", Args: []ast.Expr{valCol}, Type: int64T}, NullBehavior: "IGNORE NULLS", WindowSpec: &ast.WindowSpecNode{PartitionBy: []ast.Expr{grpCol}, OrderBy: []ast.OrderNode{{Expr: valCol}}}, Type: int64T}, "last_value(`t`.`val`) IGNORE NULLS OVER (PARTITION BY `t`.`grp` ORDER BY `t`.`val` ASC)"},
		{ast.OverExpr{Inner: ast.FuncExpr{Name: "sum", Args: []ast.Expr{valCol}, Type: int64T}, WindowName: "w1", Type: int64T}, "sum(`t`.`val`) OVER `w1`"},
		{ast.AliasedExpr{Inner: ast.FuncExpr{Name: "grouping", Args: []ast.Expr{ast.AliasedExpr{Inner: grpCol, Alias: "dept"}}, UseDeclaredAliases: true, Type: chtype.MustParse("UInt8")}, Alias: "is_dept_total"}, "grouping(`dept`) AS `is_dept_total`"},
		{ast.AliasedExpr{Inner: ast.ScalarCTERef{Name: "total", Type: int64T}, Alias: "total"}, "`total`"},
		{ast.ScalarSubqueryExpr{Subquery: stubQueryNode{sql: "SELECT max(`x`) FROM `t`", projs: 1}, Type: int64T}, "(SELECT max(`x`) FROM `t`)"},
	} {
		if got := renderSQL(rc, tc.e); rc.Err != nil || got != tc.want {
			t.Fatalf("got %q err=%v, want %q", got, rc.Err, tc.want)
		}
	}
	for _, bad := range []ast.Expr{
		ast.ParamExpr{Type: chtype.MustParse("DateTime64(3, 'UTC')"), Value: time.Time{}},
		ast.ScalarSubqueryExpr{Subquery: stubQueryNode{sql: "SELECT 1, 2", projs: 2}},
	} {
		rcBad := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		if renderSQL(rcBad, bad); rcBad.Err == nil {
			t.Fatalf("expected error for %T", bad)
		}
	}
}

func TestASTRangeIntervalLowering(t *testing.T) {
	dtCol, dateCol := ast.ColRef{Source: "t", Name: "ts", Type: chtype.MustParse("DateTime('UTC')")}, ast.ColRef{Source: "t", Name: "d", Type: chtype.MustParse("Date")}
	dt64Col, intCol := ast.ColRef{Source: "t", Name: "ts64", Type: chtype.MustParse("DateTime64(3, 'UTC')")}, ast.ColRef{Source: "t", Name: "n", Type: chtype.MustParse("Int64")}
	for _, tc := range []struct {
		col  ast.ColRef
		iv   ast.IntervalExpr
		want string
	}{
		{dtCol, ast.IntervalExpr{Value: 5, Unit: cktype.Minute}, "ORDER BY `t`.`ts` ASC RANGE BETWEEN 300 PRECEDING AND CURRENT ROW"},
		{dateCol, ast.IntervalExpr{Value: 2, Unit: cktype.Week}, "ORDER BY `t`.`d` ASC RANGE BETWEEN 14 PRECEDING AND CURRENT ROW"},
	} {
		if got, err := renderWin(ast.WindowSpecNode{OrderBy: []ast.OrderNode{{Expr: tc.col}}, FrameUnits: "RANGE", FrameStart: &ast.WindowBoundNode{Kind: "PRECEDING", Offset: tc.iv}, FrameEnd: &ast.WindowBoundNode{Kind: "CURRENT ROW"}}); err != nil || got != tc.want {
			t.Fatalf("got %q err=%v, want %q", got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		orderBy []ast.OrderNode
		iv      ast.IntervalExpr
		wantSub string
	}{
		{[]ast.OrderNode{{Expr: dtCol}}, ast.IntervalExpr{Value: 1, Unit: cktype.Month}, "variable calendar"},
		{[]ast.OrderNode{{Expr: dtCol}}, ast.IntervalExpr{Value: 500, Unit: cktype.Millisecond}, "subsecond"},
		{[]ast.OrderNode{{Expr: dateCol}}, ast.IntervalExpr{Value: 1, Unit: cktype.Hour}, "Day or Week"},
		{[]ast.OrderNode{{Expr: dt64Col}}, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "DateTime64"},
		{[]ast.OrderNode{{Expr: intCol}}, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "Date, Date32, or DateTime"},
		{nil, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "single temporal ORDER BY"},
	} {
		if _, err := renderWin(ast.WindowSpecNode{OrderBy: tc.orderBy, FrameUnits: "RANGE", FrameStart: &ast.WindowBoundNode{Kind: "PRECEDING", Offset: tc.iv}}); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("got err=%v, want %q", err, tc.wantSub)
		}
	}
}
