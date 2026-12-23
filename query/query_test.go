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

// ---------------------------------------------------------------------------
// S1 — Quickstart: Pointer-Promoted Schema, Context-Aware Auto-Aliasing (NO .Ref())
// ---------------------------------------------------------------------------

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Status     schema.Col[int16]
	Day        schema.ComputedCol[cktype.Date]
	RawPayload schema.EphemeralCol[string]
}

func newProbesTable() ProbesTable {
	return schema.Define("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
		t.Signal = d.Col("signal", schema.Decimal(20, 5))
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"), schema.Codec(schema.DoubleDelta, schema.ZSTD(1)))
		t.Status = d.Col("status", schema.Int16())
		t.Day = d.Materialized("day", schema.Date(), expr.ToDate(t.RecordedAt))
		t.RawPayload = d.Ephemeral("raw_payload", schema.String())
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.PartitionBy(t.Day)
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
}

func TestS1_QuickstartAndCompileTargets(t *testing.T) {
	probes := newProbesTable()
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	totalSig := expr.Sum(probes.Signal).As("total_signal")
	cnt := expr.Count().As("cnt")

	q := query.From(probes).
		Pipe(query.Final).
		Select(probes.ProbeID, totalSig, cnt).
		Where(probes.Status.Eq(200), probes.RecordedAt.Gte(since)).
		GroupBy(probes.ProbeID).
		Having(cnt.Gt(5)).
		OrderBy(totalSig.Desc()).
		Limit(10)

	plan, err := q.ToSQL()
	if err != nil {
		t.Fatalf("S1 ToSQL failed: %v", err)
	}
	wantSQL := "SELECT `probes`.`probe_id`, sum(`probes`.`signal`) AS `total_signal`, count() AS `cnt` " +
		"FROM `probes` FINAL " +
		"WHERE (`probes`.`status` = {ckp_1:Int16}) AND (`probes`.`recorded_at` >= {ckp_2:DateTime64(3, 'UTC')}) " +
		"GROUP BY `probes`.`probe_id` " +
		"HAVING `cnt` > {ckp_3:UInt64} " +
		"ORDER BY `total_signal` DESC LIMIT 10"
	if plan.Statement != wantSQL {
		t.Fatalf("S1 SQL mismatch:\ngot:  %s\nwant: %s", plan.Statement, wantSQL)
	}
	if len(plan.OrderedParams) != 3 || plan.OrderedParams[1].HTTPText != "2026-12-01 00:00:00.000" {
		t.Fatalf("unexpected params: %+v", plan.OrderedParams)
	}
	if len(plan.Projections) != 3 || plan.Projections[1].Alias != "total_signal" || plan.Projections[1].TypeSQL != "Decimal(38, 5)" {
		t.Fatalf("unexpected projections: %+v", plan.Projections)
	}

	// Verify HTTPTarget, StdSQLTarget (named and positional), WithParamPrefix, WithParamDialect, EffectiveSettings.
	httpPlan, err := q.Settings(query.Setting("max_threads", 4)).ToSQL(query.WithTarget(query.HTTPTarget()))
	if err != nil || httpPlan.EffectiveSettings()["max_threads"] != 4 {
		t.Fatalf("HTTPTarget failed: %v %+v", err, httpPlan)
	}
	posPlan, err := q.ToSQL(query.WithTarget(query.StdSQLTarget(true)))
	if err != nil || !strings.Contains(posPlan.Statement, "WHERE (`probes`.`status` = ?) AND (`probes`.`recorded_at` >= ?)") {
		t.Fatalf("StdSQLTarget positional failed: %v %s", err, posPlan.Statement)
	}
	prefPlan, err := q.ToSQL(query.WithParamPrefix("p_"), query.WithParamDialect(query.ParamClickHouseNamedStd))
	if err != nil || !strings.Contains(prefPlan.Statement, "{p_1:Int16}") {
		t.Fatalf("WithParamPrefix failed: %v %s", err, prefPlan.Statement)
	}
}

// ---------------------------------------------------------------------------
// S2 — Observability: Distributed[SharedReplacingMergeTree], Nested+Dotted
// OTel JSON, Lazy PipeWhen, Apply(Mod), RequiredSlice fail-closed, Keyset
// ---------------------------------------------------------------------------

type SpansTable struct {
	schema.Table[SpansTable, schema.CapFinalizable]
	TenantID   schema.Col[string]
	TraceID    schema.Col[string]
	SpanID     schema.Col[string]
	ParentID   schema.Col[string]
	Timestamp  schema.Col[time.Time]
	DurationMs schema.Col[float64]
	Attrs      schema.Col[map[string]string]
	Payload    schema.Col[cktype.JSONDoc]
	Tags       schema.Col[[]string]
}

func defineSpans(prod bool) SpansTable {
	return schema.Define("spans", func(t *SpansTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID = d.Col("tenant_id", schema.LowCardinality(schema.String()))
		t.TraceID = d.Col("trace_id", schema.String())
		t.SpanID = d.Col("span_id", schema.String())
		t.ParentID = d.Col("parent_id", schema.String())
		t.Timestamp = d.Col("timestamp", schema.DateTime64(3, "UTC"))
		t.DurationMs = d.Col("duration_ms", schema.Float64())
		t.Attrs = d.Col("attrs", schema.Map(schema.String(), schema.String()))
		t.Payload = d.Col("payload", schema.JSON("max_dynamic_paths=256"))
		t.Tags = d.Col("tags", schema.Array(schema.String()))
		if prod {
			d.Engine(schema.Distributed(
				schema.SharedReplacingMergeTree(t.Timestamp),
				schema.DistConfig{Cluster: "prod_cluster", Database: "otel", Table: "spans_local"},
			))
		} else {
			d.Engine(schema.ReplacingMergeTree(t.Timestamp))
		}
		d.OrderBy(t.TenantID, t.Timestamp, t.SpanID)
	})
}

func withTenantScope(col schema.Col[string], allowed []string) query.Mod {
	return query.Where(expr.RequiredSlice(allowed, col.In))
}

func TestS2_ObservabilityDevProdPolymorphismAndLazyPipeWhen(t *testing.T) {
	devSpans := defineSpans(false)
	prodSpans := defineSpans(true)

	// Identical Go type SpansTable across dev ReplacingMergeTree and prod Distributed[SharedReplacingMergeTree]!
	buildQuery := func(spans SpansTable, prewhereSvc *string, statuses []int64, cur *expr.Cursor2[time.Time, string]) query.Query[schema.CapFinalizable] {
		otelStatus := expr.JSONPath(spans.Payload, schema.Int64(), "attributes", "http.response.status_code").As("http_status")
		atTS := expr.JSONPath(spans.Payload, schema.DateTime64(3), "@timestamp").As("at_ts")
		pQuant := expr.QuantilesTDigest([]float64{0.5, 0.95, 0.99}, spans.DurationMs).As("latency_p")

		return query.From(spans).
			Pipe(query.Final).
			// Lazy PipeWhen MUST NOT panic when prewhereSvc == nil!
			PipeWhen(prewhereSvc != nil, func(q query.Query[schema.CapFinalizable]) query.Query[schema.CapFinalizable] {
				return q.Pipe(query.Prewhere, expr.MapAt(spans.Attrs, "service").Eq(*prewhereSvc))
			}).
			Pipe(query.Prewhere, spans.TenantID.Eq("acme")).
			Select(spans.SpanID, otelStatus, atTS, pQuant).
			Where(
				expr.OptSlice(statuses, expr.IfNullOpt(otelStatus, 0).In),
				expr.When(prewhereSvc != nil, func() expr.Bool { return expr.Has(spans.Tags, *prewhereSvc) }),
				expr.KeysetCursor(spans.Timestamp, spans.SpanID, cur, true),
			).
			Apply(
				withTenantScope(spans.TenantID, []string{"acme"}),
				query.OrderBy(spans.SpanID.Desc()),
				query.Limit(50),
				query.Offset(0),
				query.Settings(query.Setting("max_threads", 8)),
			).
			GroupBy(spans.SpanID, otelStatus, atTS)
	}

	cur := &expr.Cursor2[time.Time, string]{
		First:  time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
		Second: "span-001",
	}
	devPlan, err := buildQuery(devSpans, nil, nil, cur).ToSQL()
	if err != nil {
		t.Fatalf("S2 dev ToSQL failed: %v", err)
	}
	svc := "checkout"
	prodPlan, err := buildQuery(prodSpans, &svc, []int64{500, 503}, cur).ToSQL()
	if err != nil {
		t.Fatalf("S2 prod ToSQL failed: %v", err)
	}
	for _, want := range []string{
		"FROM `spans` FINAL PREWHERE (`spans`.`attrs`[{ckp_1:String}] = {ckp_2:String}) AND (`spans`.`tenant_id` = {ckp_3:String})",
		"`spans`.`payload`.`attributes`.`http.response.status_code`.:Int64 AS `http_status`",
		"`spans`.`payload`.`@timestamp`.:`DateTime64(3)` AS `at_ts`",
		"quantilesTDigest(0.5, 0.95, 0.99)(`spans`.`duration_ms`) AS `latency_p`",
		"GROUP BY `spans`.`span_id`, `http_status`, `at_ts`",
		"ORDER BY `spans`.`span_id` DESC LIMIT 50 OFFSET 0",
	} {
		if !strings.Contains(prodPlan.Statement, want) {
			t.Fatalf("S2 prod SQL missing %q:\n%s", want, prodPlan.Statement)
		}
	}
	if !strings.Contains(devPlan.Statement, "FROM `spans` FINAL PREWHERE `spans`.`tenant_id` = {ckp_1:String}") {
		t.Fatalf("S2 dev SQL mismatch:\n%s", devPlan.Statement)
	}

	// Empty tenant slice MUST fail closed with 0 = 1.
	emptyAuth, err := query.From(prodSpans).Select(prodSpans.SpanID).Apply(withTenantScope(prodSpans.TenantID, nil)).ToSQL()
	if err != nil || !strings.Contains(emptyAuth.Statement, "WHERE 0 = 1") {
		t.Fatalf("expected fail-closed WHERE 0 = 1, got: %v %s", err, emptyAuth.Statement)
	}
}

// ---------------------------------------------------------------------------
// S3 — Clickstream Funnel, ArraySort Lambdas, ARRAY JOIN before LEFT JOIN,
// Partial ROLLUP + CUBE + GROUPING SETS + grouping(), LIMIT BY, WITH TOTALS
// ---------------------------------------------------------------------------

type SessionsTable struct {
	schema.Table[SessionsTable, schema.CapMergeTree]
	TenantID   schema.Col[string]
	UserID     schema.Col[uint64]
	Channel    schema.Col[string]
	Country    schema.Col[string]
	TS         schema.Col[time.Time]
	Event      schema.Col[string]
	Events     schema.Col[[]string]
	Timestamps schema.Col[[]time.Time]
}

type CampaignsTable struct {
	schema.Table[CampaignsTable, schema.CapMergeTree]
	EventCode schema.Col[string]
	Name      schema.Col[string]
}

func TestS3_ClickstreamFunnelArrayJoinOrderAndRollup(t *testing.T) {
	sessions := schema.Define("sessions", func(t *SessionsTable, d *schema.Def[schema.CapMergeTree]) {
		t.TenantID = d.Col("tenant_id", schema.String())
		t.UserID = d.Col("user_id", schema.UInt64())
		t.Channel = d.Col("channel", schema.LowCardinality(schema.String()))
		t.Country = d.Col("country", schema.LowCardinality(schema.String()))
		t.TS = d.Col("ts", schema.DateTime64(3, "UTC"))
		t.Event = d.Col("event", schema.String())
		t.Events = d.Col("events", schema.Array(schema.String()))
		t.Timestamps = d.Col("timestamps", schema.Array(schema.DateTime64(3, "UTC")))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.TenantID, t.UserID, t.TS)
	})
	campaigns := schema.Define("campaigns", func(t *CampaignsTable, d *schema.Def[schema.CapMergeTree]) {
		t.EventCode = d.Col("event_code", schema.String())
		t.Name = d.Col("name", schema.String())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.EventCode)
	})

	funnel := expr.WindowFunnel(3600, sessions.TS,
		sessions.Event.Eq("view"),
		sessions.Event.Eq("cart"),
		sessions.Event.Eq("buy"),
	).Modes(expr.FunnelStrictOrder, expr.FunnelStrictDeduplication).As("funnel_step")

	ep := expr.LambdaParam("e", schema.String())
	tp := expr.LambdaParam("t", schema.DateTime64(3, "UTC"))
	sortedEvents := expr.ArraySort(expr.Lambda2(ep, tp, tp), sessions.Events, sessions.Timestamps).As("ordered_events")

	qFunnel := query.From(sessions).
		Select(
			sessions.TenantID,
			sessions.Channel,
			sessions.Country,
			expr.Grouping(sessions.Channel, sessions.Country).As("grp_mask"),
			funnel,
			sortedEvents,
		).
		GroupBy(sessions.TenantID, query.Rollup(sessions.Channel, sessions.Country), sessions.Events, sessions.Timestamps, sessions.UserID).
		WithTotals().
		LimitByOffset(3, 1, sessions.UserID)

	plan1, err := qFunnel.ToSQL()
	if err != nil {
		t.Fatalf("S3 funnel ToSQL failed: %v", err)
	}
	for _, want := range []string{
		"windowFunnel(3600, 'strict_order', 'strict_deduplication')(`sessions`.`ts`, `sessions`.`event` = {ckp_1:String}, `sessions`.`event` = {ckp_2:String}, `sessions`.`event` = {ckp_3:String}) AS `funnel_step`",
		"arraySort((e, t) -> t, `sessions`.`events`, `sessions`.`timestamps`) AS `ordered_events`",
		"GROUP BY GROUPING SETS ((`sessions`.`tenant_id`, `sessions`.`channel`, `sessions`.`country`, `sessions`.`events`, `sessions`.`timestamps`, `sessions`.`user_id`), (`sessions`.`tenant_id`, `sessions`.`channel`, `sessions`.`events`, `sessions`.`timestamps`, `sessions`.`user_id`), (`sessions`.`tenant_id`, `sessions`.`events`, `sessions`.`timestamps`, `sessions`.`user_id`))",
		"WITH TOTALS",
		"LIMIT 1, 3 BY `sessions`.`user_id`",
	} {
		if !strings.Contains(plan1.Statement, want) {
			t.Fatalf("S3 funnel SQL missing %q:\n%s", want, plan1.Statement)
		}
	}
	if !plan1.WithTotals || plan1.RequiredCaps&query.CapTotals == 0 {
		t.Fatalf("expected WithTotals and CapTotals")
	}

	// Cube and GroupingSets + ClearPagination + ReplaceSelect.
	qCube, err := query.From(sessions).
		Select(sessions.Channel, sessions.Country, expr.Count()).
		GroupBy(query.Cube(sessions.Channel, sessions.Country)).
		Limit(10).Offset(5).ClearPagination().
		ReplaceSelect(sessions.Channel, expr.Count()).
		ToSQL()
	if err != nil || !strings.Contains(qCube.Statement, "CUBE(`sessions`.`channel`, `sessions`.`country`)") || strings.Contains(qCube.Statement, "LIMIT") {
		t.Fatalf("Cube/ClearPagination/ReplaceSelect failed: %v %s", err, qCube.Statement)
	}
	qGS, err := query.From(sessions).
		Select(sessions.Channel, sessions.Country).
		GroupBy(query.GroupingSets([]expr.AnyExpr{sessions.Channel}, []expr.AnyExpr{sessions.Country})).
		ToSQL()
	if err != nil || !strings.Contains(qGS.Statement, "GROUPING SETS ((`sessions`.`channel`), (`sessions`.`country`))") {
		t.Fatalf("GroupingSets failed: %v %s", err, qGS.Statement)
	}

	// ARRAY JOIN must render BEFORE LEFT JOIN.
	arrItem, evElem := query.ArrayElem(sessions.Events, "ev")
	qOrder := query.From(sessions).
		ArrayJoin(arrItem).
		LeftJoin(campaigns, evElem.EqExpr(campaigns.EventCode)).
		Select(sessions.UserID, evElem, expr.IfNull(campaigns.Name, "organic").As("campaign"))
	plan2, err := qOrder.ToSQL()
	if err != nil {
		t.Fatalf("S3 array-join order failed: %v", err)
	}
	idxAJ := strings.Index(plan2.Statement, "ARRAY JOIN `sessions`.`events` AS `ev`")
	idxLJ := strings.Index(plan2.Statement, "LEFT JOIN `campaigns` ON `ev` = `campaigns`.`event_code`")
	if idxAJ < 0 || idxLJ < 0 || idxAJ >= idxLJ {
		t.Fatalf("ARRAY JOIN must precede LEFT JOIN:\n%s", plan2.Statement)
	}

	// Invalid INNER SEMI JOIN caught fail-fast.
	if _, err := query.From(sessions).InnerJoin(campaigns, sessions.Event.EqExpr(campaigns.EventCode), query.Semi()).Select(sessions.UserID).ToSQL(); err == nil || !strings.Contains(err.Error(), "SEMI") {
		t.Fatalf("expected INNER SEMI JOIN error, got: %v", err)
	}
	// ON + USING conflict caught fail-fast.
	if _, err := query.From(sessions).InnerJoin(campaigns, sessions.Event.EqExpr(campaigns.EventCode), query.Using(sessions.Event)).Select(sessions.UserID).ToSQL(); err == nil || !strings.Contains(err.Error(), "both ON and USING") {
		t.Fatalf("expected ON+USING conflict error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// S4 — FinTech ASOF LEFT JOIN, AddDecimal/SubDecimal/SafeDivideDecimal,
// ToDateTime64/Now64, Full-Tree Outer-Join Check, Explicit JoinUseDefaults (= 0),
// RANGE BETWEEN INTERVAL + QUALIFY
// ---------------------------------------------------------------------------

type TradesTable struct {
	schema.Table[TradesTable, schema.CapMergeTree]
	Symbol  schema.Col[string]
	TradeTS schema.Col[time.Time]
	Price   schema.Col[cktype.Decimal]
	Qty     schema.Col[cktype.Decimal]
	Fee     schema.Col[cktype.Decimal]
}

type QuotesTable struct {
	schema.Table[QuotesTable, schema.CapMergeTree]
	Symbol  schema.Col[string]
	QuoteTS schema.Col[time.Time]
	Bid     schema.Col[cktype.Decimal]
	Venue   schema.Col[string]
}

func TestS4_FinTechASOFDecimalRangeIntervalAndJoinUseDefaults(t *testing.T) {
	trades := schema.Define("trades", func(t *TradesTable, d *schema.Def[schema.CapMergeTree]) {
		t.Symbol = d.Col("symbol", schema.LowCardinality(schema.String()))
		t.TradeTS = d.Col("trade_ts", schema.DateTime64(6, "UTC"))
		t.Price = d.Col("price", schema.Decimal128(18))
		t.Qty = d.Col("qty", schema.Decimal128(18))
		t.Fee = d.Col("fee", schema.Decimal128(18))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.Symbol, t.TradeTS)
	})
	quotes := schema.Define("quotes", func(t *QuotesTable, d *schema.Def[schema.CapMergeTree]) {
		t.Symbol = d.Col("symbol", schema.LowCardinality(schema.String()))
		t.QuoteTS = d.Col("quote_ts", schema.DateTime64(6, "UTC"))
		t.Bid = d.Col("bid", schema.Decimal128(18))
		t.Venue = d.Col("venue", schema.String())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.Symbol, t.QuoteTS)
	})

	// Exact DecimalFromUnscaledBigInt > $9.23.
	bigUnscaled, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	bigDec, err := cktype.DecimalFromUnscaledBigInt(bigUnscaled, 38, 18)
	if err != nil || bigDec.String() != "123456789012.345678901234567890" {
		t.Fatalf("DecimalFromUnscaledBigInt failed: %v %v", bigDec, err)
	}

	asofOn := trades.Symbol.EqExpr(quotes.Symbol).And(trades.TradeTS.GteExpr(quotes.QuoteTS))

	// 1. Full-tree outer-join check catches unlifted compound expr `expr.Upper(quotes.Venue)`!
	if _, err := query.From(trades).AsofLeftJoin(quotes, asofOn).Select(trades.Symbol, expr.Upper(quotes.Venue).As("venue")).ToSQL(); err == nil || !strings.Contains(err.Error(), "quotes.venue") {
		t.Fatalf("expected outer-join nullability error on quotes.venue, got: %v", err)
	}

	// 2. Single-call .JoinUseDefaults() MUST explicitly force join_use_nulls = 0!
	defaultsPlan, err := query.From(trades).
		AsofLeftJoin(quotes, asofOn).
		JoinUseDefaults().
		Select(trades.Symbol, expr.Upper(quotes.Venue).As("venue")).
		ToSQL(query.WithSettingsMode(query.SettingsInlineForced))
	if err != nil {
		t.Fatalf("JoinUseDefaults failed: %v", err)
	}
	if defaultsPlan.ForcedSettings["join_use_nulls"] != 0 {
		t.Fatalf("JoinUseDefaults MUST force join_use_nulls=0, got: %+v", defaultsPlan.ForcedSettings)
	}
	if !strings.Contains(defaultsPlan.Statement, "SETTINGS join_use_nulls = 0") {
		t.Fatalf("SettingsInlineForced must inline join_use_nulls = 0, got: %s", defaultsPlan.Statement)
	}

	// 3. Conflicting join_use_nulls between hoisted CTE (=1) and outer query (=0) fails fast!
	cteNulls := query.CTE("q_nulls", query.From(trades).AsofLeftJoin(quotes, asofOn).Select(trades.Symbol, expr.IfNull(quotes.Venue, "X").As("v")))
	conflictQ := query.FromCTE(cteNulls).LeftJoin(quotes, cteNulls.Col(trades.Symbol).EqExpr(quotes.Symbol)).JoinUseDefaults().Select(cteNulls.Col(trades.Symbol), quotes.Venue)
	if _, err := conflictQ.ToSQL(); err == nil || !strings.Contains(err.Error(), "conflicting forced setting") {
		t.Fatalf("expected conflicting join_use_nulls error across CTE, got: %v", err)
	}

	// 4. Exact Decimal AddDecimal/SubDecimal/MultiplyDecimal/SafeDivideDecimal + RANGE INTERVAL + ToDateTime64/Now64 + QUALIFY!
	notional := expr.MultiplyDecimal(trades.Price, trades.Qty, 18)
	netNotional := expr.SubDecimal(notional, trades.Fee, 18)
	win5m := expr.WindowDef().
		PartitionBy(trades.Symbol).
		OrderBy(expr.ToDateTime(trades.TradeTS, "UTC").Asc()).
		RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())

	var vwapSafe expr.Expr[cktype.Nullable[cktype.Decimal]] = expr.SafeDivideDecimal(
		expr.Sum(netNotional).OverNamed("w5m"),
		expr.Sum(trades.Qty).OverNamed("w5m"),
		18,
	).As("vwap_5m")

	minVWAP := cktype.MustDecimalStrict("100.000000000000000000", 38, 18)
	qFin := query.From(trades).
		AsofLeftJoin(quotes, asofOn).
		Select(
			trades.Symbol,
			expr.Upper(expr.IfNull(quotes.Venue, "UNKNOWN")).As("venue_upper"),
			expr.Nullable(quotes.Bid).As("quote_bid"),
			vwapSafe,
		).
		Where(trades.TradeTS.LteExpr(expr.Now64(6, "UTC"))).
		Window("w5m", win5m).
		Qualify(vwapSafe.Gt(cktype.SomeNullable(minVWAP)))

	plan, err := qFin.ToSQL()
	if err != nil {
		t.Fatalf("S4 FinTech ToSQL failed: %v", err)
	}
	if plan.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatalf("expected forced join_use_nulls=1, got %+v", plan.ForcedSettings)
	}
	for _, want := range []string{
		"ASOF LEFT JOIN `quotes` ON (`trades`.`symbol` = `quotes`.`symbol` AND `trades`.`trade_ts` >= `quotes`.`quote_ts`)",
		"upper(ifNull(`quotes`.`venue`, {ckp_1:String})) AS `venue_upper`",
		"if(ifNull(sum(`trades`.`qty`) OVER `w5m` = 0, 1), NULL, divideDecimal(sum((multiplyDecimal(`trades`.`price`, `trades`.`qty`, 18) - `trades`.`fee`)) OVER `w5m`, if(ifNull(sum(`trades`.`qty`) OVER `w5m` = 0, 1), 1, assumeNotNull(sum(`trades`.`qty`) OVER `w5m`)), 18)) AS `vwap_5m`",
		"WHERE `trades`.`trade_ts` <= now64(6, 'UTC')",
		"WINDOW `w5m` AS (PARTITION BY `trades`.`symbol` ORDER BY toDateTime(`trades`.`trade_ts`, 'UTC') ASC RANGE BETWEEN 300 PRECEDING AND CURRENT ROW)",
		"QUALIFY `vwap_5m` > {ckp_2:Nullable(Decimal(38, 18))}",
	} {
		if !strings.Contains(plan.Statement, want) {
			t.Fatalf("S4 SQL missing %q:\n%s", want, plan.Statement)
		}
	}
}

// ---------------------------------------------------------------------------
// S5 — Billing / CDC: Code 43 Fail-Fast on Merge AND InsertInto.FromSelect,
// CoalescingMergeTree FINAL, BatchSpec (FORMAT Native), Insert VALUES
// ---------------------------------------------------------------------------

type BillingEventsTable struct {
	schema.Table[BillingEventsTable, schema.CapFinalizable]
	TenantID  schema.Col[string]
	Amount    schema.Col[cktype.Decimal]
	LatencyMs schema.Col[float64]
	Status    schema.Col[string]
	Billable  schema.Col[bool]
	Version   schema.Col[uint64]
	IsDeleted schema.Col[uint8]
	LineItems schema.Col[[]int64]
}

type BillingRollupTable struct {
	schema.Table[BillingRollupTable, schema.CapFinalizable]
	TenantID   schema.Col[string]
	SumState   schema.Col[cktype.AggState[cktype.Decimal]]
	SumIfState schema.Col[cktype.AggState[cktype.Decimal]]
	P99State   schema.Col[cktype.AggState[float32]]
	LastStatus schema.Col[cktype.AggState[string]]
}

func TestS5_BillingCode43InsertSelectAndBatchSpec(t *testing.T) {
	events := schema.Define("billing_events", func(t *BillingEventsTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID = d.Col("tenant_id", schema.String())
		t.Amount = d.Col("amount", schema.Decimal128(6))
		t.LatencyMs = d.Col("latency_ms", schema.Float64())
		t.Status = d.Col("status", schema.String())
		t.Billable = d.Col("billable", schema.Bool())
		t.Version = d.Col("version", schema.UInt64())
		t.IsDeleted = d.Col("is_deleted", schema.UInt8())
		t.LineItems = d.Col("line_items", schema.Array(schema.Int64()))
		d.Engine(schema.ReplacingMergeTree(t.Version, t.IsDeleted))
		d.OrderBy(t.TenantID)
	})
	rollup := schema.Define("billing_rollup", func(t *BillingRollupTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID = d.Col("tenant_id", schema.String())
		t.SumState = d.Col("sum_state", schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal128(6)))
		t.SumIfState = d.Col("sum_if_state", schema.AggregateFunction[cktype.Decimal]("sumIf", nil, schema.Decimal128(6), schema.UInt8()))
		t.P99State = d.Col("p99_state", schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()))
		t.LastStatus = d.Col("last_status", schema.AggregateFunction[string]("argMax", nil, schema.String(), schema.UInt64()))
		d.Engine(schema.AggregatingMergeTree())
		d.OrderBy(t.TenantID)
	})

	cond := events.Billable.Eq(true)

	// 1. Valid INSERT INTO rollup SELECT ...State(...)!
	validSel := query.From(events).
		Pipe(query.Final).
		Select(
			events.TenantID,
			expr.Sum(events.Amount).StateIf(cond),
			expr.Sum(events.Amount).If(cond).State(),
			expr.QuantileTDigest(0.99, events.LatencyMs).State(),
			expr.ArgMax(events.Status, events.Version).State(),
		).
		GroupBy(events.TenantID)

	insPlan, err := query.InsertInto(rollup).
		Columns(rollup.TenantID, rollup.SumState, rollup.SumIfState, rollup.P99State, rollup.LastStatus).
		FromSelect(validSel).
		ToSQL()
	if err != nil {
		t.Fatalf("S5 valid INSERT SELECT failed: %v", err)
	}
	if !strings.Contains(insPlan.Statement, "INSERT INTO `billing_rollup` (`tenant_id`, `sum_state`, `sum_if_state`, `p99_state`, `last_status`) SELECT") {
		t.Fatalf("unexpected INSERT SELECT SQL: %s", insPlan.Statement)
	}

	// 2. Code 43 fail-fast on INSERT SELECT when sumIfState is inserted into AggregateFunction(sum, ...) column!
	badSel := query.From(events).
		Select(events.TenantID, expr.Sum(events.Amount).If(cond).State()).
		GroupBy(events.TenantID)
	if _, err := query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(badSel).ToSQL(); err == nil || !strings.Contains(err.Error(), "Code 43") {
		t.Fatalf("expected Code 43 mismatch on InsertInto.FromSelect, got: %v", err)
	}
	// Also catch mismatched quantile level (0.95 into 0.99 column)!
	badP95 := query.From(events).Select(events.TenantID, expr.QuantileTDigest(0.95, events.LatencyMs).State()).GroupBy(events.TenantID)
	if _, err := query.InsertInto(rollup).Columns(rollup.TenantID, rollup.P99State).FromSelect(badP95).ToSQL(); err == nil || !strings.Contains(err.Error(), "Code 43") {
		t.Fatalf("expected Code 43 mismatch for quantile 0.95 vs 0.99, got: %v", err)
	}

	// 3. Read back with Merge + SumArray check.
	readPlan, err := query.From(rollup).
		Select(
			rollup.TenantID,
			expr.SumMerge(rollup.SumState).As("total"),
			expr.SumIfMerge(rollup.SumIfState).As("billable"),
			expr.QuantileTDigestMerge(rollup.P99State).As("p99"),
			expr.ArgMaxMerge(rollup.LastStatus).As("latest"),
		).
		GroupBy(rollup.TenantID).
		ToSQL()
	if err != nil || !strings.Contains(readPlan.Statement, "quantileTDigestMerge(0.99)(`billing_rollup`.`p99_state`) AS `p99`") {
		t.Fatalf("S5 read rollup failed: %v %s", err, readPlan.Statement)
	}

	sumArrPlan, err := query.From(events).Select(expr.SumArray(events.LineItems).As("line_sum")).ToSQL()
	if err != nil || sumArrPlan.Statement != "SELECT sumArray(`billing_events`.`line_items`) AS `line_sum` FROM `billing_events`" {
		t.Fatalf("SumArray failed: %v %s", err, sumArrPlan.Statement)
	}

	// 4. InsertInto VALUES + BatchSpec (FORMAT Native).
	valPlan, err := query.InsertInto(events).
		Columns(events.TenantID, events.Billable, events.Version).
		Row(events.TenantID.Set("t1"), events.Billable.Set(true), events.Version.SetDefault()).
		Row(events.TenantID.Set("t2"), events.Billable.SetOptional(cktype.Some(false)), events.Version.Set(2)).
		Settings(query.Setting("async_insert", 1)).
		ToSQL()
	if err != nil {
		t.Fatalf("InsertInto Row failed: %v", err)
	}
	wantVal := "INSERT INTO `billing_events` (`tenant_id`, `billable`, `version`) VALUES ({ckp_1:String}, {ckp_2:Bool}, DEFAULT), ({ckp_3:String}, {ckp_4:Bool}, 2)"
	if valPlan.Statement != wantVal {
		t.Fatalf("InsertInto VALUES mismatch:\ngot:  %s\nwant: %s", valPlan.Statement, wantVal)
	}

	spec, err := query.InsertInto(events).Columns(events.TenantID, events.Amount).BatchSpec()
	if err != nil {
		t.Fatalf("BatchSpec failed: %v", err)
	}
	if spec.Statement != "INSERT INTO `billing_events` (`tenant_id`, `amount`) FORMAT Native" || len(spec.Columns) != 2 || spec.RequiredCaps&query.CapBatch == 0 {
		t.Fatalf("unexpected BatchSpec: %+v", spec)
	}
	// Error paths on InsertInto.
	if _, err := query.InsertInto(events).ToSQL(); err == nil {
		t.Fatal("expected error when neither Row nor FromSelect given")
	}
	if _, err := query.InsertInto(events).Columns(events.TenantID, events.TenantID).BatchSpec(); err == nil {
		t.Fatal("expected duplicate column error")
	}
	if _, err := query.InsertInto(events).Row(events.TenantID.Set("a")).FromSelect(validSel).ToSQL(); err == nil {
		t.Fatal("expected error combining Row and FromSelect")
	}
}

// ---------------------------------------------------------------------------
// S6 — IoT Downsampling (WITH FILL + INTERPOLATE Carry) & Hybrid RAG RRF
// ---------------------------------------------------------------------------

type SensorsTable struct {
	schema.Table[SensorsTable, schema.CapMergeTree]
	DeviceID schema.Col[string]
	TS       schema.Col[time.Time]
	Temp     schema.Col[float64]
	Pressure schema.Col[float64]
}

type DocsTable struct {
	schema.Table[DocsTable, schema.CapMergeTree]
	DocID     schema.Col[string]
	Body      schema.Col[string]
	Embedding schema.Col[cktype.QBit[cktype.BFloat16]]
}

func TestS6_IoTInterpolateAndHybridRAG(t *testing.T) {
	sensors := schema.Define("sensors", func(t *SensorsTable, d *schema.Def[schema.CapMergeTree]) {
		t.DeviceID = d.Col("device_id", schema.String())
		t.TS = d.Col("ts", schema.DateTime64(3, "UTC"))
		t.Temp = d.Col("temp", schema.Float64())
		t.Pressure = d.Col("pressure", schema.Float64())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.DeviceID, t.TS)
	})

	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fromT := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	toT := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	bucket := expr.ToStartOfInterval(sensors.TS, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(origin)).As("bucket")
	tempAvg := expr.Avg(sensors.Temp).As("temp")
	pressAvg := expr.Avg(sensors.Pressure).As("pressure")

	iotPlan, err := query.From(sensors).
		Select(bucket, tempAvg, pressAvg).
		GroupBy(bucket).
		OrderBy(bucket.Asc().WithFill(
			expr.FillFrom(expr.Param(schema.DateTime64(3, "UTC"), fromT)),
			expr.FillTo(expr.Param(schema.DateTime64(3, "UTC"), toT)),
			expr.FillStep(expr.Interval(5, cktype.Minute)),
		)).
		Interpolate(
			query.Carry(tempAvg),
			query.InterpolateAs(pressAvg, expr.Avg(sensors.Pressure)),
		).ToSQL()
	if err != nil {
		t.Fatalf("S6 IoT failed: %v", err)
	}
	for _, want := range []string{
		"toStartOfInterval(`sensors`.`ts`, INTERVAL 5 Minute, {ckp_1:DateTime64(3, 'UTC')}) AS `bucket`",
		"ORDER BY `bucket` ASC WITH FILL FROM {ckp_2:DateTime64(3, 'UTC')} TO {ckp_3:DateTime64(3, 'UTC')} STEP INTERVAL 5 Minute",
		"INTERPOLATE (`temp`, `pressure` AS avg(`pressure`))",
	} {
		if !strings.Contains(iotPlan.Statement, want) {
			t.Fatalf("S6 IoT SQL missing %q:\n%s", want, iotPlan.Statement)
		}
	}

	// Hybrid RAG: QBit + Dual Materialized/NotMaterialized CTEs + FULL OUTER JOIN + RRF.
	docs := schema.Define("docs", func(t *DocsTable, d *schema.Def[schema.CapMergeTree]) {
		t.DocID = d.Col("doc_id", schema.String())
		t.Body = d.Col("body", schema.String())
		t.Embedding = d.Col("embedding", schema.QBit(schema.BFloat16(), 768))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.DocID)
	})
	qVec := []float32{0.1, 0.2, 0.3}
	lexRank := expr.RowNumber().Over(expr.WindowDef().OrderBy(docs.DocID.Asc())).As("lex_rank")
	vecDist := expr.CosineDistanceTransposed(docs.Embedding, qVec, 16)
	vecRank := expr.RowNumber().Over(expr.WindowDef().OrderBy(vecDist.Asc())).As("vec_rank")

	lexCTE := query.MaterializedCTE("lex", query.From(docs).Select(docs.DocID, lexRank).Where(expr.HasAnyTokens(docs.Body, "clickhouse", "vector")).Limit(20))
	vecCTE := query.NotMaterializedCTE("vec", query.From(docs).Select(docs.DocID, vecRank).OrderBy(vecDist.Asc()).Limit(20))

	lID, vID := lexCTE.Col(docs.DocID), vecCTE.Col(docs.DocID)
	lR, vR := lexCTE.ColByName("lex_rank", schema.UInt64()), vecCTE.Col(vecRank)
	docID := expr.Coalesce(lID, vID).As("doc_id")
	rrf := expr.Add(
		expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(lR, 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
		expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(vR, 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
	).As("rrf_score")

	ragPlan, err := query.FromCTE(lexCTE).
		FullJoin(vecCTE, lID.EqExpr(vID)).
		Select(docID, rrf).
		OrderBy(rrf.Desc()).
		Limit(10).
		ToSQL()
	if err != nil {
		t.Fatalf("S6 RAG failed: %v", err)
	}
	for _, want := range []string{
		"WITH `lex` AS MATERIALIZED (SELECT",
		"`vec` AS (SELECT",
		"cosineDistanceTransposed(`docs`.`embedding`, {ckp_2:Array(Float32)}, 16)",
		"FULL OUTER JOIN `vec` ON `lex`.`doc_id` = `vec`.`doc_id`",
		"ORDER BY `rrf_score` DESC LIMIT 10",
	} {
		if !strings.Contains(ragPlan.Statement, want) {
			t.Fatalf("S6 RAG missing %q:\n%s", want, ragPlan.Statement)
		}
	}
	if ragPlan.ForcedSettings["enable_materialized_cte"] != 1 {
		t.Fatalf("expected forced setting enable_materialized_cte=1, got %v", ragPlan.ForcedSettings)
	}
}

// ---------------------------------------------------------------------------
// S7 — RecursiveCTE (zero self.Handle()), Auto-Hoisted ScalarCTE, Self-Join,
// Subqueries, ExternalTables, and Remaining Join/Clause Coverage
// ---------------------------------------------------------------------------

type SpanTreeCTE struct {
	query.RecursiveTable
	SpanID   expr.Expr[string]
	ParentID expr.Expr[string]
	Depth    expr.Expr[uint32]
}

func TestS7_RecursiveCTESelfJoinSubqueryAndExternalTables(t *testing.T) {
	spans := defineSpans(false)
	cutoff := query.ScalarCTE("cutoff", expr.SubInterval(expr.Now("UTC"), cktype.MustNewInterval(1, cktype.Hour)))

	tree := query.RecursiveCTE("span_tree",
		func(t *SpanTreeCTE, d *query.RecursiveDef) {
			t.SpanID = d.Col("span_id", schema.String())
			t.ParentID = d.Col("parent_id", schema.String())
			t.Depth = d.Col("depth", schema.UInt32())
		},
		func(t SpanTreeCTE) query.AnyQuery {
			base := query.From(spans).
				Select(spans.SpanID, spans.ParentID, expr.Lit(schema.UInt32(), 0).As("depth")).
				Where(spans.ParentID.Eq(""), spans.Timestamp.GteExpr(cutoff))
			step := query.From(spans).
				InnerJoin(t, spans.ParentID.EqExpr(t.SpanID)).
				Select(spans.SpanID, spans.ParentID, expr.Add(t.Depth, expr.Lit(schema.UInt32(), 1)).As("depth"))
			return base.UnionAll(step)
		},
	)

	recPlan, err := query.FromCTE(tree).
		With(cutoff).
		Select(tree.SpanID, tree.ParentID, tree.Depth).
		OrderBy(tree.Depth.Asc()).
		ToSQL()
	if err != nil {
		t.Fatalf("S7 RecursiveCTE failed: %v", err)
	}
	for _, want := range []string{
		"WITH RECURSIVE (now('UTC') - INTERVAL 1 Hour) AS `cutoff`, `span_tree` AS (",
		"UNION ALL SELECT `spans`.`span_id`, `spans`.`parent_id`, (`span_tree`.`depth` + 1) AS `depth` FROM `spans` INNER JOIN `span_tree` ON `spans`.`parent_id` = `span_tree`.`span_id`",
		"FROM `span_tree` ORDER BY `span_tree`.`depth` ASC",
	} {
		if !strings.Contains(recPlan.Statement, want) {
			t.Fatalf("S7 RecursiveCTE missing %q:\n%s", want, recPlan.Statement)
		}
	}

	// Self-join with atomic .As("alias") + auto-hoisted ScalarCTE.
	parent, child := spans.As("parent"), spans.As("child")
	selfPlan, err := query.From(parent).
		LeftJoin(child, parent.SpanID.EqExpr(child.ParentID)).
		Select(parent.SpanID, expr.IfNull(child.SpanID, "").As("child_span")).
		Where(parent.Timestamp.GteExpr(cutoff)).
		ToSQL()
	if err != nil {
		t.Fatalf("S7 self-join failed: %v", err)
	}
	wantSelf := "WITH (now('UTC') - INTERVAL 1 Hour) AS `cutoff` SELECT `parent`.`span_id`, ifNull(`child`.`span_id`, {ckp_1:String}) AS `child_span` FROM `spans` AS `parent` LEFT JOIN `spans` AS `child` ON `parent`.`span_id` = `child`.`parent_id` WHERE `parent`.`timestamp` >= `cutoff`"
	if selfPlan.Statement != wantSelf {
		t.Fatalf("S7 self-join mismatch:\ngot:  %s\nwant: %s", selfPlan.Statement, wantSelf)
	}

	// Subquery, Distinct, DistinctOn, GroupByAll, OrderByAll, UnionDistinct, Sample, Format, ExternalTables, Join variants.
	sub := query.Subquery("s", query.From(spans).Pipe(query.Sample, 0.25, 0.5).Distinct().Select(spans.SpanID, spans.TenantID))
	ext := query.NewExternalTable("allowlist", "TabSeparated", []query.ExternalTableColumn{
		query.ExternalCol("tenant_id", schema.String()),
	}, []byte("acme\n"))

	subPlan, err := query.FromSubquery(sub).
		DistinctOn(sub.Col(spans.SpanID)).
		Select(sub.Col(spans.SpanID), sub.Col(spans.TenantID)).
		GroupByAll().
		OrderByAll().
		ExternalTables(ext).
		Format("JSONEachRow").
		ToSQL()
	if err != nil {
		t.Fatalf("FromSubquery/ExternalTables failed: %v", err)
	}
	if len(subPlan.ExternalTables) != 1 || subPlan.RequiredCaps&query.CapExternalTables == 0 {
		t.Fatalf("expected ExternalTables and CapExternalTables: %+v", subPlan)
	}
	for _, want := range []string{
		"SELECT DISTINCT ON (`s`.`span_id`)",
		"FROM (SELECT DISTINCT `spans`.`span_id`, `spans`.`tenant_id` FROM `spans` SAMPLE 0.25 OFFSET 0.5) AS `s`",
		"GROUP BY ALL ORDER BY ALL FORMAT JSONEachRow",
	} {
		if !strings.Contains(subPlan.Statement, want) {
			t.Fatalf("Subquery SQL missing %q:\n%s", want, subPlan.Statement)
		}
	}

	// Join variants: RightJoin, CrossJoin, AsofJoin, LeftSemiJoin, LeftAntiJoin, PasteJoin, LeftArrayJoin, Global/Local/Any/All/Using, UnionDistinct.
	arrItem, tag := query.ArrayElem(spans.Tags, "tag")
	joinPlan, err := query.From(spans).
		LeftArrayJoin(arrItem).
		LeftSemiJoin(child, spans.TenantID.EqExpr(child.TenantID), query.Global()).
		LeftAntiJoin(parent, spans.SpanID.EqExpr(parent.ParentID), query.Local()).
		RightJoin(parent, expr.Bool{}, query.Using(spans.SpanID), query.Any()).
		CrossJoin(child, query.All()).
		AsofJoin(child, spans.TenantID.EqExpr(child.TenantID)).
		PasteJoin(child).
		JoinUseDefaults().
		Select(spans.SpanID, tag).
		UnionDistinct(query.From(spans).Select(spans.SpanID, spans.TenantID)).
		ToSQL()
	if err != nil {
		t.Fatalf("join variants failed: %v", err)
	}
	for _, want := range []string{
		"LEFT ARRAY JOIN `spans`.`tags` AS `tag`",
		"GLOBAL SEMI LEFT JOIN `spans` AS `child`",
		"LOCAL ANTI LEFT JOIN `spans` AS `parent`",
		"ANY RIGHT JOIN `spans` AS `parent` USING (`span_id`)",
		"ALL CROSS JOIN `spans` AS `child`",
		"ASOF JOIN `spans` AS `child`",
		"PASTE JOIN `spans` AS `child`",
		"UNION DISTINCT SELECT",
	} {
		if !strings.Contains(joinPlan.Statement, want) {
			t.Fatalf("join variants SQL missing %q:\n%s", want, joinPlan.Statement)
		}
	}

	// Error paths: bad sample, bad external table, reserved setting, invalid format.
	if _, err := query.From(spans).Pipe(query.Sample, -0.5).ToSQL(); err == nil {
		t.Fatal("expected error for negative sample ratio")
	}
	if _, err := query.From(spans).Settings(query.Setting("query_id", "bad")).ToSQL(); err == nil {
		t.Fatal("expected error for reserved setting key")
	}
	if _, err := query.From(spans).Format("bad;fmt").ToSQL(); err == nil {
		t.Fatal("expected error for invalid format")
	}
	if _, err := query.From(spans).ExternalTables(query.NewExternalTable("bad name", "Native", nil, nil)).ToSQL(); err == nil {
		t.Fatal("expected error for invalid external table")
	}

	// Exercise all Builder methods inside a reusable Mod + RIGHT/FULL outer join errors + Sample edge errors.
	fullMod := func(b query.Builder) query.Builder {
		return b.Distinct().
			Select(spans.SpanID, spans.TenantID).
			ReplaceSelect(spans.SpanID, spans.TenantID).
			GroupBy(spans.SpanID, spans.TenantID).
			GroupByAll().
			WithTotals().
			Having(spans.SpanID.Neq("")).
			Qualify(spans.SpanID.Neq("")).
			LimitBy(2, spans.TenantID).
			ClearPagination().
			ExternalTables(ext).
			JoinUseDefaults()
	}
	modPlan, err := query.From(spans).Apply(fullMod).ToSQL()
	if err != nil || !strings.Contains(modPlan.Statement, "SELECT DISTINCT") || !modPlan.WithTotals {
		t.Fatalf("fullMod failed: %v %s", err, modPlan.Statement)
	}
	if _, err := query.From(spans).RightJoin(child, spans.TenantID.EqExpr(child.TenantID)).Select(spans.SpanID).ToSQL(); err == nil || !strings.Contains(err.Error(), "spans.span_id") {
		t.Fatalf("expected RIGHT JOIN left-side nullability error, got: %v", err)
	}
	if _, err := query.From(spans).FullJoin(child, spans.TenantID.EqExpr(child.TenantID)).Select(child.SpanID).ToSQL(); err == nil || !strings.Contains(err.Error(), "child.span_id") {
		t.Fatalf("expected FULL JOIN right-side nullability error, got: %v", err)
	}
	if _, err := query.From(spans).Pipe(query.Sample).ToSQL(); err == nil {
		t.Fatal("expected error for 0-arg Sample")
	}
	if _, err := query.From(spans).Pipe(query.Sample, 0.1, -1.0).ToSQL(); err == nil {
		t.Fatal("expected error for negative Sample offset")
	}

	// Database-qualified InsertInto (implicit columns) + BatchSpec without .Columns().
	dbSpans := schema.DefineIn("otel", "spans", func(t *SpansTable, d *schema.Def[schema.CapFinalizable]) {
		t.TenantID = d.Col("tenant_id", schema.String())
		t.SpanID = d.Col("span_id", schema.String())
		t.Timestamp = d.Col("timestamp", schema.DateTime64(3, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.Timestamp))
	})
	if spec, err := query.InsertInto(dbSpans).BatchSpec(); err != nil || !strings.HasPrefix(spec.Statement, "INSERT INTO `otel`.`spans` (`tenant_id`, `span_id`, `timestamp`) FORMAT Native") {
		t.Fatalf("implicit BatchSpec failed: %v %+v", err, spec)
	}
	if p, err := query.InsertInto(dbSpans).Row(dbSpans.TenantID.Set("a"), dbSpans.SpanID.Set("s1")).ToSQL(); err != nil || !strings.HasPrefix(p.Statement, "INSERT INTO `otel`.`spans` (`tenant_id`, `span_id`) VALUES") {
		t.Fatalf("implicit Row insert failed: %v %s", err, p.Statement)
	}
}

func TestWave2AQueryFixesAndNewBuilders(t *testing.T) {
	probes := newProbesTable()
	spans := defineSpans(false)

	// 1. P0 INTERPOLATE preserves SELECT alias refs and unqualifies bare column refs.
	bucket := expr.ToStartOfInterval(probes.RecordedAt, cktype.MustNewInterval(5, cktype.Minute)).As("bucket")
	sigSum := expr.Sum(probes.Signal).As("sig_sum")
	interpPlan, err := query.From(probes).
		Select(bucket, sigSum, probes.Status).
		GroupBy(bucket, probes.Status).
		OrderBy(bucket.Asc().WithFill(expr.FillStep(expr.Interval(5, cktype.Minute)))).
		Interpolate(
			query.InterpolateAs(sigSum, expr.AddDecimal(sigSum, expr.Lit(schema.Decimal(20, 5), cktype.MustDecimalStrict("1.00000", 20, 5)))),
			query.InterpolateAs(probes.Status, expr.Add(probes.Status, expr.Lit(schema.Int16(), 1))),
		).ToSQL()
	if err != nil {
		t.Fatalf("INTERPOLATE alias/unqualified failed: %v", err)
	}
	wantInterp := "INTERPOLATE (`sig_sum` AS (`sig_sum` + CAST('1.00000' AS Decimal(20, 5))), `status` AS (`status` + 1))"
	if !strings.Contains(interpPlan.Statement, wantInterp) {
		t.Fatalf("INTERPOLATE mismatch:\ngot:  %s\nwant substring: %s", interpPlan.Statement, wantInterp)
	}

	// 2. P1 Multi-row InsertInto mixing value in Row 0 and DEFAULT in Row 1 emits bare FormatSQLLiteral.
	insMix, err := query.InsertInto(probes).
		Columns(probes.ProbeID, probes.Signal, probes.RecordedAt, probes.Status).
		Row(
			probes.ProbeID.Set("p1"),
			probes.Signal.Set(cktype.MustDecimalStrict("12.34500", 20, 5)),
			probes.RecordedAt.Set(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)),
			probes.Status.Set(200),
		).
		Row(
			probes.ProbeID.Set("p2"),
			probes.Signal.SetDefault(),
			probes.RecordedAt.SetDefault(),
			probes.Status.Set(201),
		).ToSQL()
	if err != nil {
		t.Fatalf("InsertInto mixed DEFAULT failed: %v", err)
	}
	wantMix := "INSERT INTO `probes` (`probe_id`, `signal`, `recorded_at`, `status`) VALUES ({ckp_1:String}, 12.34500, '2026-12-01 00:00:00.000', {ckp_2:Int16}), ({ckp_3:String}, DEFAULT, DEFAULT, {ckp_4:Int16})"
	if insMix.Statement != wantMix {
		t.Fatalf("InsertInto mixed DEFAULT mismatch:\ngot:  %s\nwant: %s", insMix.Statement, wantMix)
	}

	// 3. P1 Distinct + DistinctOn conflict & Builder.DistinctOn.
	if _, err := query.From(probes).Distinct().DistinctOn(probes.ProbeID).Select(probes.ProbeID).ToSQL(); err == nil || !strings.Contains(err.Error(), "Distinct") {
		t.Fatalf("expected Distinct/DistinctOn conflict error, got: %v", err)
	}
	if _, err := query.From(probes).DistinctOn().Select(probes.ProbeID).ToSQL(); err == nil {
		t.Fatal("expected error for empty DistinctOn()")
	}
	bDistPlan, err := query.From(probes).Apply(func(b query.Builder) query.Builder {
		return b.DistinctOn(probes.ProbeID).Select(probes.ProbeID, probes.Status)
	}).ToSQL()
	if err != nil || !strings.HasPrefix(bDistPlan.Statement, "SELECT DISTINCT ON (`probes`.`probe_id`) ") {
		t.Fatalf("Builder.DistinctOn failed: %v %s", err, bDistPlan.Statement)
	}

	// 4. P1 UnionAll / UnionDistinct trailing OrderBy / Limit / Offset wraps compound union.
	tot := expr.Sum(probes.Signal).As("total")
	u1 := query.From(probes).Select(probes.ProbeID, tot).GroupBy(probes.ProbeID)
	u2 := query.From(probes).Select(probes.ProbeID, expr.Sum(probes.Signal).As("total")).GroupBy(probes.ProbeID)
	unionPlan, err := u1.UnionAll(u2).OrderBy(tot.Desc(), probes.ProbeID.Asc()).Limit(10).Offset(5).ToSQL()
	if err != nil {
		t.Fatalf("UnionAll trailing OrderBy/Limit/Offset failed: %v", err)
	}
	wantUnionPrefix := "SELECT * FROM (SELECT `probes`.`probe_id`, sum(`probes`.`signal`) AS `total` FROM `probes` GROUP BY `probes`.`probe_id` UNION ALL SELECT `probes`.`probe_id`, sum(`probes`.`signal`) AS `total` FROM `probes` GROUP BY `probes`.`probe_id`) ORDER BY `total` DESC, `probe_id` ASC LIMIT 10 OFFSET 5"
	if unionPlan.Statement != wantUnionPrefix {
		t.Fatalf("UnionAll trailing mismatch:\ngot:  %s\nwant: %s", unionPlan.Statement, wantUnionPrefix)
	}
	// Projection count mismatch across UNION branches fails fast.
	if _, err := query.From(probes).Select(probes.ProbeID).UnionAll(query.From(probes).Select(probes.ProbeID, probes.Status)).ToSQL(); err == nil {
		t.Fatal("expected projection count mismatch error on UNION ALL")
	}

	// 5. P1 validateJoins: compound non-nullable types allowed + NullBarrier soundness.
	leftSpans, rightSpans := spans.As("l"), spans.As("r")
	// Array/Map/JSON columns on right side of LEFT JOIN are never Nullable under join_use_nulls=1.
	compoundPlan, err := query.From(leftSpans).
		LeftJoin(rightSpans, leftSpans.SpanID.EqExpr(rightSpans.SpanID)).
		Select(leftSpans.SpanID, rightSpans.Tags, rightSpans.Attrs, rightSpans.Payload).
		ToSQL()
	if err != nil {
		t.Fatalf("outer join compound types should be allowed without IfNull: %v", err)
	}
	if compoundPlan.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatalf("expected join_use_nulls=1, got %+v", compoundPlan.ForcedSettings)
	}
	// Soundness: ifNull(r.span_id, r.parent_id) both from right side -> MUST FAIL!
	if _, err := query.From(leftSpans).
		LeftJoin(rightSpans, leftSpans.SpanID.EqExpr(rightSpans.SpanID)).
		Select(expr.IfNullExpr(rightSpans.SpanID, rightSpans.ParentID)).
		ToSQL(); err == nil {
		t.Fatal("expected outer-join nullability error when both ifNull args come from nullable side")
	}
	// Soundness: coalesce(r.span_id, r.parent_id) both from right side -> MUST FAIL!
	if _, err := query.From(leftSpans).
		LeftJoin(rightSpans, leftSpans.SpanID.EqExpr(rightSpans.SpanID)).
		Select(expr.Coalesce(rightSpans.SpanID, rightSpans.ParentID)).
		ToSQL(); err == nil {
		t.Fatal("expected outer-join nullability error when all coalesce args come from nullable side")
	}
	// Soundness: ifNull(r.span_id, l.span_id) has non-null left fallback -> ALLOWED!
	if _, err := query.From(leftSpans).
		LeftJoin(rightSpans, leftSpans.SpanID.EqExpr(rightSpans.SpanID)).
		Select(expr.IfNullExpr(rightSpans.SpanID, leftSpans.SpanID)).
		ToSQL(); err != nil {
		t.Fatalf("ifNull with non-null left fallback should succeed: %v", err)
	}
	// Soundness: r.span_id IS NULL -> ALLOWED!
	if _, err := query.From(leftSpans).
		LeftJoin(rightSpans, leftSpans.SpanID.EqExpr(rightSpans.SpanID)).
		Select(leftSpans.SpanID).
		Where(rightSpans.SpanID.IsNull()).
		ToSQL(); err != nil {
		t.Fatalf("IS NULL on right side should succeed: %v", err)
	}

	// 6. P1 Transitive ScalarCTE topological hoisting + ScalarCTERef projection name.
	c1 := query.ScalarCTE("c1", expr.Lit(schema.Int64(), 10))
	c2 := query.ScalarCTE("c2", expr.Add(c1, expr.Lit(schema.Int64(), 20)))
	c3 := query.ScalarCTE("c3", expr.Mul(c2, expr.Lit(schema.Int64(), 2)))
	ctePlan, err := query.From(probes).Select(probes.ProbeID, c3).ToSQL()
	if err != nil {
		t.Fatalf("transitive ScalarCTE failed: %v", err)
	}
	wantCTEPrefix := "WITH 10 AS `c1`, (`c1` + 20) AS `c2`, (`c2` * 2) AS `c3` SELECT `probes`.`probe_id`, `c3` FROM `probes`"
	if ctePlan.Statement != wantCTEPrefix {
		t.Fatalf("transitive ScalarCTE mismatch:\ngot:  %s\nwant: %s", ctePlan.Statement, wantCTEPrefix)
	}
	if len(ctePlan.Projections) != 2 || ctePlan.Projections[1].Name != "c3" {
		t.Fatalf("ScalarCTE projection name = %+v, want c3", ctePlan.Projections)
	}

	// 7. P1 Metadata propagation through FromSubquery, CTE, ScalarSubquery, and InsertInto.FromSelect.
	type AllowTbl struct {
		schema.Table[AllowTbl, schema.CapPlain]
		ProbeID schema.Col[string]
	}
	allowSchema := schema.Define("allow_probes", func(t *AllowTbl, d *schema.Def[schema.CapPlain]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		d.Engine(schema.Memory())
	})
	ext := query.ExternalTableFromSchema(allowSchema, "TabSeparated", []byte("p1\np2\n"))
	innerQ := query.From(probes).
		InnerJoin(ext, probes.ProbeID.EqExpr(ext.Col(allowSchema.ProbeID))).
		Select(probes.ProbeID, probes.Signal).
		Settings(query.Setting("max_threads", 2), query.Setting("max_memory_usage", 1000000))
	sub := query.Subquery("sub", innerQ)
	outerPlan, err := query.FromSubquery(sub).
		Select(sub.Col(probes.ProbeID)).
		Settings(query.Setting("max_threads", 8)).
		ToSQL()
	if err != nil {
		t.Fatalf("FromSubquery metadata propagation failed: %v", err)
	}
	if len(outerPlan.ExternalTables) != 1 || outerPlan.ExternalTables[0].Name != "allow_probes" {
		t.Fatalf("expected propagated ExternalTables, got %+v", outerPlan.ExternalTables)
	}
	if outerPlan.RequiredCaps&query.CapExternalTables == 0 {
		t.Fatalf("expected CapExternalTables propagated")
	}
	eff := outerPlan.EffectiveSettings()
	if eff["max_threads"] != 8 || eff["max_memory_usage"] != 1000000 {
		t.Fatalf("expected outer override + inner propagation in settings, got %+v", eff)
	}

	// InsertInto.FromSelect propagates inner ExternalTables, UserSettings, RequiredCaps.
	insProp, err := query.InsertInto(probes).
		Columns(probes.ProbeID, probes.Signal).
		FromSelect(innerQ).
		ToSQL()
	if err != nil {
		t.Fatalf("InsertInto.FromSelect metadata propagation failed: %v", err)
	}
	if len(insProp.ExternalTables) != 1 || insProp.RequiredCaps&query.CapExternalTables == 0 || insProp.EffectiveSettings()["max_threads"] != 2 {
		t.Fatalf("InsertInto.FromSelect did not propagate metadata: %+v", insProp)
	}

	// 8. P1 Reject leaked DDLOnly EphemeralRef in SELECT and WHERE.
	var leakedEphem expr.Expr[string]
	type EphemLeakTbl struct {
		schema.Table[EphemLeakTbl, schema.CapMergeTree]
		ID  schema.Col[string]
		Raw schema.EphemeralCol[string]
	}
	ephemTbl := schema.Define("ephem_leak", func(t *EphemLeakTbl, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.String())
		t.Raw = d.Ephemeral("raw", schema.String())
		leakedEphem = d.EphemeralRef(t.Raw)
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
	if _, err := query.From(ephemTbl).Select(leakedEphem).ToSQL(); err == nil || !strings.Contains(err.Error(), "EPHEMERAL") {
		t.Fatalf("expected EPHEMERAL rejection in SELECT, got: %v", err)
	}
	if _, err := query.From(ephemTbl).Select(ephemTbl.ID).Where(leakedEphem.Eq("x")).ToSQL(); err == nil || !strings.Contains(err.Error(), "EPHEMERAL") {
		t.Fatalf("expected EPHEMERAL rejection in WHERE, got: %v", err)
	}

	// 9. P1 New Layer 3 primitives: ScalarSubquery, FromExternalTable, FromTableFunc, CreateMaterializedView.
	maxSig := query.ScalarCTE("max_sig", query.ScalarSubquery(
		query.From(probes).Select(expr.Max(probes.Signal)),
		schema.Decimal(20, 5),
	))
	scPlan, err := query.From(probes).Select(probes.ProbeID, maxSig).Where(probes.Signal.GteExpr(maxSig)).ToSQL()
	if err != nil {
		t.Fatalf("ScalarSubquery + ScalarCTE failed: %v", err)
	}
	if !strings.Contains(scPlan.Statement, "WITH (SELECT max(`probes`.`signal`) FROM `probes`) AS `max_sig` SELECT `probes`.`probe_id`, `max_sig` FROM `probes` WHERE `probes`.`signal` >= `max_sig`") {
		t.Fatalf("unexpected ScalarSubquery SQL: %s", scPlan.Statement)
	}
	// Multi-column scalar subquery fails cleanly.
	badSc := query.ScalarSubquery(query.From(probes).Select(probes.ProbeID, probes.Status), schema.String())
	if _, err := query.From(probes).Select(badSc).ToSQL(); err == nil {
		t.Fatal("expected error for 2-column ScalarSubquery")
	}

	// FromExternalTable + ColByName.
	extQPlan, err := query.FromExternalTable(ext).Select(ext.ColByName("probe_id", schema.String())).ToSQL()
	if err != nil || extQPlan.Statement != "SELECT `allow_probes`.`probe_id` FROM `allow_probes`" || len(extQPlan.ExternalTables) != 1 {
		t.Fatalf("FromExternalTable failed: %v %+v", err, extQPlan)
	}

	// FromTableFunc (with and without alias).
	tfPlan, err := query.FromTableFunc(expr.Call("numbers", schema.UInt64(), expr.Lit(schema.UInt64(), 10)), "n").
		Select(expr.Lit(schema.UInt64(), 1)).
		ToSQL()
	if err != nil || tfPlan.Statement != "SELECT 1 FROM numbers(10) AS `n`" {
		t.Fatalf("FromTableFunc failed: %v %s", err, tfPlan.Statement)
	}
	tfNoAlias, err := query.FromTableFunc(expr.Call("numbers", schema.UInt64(), expr.Lit(schema.UInt64(), 5))).
		Select(expr.Lit(schema.UInt64(), 1)).
		ToSQL()
	if err != nil || tfNoAlias.Statement != "SELECT 1 FROM numbers(5)" {
		t.Fatalf("FromTableFunc without alias failed: %v %s", err, tfNoAlias.Statement)
	}

	// CreateMaterializedView automatically inlines inner SELECT params (ParamInlineLiteral!).
	mvSelect := query.From(probes).
		Select(probes.ProbeID, expr.Count().As("cnt")).
		Where(probes.Status.Eq(200)).
		GroupBy(probes.ProbeID)
	mv := query.CreateMaterializedView("probes_mv", mvSelect).
		Database("analytics").
		OnCluster("prod_cluster").
		IfNotExists().
		To(probes).
		Settings(query.Setting("max_threads", 4))
	mvPlan, err := mv.ToSQL()
	if err != nil {
		t.Fatalf("CreateMaterializedView.ToSQL failed: %v", err)
	}
	wantMV := "CREATE MATERIALIZED VIEW IF NOT EXISTS `analytics`.`probes_mv` ON CLUSTER `prod_cluster` TO `probes` AS SELECT `probes`.`probe_id`, count() AS `cnt` FROM `probes` WHERE `probes`.`status` = 200 GROUP BY `probes`.`probe_id`"
	if mvPlan.Statement != wantMV || len(mvPlan.OrderedParams) != 0 {
		t.Fatalf("CreateMaterializedView mismatch:\ngot:  %s (params=%d)\nwant: %s", mvPlan.Statement, len(mvPlan.OrderedParams), wantMV)
	}
	mvDDL, err := mv.CreateDDL()
	if err != nil || mvDDL != wantMV+" SETTINGS max_threads = 4" {
		t.Fatalf("CreateMaterializedView.CreateDDL mismatch: %q err=%v", mvDDL, err)
	}
	mvDrop, err := mv.DropDDL(true)
	if err != nil || mvDrop != "DROP VIEW IF EXISTS `analytics`.`probes_mv` ON CLUSTER `prod_cluster`" {
		t.Fatalf("CreateMaterializedView.DropDDL mismatch: %q err=%v", mvDrop, err)
	}
	mvOrRep, err := query.CreateMaterializedView("probes_mv", mvSelect).OrReplace().Populate().CreateDDL()
	if err != nil || !strings.HasPrefix(mvOrRep, "CREATE OR REPLACE MATERIALIZED VIEW `probes_mv` POPULATE AS SELECT ") {
		t.Fatalf("CreateMaterializedView OrReplace/Populate mismatch: %q err=%v", mvOrRep, err)
	}
	if _, err := query.CreateMaterializedView("probes_mv", mvSelect).IfNotExists().OrReplace().ToSQL(); err == nil {
		t.Fatal("expected error combining IfNotExists and OrReplace on MaterializedView")
	}

	// Grouping with declared SELECT alias matches GROUP BY ROLLUP alias.
	bookDay := expr.ToDate(probes.RecordedAt).As("book_day")
	grpPlan, err := query.From(probes).
		Select(
			bookDay,
			probes.ProbeID,
			expr.Grouping(bookDay, probes.ProbeID).As("grp_id"),
			expr.Count().As("cnt"),
		).
		GroupBy(query.Rollup(bookDay, probes.ProbeID)).
		ToSQL()
	if err != nil {
		t.Fatalf("Grouping + Rollup failed: %v", err)
	}
	wantGrp := "SELECT toDate(`probes`.`recorded_at`) AS `book_day`, `probes`.`probe_id`, grouping(`book_day`, `probes`.`probe_id`) AS `grp_id`, count() AS `cnt` FROM `probes` GROUP BY ROLLUP(`book_day`, `probes`.`probe_id`)"
	if grpPlan.Statement != wantGrp {
		t.Fatalf("Grouping + Rollup mismatch:\ngot:  %s\nwant: %s", grpPlan.Statement, wantGrp)
	}

	// Outer-join NULL barrier also inspects named WINDOW PartitionBy/OrderBy expressions.
	pRight := probes.As("pr")
	_, err = query.From(probes).
		LeftJoin(pRight, probes.ProbeID.EqExpr(pRight.ProbeID)).
		Select(probes.ProbeID, expr.RowNumber().OverNamed("w").As("rn")).
		Window("w", expr.WindowDef().PartitionBy(pRight.ProbeID).OrderBy(probes.RecordedAt.Asc())).
		ToSQL()
	if err == nil || !strings.Contains(err.Error(), "join_use_nulls=1") {
		t.Fatalf("expected outer-join NULL barrier error on named WINDOW PartitionBy, got %v", err)
	}
}
