package query_test

import (
	"math/big"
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
	Tags                       schema.Col[[]string]
}
type SpanTreeCTE struct {
	query.RecursiveTable
	SpanID, ParentID expr.Expr[string]
	Depth            expr.Expr[uint32]
}
type BillingRollupTable struct {
	schema.Table[BillingRollupTable, schema.CapFinalizable]
	TenantID schema.Col[string]
	SumState schema.Col[cktype.AggState[cktype.Decimal]]
	P99State schema.Col[cktype.AggState[float32]]
}

func newProbes() (ProbesTable, expr.Expr[string]) {
	var leaked expr.Expr[string]
	p := schema.Define("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.Signal = d.Col("probe_id", schema.LowCardinality(schema.String())), d.Col("signal", schema.Decimal(20, 5))
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"), schema.Codec(schema.DoubleDelta, schema.ZSTD(1)))
		t.Status, t.Day, t.RawPayload = d.Col("status", schema.Int16()), d.Materialized("day", schema.Date(), expr.ToDate(t.RecordedAt)), d.Ephemeral("raw_payload", schema.String())
		leaked = d.EphemeralRef(t.RawPayload)
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.PartitionBy(t.Day)
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
	return p, leaked
}
func newSpans(prod bool) SpansTable {
	return schema.Define("spans", func(t *SpansTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID, t.SpanID, t.ParentID = d.Col("tenant_id", schema.LowCardinality(schema.String())), d.Col("span_id", schema.String()), d.Col("parent_id", schema.String())
		t.Timestamp, t.DurationMs = d.Col("timestamp", schema.DateTime64(3, "UTC")), d.Col("duration_ms", schema.Float64())
		t.Attrs, t.Payload, t.Tags = d.Col("attrs", schema.Map(schema.String(), schema.String())), d.Col("payload", schema.JSON("max_dynamic_paths=256")), d.Col("tags", schema.Array(schema.String()))
		eng := schema.ReplacingMergeTree(t.Timestamp)
		if prod {
			eng = schema.Distributed(schema.SharedReplacingMergeTree(t.Timestamp), schema.DistConfig{Cluster: "c", Database: "otel", Table: "spans_local"})
		}
		d.Engine(eng)
		d.OrderBy(t.TenantID, t.Timestamp, t.SpanID)
	})
}

type sqlPlanner interface{ ToSQL(...query.CompileOption) (query.CompiledPlan, error) }

func assertTrue(t *testing.T, cond bool, format string, args ...any) { t.Helper(); if !cond { t.Fatalf(format, args...) } }
func mustPlan(t *testing.T, q sqlPlanner, opts ...query.CompileOption) query.CompiledPlan {
	t.Helper()
	p, err := q.ToSQL(opts...)
	assertTrue(t, err == nil, "ToSQL failed: %v", err)
	return p
}
func assertSQL(t *testing.T, q sqlPlanner, want string, opts ...query.CompileOption) query.CompiledPlan {
	t.Helper()
	p := mustPlan(t, q, opts...)
	assertTrue(t, p.Statement == want, "SQL mismatch:\ngot:  %s\nwant: %s", p.Statement, want)
	return p
}
func assertHas(t *testing.T, sql string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		assertTrue(t, strings.Contains(sql, w), "SQL missing %q:\n%s", w, sql)
	}
}
func expectErrs(t *testing.T, sub string, bads ...sqlPlanner) {
	t.Helper()
	for i, bad := range bads {
		_, err := bad.ToSQL()
		assertTrue(t, err != nil && (sub == "" || strings.Contains(err.Error(), sub)), "case %d: want error %q, got %v", i, sub, err)
	}
}

func TestSelectTargetsModsRollupAndArrayJoin(t *testing.T) {
	probes, _ := newProbes()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	totalSig, cnt := expr.Sum(probes.Signal).As("total_signal"), expr.Count().As("cnt")
	q := query.From(probes).Pipe(query.Final).Select(probes.ProbeID, totalSig, cnt).
		Where(probes.Status.Eq(200), probes.RecordedAt.Gte(since)).GroupBy(probes.ProbeID).Having(cnt.Gt(5)).OrderBy(totalSig.Desc()).Limit(10)

	plan := assertSQL(t, q, "SELECT `probes`.`probe_id`, sum(`probes`.`signal`) AS `total_signal`, count() AS `cnt` FROM `probes` FINAL WHERE (`probes`.`status` = {ckp_1:Int16}) AND (`probes`.`recorded_at` >= {ckp_2:DateTime64(3, 'UTC')}) GROUP BY `probes`.`probe_id` HAVING `cnt` > {ckp_3:UInt64} ORDER BY `total_signal` DESC LIMIT 10")
	assertTrue(t, len(plan.OrderedParams) == 3 && plan.Projections[1].TypeSQL == "Decimal(38, 5)", "S1 meta mismatch")
	assertTrue(t, mustPlan(t, q.Settings(query.Setting("max_threads", 4)), query.WithTarget(query.HTTPTarget())).EffectiveSettings()["max_threads"] == 4, "HTTPTarget settings")
	assertHas(t, mustPlan(t, q, query.WithTarget(query.StdSQLTarget(true))).Statement, "WHERE (`probes`.`status` = ?) AND (`probes`.`recorded_at` >= ?)")
	assertHas(t, mustPlan(t, q, query.WithParamPrefix("p_"), query.WithParamDialect(query.ParamClickHouseNamedStd)).Statement, "{p_1:Int16}")

	devSpans, prodSpans := newSpans(false), newSpans(true)
	withTenant := func(col schema.Col[string], allowed []string) query.Mod { return query.Where(expr.RequiredSlice(allowed, col.In)) }
	buildObs := func(sp SpansTable, svc *string, cur *expr.Cursor2[time.Time, string]) query.Query[schema.CapFinalizable] {
		httpStatus := expr.JSONPath(sp.Payload, schema.Int64(), "attributes", "http.response.status_code").As("http_status")
		return query.From(sp).Pipe(query.Final).
			PipeWhen(svc != nil, func(q query.Query[schema.CapFinalizable]) query.Query[schema.CapFinalizable] { return q.Pipe(query.Prewhere, expr.MapAt(sp.Attrs, "service").Eq(*svc)) }).
			Pipe(query.Prewhere, sp.TenantID.Eq("acme")).
			Select(sp.SpanID, httpStatus, expr.QuantilesTDigest([]float64{0.5, 0.99}, sp.DurationMs).As("p")).
			Where(expr.KeysetCursor(sp.Timestamp, sp.SpanID, cur, true)).
			Apply(withTenant(sp.TenantID, []string{"acme"}), query.OrderBy(sp.SpanID.Desc()), query.Limit(50), query.Offset(0), query.Settings(query.Setting("max_threads", 8))).
			GroupBy(sp.SpanID, httpStatus)
	}
	cur, svc := &expr.Cursor2[time.Time, string]{First: since, Second: "s1"}, "checkout"
	assertHas(t, mustPlan(t, buildObs(devSpans, nil, cur)).Statement, "PREWHERE `spans`.`tenant_id` = {ckp_1:String}")
	assertHas(t, mustPlan(t, buildObs(prodSpans, &svc, cur)).Statement, "PREWHERE (`spans`.`attrs`[{ckp_1:String}] = {ckp_2:String}) AND (`spans`.`tenant_id` = {ckp_3:String})", "`spans`.`payload`.`attributes`.`http.response.status_code`.:Int64 AS `http_status`", "GROUP BY `spans`.`span_id`, `http_status`", "LIMIT 50 OFFSET 0")
	assertHas(t, mustPlan(t, query.From(prodSpans).Select(prodSpans.SpanID).Apply(withTenant(prodSpans.TenantID, nil))).Statement, "WHERE 0 = 1")

	bookDay := expr.ToDate(probes.RecordedAt).As("book_day")
	pRoll := mustPlan(t, query.From(probes).Select(bookDay, probes.ProbeID, expr.Grouping(bookDay, probes.ProbeID).As("g"), expr.Count().As("c")).GroupBy(bookDay, query.Rollup(probes.ProbeID, probes.Status)).WithTotals().LimitByOffset(3, 1, probes.ProbeID))
	assertTrue(t, pRoll.WithTotals && pRoll.RequiredCaps&query.CapTotals != 0, "Rollup/Totals caps")
	assertHas(t, pRoll.Statement, "grouping(`book_day`, `probes`.`probe_id`) AS `g`", "GROUP BY GROUPING SETS ((`book_day`, `probes`.`probe_id`, `probes`.`status`), (`book_day`, `probes`.`probe_id`), (`book_day`)) WITH TOTALS LIMIT 1, 3 BY `probes`.`probe_id`")

	pCube := mustPlan(t, query.From(probes).Select(probes.ProbeID, probes.Status).GroupBy(query.Cube(probes.ProbeID, probes.Status)).Limit(5).ClearPagination().ReplaceSelect(probes.ProbeID))
	assertHas(t, pCube.Statement, "CUBE(`probes`.`probe_id`, `probes`.`status`)")
	assertTrue(t, !strings.Contains(pCube.Statement, "LIMIT"), "ClearPagination kept LIMIT: %s", pCube.Statement)
	assertHas(t, mustPlan(t, query.From(probes).Select(probes.ProbeID).GroupBy(query.GroupingSets([]expr.AnyExpr{probes.ProbeID}, []expr.AnyExpr{probes.Status}))).Statement, "GROUPING SETS ((`probes`.`probe_id`), (`probes`.`status`))")

	arrItem, tag := query.ArrayElem(devSpans.Tags, "tag")
	aj := mustPlan(t, query.From(devSpans).ArrayJoin(arrItem).LeftJoin(probes, tag.EqExpr(probes.ProbeID)).Select(devSpans.SpanID, tag, expr.IfNull(probes.Status, 0).As("st")))
	assertTrue(t, strings.Index(aj.Statement, "ARRAY JOIN") < strings.Index(aj.Statement, "LEFT JOIN"), "ARRAY JOIN order: %s", aj.Statement)
	expectErrs(t, "",
		query.From(devSpans).InnerJoin(probes, devSpans.SpanID.EqExpr(probes.ProbeID), query.Semi()).Select(devSpans.SpanID),
		query.From(devSpans).InnerJoin(probes, devSpans.SpanID.EqExpr(probes.ProbeID), query.Using(devSpans.SpanID)).Select(devSpans.SpanID),
	)
}

func TestOuterJoinNullabilityASOFDecimalAndWindow(t *testing.T) {
	spans := newSpans(false)
	probes, _ := newProbes()
	l, r := spans.As("l"), spans.As("r")
	bigU, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	bd, err := cktype.DecimalFromUnscaledBigInt(bigU, 38, 18)
	assertTrue(t, err == nil && bd.String() == "123456789012.345678901234567890", "DecimalFromUnscaledBigInt: %v %v", bd, err)

	expectErrs(t, "",
		query.From(l).AsofLeftJoin(r, l.TenantID.EqExpr(r.TenantID).And(l.Timestamp.GteExpr(r.Timestamp))).Select(l.SpanID, expr.Upper(r.SpanID)),
		query.From(l).LeftJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(expr.IfNullExpr(r.SpanID, r.ParentID)),
		query.From(l).LeftJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(expr.Coalesce(r.SpanID, r.ParentID)),
		query.From(l).RightJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(l.SpanID), query.From(l).FullJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(r.SpanID),
		query.From(l).LeftJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(l.SpanID, expr.RowNumber().OverNamed("w")).Window("w", expr.WindowDef().PartitionBy(r.SpanID)),
	)
	for _, okQ := range []query.AnyQuery{
		query.From(l).LeftJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(l.SpanID, r.Tags, r.Attrs, r.Payload, expr.IfNullExpr(r.SpanID, l.SpanID)).Where(r.ParentID.IsNull()),
		query.From(l).FullJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(expr.Coalesce(l.SpanID, r.SpanID)),
	} {
		assertTrue(t, mustPlan(t, okQ).ForcedSettings["join_use_nulls"] == 1, "expected join_use_nulls=1")
	}
	pDef := mustPlan(t, query.From(l).AsofLeftJoin(r, l.TenantID.EqExpr(r.TenantID)).JoinUseDefaults().Select(l.SpanID, expr.Upper(r.SpanID)), query.WithSettingsMode(query.SettingsInlineForced))
	assertHas(t, pDef.Statement, "SETTINGS join_use_nulls = 0")
	assertTrue(t, pDef.ForcedSettings["join_use_nulls"] == 0, "JoinUseDefaults setting")
	cteNulls := query.CTE("q_nulls", query.From(l).LeftJoin(r, l.SpanID.EqExpr(r.SpanID)).Select(l.SpanID, expr.IfNull(r.ParentID, "").As("p")))
	expectErrs(t, "conflicting forced setting", query.FromCTE(cteNulls).LeftJoin(r, cteNulls.Col(l.SpanID).EqExpr(r.SpanID)).JoinUseDefaults().Select(r.SpanID))

	win5m := expr.WindowDef().PartitionBy(probes.ProbeID).OrderBy(expr.ToDateTime(probes.RecordedAt, "UTC").Asc()).RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())
	vwap := expr.SafeDivideDecimal(expr.Sum(probes.Signal).OverNamed("w5m"), expr.Sum(probes.Signal).OverNamed("w5m"), 5).As("vwap")
	assertHas(t, mustPlan(t, query.From(probes).Select(probes.ProbeID, vwap).Where(probes.RecordedAt.LteExpr(expr.Now64(3, "UTC"))).Window("w5m", win5m).Qualify(vwap.Gt(cktype.SomeNullable(cktype.MustDecimalStrict("1.00000", 20, 5))))).Statement,
		"WINDOW `w5m` AS (PARTITION BY `probes`.`probe_id` ORDER BY toDateTime(`probes`.`recorded_at`, 'UTC') ASC RANGE BETWEEN 300 PRECEDING AND CURRENT ROW)", "QUALIFY `vwap` > {ckp_1:Nullable(Decimal(38, 5))}")
	bucket, sigSum := expr.ToStartOfInterval(probes.RecordedAt, cktype.MustNewInterval(5, cktype.Minute)).As("bucket"), expr.Sum(probes.Signal).As("sig_sum")
	assertHas(t, mustPlan(t, query.From(probes).Select(bucket, sigSum, probes.Status).GroupBy(bucket, probes.Status).OrderBy(bucket.Asc().WithFill(expr.FillStep(expr.Interval(5, cktype.Minute)))).Interpolate(query.Carry(sigSum), query.InterpolateAs(probes.Status, expr.Add(probes.Status, expr.Lit(schema.Int16(), 1))))).Statement, "INTERPOLATE (`sig_sum`, `status` AS (`status` + 1))")
}

func TestCTEsUnionsSubqueriesExternalTablesAndMV(t *testing.T) {
	spans := newSpans(false)
	probes, leaked := newProbes()
	c1 := query.ScalarCTE("c1", expr.Lit(schema.Int64(), 10))
	c2 := query.ScalarCTE("c2", expr.Add(c1, expr.Lit(schema.Int64(), 20)))
	assertTrue(t, assertSQL(t, query.From(probes).Select(probes.ProbeID, c2), "WITH 10 AS `c1`, (`c1` + 20) AS `c2` SELECT `probes`.`probe_id`, `c2` FROM `probes`").Projections[1].Name == "c2", "ScalarCTE proj")
	maxSig := query.ScalarCTE("max_sig", query.ScalarSubquery(query.From(probes).Select(expr.Max(probes.Signal)), schema.Decimal(20, 5)))
	assertHas(t, mustPlan(t, query.From(probes).Select(probes.ProbeID, maxSig).Where(probes.Signal.GteExpr(maxSig))).Statement, "WITH (SELECT max(`probes`.`signal`) FROM `probes`) AS `max_sig`")

	tree := query.RecursiveCTE("span_tree",
		func(t *SpanTreeCTE, d *query.RecursiveDef) { t.SpanID, t.ParentID, t.Depth = d.Col("span_id", schema.String()), d.Col("parent_id", schema.String()), d.Col("depth", schema.UInt32()) },
		func(t SpanTreeCTE) query.AnyQuery {
			base := query.From(spans).Select(spans.SpanID, spans.ParentID, expr.Lit(schema.UInt32(), 0).As("depth")).Where(spans.ParentID.Eq(""))
			step := query.From(spans).InnerJoin(t, spans.ParentID.EqExpr(t.SpanID)).Select(spans.SpanID, spans.ParentID, expr.Add(t.Depth, expr.Lit(schema.UInt32(), 1)).As("depth"))
			return base.UnionAll(step)
		},
	)
	assertHas(t, mustPlan(t, query.FromCTE(tree).Select(tree.SpanID, tree.Depth).OrderBy(tree.Depth.Asc())).Statement, "WITH RECURSIVE `span_tree` AS (", "UNION ALL SELECT", "FROM `span_tree`")

	matCTE, notMat := query.MaterializedCTE("m", query.From(probes).Select(probes.ProbeID)), query.NotMaterializedCTE("nm", query.From(probes).Select(probes.ProbeID))
	pMat := mustPlan(t, query.FromCTE(matCTE).InnerJoin(notMat, matCTE.Col(probes.ProbeID).EqExpr(notMat.ColByName("probe_id", schema.String()))).Select(matCTE.Col(probes.ProbeID)))
	assertHas(t, pMat.Statement, "`m` AS MATERIALIZED")
	assertTrue(t, pMat.ForcedSettings["enable_materialized_cte"] == 1, "MaterializedCTE setting")

	tot := expr.Sum(probes.Signal).As("total")
	u1, u2 := query.From(probes).Select(probes.ProbeID, tot).GroupBy(probes.ProbeID), query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).As("total")).GroupBy(probes.ProbeID)
	pUnion := mustPlan(t, u1.UnionAll(u2).OrderBy(tot.Desc(), probes.ProbeID.Asc()).Limit(10).Offset(5))
	assertTrue(t, strings.HasPrefix(pUnion.Statement, "SELECT * FROM (SELECT ") && strings.HasSuffix(pUnion.Statement, ") ORDER BY `total` DESC, `probe_id` ASC LIMIT 10 OFFSET 5"), "Union trailing: %s", pUnion.Statement)

	ext := query.ExternalTableFromSchema(probes, "TabSeparated", []byte("p1\n"))
	sub := query.Subquery("s", query.From(probes).InnerJoin(ext, probes.ProbeID.EqExpr(ext.Col(probes.ProbeID))).Select(probes.ProbeID).Settings(query.Setting("max_threads", 2), query.Setting("max_memory_usage", 1000)))
	outerP := mustPlan(t, query.FromSubquery(sub).DistinctOn(sub.Col(probes.ProbeID)).Select(sub.Col(probes.ProbeID)).GroupByAll().OrderByAll().Settings(query.Setting("max_threads", 8)).Format("JSONEachRow"))
	assertTrue(t, len(outerP.ExternalTables) == 1 && outerP.RequiredCaps&query.CapExternalTables != 0 && outerP.EffectiveSettings()["max_threads"] == 8 && outerP.EffectiveSettings()["max_memory_usage"] == 1000, "Subquery metadata")
	assertSQL(t, query.FromExternalTable(ext).Select(ext.ColByName("probe_id", schema.String())), "SELECT `probes`.`probe_id` FROM `probes`")
	assertSQL(t, query.FromTableFunc(expr.Call("numbers", schema.UInt64(), expr.Lit(schema.UInt64(), 10)), "n").Select(expr.Lit(schema.UInt64(), 1)), "SELECT 1 FROM numbers(10) AS `n`")

	mvSel := query.From(probes).Select(probes.ProbeID, expr.Count().As("cnt")).Where(probes.Status.Eq(200)).GroupBy(probes.ProbeID)
	mv := query.CreateMaterializedView("probes_mv", mvSel).Database("analytics").OnCluster("c").IfNotExists().To(probes).Settings(query.Setting("max_threads", 4))
	wantMV := "CREATE MATERIALIZED VIEW IF NOT EXISTS `analytics`.`probes_mv` ON CLUSTER `c` TO `probes` AS SELECT `probes`.`probe_id`, count() AS `cnt` FROM `probes` WHERE `probes`.`status` = 200 GROUP BY `probes`.`probe_id`"
	assertTrue(t, len(assertSQL(t, mv, wantMV).OrderedParams) == 0, "MV params")
	ddl, err := mv.CreateDDL()
	assertTrue(t, err == nil && ddl == wantMV+" SETTINGS max_threads = 4", "MV CreateDDL: %v %s", err, ddl)
	drop, err := mv.DropDDL(true)
	assertTrue(t, err == nil && drop == "DROP VIEW IF EXISTS `analytics`.`probes_mv` ON CLUSTER `c`", "MV DropDDL: %v %s", err, drop)

	expectErrs(t, "",
		query.From(probes).Select(probes.ProbeID).UnionAll(query.From(probes).Select(probes.ProbeID, probes.Status)),
		query.CreateMaterializedView("m", mvSel).IfNotExists().OrReplace(),
		query.From(probes).Select(leaked), query.From(probes).Select(probes.ProbeID).Where(leaked.Eq("x")),
		query.From(probes).Distinct().DistinctOn(probes.ProbeID), query.From(probes).Pipe(query.Sample, -0.5),
		query.From(probes).Settings(query.Setting("query_id", "bad")), query.From(probes).Format("bad;fmt"),
		query.From(probes).ExternalTables(query.NewExternalTable("bad name", "Native", nil, nil)),
	)
}

func TestInsertCode43ValuesMixedDefaultAndBatchSpec(t *testing.T) {
	probes, _ := newProbes()
	rollup := schema.Define("billing_rollup", func(t *BillingRollupTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID, t.SumState = d.Col("tenant_id", schema.String()), d.Col("sum_state", schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal(20, 5)))
		t.P99State = d.Col("p99_state", schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()))
		d.Engine(schema.AggregatingMergeTree())
	})
	cond := probes.Status.Eq(200)
	validSel := query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).StateIf(cond)).GroupBy(probes.ProbeID)
	assertHas(t, mustPlan(t, query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(validSel)).Statement, "INSERT INTO `billing_rollup` (`tenant_id`, `sum_state`) SELECT")
	expectErrs(t, "Code 43", query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).If(cond).State()).GroupBy(probes.ProbeID)))

	assertSQL(t, query.InsertInto(probes).Columns(probes.ProbeID, probes.Signal, probes.RecordedAt, probes.Status).
		Row(probes.ProbeID.Set("p1"), probes.Signal.Set(cktype.MustDecimalStrict("12.34500", 20, 5)), probes.RecordedAt.Set(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)), probes.Status.Set(200)).
		Row(probes.ProbeID.Set("p2"), probes.Signal.SetDefault(), probes.RecordedAt.SetDefault(), probes.Status.Set(201)),
		"INSERT INTO `probes` (`probe_id`, `signal`, `recorded_at`, `status`) VALUES ({ckp_1:String}, 12.34500, '2026-12-01 00:00:00.000', {ckp_2:Int16}), ({ckp_3:String}, DEFAULT, DEFAULT, {ckp_4:Int16})")
	assertTrue(t, assertSQL(t, query.InsertInto(probes).Columns(probes.ProbeID, probes.Status).Row(probes.Status.Set(200), probes.ProbeID.Set("p1")), "INSERT INTO `probes` (`probe_id`, `status`) VALUES ({ckp_1:String}, {ckp_2:Int16})").OrderedParams[0].HTTPText == "p1", "out-of-order row")
	spec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.Signal).BatchSpec()
	assertTrue(t, err == nil && spec.Statement == "INSERT INTO `probes` (`probe_id`, `signal`) FORMAT Native" && spec.RequiredCaps&query.CapBatch != 0, "BatchSpec: %v %+v", err, spec)
	expectErrs(t, "", query.InsertInto(probes), query.InsertInto(probes).Row(probes.ProbeID.Set("a")).FromSelect(validSel))
	_, err = query.InsertInto(probes).Columns(probes.ProbeID, probes.ProbeID).BatchSpec()
	assertTrue(t, err != nil, "expected duplicate col error")
}
