package ast_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

func TestASTContextAwareAliasAndJSONSegments(t *testing.T) {
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	col := ast.ColRef{Source: "spans", Name: "payload", Type: chtype.MustParse("JSON")}
	jExpr := ast.JSONSubcolExpr{
		Target:     col,
		Segments:   []string{"attributes", "http.response.status_code"},
		TargetType: chtype.MustParse("Array(Int64)"),
	}
	aliased := ast.AliasedExpr{Inner: jExpr, Alias: "status_codes"}

	// SELECT emits definition with backticked compound cast.
	rc.AliasMode = ast.AliasEmitDefinition
	rc.DeclareAlias("status_codes")
	var sel strings.Builder
	aliased.Render(rc, &sel)
	if rc.Err != nil {
		t.Fatalf("select render err: %v", rc.Err)
	}
	wantSel := "`spans`.`payload`.`attributes`.`http.response.status_code`.:`Array(Int64)` AS `status_codes`"
	if sel.String() != wantSel {
		t.Fatalf("got %s, want %s", sel.String(), wantSel)
	}

	// ORDER BY emits alias ref automatically (no .Ref() needed).
	rc.AliasMode = ast.AliasEmitRefIfDeclared
	var ord strings.Builder
	(ast.OrderNode{Expr: aliased, Desc: true}).Render(rc, &ord)
	if ord.String() != "`status_codes` DESC" {
		t.Fatalf("got %s, want `status_codes` DESC", ord.String())
	}
}

func TestASTParamBindingIdentifierAndDateTime64(t *testing.T) {
	rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")

	idPH := rc.AddParam(chtype.MustParse("Identifier"), "probe_id")
	tsPH := rc.AddParam(chtype.MustParse("DateTime64(3, 'UTC')"), time.Date(2280, 6, 15, 12, 0, 0, 123_000_000, time.UTC))
	nulPH := rc.AddParam(chtype.MustParse("Nullable(String)"), cktype.SomeNullable("ok"))
	if rc.Err != nil {
		t.Fatalf("unexpected param error: %v", rc.Err)
	}
	if idPH != "{ckp_1:Identifier}" || rc.Params[0].HTTPText != "probe_id" || rc.Params[0].NativeText != "'probe_id'" {
		t.Fatalf("unexpected identifier param: ph=%s param=%+v", idPH, rc.Params[0])
	}
	if tsPH != "{ckp_2:DateTime64(3, 'UTC')}" || rc.Params[1].HTTPText != "2280-06-15 12:00:00.123" {
		t.Fatalf("unexpected datetime64 param: ph=%s param=%+v", tsPH, rc.Params[1])
	}
	if nulPH != "{ckp_3:Nullable(String)}" || rc.Params[2].HTTPText != "ok" {
		t.Fatalf("unexpected nullable param: ph=%s param=%+v", nulPH, rc.Params[2])
	}

	// Zero time.Time must fail DateTime64 bounds validation.
	rcBad := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
	rcBad.AddParam(chtype.MustParse("DateTime64(3, 'UTC')"), time.Time{})
	if rcBad.Err == nil {
		t.Fatalf("expected error for zero time.Time on DateTime64")
	}

	// 2-arg QBit succeeds; 3-arg QBit is rejected per ClickHouse 26.3.
	qb, err := chtype.Parse("QBit(Float32, 768)")
	if err != nil || qb.Format() != "QBit(Float32, 768)" || qb.QBitDim() != 768 {
		t.Fatalf("unexpected 2-arg QBit: desc=%v err=%v", qb, err)
	}
	if _, err := chtype.Parse("QBit(Float32, 768, 64)"); err == nil {
		t.Fatal("expected error for 3-arg QBit")
	}
}

type stubQueryNode struct {
	sql   string
	projs int
}

func (s stubQueryNode) RenderQuery(_ *ast.RenderContext, b *strings.Builder) { b.WriteString(s.sql) }
func (s stubQueryNode) ProjectionCount() int                                 { return s.projs }

func TestASTWave1Features(t *testing.T) {
	t.Run("OverExpr", func(t *testing.T) {
		rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		col := ast.ColRef{Source: "t", Name: "val", Type: chtype.MustParse("Int64")}
		part := ast.ColRef{Source: "t", Name: "grp", Type: chtype.MustParse("String")}
		ov := ast.OverExpr{
			Inner:        ast.FuncExpr{Name: "last_value", Args: []ast.Expr{col}, Type: chtype.MustParse("Int64")},
			NullBehavior: "IGNORE NULLS",
			WindowSpec: &ast.WindowSpecNode{
				PartitionBy: []ast.Expr{part},
				OrderBy:     []ast.OrderNode{{Expr: col}},
			},
			Type: chtype.MustParse("Int64"),
		}
		var b strings.Builder
		ov.Render(rc, &b)
		if rc.Err != nil {
			t.Fatalf("OverExpr render err: %v", rc.Err)
		}
		want := "last_value(`t`.`val`) IGNORE NULLS OVER (PARTITION BY `t`.`grp` ORDER BY `t`.`val` ASC)"
		if b.String() != want {
			t.Fatalf("got %s, want %s", b.String(), want)
		}
		visited := 0
		ov.Walk(func(ast.Expr) bool { visited++; return true })
		if visited < 4 {
			t.Fatalf("OverExpr.Walk visited only %d nodes", visited)
		}
		// Named window reference
		ovNamed := ast.OverExpr{
			Inner:      ast.FuncExpr{Name: "sum", Args: []ast.Expr{col}, Type: chtype.MustParse("Int64")},
			WindowName: "w1",
			Type:       chtype.MustParse("Int64"),
		}
		b.Reset()
		ovNamed.Render(rc, &b)
		if rc.Err != nil || b.String() != "sum(`t`.`val`) OVER `w1`" {
			t.Fatalf("named OverExpr = %s, err=%v", b.String(), rc.Err)
		}
	})

	t.Run("FuncExpr.UseDeclaredAliases", func(t *testing.T) {
		rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		dept := ast.AliasedExpr{
			Inner: ast.ColRef{Source: "t", Name: "department", Type: chtype.MustParse("String")},
			Alias: "dept",
		}
		rc.DeclareAlias("dept")
		rc.AliasMode = ast.AliasEmitDefinition
		grouping := ast.AliasedExpr{
			Inner: ast.FuncExpr{
				Name:               "grouping",
				Args:               []ast.Expr{dept},
				UseDeclaredAliases: true,
				Type:               chtype.MustParse("UInt8"),
			},
			Alias: "is_dept_total",
		}
		var b strings.Builder
		grouping.Render(rc, &b)
		if rc.Err != nil || b.String() != "grouping(`dept`) AS `is_dept_total`" {
			t.Fatalf("grouping render = %s, err=%v", b.String(), rc.Err)
		}
	})

	t.Run("AliasedExpr self-shadowing ScalarCTERef guard", func(t *testing.T) {
		rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		rc.AliasMode = ast.AliasEmitDefinition
		same := ast.AliasedExpr{
			Inner: ast.ScalarCTERef{Name: "total", Type: chtype.MustParse("Int64")},
			Alias: "total",
		}
		var b strings.Builder
		same.Render(rc, &b)
		if rc.Err != nil || b.String() != "`total`" {
			t.Fatalf("self-aliased ScalarCTERef = %s, err=%v", b.String(), rc.Err)
		}
		renamed := ast.AliasedExpr{
			Inner: ast.ScalarCTERef{Name: "total", Type: chtype.MustParse("Int64")},
			Alias: "grand_total",
		}
		b.Reset()
		renamed.Render(rc, &b)
		if rc.Err != nil || b.String() != "`total` AS `grand_total`" {
			t.Fatalf("renamed ScalarCTERef = %s, err=%v", b.String(), rc.Err)
		}
	})

	t.Run("ScalarSubqueryExpr", func(t *testing.T) {
		rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		sq := ast.ScalarSubqueryExpr{
			Subquery: stubQueryNode{sql: "SELECT max(`x`) FROM `t`", projs: 1},
			Type:     chtype.MustParse("Int64"),
		}
		var b strings.Builder
		sq.Render(rc, &b)
		if rc.Err != nil || b.String() != "(SELECT max(`x`) FROM `t`)" {
			t.Fatalf("ScalarSubqueryExpr = %s, err=%v", b.String(), rc.Err)
		}
		rcBad := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		ast.ScalarSubqueryExpr{Subquery: stubQueryNode{sql: "SELECT 1, 2", projs: 2}}.Render(rcBad, &b)
		if rcBad.Err == nil {
			t.Fatal("expected error for 2-column scalar subquery")
		}
		rcNil := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		ast.ScalarSubqueryExpr{}.Render(rcNil, &b)
		if rcNil.Err == nil {
			t.Fatal("expected error for nil scalar subquery")
		}
	})

	t.Run("LiteralExpr and ParamInlineLiteral emit typed SQL", func(t *testing.T) {
		rc := ast.NewRenderContext(ast.ParamInlineLiteral, "ckp_")
		var b strings.Builder
		ast.LiteralExpr{Type: chtype.MustParse("Decimal(18, 4)"), Value: cktype.MustParseDecimal("12.5")}.Render(rc, &b)
		if rc.Err != nil || b.String() != "CAST('12.5000' AS Decimal(18, 4))" {
			t.Fatalf("LiteralExpr Decimal = %s, err=%v", b.String(), rc.Err)
		}
		lit := rc.AddParam(chtype.MustParse("Date32"), "1900-01-01")
		if rc.Err != nil || lit != "toDate32('1900-01-01')" {
			t.Fatalf("ParamInlineLiteral Date32 = %s, err=%v", lit, rc.Err)
		}
	})

	t.Run("WindowSpecNode RANGE interval lowering", func(t *testing.T) {
		dtCol := ast.ColRef{Source: "t", Name: "ts", Type: chtype.MustParse("DateTime('UTC')")}
		dateCol := ast.ColRef{Source: "t", Name: "d", Type: chtype.MustParse("Date")}
		dt64Col := ast.ColRef{Source: "t", Name: "ts64", Type: chtype.MustParse("DateTime64(3, 'UTC')")}
		intCol := ast.ColRef{Source: "t", Name: "n", Type: chtype.MustParse("Int64")}

		// DateTime + 5 Minute -> 300 PRECEDING
		rc := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		w := ast.WindowSpecNode{
			OrderBy:    []ast.OrderNode{{Expr: dtCol}},
			FrameUnits: "RANGE",
			FrameStart: &ast.WindowBoundNode{Kind: "PRECEDING", Offset: ast.IntervalExpr{Value: 5, Unit: cktype.Minute}},
			FrameEnd:   &ast.WindowBoundNode{Kind: "CURRENT ROW"},
		}
		var b strings.Builder
		w.Render(rc, &b)
		if rc.Err != nil || b.String() != "ORDER BY `t`.`ts` ASC RANGE BETWEEN 300 PRECEDING AND CURRENT ROW" {
			t.Fatalf("DateTime RANGE = %s, err=%v", b.String(), rc.Err)
		}

		// Date + 2 Week -> 14 PRECEDING
		rc = ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
		w.OrderBy = []ast.OrderNode{{Expr: dateCol}}
		w.FrameStart = &ast.WindowBoundNode{Kind: "PRECEDING", Offset: ast.IntervalExpr{Value: 2, Unit: cktype.Week}}
		b.Reset()
		w.Render(rc, &b)
		if rc.Err != nil || b.String() != "ORDER BY `t`.`d` ASC RANGE BETWEEN 14 PRECEDING AND CURRENT ROW" {
			t.Fatalf("Date RANGE = %s, err=%v", b.String(), rc.Err)
		}

		// Error cases: variable unit on DateTime, subsecond on DateTime, Hour on Date, DateTime64, non-temporal, missing OrderBy.
		for _, tc := range []struct {
			name    string
			orderBy []ast.OrderNode
			iv      ast.IntervalExpr
			wantSub string
		}{
			{"dt_month", []ast.OrderNode{{Expr: dtCol}}, ast.IntervalExpr{Value: 1, Unit: cktype.Month}, "variable calendar"},
			{"dt_ms", []ast.OrderNode{{Expr: dtCol}}, ast.IntervalExpr{Value: 500, Unit: cktype.Millisecond}, "subsecond"},
			{"date_hour", []ast.OrderNode{{Expr: dateCol}}, ast.IntervalExpr{Value: 1, Unit: cktype.Hour}, "Day or Week"},
			{"dt64", []ast.OrderNode{{Expr: dt64Col}}, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "DateTime64"},
			{"int_col", []ast.OrderNode{{Expr: intCol}}, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "Date, Date32, or DateTime"},
			{"no_orderby", nil, ast.IntervalExpr{Value: 5, Unit: cktype.Second}, "single temporal ORDER BY"},
		} {
			rcErr := ast.NewRenderContext(ast.ParamClickHouseNative, "ckp_")
			badW := ast.WindowSpecNode{
				OrderBy:    tc.orderBy,
				FrameUnits: "RANGE",
				FrameStart: &ast.WindowBoundNode{Kind: "PRECEDING", Offset: tc.iv},
			}
			b.Reset()
			badW.Render(rcErr, &b)
			if rcErr.Err == nil || !strings.Contains(rcErr.Err.Error(), tc.wantSub) {
				t.Errorf("%s: got err %v, want substring %q", tc.name, rcErr.Err, tc.wantSub)
			}
		}
	})

	t.Run("ColRef.DDLOnly flag", func(t *testing.T) {
		c := ast.ColRef{Source: "t", Name: "raw_input", Type: chtype.MustParse("String"), DDLOnly: true}
		if !c.DDLOnly {
			t.Fatal("DDLOnly flag not set")
		}
	})
}
