package query_test

import (
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Status     schema.Col[int16]
	Day        schema.ComputedCol[cktype.Date]
	RawPayload schema.EphemeralCol[string]
}
type SpansTable struct {
	schema.Table[SpansTable, schema.CapFinalizable]
	TenantID, SpanID, ParentID schema.Col[string]
	Timestamp                  schema.Col[time.Time]
	DurationMs                 schema.Col[float64]
	Attrs                      schema.Col[map[string]string]
	Payload                    schema.Col[cktype.JSONDoc]
}
type BillingRollupTable struct {
	schema.Table[BillingRollupTable, schema.CapFinalizable]
	TenantID schema.Col[string]
	SumState schema.Col[cktype.AggState[cktype.Decimal]]
}

func newFixtures() (ProbesTable, expr.Expr[string], SpansTable) {
	var leaked expr.Expr[string]
	probes := schema.Define("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.Signal = d.Col("probe_id", schema.LowCardinality(schema.String())), d.Col("signal", schema.Decimal(20, 5))
		t.RecordedAt, t.Status = d.Col("recorded_at", schema.DateTime64(3, "UTC")), d.Col("status", schema.Int16())
		t.Day, t.RawPayload = d.Materialized("day", schema.Date(), expr.ToDate(t.RecordedAt)), d.Ephemeral("raw_payload", schema.String())
		leaked = d.EphemeralRef(t.RawPayload)
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
	spans := schema.Define("spans", func(t *SpansTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID, t.SpanID, t.ParentID = d.Col("tenant_id", schema.LowCardinality(schema.String())), d.Col("span_id", schema.String()), d.Col("parent_id", schema.String())
		t.Timestamp, t.DurationMs = d.Col("timestamp", schema.DateTime64(3, "UTC")), d.Col("duration_ms", schema.Float64())
		t.Attrs, t.Payload = d.Col("attrs", schema.Map(schema.String(), schema.String())), d.Col("payload", schema.JSON("max_dynamic_paths=256"))
		d.Engine(schema.ReplacingMergeTree(t.Timestamp))
		d.OrderBy(t.TenantID, t.Timestamp, t.SpanID)
	})
	return probes, leaked, spans
}

func mustPlan(t *testing.T, q query.Executable, opts ...query.CompileOption) query.CompiledPlan {
	t.Helper()
	p, err := q.ToSQL(opts...)
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	return p
}
func assertHas(t *testing.T, sql string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(sql, w) {
			t.Fatalf("missing %q in:\n%s", w, sql)
		}
	}
}
func expectErrs(t *testing.T, sub string, bads ...query.Executable) {
	t.Helper()
	for i, bad := range bads {
		if _, err := bad.ToSQL(); err == nil || (sub != "" && !strings.Contains(err.Error(), sub)) {
			t.Fatalf("case %d: want %q, got %v", i, sub, err)
		}
	}
}

func TestSelectJoinsCTEsMVAndInsert(t *testing.T) {
	probes, leaked, spans := newFixtures()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	totalSig, cnt := expr.Sum(probes.Signal).As("total_signal"), expr.Count().As("cnt")
	q := query.From(probes).Pipe(query.Final).Select(probes.ProbeID, totalSig, cnt).
		Where(probes.Status.Eq(200), probes.RecordedAt.Gte(since)).GroupBy(probes.ProbeID).Having(cnt.Gt(5)).OrderBy(totalSig.Desc()).Limit(10).Offset(2)
	p := mustPlan(t, q)
	if len(p.OrderedParams) != 3 || p.Projections[1].TypeSQL != "Decimal(38, 5)" ||
		mustPlan(t, q.Settings(query.Setting("max_threads", 4)), query.WithTarget(query.HTTPTarget())).EffectiveSettings()["max_threads"] != 4 {
		t.Fatalf("plan meta mismatch: %+v", p)
	}
	assertHas(t, p.Statement, "FROM `probes` FINAL WHERE (`probes`.`status` = {ckp_1:Int16})", "HAVING `cnt` > {ckp_3:UInt64} ORDER BY `total_signal` DESC LIMIT 10 OFFSET 2")
	assertHas(t, mustPlan(t, q, query.WithTarget(query.StdSQLTarget(true))).Statement, "WHERE (`probes`.`status` = ?) AND (`probes`.`recorded_at` >= ?)")

	svc := "checkout"
	qObs := query.From(spans).Pipe(query.Final).
		PipeWhen(true, func(q query.Query[schema.CapFinalizable]) query.Query[schema.CapFinalizable] {
			return q.Pipe(query.Prewhere, expr.MapAt(spans.Attrs, "service").Eq(svc))
		}).
		Select(spans.SpanID, expr.JSONPath(spans.Payload, schema.Int64(), "attrs", "status").As("st"))
	assertHas(t, mustPlan(t, qObs).Statement, "PREWHERE `spans`.`attrs`[{ckp_1:String}] = {ckp_2:String}", "`spans`.`payload`.`attrs`.`status`.:Int64 AS `st`")

	bookDay := expr.ToDate(probes.RecordedAt).As("book_day")
	pTot := mustPlan(t, query.From(probes).Select(bookDay, probes.ProbeID).GroupBy(bookDay, probes.ProbeID).WithTotals())
	if !pTot.WithTotals || pTot.RequiredCaps&query.CapTotals == 0 {
		t.Fatal("missing WithTotals cap")
	}
	assertHas(t, pTot.Statement, "GROUP BY `book_day`, `probes`.`probe_id` WITH TOTALS")

	l, r := spans.As("l"), spans.As("r")
	bigU, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	if bd, err := cktype.DecimalFromUnscaledBigInt(bigU, 38, 18); err != nil || bd.String() != "123456789012.345678901234567890" {
		t.Fatalf("DecimalFromUnscaledBigInt: %v %v", bd, err)
	}
	if mustPlan(t, query.From(l).FullJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(expr.Coalesce(l.SpanID, r.SpanID))).ForcedSettings["join_use_nulls"] != 1 ||
		mustPlan(t, query.From(l).LeftJoin(r, l.TenantID.EqExpr(r.TenantID)).JoinUseDefaults().Select(l.SpanID, expr.Upper(r.SpanID)), query.WithSettingsMode(query.SettingsInlineForced)).ForcedSettings["join_use_nulls"] != 0 {
		t.Fatal("join_use_nulls setting mismatch")
	}
	win5 := expr.WindowDef().PartitionBy(probes.ProbeID).OrderBy(expr.ToDateTime(probes.RecordedAt, "UTC").Asc()).RowsBetween(expr.Preceding(5), expr.CurrentRow())
	vwap := expr.SafeDivideDecimal(expr.Sum(probes.Signal).OverNamed("w5"), expr.Sum(probes.Signal).OverNamed("w5"), 5).As("vwap")
	assertHas(t, mustPlan(t, query.From(probes).Select(probes.ProbeID, vwap).Window("w5", win5).Qualify(vwap.Gt(cktype.Some(cktype.MustParseDecimal("1.00000"))))).Statement, "WINDOW `w5` AS (", "QUALIFY `vwap` > ")

	c1 := query.ScalarCTE("c1", expr.Lit(schema.Int64(), 10))
	c2 := query.ScalarCTE("c2", expr.Add(c1, expr.Lit(schema.Int64(), 20)))
	assertHas(t, mustPlan(t, query.From(probes).Select(probes.ProbeID, c2)).Statement, "WITH 10 AS `c1`, (`c1` + 20) AS `c2`")
	tCTE := query.CTE("m", query.From(probes).Select(probes.ProbeID))
	assertHas(t, mustPlan(t, query.FromCTE(tCTE).Select(tCTE.Col(probes.ProbeID))).Statement, "WITH `m` AS (SELECT")
	extProbeID := query.ExternalCol("probe_id", schema.String())
	ext := query.NewExternalTable("ext_p", "TabSeparated", []byte("p1\n"), extProbeID)
	sub := query.Subquery("s", query.From(probes).InnerJoin(ext, probes.ProbeID.EqExpr(ext.Col(extProbeID))).Select(probes.ProbeID).Settings(query.Setting("max_threads", 2)))
	outerP := mustPlan(t, query.FromSubquery(sub).Distinct().Select(sub.Col(probes.ProbeID)).Settings(query.Setting("max_threads", 8)).Format("JSONEachRow"))
	if len(outerP.ExternalTables) != 1 || outerP.RequiredCaps&query.CapExternalTables == 0 || outerP.EffectiveSettings()["max_threads"] != 8 {
		t.Fatalf("Subquery/Ext meta mismatch: %+v", outerP)
	}
	extSub := query.FromExternalTable(ext)
	inExt := probes.ProbeID.InSubquery(extSub)
	preSub := query.From(probes).Select(probes.ProbeID, probes.Status).Where(inExt)
	subP := mustPlan(t, query.From(probes).Select(probes.ProbeID).Where(
		expr.Tuple(probes.ProbeID, probes.Status).InSubquery(preSub).Or(probes.ProbeID.NotInSubquery(extSub)),
	))
	assertHas(t, subP.Statement, "(`probes`.`probe_id`, `probes`.`status`) IN (SELECT `probes`.`probe_id`, `probes`.`status` FROM `probes` WHERE `probes`.`probe_id` IN (SELECT * FROM `ext_p`))", "`probes`.`probe_id` NOT IN (SELECT * FROM `ext_p`)")
	if len(subP.ExternalTables) != 1 || subP.RequiredCaps&query.CapExternalTables == 0 {
		t.Fatalf("InSubquery ExternalTables propagation failed: %+v", subP)
	}

	rollup := schema.Define("billing_rollup", func(t *BillingRollupTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID, t.SumState = d.Col("tenant_id", schema.String()), d.Col("sum_state", schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal(20, 5)))
		d.Engine(schema.AggregatingMergeTree())
	})
	cond := probes.Status.Eq(200)
	validSel := query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).StateIf(cond)).GroupBy(probes.ProbeID)
	assertHas(t, mustPlan(t, query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(validSel)).Statement, "INSERT INTO `billing_rollup` (`tenant_id`, `sum_state`) SELECT")
	assertHas(t, mustPlan(t, query.InsertInto(probes).Columns(probes.ProbeID, probes.Signal, probes.Status).
		Row(probes.ProbeID.Set("p1"), probes.Signal.Set(cktype.MustParseDecimal("12.34500")), probes.Status.Set(200)).
		Row(probes.ProbeID.Set("p2"), probes.Signal.SetDefault(), probes.Status.Set(201))).Statement, "VALUES ({ckp_1:String}, 12.34500, {ckp_2:Int16}), ({ckp_3:String}, DEFAULT, {ckp_4:Int16})")
	if spec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.Signal).BatchSpec(); err != nil || spec.Statement != "INSERT INTO `probes` (`probe_id`, `signal`) FORMAT Native" {
		t.Fatalf("BatchSpec: %v %+v", err, spec)
	}
	if defSpec, err := query.InsertInto(probes).BatchSpec(); err != nil || strings.Contains(defSpec.Statement, "raw_payload") || strings.Contains(defSpec.Statement, "`day`") {
		t.Fatalf("default BatchSpec must exclude EPHEMERAL and MATERIALIZED columns: err=%v stmt=%s", err, defSpec.Statement)
	}
	if ephSpec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.RawPayload).BatchSpec(); err != nil || !strings.Contains(ephSpec.Statement, "`raw_payload`") {
		t.Fatalf("explicit Columns BatchSpec must allow EPHEMERAL column: err=%v stmt=%s", err, ephSpec.Statement)
	}

	expectErrs(t, "Code 43", query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).If(cond).State()).GroupBy(probes.ProbeID)))
	expectErrs(t, "",
		query.From(l).RightJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(l.SpanID),
		query.From(spans).InnerJoin(probes, spans.SpanID.EqExpr(probes.ProbeID), query.Semi()).Select(spans.SpanID),
		query.From(spans).InnerJoin(probes, spans.SpanID.EqExpr(probes.ProbeID), query.Using(spans.SpanID)).Select(spans.SpanID),
		query.From(probes).Select(leaked), query.From(probes).Pipe(query.Sample, -0.5),
		query.From(probes).Settings(query.Setting("query_id", "bad")), query.From(probes).Format("bad;fmt"), query.InsertInto(probes),
		query.From(probes).Select(probes.ProbeID).Where(probes.ProbeID.InSubquery(nil)),
		query.From(probes).Select(probes.ProbeID).Where(expr.Tuple(probes.ProbeID, probes.Status).InSubquery(query.From(probes).Select(probes.ProbeID))),
	)

	devEvents := schema.DefineIn("db_dev", "events", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID)
	})
	userEvents := schema.DefineIn("db_user", "events", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID)
	})
	expectErrs(t, "disambiguate with .As",
		query.From(devEvents).InnerJoin(userEvents, devEvents.ProbeID.EqExpr(userEvents.ProbeID)).Select(devEvents.ProbeID),
		query.From(devEvents.As("e")).InnerJoin(userEvents.As("e"), devEvents.As("e").ProbeID.EqExpr(userEvents.As("e").ProbeID)).Select(devEvents.As("e").ProbeID),
		query.From(devEvents).Select(userEvents.ProbeID),
		query.From(devEvents).Select(devEvents.ProbeID).Where(devEvents.ProbeID.InSubquery(
			query.From(userEvents).Select(userEvents.ProbeID).Where(userEvents.ProbeID.EqExpr(devEvents.ProbeID)),
		)),
	)
	expectErrs(t, "self-join",
		query.From(spans).InnerJoin(spans, spans.SpanID.EqExpr(spans.ParentID)).Select(spans.SpanID),
	)
	de, ue := devEvents.As("de"), userEvents.As("ue")
	crossPlan := mustPlan(t, query.From(de).InnerJoin(ue, de.ProbeID.EqExpr(ue.ProbeID)).Select(de.ProbeID, ue.ProbeID.As("u_pid")))
	assertHas(t, crossPlan.Statement, "FROM `db_dev`.`events` AS `de` INNER JOIN `db_user`.`events` AS `ue` ON `de`.`probe_id` = `ue`.`probe_id`")

	wildSpans := mustPlan(t, query.From(spans))
	if wildSpans.RequiredCaps&query.CapJSON == 0 {
		t.Fatalf("SELECT * on table with JSON column must require CapJSON, got 0x%x", wildSpans.RequiredCaps)
	}

	// Verify compiler-owned INSERT ... SETTINGS ... VALUES placement and cross-dialect re-compilation.
	insPre := mustPlan(t, query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt).Row(probes.ProbeID.Set("p1"), probes.RecordedAt.Set(time.Date(2026, 3, 10, 14, 20, 30, 456_000_000, time.UTC))).Settings(query.Setting("max_insert_block_size", 1024)))
	insPos, err := query.CompileForTarget(insPre, query.StdSQLTarget(true), query.Setting("async_insert", 0))
	if err != nil {
		t.Fatalf("CompileForTarget INSERT VALUES: %v", err)
	}
	assertHas(t, insPos.Statement, "INSERT INTO `probes` (`probe_id`, `recorded_at`) SETTINGS async_insert = 0, max_insert_block_size = 1024 VALUES (?, ?)")
	if v1, err := insPos.OrderedParams[1].SQLDriverValue(true); err != nil || v1 != "2026-03-10 14:20:30.456" {
		t.Fatalf("SQLDriverValue DateTime64 positional = (%v, %v)", v1, err)
	}
}

func TestCompileFailProofs(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	const hdr = `package neg
import ("embed"; "io/fs"; "os"; "github.com/ecospec/go-ckom/cksql"; "github.com/ecospec/go-ckom/cktype"; "github.com/ecospec/go-ckom/expr"; "github.com/ecospec/go-ckom/query"; "github.com/ecospec/go-ckom/schema")
var (_ = embed.FS{}; _ fs.FS; _ = os.DirFS; _ = cktype.Second; _ = expr.Count; _ = query.From[schema.CapPlain]; _ = cksql.SQL)
type MT struct { schema.Table[MT, schema.CapMergeTree]; ID schema.Col[string]; S schema.Col[int16]; A schema.Col[cktype.Decimal]; C schema.ComputedCol[string]; E schema.EphemeralCol[string] }
type Mem struct { schema.Table[Mem, schema.CapPlain]; ID schema.Col[string] }
var mt = schema.Define("mt", func(t *MT, d *schema.Def[schema.CapMergeTree]) { t.ID, t.S, t.A = d.Col("id", schema.String()), d.Col("s", schema.Int16()), d.Col("a", schema.Decimal128(18)); t.C, t.E = d.Materialized("c", schema.String(), expr.Upper(t.ID)), d.Ephemeral("e", schema.String()); d.Engine(schema.MergeTree()) })
var mem = schema.Define("mem", func(t *Mem, d *schema.Def[schema.CapPlain]) { t.ID = d.Col("id", schema.String()); d.Engine(schema.Memory()) })
`
	cases := [][2]string{
		{"Final_MergeTree", `func f() { _ = query.From(mt).Pipe(query.Final) }`},
		{"Prewhere_Mem", `func f() { _ = query.From(mem).Pipe(query.Prewhere, mem.ID.Eq("a")) }`},
		{"Sample_Mem", `func f() { _ = query.From(mem).Pipe(query.Sample, 0.1) }`},
		{"Write_Computed", `func f() { _ = query.InsertInto(mt).Columns(mt.C) }`},
		{"Read_Ephemeral", `func f() { _ = query.From(mt).Select(mt.E) }`},
		{"Add_Decimal", `func f() { _ = expr.Add(mt.A, mt.A) }`},
		{"Add_String", `func f() { _ = expr.Add(mt.ID, mt.ID) }`},
		{"JSONPath_Int", `func f() { _ = expr.JSONPath(mt.S, schema.Int64(), "k") }`},
		{"Interval_Str", `func f() { _ = expr.AddInterval(mt.ID, cktype.MustNewInterval(1, cktype.Second)) }`},
		{"TypeMismatch_Eq", `func f() { _ = mt.S.Eq("bad") }`},
		{"Dyn_cksql_SQL", `func f(s string) { _ = cksql.SQL(s) }`},
		{"NonEmbed_cksql", `func f() { var fsys fs.FS = os.DirFS("."); _ = cksql.Embed(fsys, "p.sql") }`},
		{"DynPath_cksql", `func f(fsys embed.FS, p string) { _ = cksql.Embed(fsys, p) }`},
		{"DynSep_cksql", `func f(sep string) { _ = cksql.Join(nil, sep) }`},
		{"QBit_Int8", `func f() { _ = schema.QBit(schema.Int8(), 4) }`},
		{"Define_NoEmbed", `func f() { type B struct{ ID schema.Col[string] }; _ = schema.Define("b", func(t *B, d *schema.Def[schema.CapPlain]) {}) }`},
	}
	tmpDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module negmod\ngo 1.27\nrequire github.com/ecospec/go-ckom v0.0.0\nreplace github.com/ecospec/go-ckom => "+filepath.Dir(cwd)+"\n"), 0o600)
	for _, tc := range cases {
		t.Run(tc[0], func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(tmpDir, tc[0])
			_ = os.MkdirAll(dir, 0o700)
			_ = os.WriteFile(filepath.Join(dir, "neg.go"), []byte(hdr+tc[1]+"\n"), 0o600)
			cmd := exec.Command("go", "build", ".")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("expected compile failure for %s:\n%s", tc[0], out)
			}
		})
	}
}
