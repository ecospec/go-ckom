package cksql_test

import (
	"embed"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

//go:embed testdata/probe.sql
var probeSQLFS embed.FS

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Status     schema.Col[int16]
}

func newProbes() ProbesTable {
	return schema.Define("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
		t.Signal = d.Col("signal", schema.Decimal(20, 5))
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		t.Status = d.Col("status", schema.Int16())
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
}

func TestEmbedSQLKeywordsLiftingAndGuards(t *testing.T) {
	probes := newProbes()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// Embed + IdentParam + Final.
	plan, err := cksql.Embed(probeSQLFS, "testdata/probe.sql",
		cksql.IdentParam("signal"), schema.Final(probes),
		cksql.Param(schema.Int16(), int16(200)), cksql.Param(schema.DateTime64(3, "UTC"), since), uint64(25),
	).ToSQL()
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	for _, want := range []string{
		"SELECT `probe_id`, {ckp_1:Identifier} AS `metric`", "FROM `probes` FINAL",
		"WHERE `status` = {ckp_2:Int16} AND `recorded_at` >= {ckp_3:DateTime64(3, 'UTC')}", "LIMIT {ckp_4:UInt64}",
	} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("missing %q in %s", want, plan.Statement)
		}
	}
	if plan.OrderedParams[0].HTTPText != "signal" || plan.OrderedParams[0].NativeText != "'signal'" || plan.RequiredCaps&query.CapNativeParams == 0 {
		t.Fatalf("param/caps mismatch: %+v", plan.OrderedParams[0])
	}
	if _, err := cksql.Embed(probeSQLFS, "testdata/missing.sql").ToSQL(); err == nil {
		t.Fatal("expected missing embed error")
	}

	// Lexer (quotes, heredoc, nested comments, ??) + Sample + Join + Keyword + lifting into query + Lambda.
	parts := []cksql.Fragment{cksql.SQL("`status` = ?", int16(200)), cksql.SQL("`probe_id` != ?", cksql.RawParam(schema.String(), "bad"))}
	p2, err := cksql.SQL(
		"SELECT ?, 'literal?' AS q, $tag$heredoc?$tag$ AS h, /* nested /* ? */ */ ? FROM ? WHERE ? -- ?",
		cksql.Ident("probe_id"), cksql.SQL("??"), schema.Sample(probes, 0.1, 0.5), cksql.Join(parts, " AND "),
	).ToSQL()
	if err != nil || !strings.Contains(p2.Statement, "FROM `probes` SAMPLE 0.1 OFFSET 0.5 WHERE `status` = {ckp_1:Int16} AND `probe_id` != {ckp_2:String}") {
		t.Fatalf("SQL lexer/join: err=%v sql=%s", err, p2.Statement)
	}
	for _, kw := range []string{"SELECT", "final", "PREWHERE", "QUALIFY", "INTERPOLATE", "SETTINGS", "MATERIALIZED", "TTL"} {
		if p, err := cksql.Keyword(kw).ToSQL(); err != nil || p.Statement != strings.ToUpper(kw) {
			t.Fatalf("Keyword(%q): %q %v", kw, p.Statement, err)
		}
	}

	w := expr.WindowDef().PartitionBy(probes.ProbeID).OrderBy(probes.RecordedAt.Asc())
	qPlan, err := query.From(probes).
		Select(
			cksql.Expr(cksql.SQL("cityHash64(?)", probes.ProbeID), schema.UInt64()).As("h"),
			cksql.WindowExpr(cksql.SQL("leadInFrame(?, 1)", probes.Signal), schema.Decimal(20, 5)).IgnoreNulls().OverNamed("w").As("next_sig"),
		).
		Where(cksql.Bool(cksql.SQL("length(?) > ?", probes.ProbeID, uint64(3)))).
		Window("w", w).ToSQL()
	if err != nil || !strings.Contains(qPlan.Statement, "leadInFrame(`probes`.`signal`, 1) IGNORE NULLS OVER `w` AS `next_sig`") {
		t.Fatalf("lifted query: err=%v sql=%s", err, qPlan.Statement)
	}

	xp := expr.LambdaParam("x", schema.Int64())
	if lp, err := cksql.SQL("SELECT arrayExists(?, ?)", expr.Lambda1(xp, xp.Gt(0)), []int64{-1, 2}).ToSQL(); err != nil || lp.Statement != "SELECT arrayExists(x -> x > {ckp_1:Int64}, {ckp_2:Array(Int64)})" {
		t.Fatalf("lambda: %q %v", lp.Statement, err)
	}

	// Plain & extended Go inferred types + subquery interpolation.
	jd, _ := cktype.ParseJSONDoc([]byte(`{"a":1}`))
	sub := query.From(probes).Select(probes.ProbeID).Limit(5)
	if pp, err := cksql.SQL(
		"SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM ?",
		"s", true, int64(5), uint64(10), float64(2.5), netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("2001:db8::1"),
		cktype.NewUUID(), []string{"a"}, []int64{1}, cktype.BFloat16FromFloat32(1.5), cktype.MustParseInt128("1"),
		cktype.MustParseDate("2026-01-01"), since, jd, []uint8{4}, cksql.Param(schema.Nullable(schema.String()), cktype.NullValue[string]()), sub,
	).ToSQL(); err != nil || len(pp.OrderedParams) != 17 || !strings.Contains(pp.Statement, "FROM (SELECT `probes`.`probe_id` FROM `probes` LIMIT 5)") {
		t.Fatalf("inferred types: err=%v params=%d sql=%s", err, len(pp.OrderedParams), pp.Statement)
	}

	// Guardrail error cases.
	for _, bad := range []cksql.Fragment{
		cksql.SQL("SELECT 1; DROP TABLE probes"), cksql.SQL("SELECT 1\x00"),
		cksql.SQL("SELECT ?, ?", 1), cksql.SQL("SELECT ?", 1, 2),
		cksql.SQL("SELECT 'abc"), cksql.SQL("SELECT /* abc"), cksql.SQL("SELECT $a$abc"),
		cksql.SQL("SELECT ?", nil), cksql.SQL("SELECT ?", cktype.MustDecimalStrict("1.23", 10, 2)),
		cksql.SQL("SELECT ?", cksql.Ident("a; DROP")), cksql.SQL("SELECT ?", cksql.IdentParam("a; DROP")),
		cksql.SQL("SELECT ?", cksql.RawParam(cktype.NewType[int]("NotAType"), 1)),
		cksql.SQL("SELECT ?", netip.Addr{}), cksql.SQL("SELECT ?", expr.Omitted()),
		cksql.Keyword("NOT_A_REAL_KEYWORD"), cksql.Keyword("DROP; SELECT 1"),
	} {
		if _, err := bad.ToSQL(); err == nil {
			t.Fatalf("expected error for bad fragment")
		}
	}
}
