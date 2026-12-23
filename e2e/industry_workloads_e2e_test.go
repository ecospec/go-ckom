//go:build e2e

package e2e_test

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func TestIndustryObservabilityFiltersAndDynamicCursor(t *testing.T) {
	type llmTraceTable struct {
		schema.Table[llmTraceTable, schema.CapMergeTree]
		TenantID  schema.Col[string]
		Model     schema.Col[string]
		Prompt    schema.Col[string]
		Day       schema.ComputedCol[cktype.Date]
		UpperMdl  schema.ComputedCol[string]
		RawPrompt schema.EphemeralCol[string]
		Tokens    schema.Col[uint32]
		LatencyMS schema.Col[float64]
		CreatedAt schema.Col[time.Time]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("ind_llm"), func(t *llmTraceTable, d *schema.Def[schema.CapMergeTree]) {
			t.TenantID = d.Col("tenant_id", schema.LowCardinality(schema.String()))
			t.Model = d.Col("model", schema.String())
			t.Prompt = d.Col("prompt", schema.String())
			t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
			t.Day = d.Materialized("day", schema.Date(), expr.ToDate(t.CreatedAt))
			t.UpperMdl = d.Alias("upper_mdl", schema.String(), expr.Upper(t.Model))
			t.RawPrompt = d.Ephemeral("raw_prompt", schema.String())
			t.Tokens = d.Col("tokens", schema.UInt32())
			t.LatencyMS = d.Col("latency_ms", schema.Float64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.TenantID, t.CreatedAt)
		})
		createManagedTable(t, ctx, drv, tbl)

		ts := time.Date(2026, 12, 22, 8, 30, 0, 123_000_000, time.UTC)
		ins, err := query.InsertInto(tbl).
			Columns(tbl.TenantID, tbl.Model, tbl.Prompt, tbl.RawPrompt, tbl.Tokens, tbl.LatencyMS, tbl.CreatedAt).
			Row(tbl.TenantID.Set("acme"), tbl.Model.Set("gemini-pro"), tbl.Prompt.Set("summarize logs"), tbl.RawPrompt.Set("ignored-ephemeral"), tbl.Tokens.Set(500), tbl.LatencyMS.Set(42.5), tbl.CreatedAt.Set(ts)).
			Row(tbl.TenantID.Set("acme"), tbl.Model.Set("gemini-flash"), tbl.Prompt.Set("classify"), tbl.RawPrompt.Set("ignored"), tbl.Tokens.Set(120), tbl.LatencyMS.Set(11.0), tbl.CreatedAt.Set(ts.Add(time.Second))).
			Row(tbl.TenantID.Set("other"), tbl.Model.Set("gemini-pro"), tbl.Prompt.Set("hidden"), tbl.RawPrompt.Set("ignored"), tbl.Tokens.Set(900), tbl.LatencyMS.Set(99.0), tbl.CreatedAt.Set(ts.Add(2*time.Second))).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// 1. Dynamic filters: Opt, OptSlice, RequiredSlice (both non-empty & empty fail-closed), lazy When, PipeWhen.
		filterTraces := func(tenants []string, models []string, minTok *uint32, needle *string) query.Query[schema.CapMergeTree] {
			return query.From(tbl).
				PipeWhen(minTok != nil, func(q query.Query[schema.CapMergeTree]) query.Query[schema.CapMergeTree] {
					return q.Pipe(query.Prewhere, tbl.Tokens.Gte(*minTok))
				}).
				Select(tbl.Model, tbl.UpperMdl, tbl.Tokens, tbl.Day).
				Where(
					expr.RequiredSlice(tenants, tbl.TenantID.In),
					expr.OptSlice(models, tbl.Model.In),
					expr.Opt(minTok, tbl.Tokens.Gte),
					expr.When(needle != nil, func() expr.Bool { return expr.Contains(tbl.Prompt, *needle) }),
				).
				OrderBy(tbl.CreatedAt.Asc())
		}

		// Empty RequiredSlice MUST fail closed (0 rows, not full table).
		curEmpty, err := ckexec.QueryDynamic(ctx, drv, filterTraces(nil, nil, nil, nil))
		if err != nil {
			t.Fatalf("QueryDynamic fail-closed: %v", err)
		}
		defer func() { _ = curEmpty.Close() }()
		if curEmpty.Next(ctx) || curEmpty.Err() != nil {
			t.Fatalf("RequiredSlice(nil) MUST fail closed to 0 rows, got err=%v", curEmpty.Err())
		}
		_ = curEmpty.Close()

		// Selective dynamic filter + runtime columns via QueryDynamic.
		minT := uint32(200)
		kw := "logs"
		cur, err := ckexec.QueryDynamic(ctx, drv, filterTraces([]string{"acme"}, []string{"gemini-pro"}, &minT, &kw))
		if err != nil {
			t.Fatalf("QueryDynamic filtered: %v", err)
		}
		defer func() { _ = cur.Close() }()

		cols := cur.Columns()
		if len(cols) != 4 || cols[0].Name != "model" || cols[1].Name != "upper_mdl" {
			t.Fatalf("unexpected DynamicCursor columns: %+v", cols)
		}
		var rows [][]any
		for cur.Next(ctx) {
			mdl, okM := cur.Get("model")
			up, okU := cur.Get("upper_mdl")
			tok, okT := cur.Get("tokens")
			if !okM || !okU || !okT || mdl != "gemini-pro" || up != "GEMINI-PRO" || tok != uint32(500) {
				t.Fatalf("unexpected DynamicCursor cells: mdl=%v up=%v tok=%v", mdl, up, tok)
			}
			row, err := cur.Row()
			if err != nil {
				t.Fatalf("DynamicCursor.Row: %v", err)
			}
			rows = append(rows, row)
		}
		if err := cur.Err(); err != nil || len(rows) != 1 {
			t.Fatalf("QueryDynamic filtered count=%d err=%v", len(rows), err)
		}
	})
}

func TestIndustryFinTechExactDecimalAndDateTime64(t *testing.T) {
	type ledgerTable struct {
		schema.Table[ledgerTable, schema.CapMergeTree]
		Account   schema.Col[string]
		Price     schema.Col[cktype.Decimal]
		Qty       schema.Col[cktype.Decimal]
		Fee       schema.Col[cktype.Decimal]
		SettledAt schema.Col[time.Time]
	}
	type ledgerRow struct {
		Account   string                          `ch:"account"`
		Gross     cktype.Decimal                  `ch:"gross"`
		Net       cktype.Decimal                  `ch:"net"`
		Adjusted  cktype.Decimal                  `ch:"adjusted"`
		UnitAvg   cktype.Nullable[cktype.Decimal] `ch:"unit_avg"`
		SettledAt time.Time                       `ch:"settled_at"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("ind_ledger"), func(t *ledgerTable, d *schema.Def[schema.CapMergeTree]) {
			t.Account = d.Col("account", schema.String())
			t.Price = d.Col("price", schema.Decimal128(18))
			t.Qty = d.Col("qty", schema.Decimal128(18))
			t.Fee = d.Col("fee", schema.Decimal128(18))
			t.SettledAt = d.Col("settled_at", schema.DateTime64(6, "UTC"))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Account, t.SettledAt)
		})
		createManagedTable(t, ctx, drv, tbl)

		bigUnscaled, _ := new(big.Int).SetString("10000000000000000000000000", 10) // 10_000_000.000000000000000000
		price1, err := cktype.DecimalFromUnscaledBigInt(bigUnscaled, 38, 18)
		if err != nil {
			t.Fatal(err)
		}
		qty1 := cktype.MustDecimalStrict("2.500000000000000000", 38, 18)
		fee1 := cktype.MustDecimalStrict("0.123456789012345678", 38, 18)

		price2 := cktype.MustDecimalStrict("500.000000000000000000", 38, 18)
		qtyZero := cktype.MustDecimalStrict("0.000000000000000000", 38, 18)
		fee2 := cktype.MustDecimalStrict("1.000000000000000000", 38, 18)

		ts1 := time.Date(2026, 12, 22, 14, 15, 16, 123_456_000, time.UTC)
		ts2 := ts1.Add(500 * time.Microsecond)

		ins, err := query.InsertInto(tbl).
			Row(tbl.Account.Set("a_filled"), tbl.Price.Set(price1), tbl.Qty.Set(qty1), tbl.Fee.Set(fee1), tbl.SettledAt.Set(ts1)).
			Row(tbl.Account.Set("b_zero_qty"), tbl.Price.Set(price2), tbl.Qty.Set(qtyZero), tbl.Fee.Set(fee2), tbl.SettledAt.Set(ts2)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		gross := expr.MultiplyDecimal(tbl.Price, tbl.Qty, 18).As("gross")
		net := expr.SubDecimal(gross, tbl.Fee, 18).As("net")
		adjusted := expr.AddDecimal(net, tbl.Fee, 18).As("adjusted")
		unitAvg := expr.SafeDivideDecimal(net, tbl.Qty, 18).As("unit_avg")

		res, err := ckexec.ScanStructs[ledgerRow](ctx, drv,
			query.From(tbl).
				Select(
					tbl.Account,
					gross,
					net,
					adjusted,
					unitAvg,
					expr.ToDateTime64(tbl.SettledAt, 6, "UTC").As("settled_at"),
				).
				Where(tbl.SettledAt.LteExpr(expr.Now64(6, "UTC"))).
				OrderBy(tbl.Account.Asc()),
		)
		if err != nil || len(res.Rows) != 2 {
			t.Fatalf("FinTech Decimal query = (%+v, %v), want 2 rows", res.Rows, err)
		}

		r0 := res.Rows[0]
		if r0.Gross.String() != "25000000.000000000000000000" ||
			r0.Net.String() != "24999999.876543210987654322" ||
			r0.Adjusted.String() != "25000000.000000000000000000" ||
			!r0.UnitAvg.Valid || r0.UnitAvg.Val.String() != "9999999.950617284395061728" ||
			r0.SettledAt.UnixMicro() != ts1.UnixMicro() {
			t.Fatalf("row 0 precision/datetime mismatch: %+v", r0)
		}

		r1 := res.Rows[1]
		if r1.UnitAvg.Valid || r1.SettledAt.UnixMicro() != ts2.UnixMicro() {
			t.Fatalf("row 1 zero-denominator SafeDivideDecimal = %+v, want Valid=false (SQL NULL)", r1)
		}
	})
}

func TestIndustryBillingCDCAggregatingMergeTree(t *testing.T) {
	type eventsTable struct {
		schema.Table[eventsTable, schema.CapFinalizable]
		TenantID  schema.Col[string]
		Amount    schema.Col[cktype.Decimal]
		LatencyMS schema.Col[float64]
		Status    schema.Col[string]
		Billable  schema.Col[bool]
		Version   schema.Col[uint64]
	}
	type rollupTable struct {
		schema.Table[rollupTable, schema.CapFinalizable]
		TenantID   schema.Col[string]
		SumState   schema.Col[cktype.AggState[cktype.Decimal]]
		SumIfState schema.Col[cktype.AggState[cktype.Decimal]]
		P99State   schema.Col[cktype.AggState[float32]]
		LastStatus schema.Col[cktype.AggState[string]]
	}
	type mergedRow struct {
		TenantID string         `ch:"tenant_id"`
		Total    cktype.Decimal `ch:"total"`
		TotalGen cktype.Decimal `ch:"total_gen"`
		Billable cktype.Decimal `ch:"billable"`
		P99      float64        `ch:"p99"`
		Latest   string         `ch:"latest"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		events := schema.Define(uniqueIdent("ind_bill_ev"), func(t *eventsTable, d *schema.Def[schema.CapFinalizable]) {
			t.TenantID = d.Col("tenant_id", schema.String())
			t.Amount = d.Col("amount", schema.Decimal128(6))
			t.LatencyMS = d.Col("latency_ms", schema.Float64())
			t.Status = d.Col("status", schema.String())
			t.Billable = d.Col("billable", schema.Bool())
			t.Version = d.Col("version", schema.UInt64())
			d.Engine(schema.ReplacingMergeTree(t.Version))
			d.OrderBy(t.TenantID, t.Version)
		})
		rollup := schema.Define(uniqueIdent("ind_bill_rollup"), func(t *rollupTable, d *schema.Def[schema.CapFinalizable]) {
			t.TenantID = d.Col("tenant_id", schema.String())
			t.SumState = d.Col("sum_state", schema.AggregateFunction[cktype.Decimal]("sum", nil, schema.Decimal128(6)))
			t.SumIfState = d.Col("sum_if_state", schema.AggregateFunction[cktype.Decimal]("sumIf", nil, schema.Decimal128(6), schema.UInt8()))
			t.P99State = d.Col("p99_state", schema.AggregateFunction[float32]("quantileTDigest", []any{0.99}, schema.Float64()))
			t.LastStatus = d.Col("last_status", schema.AggregateFunction[string]("argMax", nil, schema.String(), schema.UInt64()))
			d.Engine(schema.AggregatingMergeTree())
			d.OrderBy(t.TenantID)
		})
		createManagedTable(t, ctx, drv, events)
		createManagedTable(t, ctx, drv, rollup)

		// Verify compile-time/ToSQL Code 43 mismatch detection.
		badSel := query.From(events).Select(events.TenantID, expr.Sum(events.Amount).If(events.Billable.Eq(true)).State()).GroupBy(events.TenantID)
		if _, err := query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(badSel).ToSQL(); err == nil || !strings.Contains(err.Error(), "Code 43") {
			t.Fatalf("expected fail-fast Code 43 error, got: %v", err)
		}

		// Batch 1.
		p1, err := query.InsertInto(events).
			Row(events.TenantID.Set("acme"), events.Amount.Set(cktype.MustDecimalStrict("10.500000", 38, 6)), events.LatencyMS.Set(10.0), events.Status.Set("pending"), events.Billable.Set(true), events.Version.Set(1)).
			Row(events.TenantID.Set("acme"), events.Amount.Set(cktype.MustDecimalStrict("5.250000", 38, 6)), events.LatencyMS.Set(20.0), events.Status.Set("void"), events.Billable.Set(false), events.Version.Set(2)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, p1); err != nil {
			t.Fatal(err)
		}

		cond := events.Billable.Eq(true)
		insFromSel := func(minVer uint64) query.CompiledPlan {
			sel := query.From(events).
				Pipe(query.Final).
				Select(
					events.TenantID,
					expr.Sum(events.Amount).StateIf(cond),
					expr.Sum(events.Amount).If(cond).State(),
					expr.QuantileTDigest(0.99, events.LatencyMS).State(),
					expr.ArgMax(events.Status, events.Version).State(),
				).
				Where(events.Version.Gte(minVer)).
				GroupBy(events.TenantID)
			pl, err := query.InsertInto(rollup).
				Columns(rollup.TenantID, rollup.SumState, rollup.SumIfState, rollup.P99State, rollup.LastStatus).
				FromSelect(sel).
				ToSQL(query.WithTarget(drv.CompileTarget()))
			if err != nil {
				t.Fatalf("compile InsertInto.FromSelect: %v", err)
			}
			return pl
		}
		if _, err := ckexec.Run(ctx, drv, insFromSel(1)); err != nil {
			t.Fatalf("InsertInto.FromSelect batch 1: %v", err)
		}

		// Batch 2 adds incremental rows into rollup.
		p2, err := query.InsertInto(events).
			Row(events.TenantID.Set("acme"), events.Amount.Set(cktype.MustDecimalStrict("20.000000", 38, 6)), events.LatencyMS.Set(100.0), events.Status.Set("settled"), events.Billable.Set(true), events.Version.Set(3)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, p2); err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, insFromSel(3)); err != nil {
			t.Fatalf("InsertInto.FromSelect batch 2: %v", err)
		}

		res, err := ckexec.ScanStructs[mergedRow](ctx, drv,
			query.From(rollup).
				Pipe(query.Final).
				Select(
					rollup.TenantID,
					expr.SumMerge(rollup.SumState).As("total"),
					expr.Merge(rollup.SumState).As("total_gen"),
					expr.SumIfMerge(rollup.SumIfState).As("billable"),
					expr.QuantileTDigestMerge(rollup.P99State).As("p99"),
					expr.ArgMaxMerge(rollup.LastStatus).As("latest"),
				).
				GroupBy(rollup.TenantID),
		)
		if err != nil || len(res.Rows) != 1 {
			t.Fatalf("AggregatingMergeTree merge = (%+v, %v)", res.Rows, err)
		}
		row := res.Rows[0]
		if row.Total.String() != "30.500000" || row.TotalGen.String() != "30.500000" ||
			row.Billable.String() != "30.500000" || row.Latest != "settled" || row.P99 < 90.0 {
			t.Fatalf("merged rollup mismatch: %+v", row)
		}
	})
}

func TestIndustryIoTAndHybridRAG(t *testing.T) {
	t.Run("timeseries_codecs_and_projection", func(t *testing.T) {
		type iotTable struct {
			schema.Table[iotTable, schema.CapMergeTree]
			DeviceID stringCol
			TS       schema.Col[time.Time]
			Temp     schema.Col[float64]
		}
		type bucketRow struct {
			Bucket  time.Time `ch:"bucket"`
			AvgTemp float64   `ch:"avg_temp"`
		}

		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			ctx := t.Context()
			tbl := schema.Define(uniqueIdent("ind_iot"), func(t *iotTable, d *schema.Def[schema.CapMergeTree]) {
				t.DeviceID = d.Col("device_id", schema.LowCardinality(schema.String()))
				t.TS = d.Col("ts", schema.DateTime64(3, "UTC"), schema.Codec(schema.DoubleDelta, schema.ZSTD(1)))
				t.Temp = d.Col("temp", schema.Float64(), schema.Codec(schema.Gorilla, schema.ZSTD(1)))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.DeviceID, t.TS)
				if e2eCapabilities.PartOffsetProjection {
					d.Projection(schema.Projection("p_part_off", t.DeviceID, schema.PartOffset()).OrderBy(t.DeviceID))
				}
			})
			createManagedTable(t, ctx, drv, tbl)

			origin := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
			ins, err := query.InsertInto(tbl).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(1*time.Minute)), tbl.Temp.Set(21.0)).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(3*time.Minute)), tbl.Temp.Set(23.0)).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(6*time.Minute)), tbl.Temp.Set(27.0)).
				ToSQL(query.WithTarget(drv.CompileTarget()))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ckexec.Run(ctx, drv, ins); err != nil {
				t.Fatal(err)
			}

			bucket := expr.ToStartOfInterval(tbl.TS, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(origin)).As("bucket")
			res, err := ckexec.ScanStructs[bucketRow](ctx, drv,
				query.From(tbl).
					Select(bucket, expr.Avg(tbl.Temp).As("avg_temp")).
					GroupBy(bucket).
					OrderBy(bucket.Asc()),
			)
			if err != nil || len(res.Rows) != 2 || res.Rows[0].AvgTemp != 22.0 || res.Rows[1].AvgTemp != 27.0 {
				t.Fatalf("IoT ToStartOfInterval = (%+v, %v)", res.Rows, err)
			}
		})
	})

	t.Run("hybrid_rag_qbit_text_vector_rrf", func(t *testing.T) {
		if !e2eCapabilities.QBit {
			t.Skipf("QBit not supported on ClickHouse %s", e2eCapabilities.Version)
		}

		type docsTable struct {
			schema.Table[docsTable, schema.CapMergeTree]
			DocID   schema.Col[string]
			Body    schema.Col[string]
			VecQBit schema.Col[cktype.QBit[cktype.BFloat16]]
			VecArr  schema.Col[[]float32]
		}
		type ragRow struct {
			DocID    string  `ch:"doc_id"`
			RRFScore float64 `ch:"rrf_score"`
		}

		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			ctx := t.Context()
			useTextIdx := e2eCapabilities.TextIndex
			useVecIdx := e2eCapabilities.VectorIndex

			tbl := schema.Define(uniqueIdent("ind_rag_docs"), func(t *docsTable, d *schema.Def[schema.CapMergeTree]) {
				t.DocID = d.Col("doc_id", schema.String())
				t.Body = d.Col("body", schema.String())
				t.VecQBit = d.Col("vec_qbit", schema.QBit(schema.BFloat16(), 4))
				t.VecArr = d.Col("vec_arr", schema.Array(schema.Float32()))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.DocID)
				if useTextIdx {
					d.Index(schema.TextIndex("idx_body", t.Body, schema.TextIndexConfig{
						Tokenizer: "splitByNonAlpha",
					}))
				}
				if useVecIdx {
					d.Index(schema.VectorIndex("idx_vec", t.VecArr, schema.VectorIndexConfig{
						Method:       "hnsw",
						Metric:       "cosineDistance",
						Dim:          4,
						Quantization: "f32",
					}))
				}
			})
			createManagedTable(t, ctx, drv, tbl)

			spec, err := query.InsertInto(tbl).BatchSpec()
			if err != nil {
				t.Fatal(err)
			}
			ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ib.Close() }()

			wID, _ := ib.Col(tbl.DocID)
			wBody, _ := ib.Col(tbl.Body)
			wQBit, _ := ib.Col(tbl.VecQBit)
			wArr, _ := ib.Col(tbl.VecArr)

			bf := func(vals ...float32) cktype.QBit[cktype.BFloat16] {
				out := make([]cktype.BFloat16, len(vals))
				for i, v := range vals {
					out[i] = cktype.BFloat16FromFloat32(v)
				}
				return cktype.MustNewQBit(out)
			}
			wID.AppendSlice([]string{"d1", "d2", "d3"})
			wBody.AppendSlice([]string{
				"clickhouse vector search engine",
				"clickhouse olap storage",
				"graph traversal database",
			})
			wQBit.AppendSlice([]cktype.QBit[cktype.BFloat16]{
				bf(1, 0, 0, 0),
				bf(0.7, 0.7, 0, 0),
				bf(0, 0, 1, 0),
			})
			wArr.AppendSlice([][]float32{
				{1, 0, 0, 0},
				{0.7, 0.7, 0, 0},
				{0, 0, 1, 0},
			})
			if err := ib.Commit(ctx); err != nil {
				t.Fatalf("Commit RAG docs: %v", err)
			}

			// Text search filter check (capability-gated to hasAnyTokens vs Contains fallback).
			lexPred := expr.Contains(tbl.Body, "clickhouse")
			if useTextIdx {
				lexPred = expr.HasAnyTokens(tbl.Body, "clickhouse", "vector")
			}

			qVec := []float32{1, 0, 0, 0}
			vecDist := expr.CosineDistanceTransposed(tbl.VecQBit, qVec, 16)
			lexRank := expr.RowNumber().Over(expr.WindowDef().OrderBy(tbl.DocID.Asc())).As("lex_rank")
			vecRank := expr.RowNumber().Over(expr.WindowDef().OrderBy(vecDist.Asc())).As("vec_rank")

			lexCTE := query.MaterializedCTE("lex", query.From(tbl).Select(tbl.DocID, lexRank).Where(lexPred).Limit(10))
			vecCTE := query.NotMaterializedCTE("vec", query.From(tbl).Select(tbl.DocID, vecRank).OrderBy(vecDist.Asc()).Limit(10))

			lID, vID := lexCTE.Col(tbl.DocID), vecCTE.Col(tbl.DocID)
			lR := lexCTE.ColByName("lex_rank", schema.UInt64())
			vR := vecCTE.Col(vecRank)
			docID := expr.Coalesce(lID, vID).As("doc_id")
			rrf := expr.Add(
				expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(lR, 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
				expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(vR, 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
			).As("rrf_score")

			res, err := ckexec.ScanStructs[ragRow](ctx, drv,
				query.FromCTE(lexCTE).
					FullJoin(vecCTE, lID.EqExpr(vID)).
					Select(docID, rrf).
					OrderBy(rrf.Desc(), docID.Asc()).
					Limit(3),
			)
			if err != nil || len(res.Rows) != 3 || res.Rows[0].DocID != "d1" || res.Rows[0].RRFScore <= res.Rows[1].RRFScore {
				t.Fatalf("Hybrid RAG RRF = (%+v, %v), want d1 ranked first", res.Rows, err)
			}

			if useVecIdx {
				dNearest, err := ckexec.Scalar[string](ctx, drv,
					query.From(tbl).
						Select(tbl.DocID).
						OrderBy(expr.CosineDistance(tbl.VecArr, qVec).Asc()).
						Limit(1),
				)
				if err != nil || dNearest != "d1" {
					t.Fatalf("CosineDistance top match = (%q, %v), want d1", dNearest, err)
				}
			}
		})
	})
}

type stringCol = schema.Col[string]
