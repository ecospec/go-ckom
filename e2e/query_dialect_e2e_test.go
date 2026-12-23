//go:build e2e

package e2e_test

import (
	"slices"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func TestDialectReplacingCoalescingPrewhereSampleFinal(t *testing.T) {
	type eventsTable struct {
		schema.Table[eventsTable, schema.CapFinalizable]
		ID, Ver     schema.Col[uint64]
		Tenant, Val schema.Col[string]
		IsDeleted   schema.Col[uint8]
	}
	type eventRow struct {
		ID        uint64 `ch:"id"`
		Val       string `ch:"val"`
		Ver       uint64 `ch:"ver"`
		IsDeleted uint8  `ch:"is_deleted"`
	}
	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		tbl := schema.Define(uniqueIdent("dial_replacing"), func(t *eventsTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID, t.Tenant, t.Val = d.Col("id", schema.UInt64()), d.Col("tenant", schema.LowCardinality(schema.String())), d.Col("val", schema.String())
			t.Ver, t.IsDeleted = d.Col("ver", schema.UInt64()), d.Col("is_deleted", schema.UInt8())
			d.Engine(schema.ReplacingMergeTree(t.Ver, t.IsDeleted))
			d.OrderBy(t.ID)
			d.SampleBy(t.ID)
		})
		createTable(t, drv, tbl)

		spec, err := query.InsertInto(tbl).BatchSpec()
		ib := newInsert(t, drv, spec, err)
		wID, wTen, wVal, wVer, wDel := must(ib.Col(tbl.ID))(t), must(ib.Col(tbl.Tenant))(t), must(ib.Col(tbl.Val))(t), must(ib.Col(tbl.Ver))(t), must(ib.Col(tbl.IsDeleted))(t)
		wID.AppendSlice([]uint64{1, 1, 2, 2})
		wTen.AppendSlice([]string{"alpha", "alpha", "alpha", "alpha"})
		wVal.AppendSlice([]string{"v1", "v2_latest", "temp", "deleted"})
		wVer.AppendSlice([]uint64{1, 2, 1, 2})
		wDel.AppendSlice([]uint8{0, 0, 0, 1})
		mustOK(t, ib.Flush(t.Context()))
		for i := uint64(10); i < 60; i++ {
			wID.Append(i)
			wTen.Append("beta")
			wVal.Append("sample_row")
			wVer.Append(1)
			wDel.Append(0)
		}
		mustOK(t, ib.Commit(t.Context()))

		res := scanQ[eventRow](t, drv, query.From(tbl).Pipe(query.Final).Pipe(query.Prewhere, tbl.Tenant.Eq("alpha")).Select(tbl.ID, tbl.Val, tbl.Ver, tbl.IsDeleted).Where(tbl.IsDeleted.Eq(0)).OrderBy(tbl.ID.Asc()))
		assert(t, slices.Equal(res.Rows, []eventRow{{1, "v2_latest", 2, 0}}), "FINAL+PREWHERE = %+v", res.Rows)
		assert(t, scalarQ[uint64](t, drv, query.From(tbl).Pipe(query.Sample, 0.5).Pipe(query.Prewhere, tbl.Tenant.Eq("beta")).Select(expr.Count())) <= 50, "SAMPLE 0.5 count > 50")

		t.Run("coalescing_merge_tree", func(t *testing.T) {
			if !e2eCapabilities.CoalescingMergeTree {
				t.Skipf("CoalescingMergeTree not supported on ClickHouse %s", e2eCapabilities.Version)
			}
			type coalTable struct {
				schema.Table[coalTable, schema.CapFinalizable]
				ID    schema.Col[uint64]
				Name  schema.Col[cktype.Nullable[string]]
				Score schema.Col[cktype.Nullable[int32]]
			}
			type coalRow struct {
				ID    uint64                  `ch:"id"`
				Name  cktype.Nullable[string] `ch:"name"`
				Score cktype.Nullable[int32]  `ch:"score"`
			}
			ct := schema.Define(uniqueIdent("dial_coal"), func(t *coalTable, d *schema.Def[schema.CapFinalizable]) {
				t.ID, t.Name, t.Score = d.Col("id", schema.UInt64()), d.Col("name", schema.Nullable(schema.String())), d.Col("score", schema.Nullable(schema.Int32()))
				d.Engine(schema.CoalescingMergeTree(t.Name, t.Score))
				d.OrderBy(t.ID)
			})
			createTable(t, drv, ct)
			execQ(t, drv, query.InsertInto(ct).Row(ct.ID.Set(7), ct.Name.Set(cktype.SomeNullable("alice")), ct.Score.Set(cktype.NullValue[int32]())).Row(ct.ID.Set(7), ct.Name.Set(cktype.NullValue[string]()), ct.Score.Set(cktype.SomeNullable(int32(95)))))
			cRes := scanQ[coalRow](t, drv, query.From(ct).Pipe(query.Final).Select(ct.ID, ct.Name, ct.Score).OrderBy(ct.ID.Asc()))
			assert(t, slices.Equal(cRes.Rows, []coalRow{{7, cktype.SomeNullable("alice"), cktype.SomeNullable(int32(95))}}), "CoalescingMergeTree = %+v", cRes.Rows)
		})
	})
}

func TestDialectArrayJoinAndAsofLeftJoin(t *testing.T) {
	t.Run("array_join_before_left_join", func(t *testing.T) {
		type ordersTable struct {
			schema.Table[ordersTable, schema.CapMergeTree]
			ID   schema.Col[uint64]
			Tags schema.Col[[]string]
		}
		type metaTable struct {
			schema.Table[metaTable, schema.CapMergeTree]
			Tag, Category schema.Col[string]
		}
		type joinedRow struct {
			ID  uint64 `ch:"id"`
			Tag string `ch:"t"`
			Cat string `ch:"cat"`
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			orders := schema.Define(uniqueIdent("dial_aj_orders"), func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
				t.ID, t.Tags = d.Col("id", schema.UInt64()), d.Col("tags", schema.Array(schema.String()))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.ID)
			})
			tagMeta := schema.Define(uniqueIdent("dial_aj_meta"), func(t *metaTable, d *schema.Def[schema.CapMergeTree]) {
				t.Tag, t.Category = d.Col("tag", schema.String()), d.Col("category", schema.String())
				d.Engine(schema.MergeTree())
				d.OrderBy(t.Tag)
			})
			createTable(t, drv, orders)
			createTable(t, drv, tagMeta)
			execQ(t, drv, query.InsertInto(orders).Row(orders.ID.Set(1), orders.Tags.Set([]string{"vip", "organic"})).Row(orders.ID.Set(2), orders.Tags.Set([]string{"promo"})))
			execQ(t, drv, query.InsertInto(tagMeta).Row(tagMeta.Tag.Set("vip"), tagMeta.Category.Set("loyalty")).Row(tagMeta.Tag.Set("promo"), tagMeta.Category.Set("marketing")))

			arrItem, tagElem := query.ArrayElem(orders.Tags, "t")
			res := scanQ[joinedRow](t, drv, query.From(orders).ArrayJoin(arrItem).LeftJoin(tagMeta, tagElem.EqExpr(tagMeta.Tag)).Select(orders.ID, tagElem, expr.IfNull(tagMeta.Category, "unclassified").As("cat")).OrderBy(orders.ID.Asc(), tagElem.Asc()))
			assert(t, slices.Equal(res.Rows, []joinedRow{{1, "organic", "unclassified"}, {1, "vip", "loyalty"}, {2, "promo", "marketing"}}), "ARRAY JOIN = %+v", res.Rows)
		})
	})

	t.Run("asof_left_join_nulls_and_defaults", func(t *testing.T) {
		type tradesTable struct {
			schema.Table[tradesTable, schema.CapMergeTree]
			TradeID schema.Col[uint64]
			Symbol  schema.Col[string]
			TradeTS schema.Col[time.Time]
		}
		type quotesTable struct {
			schema.Table[quotesTable, schema.CapMergeTree]
			Symbol, Venue schema.Col[string]
			QuoteTS       schema.Col[time.Time]
			Bid           schema.Col[float64]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			trades := schema.Define(uniqueIdent("dial_trades"), func(t *tradesTable, d *schema.Def[schema.CapMergeTree]) {
				t.TradeID, t.Symbol, t.TradeTS = d.Col("trade_id", schema.UInt64()), d.Col("symbol", schema.LowCardinality(schema.String())), d.Col("trade_ts", schema.DateTime64(3, "UTC"))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.Symbol, t.TradeTS, t.TradeID)
			})
			quotes := schema.Define(uniqueIdent("dial_quotes"), func(t *quotesTable, d *schema.Def[schema.CapMergeTree]) {
				t.Symbol, t.QuoteTS, t.Bid, t.Venue = d.Col("symbol", schema.LowCardinality(schema.String())), d.Col("quote_ts", schema.DateTime64(3, "UTC")), d.Col("bid", schema.Float64()), d.Col("venue", schema.String())
				d.Engine(schema.MergeTree())
				d.OrderBy(t.Symbol, t.QuoteTS)
			})
			createTable(t, drv, trades)
			createTable(t, drv, quotes)

			base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
			execQ(t, drv, query.InsertInto(trades).Row(trades.TradeID.Set(1), trades.Symbol.Set("AAPL"), trades.TradeTS.Set(base.Add(5*time.Second))).Row(trades.TradeID.Set(2), trades.Symbol.Set("AAPL"), trades.TradeTS.Set(base.Add(15*time.Second))).Row(trades.TradeID.Set(3), trades.Symbol.Set("GOOG"), trades.TradeTS.Set(base.Add(20*time.Second))))
			execQ(t, drv, query.InsertInto(quotes).Row(quotes.Symbol.Set("AAPL"), quotes.QuoteTS.Set(base.Add(10*time.Second)), quotes.Bid.Set(150.5), quotes.Venue.Set("NASDAQ")).Row(quotes.Symbol.Set("AAPL"), quotes.QuoteTS.Set(base.Add(25*time.Second)), quotes.Bid.Set(152.0), quotes.Venue.Set("NYSE")))

			asofOn := trades.Symbol.EqExpr(quotes.Symbol).And(trades.TradeTS.GteExpr(quotes.QuoteTS))
			type nullsRow struct {
				TradeID  uint64                   `ch:"trade_id"`
				QuoteBid cktype.Nullable[float64] `ch:"quote_bid"`
				Venue    string                   `ch:"venue"`
			}
			rN := scanQ[nullsRow](t, drv, query.From(trades).AsofLeftJoin(quotes, asofOn).Select(trades.TradeID, expr.Nullable(quotes.Bid).As("quote_bid"), expr.IfNull(quotes.Venue, "NONE").As("venue")).OrderBy(trades.TradeID.Asc()))
			assert(t, slices.Equal(rN.Rows, []nullsRow{{1, cktype.NullValue[float64](), "NONE"}, {2, cktype.SomeNullable(150.5), "NASDAQ"}, {3, cktype.NullValue[float64](), "NONE"}}), "ASOF nulls = %+v", rN.Rows)
			type defRow struct {
				TradeID uint64  `ch:"trade_id"`
				Bid     float64 `ch:"bid"`
				Venue   string  `ch:"venue"`
			}
			rD := scanQ[defRow](t, drv, query.From(trades).AsofLeftJoin(quotes, asofOn).JoinUseDefaults().Select(trades.TradeID, quotes.Bid, quotes.Venue).OrderBy(trades.TradeID.Asc()))
			assert(t, slices.Equal(rD.Rows, []defRow{{1, 0, ""}, {2, 150.5, "NASDAQ"}, {3, 0, ""}}), "ASOF defaults = %+v", rD.Rows)
		})
	})
}

func TestDialectRollupTotalsLimitByFillAndWindow(t *testing.T) {
	t.Run("rollup_grouping_and_totals", func(t *testing.T) {
		type salesTable struct {
			schema.Table[salesTable, schema.CapMergeTree]
			Tenant, Region, Env schema.Col[string]
			Amount              schema.Col[int64]
		}
		type rollupRow struct {
			Tenant   string `ch:"tenant"`
			Region   string `ch:"region"`
			Env      string `ch:"env"`
			GrpMask  uint64 `ch:"grp_mask"`
			TotalAmt int64  `ch:"total_amt"`
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			sales := schema.Define(uniqueIdent("dial_sales"), func(t *salesTable, d *schema.Def[schema.CapMergeTree]) {
				t.Tenant, t.Region, t.Env, t.Amount = d.Col("tenant", schema.String()), d.Col("region", schema.String()), d.Col("env", schema.String()), d.Col("amount", schema.Int64())
				d.Engine(schema.MergeTree())
				d.OrderBy(t.Tenant, t.Region, t.Env)
			})
			createTable(t, drv, sales)
			execQ(t, drv, query.InsertInto(sales).Row(sales.Tenant.Set("acme"), sales.Region.Set("us"), sales.Env.Set("prod"), sales.Amount.Set(40)).Row(sales.Tenant.Set("acme"), sales.Region.Set("us"), sales.Env.Set("dev"), sales.Amount.Set(10)).Row(sales.Tenant.Set("acme"), sales.Region.Set("eu"), sales.Env.Set("prod"), sales.Amount.Set(25)).Row(sales.Tenant.Set("beta"), sales.Region.Set("us"), sales.Env.Set("prod"), sales.Amount.Set(25)))

			rollupQ := query.From(sales).Select(sales.Tenant, sales.Region, sales.Env, expr.Grouping(sales.Region, sales.Env).As("grp_mask"), expr.Sum(sales.Amount).As("total_amt")).
				GroupBy(sales.Tenant, query.Rollup(sales.Region, sales.Env))
			rRes := scanQ[rollupRow](t, drv, rollupQ.OrderBy(sales.Tenant.Asc(), expr.Grouping(sales.Region, sales.Env).Asc(), sales.Region.Asc(), sales.Env.Asc()))
			assert(t, len(rRes.Rows) == 9 && slices.Contains(rRes.Rows, rollupRow{"acme", "us", "", 1, 50}) && slices.Contains(rRes.Rows, rollupRow{"acme", "", "", 3, 75}), "ROLLUP = %+v", rRes.Rows)
			tRes := scanQ[struct {
				Tenant   string `ch:"tenant"`
				Region   string `ch:"region"`
				TotalAmt int64  `ch:"total_amt"`
			}](t, drv, query.From(sales).Select(sales.Tenant, sales.Region, expr.Sum(sales.Amount).As("total_amt")).GroupBy(sales.Tenant, sales.Region).WithTotals().OrderBy(sales.Tenant.Asc(), sales.Region.Asc()))
			assert(t, len(tRes.Rows) == 3 && len(tRes.Totals) == 1 && tRes.Totals[0].TotalAmt == 100, "WITH TOTALS = (%+v, %+v)", tRes.Rows, tRes.Totals)
			if rtRes, err := ckexec.ScanStructs[rollupRow](t.Context(), drv, rollupQ.WithTotals()); err != nil {
				ce, ok := ckexec.AsClickHouseError(err)
				assert(t, ok && (ce.ClickHouseCode == 48 || ce.ClickHouseCode == 36), "ROLLUP+TOTALS: %v", err)
			} else {
				assert(t, len(rtRes.Totals) == 1, "ROLLUP+TOTALS totals = %+v", rtRes.Totals)
			}
		})
	})

	t.Run("limit_by_fill_interpolate_range_qualify", func(t *testing.T) {
		type metricTable struct {
			schema.Table[metricTable, schema.CapMergeTree]
			Group          schema.Col[string]
			TS             schema.Col[time.Time]
			Temp, Pressure schema.Col[float64]
		}
		type fillRow struct {
			Bucket   time.Time `ch:"bucket"`
			Temp     float64   `ch:"temp"`
			Pressure float64   `ch:"pressure"`
		}
		type limRow struct {
			Group string  `ch:"grp"`
			Temp  float64 `ch:"temp"`
		}
		type winRow struct {
			Group string  `ch:"grp"`
			Temp  float64 `ch:"temp"`
			MAvg  float64 `ch:"mavg"`
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			tbl := schema.Define(uniqueIdent("dial_ts"), func(t *metricTable, d *schema.Def[schema.CapMergeTree]) {
				t.Group, t.TS, t.Temp, t.Pressure = d.Col("grp", schema.String()), d.Col("ts", schema.DateTime("UTC")), d.Col("temp", schema.Float64()), d.Col("pressure", schema.Float64())
				d.Engine(schema.MergeTree())
				d.OrderBy(t.Group, t.TS)
			})
			createTable(t, drv, tbl)
			origin := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
			execQ(t, drv, query.InsertInto(tbl).Row(tbl.Group.Set("g1"), tbl.TS.Set(origin), tbl.Temp.Set(20.0), tbl.Pressure.Set(100.0)).Row(tbl.Group.Set("g1"), tbl.TS.Set(origin.Add(10*time.Minute)), tbl.Temp.Set(30.0), tbl.Pressure.Set(102.0)).Row(tbl.Group.Set("g1"), tbl.TS.Set(origin.Add(20*time.Minute)), tbl.Temp.Set(50.0), tbl.Pressure.Set(104.0)).Row(tbl.Group.Set("g2"), tbl.TS.Set(origin), tbl.Temp.Set(15.0), tbl.Pressure.Set(99.0)).Row(tbl.Group.Set("g2"), tbl.TS.Set(origin.Add(2*time.Minute)), tbl.Temp.Set(45.0), tbl.Pressure.Set(101.0)))

			assert(t, len(scanQ[limRow](t, drv, query.From(tbl).Select(tbl.Group, tbl.Temp).OrderBy(tbl.Group.Asc(), tbl.Temp.Desc()).LimitBy(2, tbl.Group)).Rows) == 4, "LIMIT 2 BY grp != 4")
			sec := scanQ[limRow](t, drv, query.From(tbl).Select(tbl.Group, tbl.Temp).OrderBy(tbl.Group.Asc(), tbl.Temp.Desc()).LimitByOffset(1, 1, tbl.Group))
			assert(t, slices.Equal(sec.Rows, []limRow{{"g1", 30.0}, {"g2", 15.0}}), "LIMIT BY OFFSET = %+v", sec.Rows)
			bucket := expr.ToStartOfInterval(tbl.TS, cktype.MustNewInterval(5, cktype.Minute), expr.Origin(expr.Param(schema.DateTime("UTC"), origin))).As("bucket")
			tempAvg, pressAvg := expr.Avg(tbl.Temp).As("temp"), expr.Avg(tbl.Pressure).As("pressure")
			baseQ := query.From(tbl).Select(bucket, tempAvg, pressAvg).Where(tbl.Group.Eq("g1"), tbl.TS.Lte(origin.Add(10*time.Minute))).GroupBy(bucket)
			f1 := scanQ[fillRow](t, drv, baseQ.OrderBy(bucket.Asc().WithFill(expr.FillFrom(expr.Param(schema.DateTime("UTC"), origin)), expr.FillTo(expr.Param(schema.DateTime("UTC"), origin.Add(15*time.Minute))), expr.FillStep(expr.Interval(5, cktype.Minute)))).Interpolate(query.Carry(tempAvg), query.InterpolateAs(pressAvg, expr.Lit(schema.Float64(), 101.5))))
			assert(t, len(f1.Rows) == 3 && f1.Rows[1].Temp == 20.0 && f1.Rows[1].Pressure == 101.5, "WITH FILL = %+v", f1.Rows)
			f2 := scanQ[fillRow](t, drv, baseQ.OrderBy(bucket.Asc().WithFill(expr.FillStep(expr.Interval(5, cktype.Minute)), expr.FillStaleness(expr.Interval(15, cktype.Minute)))).Interpolate(query.Carry(tempAvg), query.InterpolateAs(pressAvg, expr.Lit(schema.Float64(), 101.5))))
			assert(t, len(f2.Rows) == 5 && f2.Rows[1].Temp == 20.0 && f2.Rows[4].Temp == 30.0, "WITH FILL STALENESS = %+v", f2.Rows)
			win5m := expr.WindowDef().PartitionBy(tbl.Group).OrderBy(tbl.TS.Asc()).RangeBetween(expr.Preceding(300), expr.CurrentRow())
			mavg := expr.Avg(tbl.Temp).OverNamed("w5m").As("mavg")
			wRes := scanQ[winRow](t, drv, query.From(tbl).Select(tbl.Group, tbl.Temp, mavg).Window("w5m", win5m).Qualify(mavg.Gt(29.0)).OrderBy(tbl.Group.Asc(), tbl.TS.Asc()))
			assert(t, slices.Equal(wRes.Rows, []winRow{{"g1", 30.0, 30.0}, {"g1", 50.0, 50.0}, {"g2", 45.0, 30.0}}), "RANGE+QUALIFY = %+v", wRes.Rows)
		})
	})
}

func TestDialectCTEFunnelKeysetAndJSON(t *testing.T) {
	t.Run("cte_scalar_recursive_self_join", func(t *testing.T) {
		type spansTable struct {
			schema.Table[spansTable, schema.CapMergeTree]
			SpanID, ParentID schema.Col[string]
			DurMS            schema.Col[uint32]
			CreatedAt        schema.Col[time.Time]
		}
		type spanTreeCTE struct {
			query.RecursiveTable
			SpanID, ParentID expr.Expr[string]
			Depth            expr.Expr[uint32]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			spans := schema.Define(uniqueIdent("dial_spans"), func(t *spansTable, d *schema.Def[schema.CapMergeTree]) {
				t.SpanID, t.ParentID, t.DurMS, t.CreatedAt = d.Col("span_id", schema.String()), d.Col("parent_id", schema.String()), d.Col("dur_ms", schema.UInt32()), d.Col("created_at", schema.DateTime("UTC"))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.SpanID)
			})
			createTable(t, drv, spans)
			now := time.Now().UTC().Truncate(time.Second)
			execQ(t, drv, query.InsertInto(spans).Row(spans.SpanID.Set("s1"), spans.ParentID.Set(""), spans.DurMS.Set(120), spans.CreatedAt.Set(now.Add(-5*time.Minute))).Row(spans.SpanID.Set("s2"), spans.ParentID.Set("s1"), spans.DurMS.Set(80), spans.CreatedAt.Set(now.Add(-4*time.Minute))).Row(spans.SpanID.Set("s3"), spans.ParentID.Set("s2"), spans.DurMS.Set(25), spans.CreatedAt.Set(now.Add(-3*time.Minute))).Row(spans.SpanID.Set("s_old"), spans.ParentID.Set(""), spans.DurMS.Set(10), spans.CreatedAt.Set(now.Add(-3*time.Hour))))

			roots := query.CTE("roots", query.From(spans).Select(spans.SpanID, spans.DurMS).Where(spans.ParentID.Eq("")))
			rRes := scanQ[struct {
				SpanID string `ch:"span_id"`
				DurMS  uint32 `ch:"dur_ms"`
			}](t, drv, query.FromCTE(roots).Select(roots.Col(spans.SpanID), roots.Col(spans.DurMS)).OrderBy(roots.Col(spans.SpanID).Asc()))
			assert(t, len(rRes.Rows) == 2 && rRes.Rows[0].SpanID == "s1", "TableCTE = %+v", rRes.Rows)
			cutoff := query.ScalarCTE("cutoff", expr.SubInterval(expr.Now("UTC"), cktype.MustNewInterval(1, cktype.Hour)))
			parent, child := spans.As("parent"), spans.As("child")
			type edgeRow struct {
				ParentSpan string `ch:"parent_span"`
				ChildSpan  string `ch:"child_span"`
			}
			eRes := scanQ[edgeRow](t, drv, query.From(parent).LeftJoin(child, parent.SpanID.EqExpr(child.ParentID)).Select(parent.SpanID.As("parent_span"), expr.IfNull(child.SpanID, "leaf").As("child_span")).Where(parent.CreatedAt.GteExpr(cutoff)).OrderBy(parent.SpanID.Asc()))
			assert(t, slices.Equal(eRes.Rows, []edgeRow{{"s1", "s2"}, {"s2", "s3"}, {"s3", "leaf"}}), "ScalarCTE = %+v", eRes.Rows)
			tree := query.RecursiveCTE("span_tree", func(t *spanTreeCTE, d *query.RecursiveDef) {
				t.SpanID, t.ParentID, t.Depth = d.Col("span_id", schema.String()), d.Col("parent_id", schema.String()), d.Col("depth", schema.UInt32())
			}, func(t spanTreeCTE) query.AnyQuery {
				base := query.From(spans).Select(spans.SpanID, spans.ParentID, expr.Lit(schema.UInt32(), 0).Cast(schema.UInt32()).As("depth")).Where(spans.ParentID.Eq(""), spans.CreatedAt.Gte(now.Add(-time.Hour)))
				step := query.From(spans).InnerJoin(t, spans.ParentID.EqExpr(t.SpanID)).Select(spans.SpanID, spans.ParentID, expr.Add(t.Depth, expr.Lit(schema.UInt32(), 1)).Cast(schema.UInt32()).As("depth"))
				return base.UnionAll(step)
			})
			type wfRow struct {
				SpanID string `ch:"span_id"`
				Depth  uint32 `ch:"depth"`
			}
			wf := scanQ[wfRow](t, drv, query.FromCTE(tree).Select(tree.SpanID, tree.Depth).OrderBy(tree.Depth.Asc(), tree.SpanID.Asc()))
			assert(t, slices.Equal(wf.Rows, []wfRow{{"s1", 0}, {"s2", 1}, {"s3", 2}}), "RecursiveCTE = %+v", wf.Rows)
		})
	})

	t.Run("array_sort_window_funnel_keyset", func(t *testing.T) {
		type streamTable struct {
			schema.Table[streamTable, schema.CapMergeTree]
			UserID     schema.Col[uint64]
			TS         schema.Col[time.Time]
			Event      schema.Col[string]
			Events     schema.Col[[]string]
			Timestamps schema.Col[[]time.Time]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			tbl := schema.Define(uniqueIdent("dial_funnel"), func(t *streamTable, d *schema.Def[schema.CapMergeTree]) {
				t.UserID, t.TS, t.Event = d.Col("user_id", schema.UInt64()), d.Col("ts", schema.DateTime64(3, "UTC")), d.Col("event", schema.String())
				t.Events, t.Timestamps = d.Col("events", schema.Array(schema.String())), d.Col("timestamps", schema.Array(schema.DateTime64(3, "UTC")))
				d.Engine(schema.MergeTree())
				d.OrderBy(t.UserID, t.TS)
			})
			createTable(t, drv, tbl)
			t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
			execQ(t, drv, query.InsertInto(tbl).Row(tbl.UserID.Set(1), tbl.TS.Set(t0), tbl.Event.Set("view"), tbl.Events.Set([]string{"buy", "view", "cart"}), tbl.Timestamps.Set([]time.Time{t0.Add(30 * time.Second), t0, t0.Add(10 * time.Second)})).Row(tbl.UserID.Set(1), tbl.TS.Set(t0.Add(10*time.Second)), tbl.Event.Set("cart"), tbl.Events.Set([]string{"view"}), tbl.Timestamps.Set([]time.Time{t0})).Row(tbl.UserID.Set(1), tbl.TS.Set(t0.Add(30*time.Second)), tbl.Event.Set("buy"), tbl.Events.Set([]string{"cart"}), tbl.Timestamps.Set([]time.Time{t0})).Row(tbl.UserID.Set(2), tbl.TS.Set(t0), tbl.Event.Set("view"), tbl.Events.Set([]string{"view"}), tbl.Timestamps.Set([]time.Time{t0})).Row(tbl.UserID.Set(2), tbl.TS.Set(t0.Add(10*time.Second)), tbl.Event.Set("buy"), tbl.Events.Set([]string{"buy"}), tbl.Timestamps.Set([]time.Time{t0})))

			ep, tp := expr.LambdaParam("e", schema.String()), expr.LambdaParam("t", schema.DateTime64(3, "UTC"))
			sRes := scanQ[struct {
				OrderedEvents []string `ch:"ordered_events"`
			}](t, drv, query.From(tbl).Select(expr.ArraySort(expr.Lambda2(ep, tp, tp), tbl.Events, tbl.Timestamps).As("ordered_events")).Where(tbl.UserID.Eq(1), tbl.Event.Eq("view")))
			assert(t, len(sRes.Rows) == 1 && slices.Equal(sRes.Rows[0].OrderedEvents, []string{"view", "cart", "buy"}), "ArraySort = %+v", sRes.Rows)
			funnel := expr.WindowFunnel(3600, expr.ToDateTime(tbl.TS, "UTC"), tbl.Event.Eq("view"), tbl.Event.Eq("cart"), tbl.Event.Eq("buy")).Modes(expr.FunnelStrictOrder, expr.FunnelStrictDeduplication).As("step")
			type funnelRow struct {
				UserID uint64 `ch:"user_id"`
				Step   uint64 `ch:"step"`
			}
			fRes := scanQ[funnelRow](t, drv, query.From(tbl).Select(tbl.UserID, funnel).GroupBy(tbl.UserID).OrderBy(tbl.UserID.Asc()))
			assert(t, slices.Equal(fRes.Rows, []funnelRow{{1, 3}, {2, 1}}), "WindowFunnel = %+v", fRes.Rows)
			type pageRow struct {
				UserID uint64    `ch:"user_id"`
				TS     time.Time `ch:"ts"`
				Event  string    `ch:"event"`
			}
			p1 := scanQ[pageRow](t, drv, query.From(tbl).Select(tbl.UserID, tbl.TS, tbl.Event).OrderBy(tbl.TS.Desc(), tbl.UserID.Desc()).Limit(2))
			last := p1.Rows[len(p1.Rows)-1]
			p2 := scanQ[pageRow](t, drv, query.From(tbl).Select(tbl.UserID, tbl.TS, tbl.Event).Where(expr.KeysetLt2(tbl.TS, last.TS, tbl.UserID, last.UserID)).OrderBy(tbl.TS.Desc(), tbl.UserID.Desc()).Limit(5))
			assert(t, len(p1.Rows) == 2 && len(p2.Rows) == 3, "keyset p1=%d p2=%d", len(p1.Rows), len(p2.Rows))
		})
	})

	t.Run("json_otel_map_and_quantiles", func(t *testing.T) {
		if !e2eCapabilities.JSON {
			t.Skipf("native JSON type not enabled on ClickHouse %s", e2eCapabilities.Version)
		}
		type telemetryTable struct {
			schema.Table[telemetryTable, schema.CapMergeTree]
			ID        schema.Col[uint64]
			Service   schema.Col[string]
			Attrs     schema.Col[map[string]string]
			Payload   schema.Col[cktype.JSONDoc]
			LatencyMS schema.Col[float64]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			tbl := schema.Define(uniqueIdent("dial_otel_json"), func(t *telemetryTable, d *schema.Def[schema.CapMergeTree]) {
				t.ID, t.Service = d.Col("id", schema.UInt64()), d.Col("service", schema.String())
				t.Attrs, t.Payload, t.LatencyMS = d.Col("attrs", schema.Map(schema.String(), schema.String())), d.Col("payload", schema.JSON("max_dynamic_paths=256")), d.Col("latency_ms", schema.Float64())
				d.Engine(schema.MergeTree())
				d.OrderBy(t.ID)
			})
			createTable(t, drv, tbl)
			spec, err := query.InsertInto(tbl).BatchSpec()
			ib := newInsert(t, drv, spec, err)
			must(ib.Col(tbl.ID))(t).AppendSlice([]uint64{1, 2, 3})
			must(ib.Col(tbl.Service))(t).AppendSlice([]string{"api", "api", "api"})
			must(ib.Col(tbl.Attrs))(t).AppendSlice([]map[string]string{{"env": "prod", "region": "us"}, {"env": "prod"}, {"region": "eu"}})
			must(ib.Col(tbl.Payload))(t).AppendSlice([]cktype.JSONDoc{
				cktype.MustParseJSONDoc([]byte(`{"attributes":{"http.response.status_code":200},"span":"root"}`)),
				cktype.MustParseJSONDoc([]byte(`{"attributes":{"http.response.status_code":503},"span":"db"}`)),
				cktype.MustParseJSONDoc([]byte(`{"attributes":{"method":"POST"}}`)),
			})
			must(ib.Col(tbl.LatencyMS))(t).AppendSlice([]float64{10.0, 50.0, 90.0})
			mustOK(t, ib.Commit(t.Context()))

			type pathRow struct {
				ID         uint64                 `ch:"id"`
				HTTPStatus cktype.Nullable[int64] `ch:"http_status"`
				Env        string                 `ch:"env"`
				HasEnv     bool                   `ch:"has_env"`
			}
			pRes := scanQ[pathRow](t, drv, query.From(tbl).Select(tbl.ID, expr.JSONPath(tbl.Payload, schema.Int64(), "attributes", "http.response.status_code").As("http_status"), expr.MapAt(tbl.Attrs, "env").As("env"), expr.MapContains(tbl.Attrs, "env").As("has_env")).OrderBy(tbl.ID.Asc()))
			assert(t, slices.Equal(pRes.Rows, []pathRow{{1, cktype.SomeNullable(int64(200)), "prod", true}, {2, cktype.SomeNullable(int64(503)), "prod", true}, {3, cktype.NullValue[int64](), "", false}}), "JSONPath+Map = %+v", pRes.Rows)
			qRes := scanQ[struct {
				Service   string    `ch:"service"`
				Quantiles []float64 `ch:"qs"`
			}](t, drv, query.From(tbl).Select(tbl.Service, expr.QuantilesTDigest([]float64{0.5, 0.95}, tbl.LatencyMS).As("qs")).GroupBy(tbl.Service))
			assert(t, len(qRes.Rows) == 1 && len(qRes.Rows[0].Quantiles) == 2 && qRes.Rows[0].Quantiles[0] >= 40.0 && qRes.Rows[0].Quantiles[0] <= 60.0, "QuantilesTDigest = %+v", qRes.Rows)
		})
	})
}
