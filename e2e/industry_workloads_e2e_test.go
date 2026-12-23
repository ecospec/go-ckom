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
	type llmTable struct {
		schema.Table[llmTable, schema.CapMergeTree]
		TenantID, Model, Prompt schema.Col[string]
		Day                     schema.ComputedCol[cktype.Date]
		UpperMdl                schema.ComputedCol[string]
		RawPrompt               schema.EphemeralCol[string]
		Tokens                  schema.Col[uint32]
		LatencyMS               schema.Col[float64]
		CreatedAt               schema.Col[time.Time]
	}
	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		tbl := schema.Define(uniqueIdent("ind_llm"), func(t *llmTable, d *schema.Def[schema.CapMergeTree]) {
			t.TenantID, t.Model, t.Prompt = d.Col("tenant_id", schema.LowCardinality(schema.String())), d.Col("model", schema.String()), d.Col("prompt", schema.String())
			t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
			t.Day, t.UpperMdl, t.RawPrompt = d.Materialized("day", schema.Date(), expr.ToDate(t.CreatedAt)), d.Alias("upper_mdl", schema.String(), expr.Upper(t.Model)), d.Ephemeral("raw_prompt", schema.String())
			t.Tokens, t.LatencyMS = d.Col("tokens", schema.UInt32()), d.Col("latency_ms", schema.Float64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.TenantID, t.CreatedAt)
		})
		createTable(t, drv, tbl)
		ts := time.Date(2026, 12, 22, 8, 30, 0, 123_000_000, time.UTC)
		execQ(t, drv, query.InsertInto(tbl).
			Columns(tbl.TenantID, tbl.Model, tbl.Prompt, tbl.RawPrompt, tbl.Tokens, tbl.LatencyMS, tbl.CreatedAt).
			Row(tbl.TenantID.Set("acme"), tbl.Model.Set("gemini-pro"), tbl.Prompt.Set("summarize logs"), tbl.RawPrompt.Set("ignored"), tbl.Tokens.Set(500), tbl.LatencyMS.Set(42.5), tbl.CreatedAt.Set(ts)).
			Row(tbl.TenantID.Set("acme"), tbl.Model.Set("gemini-flash"), tbl.Prompt.Set("classify"), tbl.RawPrompt.Set("ignored"), tbl.Tokens.Set(120), tbl.LatencyMS.Set(11.0), tbl.CreatedAt.Set(ts.Add(time.Second))).
			Row(tbl.TenantID.Set("other"), tbl.Model.Set("gemini-pro"), tbl.Prompt.Set("hidden"), tbl.RawPrompt.Set("ignored"), tbl.Tokens.Set(900), tbl.LatencyMS.Set(99.0), tbl.CreatedAt.Set(ts.Add(2*time.Second))))

		filterQ := func(tenants, models []string, minTok *uint32, needle *string) query.Query[schema.CapMergeTree] {
			return query.From(tbl).
				PipeWhen(minTok != nil, func(q query.Query[schema.CapMergeTree]) query.Query[schema.CapMergeTree] {
					return q.Pipe(query.Prewhere, tbl.Tokens.Gte(*minTok))
				}).
				Select(tbl.Model, tbl.UpperMdl, tbl.Tokens, tbl.Day).
				Where(expr.RequiredSlice(tenants, tbl.TenantID.In), expr.OptSlice(models, tbl.Model.In), expr.Opt(minTok, tbl.Tokens.Gte),
					expr.When(needle != nil, func() expr.Bool { return expr.Contains(tbl.Prompt, *needle) })).
				OrderBy(tbl.CreatedAt.Asc())
		}
		curEmpty := must(ckexec.QueryDynamic(t.Context(), drv, filterQ(nil, nil, nil, nil)))(t)
		assert(t, !curEmpty.Next(t.Context()) && curEmpty.Err() == nil, "RequiredSlice(nil) MUST fail closed, err=%v", curEmpty.Err())
		_ = curEmpty.Close()

		minT, kw := uint32(200), "logs"
		cur := must(ckexec.QueryDynamic(t.Context(), drv, filterQ([]string{"acme"}, []string{"gemini-pro"}, &minT, &kw)))(t)
		defer func() { _ = cur.Close() }()
		cols := cur.Columns()
		assert(t, len(cols) == 4 && cols[0].Name == "model" && cols[1].Name == "upper_mdl", "columns: %+v", cols)
		rows := 0
		for cur.Next(t.Context()) {
			mdl, okM := cur.Get("model")
			up, okU := cur.Get("upper_mdl")
			tok, okT := cur.Get("tokens")
			assert(t, okM && okU && okT && mdl == "gemini-pro" && up == "GEMINI-PRO" && tok == uint32(500), "cells: %v %v %v", mdl, up, tok)
			_ = must(cur.Row())(t)
			rows++
		}
		assert(t, cur.Err() == nil && rows == 1, "filtered rows=%d err=%v", rows, cur.Err())
	})
}

func TestIndustryFinTechExactDecimalAndDateTime64(t *testing.T) {
	type ledgerTable struct {
		schema.Table[ledgerTable, schema.CapMergeTree]
		Account         schema.Col[string]
		Price, Qty, Fee schema.Col[cktype.Decimal]
		SettledAt       schema.Col[time.Time]
	}
	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		tbl := schema.Define(uniqueIdent("ind_ledger"), func(t *ledgerTable, d *schema.Def[schema.CapMergeTree]) {
			t.Account, t.SettledAt = d.Col("account", schema.String()), d.Col("settled_at", schema.DateTime64(6, "UTC"))
			t.Price, t.Qty, t.Fee = d.Col("price", schema.Decimal128(18)), d.Col("qty", schema.Decimal128(18)), d.Col("fee", schema.Decimal128(18))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Account, t.SettledAt)
		})
		createTable(t, drv, tbl)
		bigU, _ := new(big.Int).SetString("10000000000000000000000000", 10)
		p1, d18 := must(cktype.DecimalFromUnscaledBigInt(bigU, 38, 18))(t), func(s string) cktype.Decimal { return cktype.MustDecimalStrict(s, 38, 18) }
		ts1 := time.Date(2026, 12, 22, 14, 15, 16, 123_456_000, time.UTC)
		ts2 := ts1.Add(500 * time.Microsecond)
		execQ(t, drv, query.InsertInto(tbl).
			Row(tbl.Account.Set("a_filled"), tbl.Price.Set(p1), tbl.Qty.Set(d18("2.500000000000000000")), tbl.Fee.Set(d18("0.123456789012345678")), tbl.SettledAt.Set(ts1)).
			Row(tbl.Account.Set("b_zero_qty"), tbl.Price.Set(d18("500.000000000000000000")), tbl.Qty.Set(d18("0.000000000000000000")), tbl.Fee.Set(d18("1.000000000000000000")), tbl.SettledAt.Set(ts2)))

		gross := expr.MultiplyDecimal(tbl.Price, tbl.Qty, 18).As("gross")
		net := expr.SubDecimal(gross, tbl.Fee, 18).As("net")
		res := scanQ[struct {
			Account   string                          `ch:"account"`
			Gross     cktype.Decimal                  `ch:"gross"`
			Net       cktype.Decimal                  `ch:"net"`
			Adjusted  cktype.Decimal                  `ch:"adjusted"`
			UnitAvg   cktype.Nullable[cktype.Decimal] `ch:"unit_avg"`
			SettledAt time.Time                       `ch:"settled_at"`
		}](t, drv, query.From(tbl).Select(tbl.Account, gross, net, expr.AddDecimal(net, tbl.Fee, 18).As("adjusted"),
			expr.SafeDivideDecimal(net, tbl.Qty, 18).As("unit_avg"), expr.ToDateTime64(tbl.SettledAt, 6, "UTC").As("settled_at")).
			Where(tbl.SettledAt.LteExpr(expr.Now64(6, "UTC"))).OrderBy(tbl.Account.Asc()))
		assert(t, len(res.Rows) == 2 && res.Rows[0].Gross.String() == "25000000.000000000000000000" &&
			res.Rows[0].Net.String() == "24999999.876543210987654322" && res.Rows[0].Adjusted.String() == "25000000.000000000000000000" &&
			res.Rows[0].UnitAvg.Valid && res.Rows[0].UnitAvg.Val.String() == "9999999.950617284395061728" &&
			res.Rows[0].SettledAt.UnixMicro() == ts1.UnixMicro() && !res.Rows[1].UnitAvg.Valid && res.Rows[1].SettledAt.UnixMicro() == ts2.UnixMicro(), "FinTech rows: %+v", res.Rows)
	})
}

func TestIndustryBillingCDCAggregatingMergeTree(t *testing.T) {
	type eventsTable struct {
		schema.Table[eventsTable, schema.CapFinalizable]
		TenantID, Status schema.Col[string]
		Amount           schema.Col[cktype.Decimal]
		LatencyMS        schema.Col[float64]
		Billable         schema.Col[bool]
		Version          schema.Col[uint64]
	}
	type rollupTable struct {
		schema.Table[rollupTable, schema.CapFinalizable]
		TenantID             schema.Col[string]
		SumState, SumIfState schema.Col[cktype.AggState[cktype.Decimal]]
		P99State             schema.Col[cktype.AggState[float32]]
		LastStatus           schema.Col[cktype.AggState[string]]
	}
	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		events := schema.Define(uniqueIdent("ind_bill_ev"), func(t *eventsTable, d *schema.Def[schema.CapFinalizable]) {
			t.TenantID, t.Amount, t.LatencyMS = d.Col("tenant_id", schema.String()), d.Col("amount", schema.Decimal128(6)), d.Col("latency_ms", schema.Float64())
			t.Status, t.Billable, t.Version = d.Col("status", schema.String()), d.Col("billable", schema.Bool()), d.Col("version", schema.UInt64())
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
		createTable(t, drv, events)
		createTable(t, drv, rollup)

		badSel := query.From(events).Select(events.TenantID, expr.Sum(events.Amount).If(events.Billable.Eq(true)).State()).GroupBy(events.TenantID)
		_, badErr := query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState).FromSelect(badSel).ToSQL()
		assert(t, badErr != nil && strings.Contains(badErr.Error(), "Code 43"), "expected Code 43, got: %v", badErr)
		d6 := func(s string) cktype.Decimal { return cktype.MustDecimalStrict(s, 38, 6) }
		execQ(t, drv, query.InsertInto(events).
			Row(events.TenantID.Set("acme"), events.Amount.Set(d6("10.500000")), events.LatencyMS.Set(10.0), events.Status.Set("pending"), events.Billable.Set(true), events.Version.Set(1)).
			Row(events.TenantID.Set("acme"), events.Amount.Set(d6("5.250000")), events.LatencyMS.Set(20.0), events.Status.Set("void"), events.Billable.Set(false), events.Version.Set(2)))

		cond := events.Billable.Eq(true)
		rollupBatch := func(minVer uint64) {
			sel := query.From(events).Pipe(query.Final).Select(events.TenantID,
				expr.Sum(events.Amount).StateIf(cond), expr.Sum(events.Amount).If(cond).State(),
				expr.QuantileTDigest(0.99, events.LatencyMS).State(), expr.ArgMax(events.Status, events.Version).State(),
			).Where(events.Version.Gte(minVer)).GroupBy(events.TenantID)
			execQ(t, drv, query.InsertInto(rollup).Columns(rollup.TenantID, rollup.SumState, rollup.SumIfState, rollup.P99State, rollup.LastStatus).FromSelect(sel))
		}
		rollupBatch(1)
		execQ(t, drv, query.InsertInto(events).Row(events.TenantID.Set("acme"), events.Amount.Set(d6("20.000000")), events.LatencyMS.Set(100.0), events.Status.Set("settled"), events.Billable.Set(true), events.Version.Set(3)))
		rollupBatch(3)

		res := scanQ[struct {
			TenantID string         `ch:"tenant_id"`
			Total    cktype.Decimal `ch:"total"`
			TotalGen cktype.Decimal `ch:"total_gen"`
			Billable cktype.Decimal `ch:"billable"`
			P99      float64        `ch:"p99"`
			Latest   string         `ch:"latest"`
		}](t, drv, query.From(rollup).Pipe(query.Final).Select(
			rollup.TenantID, expr.SumMerge(rollup.SumState).As("total"), expr.Merge(rollup.SumState).As("total_gen"),
			expr.SumIfMerge(rollup.SumIfState).As("billable"), expr.QuantileTDigestMerge(rollup.P99State).As("p99"), expr.ArgMaxMerge(rollup.LastStatus).As("latest"),
		).GroupBy(rollup.TenantID))
		assert(t, len(res.Rows) == 1 && res.Rows[0].Total.String() == "30.500000" && res.Rows[0].TotalGen.String() == "30.500000" &&
			res.Rows[0].Billable.String() == "30.500000" && res.Rows[0].Latest == "settled" && res.Rows[0].P99 >= 90.0, "merged rollup = %+v", res.Rows)
	})
}

func TestIndustryIoTAndHybridRAG(t *testing.T) {
	t.Run("timeseries_codecs_and_projection", func(t *testing.T) {
		type iotTable struct {
			schema.Table[iotTable, schema.CapMergeTree]
			DeviceID schema.Col[string]
			TS       schema.Col[time.Time]
			Temp     schema.Col[float64]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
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
			createTable(t, drv, tbl)
			origin := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
			execQ(t, drv, query.InsertInto(tbl).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(time.Minute)), tbl.Temp.Set(21.0)).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(3*time.Minute)), tbl.Temp.Set(23.0)).
				Row(tbl.DeviceID.Set("dev-1"), tbl.TS.Set(origin.Add(6*time.Minute)), tbl.Temp.Set(27.0)))
			bucket := expr.ToStartOfInterval(tbl.TS, cktype.MustNewInterval(5, cktype.Minute), expr.OriginTime(origin)).As("bucket")
			res := scanQ[struct {
				Bucket  time.Time `ch:"bucket"`
				AvgTemp float64   `ch:"avg_temp"`
			}](t, drv, query.From(tbl).Select(bucket, expr.Avg(tbl.Temp).As("avg_temp")).GroupBy(bucket).OrderBy(bucket.Asc()))
			assert(t, len(res.Rows) == 2 && res.Rows[0].AvgTemp == 22.0 && res.Rows[1].AvgTemp == 27.0, "IoT = %+v", res.Rows)
		})
	})

	t.Run("hybrid_rag_qbit_text_vector_rrf", func(t *testing.T) {
		if !e2eCapabilities.QBit {
			t.Skipf("QBit not supported on ClickHouse %s", e2eCapabilities.Version)
		}
		type docsTable struct {
			schema.Table[docsTable, schema.CapMergeTree]
			DocID, Body schema.Col[string]
			VecQBit     schema.Col[cktype.QBit[cktype.BFloat16]]
			VecArr      schema.Col[[]float32]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			useTextIdx, useVecIdx := e2eCapabilities.TextIndex, e2eCapabilities.VectorIndex
			tbl := schema.Define(uniqueIdent("ind_rag_docs"), func(t *docsTable, d *schema.Def[schema.CapMergeTree]) {
				t.DocID, t.Body = d.Col("doc_id", schema.String()), d.Col("body", schema.String())
				t.VecQBit, t.VecArr = d.Col("vec_qbit", schema.QBit(schema.BFloat16(), 4)), d.Col("vec_arr", schema.Array(schema.Float32()))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.DocID)
				if useTextIdx {
					d.Index(schema.TextIndex("idx_body", t.Body, schema.TextIndexConfig{Tokenizer: "splitByNonAlpha"}))
				}
				if useVecIdx {
					d.Index(schema.VectorIndex("idx_vec", t.VecArr, schema.VectorIndexConfig{Method: "hnsw", Metric: "cosineDistance", Dim: 4, Quantization: "f32"}))
				}
			})
			createTable(t, drv, tbl)
			spec, err := query.InsertInto(tbl).BatchSpec()
			ib := newInsert(t, drv, spec, err)
			bf := func(vals ...float32) cktype.QBit[cktype.BFloat16] {
				out := make([]cktype.BFloat16, len(vals))
				for i, v := range vals {
					out[i] = cktype.BFloat16FromFloat32(v)
				}
				return cktype.MustNewQBit(out)
			}
			must(ib.Col(tbl.DocID))(t).AppendSlice([]string{"d1", "d2", "d3"})
			must(ib.Col(tbl.Body))(t).AppendSlice([]string{"clickhouse vector search engine", "clickhouse olap storage", "graph traversal database"})
			must(ib.Col(tbl.VecQBit))(t).AppendSlice([]cktype.QBit[cktype.BFloat16]{bf(1, 0, 0, 0), bf(0.7, 0.7, 0, 0), bf(0, 0, 1, 0)})
			must(ib.Col(tbl.VecArr))(t).AppendSlice([][]float32{{1, 0, 0, 0}, {0.7, 0.7, 0, 0}, {0, 0, 1, 0}})
			mustOK(t, ib.Commit(t.Context()))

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
			docID := expr.Coalesce(lID, vID).As("doc_id")
			rrf := expr.Add(
				expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(lexCTE.ColByName("lex_rank", schema.UInt64()), 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
				expr.Div(expr.Lit(schema.Float64(), 1.0), expr.Add(expr.IfNull(vecCTE.Col(vecRank), 1000).Cast(schema.Float64()), expr.Lit(schema.Float64(), 60.0))),
			).As("rrf_score")

			res := scanQ[struct {
				DocID    string  `ch:"doc_id"`
				RRFScore float64 `ch:"rrf_score"`
			}](t, drv, query.FromCTE(lexCTE).FullJoin(vecCTE, lID.EqExpr(vID)).Select(docID, rrf).OrderBy(rrf.Desc(), docID.Asc()).Limit(3))
			assert(t, len(res.Rows) == 3 && res.Rows[0].DocID == "d1" && res.Rows[0].RRFScore > res.Rows[1].RRFScore, "Hybrid RAG RRF = %+v", res.Rows)
			assert(t, !useVecIdx || scalarQ[string](t, drv, query.From(tbl).Select(tbl.DocID).OrderBy(expr.CosineDistance(tbl.VecArr, qVec).Asc()).Limit(1)) == "d1", "CosineDistance top match != d1")
		})
	})
}
