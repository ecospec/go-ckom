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

func TestEmbedSQLKeywordsLiftingAndGuards(t *testing.T) {
	probes := schema.Define("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.Signal = d.Col("probe_id", schema.LowCardinality(schema.String())), d.Col("signal", schema.Decimal(20, 5))
		t.RecordedAt, t.Status = d.Col("recorded_at", schema.DateTime64(3, "UTC")), d.Col("status", schema.Int16())
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	})
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	plan, err := cksql.Embed(probeSQLFS, "testdata/probe.sql",
		cksql.IdentParam("signal"), schema.Final(probes), cksql.Param(schema.Int16(), int16(200)), cksql.Param(schema.DateTime64(3, "UTC"), since), uint64(25),
	).ToSQL()
	if err != nil || !strings.Contains(plan.Statement, "{ckp_1:Identifier} AS `metric`") || !strings.Contains(plan.Statement, "FROM `probes` FINAL") ||
		plan.OrderedParams[0].HTTPText != "signal" || plan.OrderedParams[0].NativeText != "'signal'" || plan.RequiredCaps&query.CapNativeParams == 0 {
		t.Fatalf("Embed failed: err=%v sql=%s", err, plan.Statement)
	}
	parts := []cksql.Fragment{cksql.SQL("`status` = ?", int16(200)), cksql.SQL("`probe_id` != ?", cksql.Param(schema.String(), "bad"))}
	p2, err := cksql.SQL("SELECT ?, 'literal?' AS q, $tag$heredoc?$tag$ AS h, /* nested /* ? */ */ ? FROM ? WHERE ? -- ?",
		cksql.Ident("probe_id"), cksql.SQL("??"), schema.Final(probes), cksql.Join(parts, " AND "),
	).ToSQL()
	if err != nil || !strings.Contains(p2.Statement, "FROM `probes` FINAL WHERE `status` = {ckp_1:Int16} AND `probe_id` != {ckp_2:String}") {
		t.Fatalf("SQL lexer/join: err=%v sql=%s", err, p2.Statement)
	}
	w := expr.WindowDef().PartitionBy(probes.ProbeID).OrderBy(probes.RecordedAt.Asc())
	qPlan, err := query.From(probes).
		Select(cksql.Expr(cksql.SQL("cityHash64(?)", probes.ProbeID), schema.UInt64()).As("h"),
			cksql.WindowExpr(cksql.SQL("leadInFrame(?, 1)", probes.Signal), schema.Decimal(20, 5)).IgnoreNulls().OverNamed("w").As("next_sig")).
		Where(cksql.Bool(cksql.SQL("length(?) > ?", probes.ProbeID, uint64(3)))).Window("w", w).ToSQL()
	if err != nil || !strings.Contains(qPlan.Statement, "leadInFrame(`probes`.`signal`, 1) IGNORE NULLS OVER `w` AS `next_sig`") {
		t.Fatalf("lifted query: err=%v sql=%s", err, qPlan.Statement)
	}
	jd, _ := cktype.ParseJSONDoc([]byte(`{"a":1}`))
	if lp, err := cksql.SQL("SELECT ?, ?, ?, ?, ? FROM ?",
		[]int64{-1, 2}, netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("2001:db8::1"),
		cktype.NewUUID(), jd, query.From(probes).Select(probes.ProbeID).Limit(5),
	).ToSQL(); err != nil || len(lp.OrderedParams) != 5 {
		t.Fatalf("inferred/subquery: err=%v params=%d", err, len(lp.OrderedParams))
	}
	for _, bad := range []cksql.Fragment{
		cksql.Embed(probeSQLFS, "testdata/missing.sql"), cksql.SQL("SELECT 1; DROP TABLE probes"), cksql.SQL("SELECT 1\x00"),
		cksql.SQL("SELECT ?, ?", 1), cksql.SQL("SELECT ?", 1, 2), cksql.SQL("SELECT 'abc"), cksql.SQL("SELECT /* abc"), cksql.SQL("SELECT $a$abc"),
		cksql.SQL("SELECT ?", nil), cksql.SQL("SELECT ?", cktype.MustParseDecimal("1.23")),
		cksql.SQL("SELECT ?", cksql.Ident("a; DROP")), cksql.SQL("SELECT ?", cksql.IdentParam("a; DROP")),
		cksql.SQL("SELECT ?", cksql.Param(cktype.NewType[int]("NotAType"), 1)),
		cksql.SQL("SELECT ?", netip.Addr{}), cksql.SQL("SELECT ?", expr.Omitted()),
	} {
		if _, err := bad.ToSQL(); err == nil {
			t.Fatal("expected error for bad fragment")
		}
	}
}
