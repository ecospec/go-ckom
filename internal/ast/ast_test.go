package ast_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

func renderSQL(rc *ast.RenderContext, e ast.Expr) string {
	var b strings.Builder
	e.Render(rc, &b)
	return b.String()
}

func TestASTCoreAndWindowRendering(t *testing.T) {
	i64, strT := chtype.MustParse("Int64"), chtype.MustParse("String")
	tSrc, sSrc := &ast.ColSource{Name: "t"}, &ast.ColSource{Name: "spans"}
	valCol, grpCol := ast.ColNode(tSrc, "val", i64, 0), ast.ColNode(tSrc, "grp", strT, 0)
	aliased := ast.AliasNode(ast.JSONSubcolNode(ast.ColNode(sSrc, "payload", chtype.MustParse("JSON"), 0), []string{"attributes", "http.response.status_code"}, chtype.MustParse("Array(Int64)")), "status_codes")
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	rc.AliasMode = ast.AliasEmitDefinition
	rc.DeclareAlias("status_codes")
	if got := renderSQL(rc, aliased); rc.Err != nil || got != "`spans`.`payload`.`attributes`.`http.response.status_code`.:`Array(Int64)` AS `status_codes`" {
		t.Fatalf("select got %q err=%v", got, rc.Err)
	}
	rc.AliasMode = ast.AliasEmitRefIfDeclared
	var ord strings.Builder
	(ast.OrderNode{Expr: aliased, Desc: true}).Render(rc, &ord)
	if ord.String() != "`status_codes` DESC" {
		t.Fatalf("order got %q", ord.String())
	}
	addParam := func(r *ast.RenderContext, td chtype.TypeDesc, v any) string {
		var sb strings.Builder
		r.WriteParam(&sb, td, v)
		return sb.String()
	}
	rc = ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	if addParam(rc, chtype.MustParse("Identifier"), "probe_id") != "{ckp_1:Identifier}" ||
		addParam(rc, chtype.MustParse("DateTime64(3, 'UTC')"), time.Date(2280, 6, 15, 12, 0, 0, 123_000_000, time.UTC)) != "{ckp_2:DateTime64(3, 'UTC')}" ||
		addParam(rc, chtype.MustParse("Nullable(String)"), cktype.Some("ok")) != "{ckp_3:Nullable(String)}" ||
		rc.Params[0].NativeText != "'probe_id'" || rc.Params[1].HTTPText != "2280-06-15 12:00:00.123" || rc.Params[2].HTTPText != "ok" {
		t.Fatalf("params mismatch: %+v", rc.Params)
	}
	rcLit := ast.NewRenderContext(ast.ParamInlineLiteral, "ckp_")
	if renderSQL(rcLit, ast.LitNode(chtype.MustParse("Decimal(18, 4)"), cktype.MustParseDecimal("12.5"))) != "CAST('12.5000' AS Decimal(18, 4))" ||
		addParam(rcLit, chtype.MustParse("Date32"), "1900-01-01") != "toDate32('1900-01-01')" || rcLit.Err != nil {
		t.Fatalf("inline literal err=%v", rcLit.Err)
	}
	rc = ast.NewRenderContext(ast.ParamClickHouseNative, "")
	rc.DeclareAlias("dept")
	rc.AliasMode = ast.AliasEmitDefinition
	for _, tc := range [][2]any{
		{ast.OverNode(ast.Func1("last_value", valCol, i64, 0), &ast.OverExtra{NullBehavior: "IGNORE NULLS", WindowSpec: &ast.WindowSpecNode{PartitionBy: []ast.Expr{grpCol}, OrderBy: []ast.OrderNode{{Expr: valCol}}}}, i64), "last_value(`t`.`val`) IGNORE NULLS OVER (PARTITION BY `t`.`grp` ORDER BY `t`.`val` ASC)"},
		{ast.OverNode(ast.Func1("sum", valCol, i64, 0), &ast.OverExtra{WindowName: "w1"}, i64), "sum(`t`.`val`) OVER `w1`"},
		{ast.AliasNode(ast.ScalarCTENode("total", i64, nil), "total"), "`total`"},
	} {
		if got := renderSQL(rc, tc[0].(ast.Expr)); rc.Err != nil || got != tc[1].(string) {
			t.Fatalf("got %q err=%v want %q", got, rc.Err, tc[1])
		}
	}
	rcBad := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	if renderSQL(rcBad, ast.ParamNode(chtype.MustParse("DateTime64(3, 'UTC')"), time.Time{})); rcBad.Err == nil {
		t.Fatal("expected error for zero DateTime64")
	}
}
