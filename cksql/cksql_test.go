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

func TestS8_EmbedPreservesFinalAndIdentParam(t *testing.T) {
	probes := newProbes()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	frag := cksql.Embed(probeSQLFS, "testdata/probe.sql",
		cksql.IdentParam("signal"),
		schema.Final(probes),
		cksql.Param(schema.Int16(), int16(200)),
		cksql.Param(schema.DateTime64(3, "UTC"), since),
		uint64(25),
	)
	plan, err := frag.ToSQL()
	if err != nil {
		t.Fatalf("cksql.Embed failed: %v", err)
	}
	for _, want := range []string{
		"SELECT `probe_id`, {ckp_1:Identifier} AS `metric`",
		"FROM `probes` FINAL",
		"WHERE `status` = {ckp_2:Int16} AND `recorded_at` >= {ckp_3:DateTime64(3, 'UTC')}",
		"LIMIT {ckp_4:UInt64}",
	} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("Embed SQL missing %q:\n%s", want, plan.Statement)
		}
	}
	if plan.OrderedParams[0].HTTPText != "signal" || plan.OrderedParams[0].NativeText != "'signal'" {
		t.Fatalf("Identifier param wire text mismatch (want HTTP unquoted, Native FieldDump quoted), got %+v", plan.OrderedParams[0])
	}
	if plan.OrderedParams[0].TypeSQL != "Identifier" {
		t.Fatalf("expected TypeSQL=Identifier, got %q", plan.OrderedParams[0].TypeSQL)
	}
	if plan.RequiredCaps&query.CapNativeParams == 0 {
		t.Fatalf("expected CapNativeParams bit set")
	}

	// Missing embed path fails cleanly.
	if _, err := cksql.Embed(probeSQLFS, "testdata/missing.sql").ToSQL(); err == nil {
		t.Fatal("expected error for missing embed path")
	}
}

func TestSQLSampleJoinKeywordExprBoolWindowAndLexer(t *testing.T) {
	probes := newProbes()

	// Sample + Join(parts, sep) + Ident + Keyword + RawParam + literal ??.
	parts := []cksql.Fragment{
		cksql.SQL("`status` = ?", int16(200)),
		cksql.SQL("`probe_id` != ?", cksql.RawParam(schema.String(), "bad")),
	}
	plan, err := cksql.SQL(
		"SELECT ?, 'literal?' AS q, $tag$heredoc?$tag$ AS h, /* nested /* ? */ comment */ ? FROM ? WHERE ? -- line comment ?",
		cksql.Ident("probe_id"),
		cksql.SQL("??"),
		schema.Sample(probes, 0.1, 0.5),
		cksql.Join(parts, " AND "),
	).ToSQL()
	if err != nil {
		t.Fatalf("cksql.SQL failed: %v", err)
	}
	for _, want := range []string{
		"SELECT `probe_id`, 'literal?' AS q, $tag$heredoc?$tag$ AS h",
		"FROM `probes` SAMPLE 0.1 OFFSET 0.5",
		"WHERE `status` = {ckp_1:Int16} AND `probe_id` != {ckp_2:String}",
	} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("SQL missing %q:\n%s", want, plan.Statement)
		}
	}

	// Keyword valid & invalid.
	kwPlan, err := cksql.SQL("SELECT 1 FROM ? ?", probes, cksql.Keyword("final")).ToSQL()
	if err != nil || kwPlan.Statement != "SELECT 1 FROM `probes` FINAL" {
		t.Fatalf("Keyword failed: %q err=%v", kwPlan.Statement, err)
	}
	if _, err := cksql.Keyword("NOT_A_REAL_KEYWORD").ToSQL(); err == nil {
		t.Fatal("expected unknown keyword error")
	}

	// Expr, Bool, WindowExpr lifting into query builder.
	rawExpr := cksql.Expr(cksql.SQL("cityHash64(?)", probes.ProbeID), schema.UInt64()).As("h")
	rawPred := cksql.Bool(cksql.SQL("length(?) > ?", probes.ProbeID, uint64(3)))
	rawWin := cksql.WindowExpr(cksql.SQL("row_number() OVER (ORDER BY ?)", probes.RecordedAt), schema.UInt64()).As("rn")
	sub := query.From(probes).Select(probes.ProbeID).Limit(5)

	qPlan, err := query.From(probes).Select(rawExpr, rawWin).Where(rawPred).ToSQL()
	if err != nil {
		t.Fatalf("lifted cksql query failed: %v", err)
	}
	for _, want := range []string{
		"cityHash64(`probes`.`probe_id`) AS `h`",
		"row_number() OVER (ORDER BY `probes`.`recorded_at`) AS `rn`",
		"WHERE length(`probes`.`probe_id`) > {ckp_1:UInt64}",
	} {
		if !strings.Contains(qPlan.Statement, want) {
			t.Fatalf("lifted query missing %q:\n%s", want, qPlan.Statement)
		}
	}

	// Subquery interpolation & plain Go inferred types.
	ip4 := netip.MustParseAddr("10.0.0.1")
	ip6 := netip.MustParseAddr("2001:db8::1")
	u := cktype.NewUUID()
	plainPlan, err := cksql.SQL(
		"SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM ?",
		"str", true, int(1), int8(2), int16(3), int32(4), int64(5),
		uint(6), uint8(7), uint16(8), uint32(9), uint64(10),
		float32(1.5), float64(2.5), ip4, ip6, u, []string{"a", "b"}, []int64{1, 2},
		sub,
	).ToSQL()
	if err != nil {
		t.Fatalf("plain types failed: %v", err)
	}
	if len(plainPlan.OrderedParams) != 19 || !strings.Contains(plainPlan.Statement, "FROM (SELECT `probes`.`probe_id` FROM `probes` LIMIT 5)") {
		t.Fatalf("unexpected plain types plan: params=%d sql=%s", len(plainPlan.OrderedParams), plainPlan.Statement)
	}

	// Extended inferred types + escaped single quotes in template.
	jd, _ := cktype.ParseJSONDoc([]byte(`{"a":1}`))
	extPlan, err := cksql.SQL(
		"SELECT 'it''s \\'ok\\'', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?",
		cktype.BFloat16FromFloat32(1.5),
		cktype.MustParseInt128("1"), cktype.MustParseInt256("2"),
		cktype.MustParseUInt128("3"), cktype.MustParseUInt256("4"),
		cktype.MustParseDate("2026-01-01"), cktype.MustParseDate32("2026-01-02"),
		time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), jd,
		[]bool{true}, []int8{1}, []int16{2}, []int32{3},
		[]uint8{4}, []uint16{5}, []uint32{6}, []uint64{7},
		[]float32{1.5}, []float64{2.5},
		cksql.Param(schema.Nullable(schema.String()), cktype.NullValue[string]()),
	).ToSQL()
	if err != nil || len(extPlan.OrderedParams) != 20 {
		t.Fatalf("extended plain types failed: err=%v params=%d", err, len(extPlan.OrderedParams))
	}
}

func TestSingleStatementGuardAndErrorPaths(t *testing.T) {
	probes := newProbes()

	badCases := []struct {
		name string
		frag cksql.Fragment
	}{
		{"MultiStatement", cksql.SQL("SELECT 1; DROP TABLE probes")},
		{"NulByte", cksql.SQL("SELECT 1\x00")},
		{"TooFewArgs", cksql.SQL("SELECT ?, ?", 1)},
		{"TooManyArgs", cksql.SQL("SELECT ?", 1, 2)},
		{"UnterminatedQuote", cksql.SQL("SELECT 'abc")},
		{"UnterminatedBlockComment", cksql.SQL("SELECT /* abc")},
		{"UnterminatedHeredoc", cksql.SQL("SELECT $a$abc")},
		{"NilArg", cksql.SQL("SELECT ?", nil)},
		{"UnsupportedDecimalWithoutParam", cksql.SQL("SELECT ?", cktype.MustDecimalStrict("1.23", 10, 2))},
		{"EmptyIdent", cksql.SQL("SELECT ?", cksql.Ident(""))},
		{"InjectionIdent", cksql.SQL("SELECT 1 FROM ?", cksql.Ident("probes; DROP TABLE x"))},
		{"BadIdentParam", cksql.SQL("SELECT ?", cksql.IdentParam("a; DROP"))},
		{"EmptyRawParamType", cksql.SQL("SELECT ?", cksql.RawParam(cktype.NewType[int](""), 1))},
		{"BadRawParamType", cksql.SQL("SELECT ?", cksql.RawParam(cktype.NewType[int]("NotAType"), 1))},
		{"InvalidIPAddr", cksql.SQL("SELECT ?", netip.Addr{})},
		{"InvalidSampleTable", cksql.SQL("SELECT * FROM ?", schema.Sample(probes, -1))},
		{"JoinPropagatesErr", cksql.Join([]cksql.Fragment{cksql.Keyword("NOPE")}, ", ")},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.frag.ToSQL(); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Error propagation through Expr / Bool / WindowExpr.
	badFrag := cksql.Keyword("NOPE")
	badTyp := cktype.NewType[string]("")
	for _, q := range []query.AnyQuery{
		query.From(probes).Select(cksql.Expr(badFrag, schema.String())),
		query.From(probes).Select(cksql.Expr(cksql.SQL("1"), badTyp)),
		query.From(probes).Select(probes.ProbeID).Where(cksql.Bool(badFrag)),
		query.From(probes).Select(cksql.WindowExpr(badFrag, schema.UInt64())),
		query.From(probes).Select(cksql.WindowExpr(cksql.SQL("1"), cktype.NewType[uint64](""))),
	} {
		if _, err := q.ToSQL(); err == nil {
			t.Fatalf("expected lifted error propagation in ToSQL")
		}
	}
}

func TestWindowExprOverAndLambdaInterpolation(t *testing.T) {
	probes := newProbes()

	// P0: cksql.WindowExpr + OverNamed / Over / IgnoreNulls / RespectNulls preserves full fragment.
	w := expr.WindowDef().PartitionBy(probes.ProbeID).OrderBy(probes.RecordedAt.Asc())
	leadNamed := cksql.WindowExpr(cksql.SQL("leadInFrame(?, 1)", probes.Signal), schema.Decimal(20, 5)).
		IgnoreNulls().
		OverNamed("w").
		As("next_sig")
	leadInline := cksql.WindowExpr(cksql.SQL("leadInFrame(?, 2)", probes.Signal), schema.Decimal(20, 5)).
		RespectNulls().
		Over(w).
		As("next2_sig")

	winPlan, err := query.From(probes).
		Select(probes.ProbeID, leadNamed, leadInline).
		Window("w", w).
		ToSQL()
	if err != nil {
		t.Fatalf("WindowExpr Over failed: %v", err)
	}
	for _, want := range []string{
		"leadInFrame(`probes`.`signal`, 1) IGNORE NULLS OVER `w` AS `next_sig`",
		"leadInFrame(`probes`.`signal`, 2) RESPECT NULLS OVER (PARTITION BY `probes`.`probe_id` ORDER BY `probes`.`recorded_at` ASC) AS `next2_sig`",
	} {
		if !strings.Contains(winPlan.Statement, want) {
			t.Fatalf("WindowExpr SQL missing %q:\n%s", want, winPlan.Statement)
		}
	}

	// Lambda interpolation inside cksql.SQL (since expr.Lambda implements expr.AnyExpr).
	xp := expr.LambdaParam("x", schema.Int64())
	fn := expr.Lambda1(xp, xp.Gt(0))
	lamPlan, err := cksql.SQL("SELECT arrayExists(?, ?)", fn, []int64{-1, 2, 3}).ToSQL()
	if err != nil {
		t.Fatalf("cksql.SQL with expr.Lambda failed: %v", err)
	}
	wantLam := "SELECT arrayExists(x -> x > {ckp_1:Int64}, {ckp_2:Array(Int64)})"
	if lamPlan.Statement != wantLam {
		t.Fatalf("cksql.SQL Lambda mismatch:\ngot:  %s\nwant: %s", lamPlan.Statement, wantLam)
	}

	// Omitted expr argument fails cleanly instead of panicking.
	if _, err := cksql.SQL("SELECT ?", expr.Omitted()).ToSQL(); err == nil {
		t.Fatal("expected error for omitted expression in cksql.SQL")
	}
}
