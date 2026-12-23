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
		ID        schema.Col[uint64]
		Tenant    schema.Col[string]
		Val       schema.Col[string]
		Ver       schema.Col[uint64]
		IsDeleted schema.Col[uint8]
	}
	type eventRow struct {
		ID        uint64 `ch:"id"`
		Val       string `ch:"val"`
		Ver       uint64 `ch:"ver"`
		IsDeleted uint8  `ch:"is_deleted"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("dial_replacing"), func(t *eventsTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Tenant = d.Col("tenant", schema.LowCardinality(schema.String()))
			t.Val = d.Col("val", schema.String())
			t.Ver = d.Col("ver", schema.UInt64())
			t.IsDeleted = d.Col("is_deleted", schema.UInt8())
			d.Engine(schema.ReplacingMergeTree(t.Ver, t.IsDeleted))
			d.OrderBy(t.ID)
			d.SampleBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		ibSpec, err := query.InsertInto(tbl).BatchSpec()
		if err != nil {
			t.Fatalf("BatchSpec: %v", err)
		}
		ib, err := ckexec.NewInsertBlock(ctx, drv, ibSpec)
		if err != nil {
			t.Fatalf("NewInsertBlock: %v", err)
		}
		defer func() { _ = ib.Close() }()

		wID, _ := ib.Col(tbl.ID)
		wTen, _ := ib.Col(tbl.Tenant)
		wVal, _ := ib.Col(tbl.Val)
		wVer, _ := ib.Col(tbl.Ver)
		wDel, _ := ib.Col(tbl.IsDeleted)

		wID.AppendSlice([]uint64{1, 1, 2, 2})
		wTen.AppendSlice([]string{"alpha", "alpha", "alpha", "alpha"})
		wVal.AppendSlice([]string{"v1", "v2_latest", "temp", "deleted"})
		wVer.AppendSlice([]uint64{1, 2, 1, 2})
		wDel.AppendSlice([]uint8{0, 0, 0, 1})
		if err := ib.Flush(ctx); err != nil {
			t.Fatalf("Flush replacing rows: %v", err)
		}
		for i := uint64(10); i < 60; i++ {
			wID.Append(i)
			wTen.Append("beta")
			wVal.Append("sample_row")
			wVer.Append(1)
			wDel.Append(0)
		}
		if err := ib.Commit(ctx); err != nil {
			t.Fatalf("Commit replacing rows: %v", err)
		}

		res, err := ckexec.ScanStructs[eventRow](ctx, drv,
			query.From(tbl).
				Pipe(query.Final).
				Pipe(query.Prewhere, tbl.Tenant.Eq("alpha")).
				Select(tbl.ID, tbl.Val, tbl.Ver, tbl.IsDeleted).
				Where(tbl.IsDeleted.Eq(0)).
				OrderBy(tbl.ID.Asc()),
		)
		if err != nil || len(res.Rows) != 1 || res.Rows[0] != (eventRow{ID: 1, Val: "v2_latest", Ver: 2, IsDeleted: 0}) {
			t.Fatalf("Replacing FINAL+PREWHERE = (%+v, %v), want single winning row id=1", res.Rows, err)
		}

		sampleCnt, err := ckexec.Scalar[uint64](ctx, drv,
			query.From(tbl).
				Pipe(query.Sample, 0.5).
				Pipe(query.Prewhere, tbl.Tenant.Eq("beta")).
				Select(expr.Count()),
		)
		if err != nil || sampleCnt > 50 {
			t.Fatalf("SAMPLE 0.5 PREWHERE count = (%d, %v), want <= 50", sampleCnt, err)
		}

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
				t.ID = d.Col("id", schema.UInt64())
				t.Name = d.Col("name", schema.Nullable(schema.String()))
				t.Score = d.Col("score", schema.Nullable(schema.Int32()))
				d.Engine(schema.CoalescingMergeTree(t.Name, t.Score))
				d.OrderBy(t.ID)
			})
			createManagedTable(t, ctx, drv, ct)

			p1, err := query.InsertInto(ct).
				Row(ct.ID.Set(7), ct.Name.Set(cktype.SomeNullable("alice")), ct.Score.Set(cktype.NullValue[int32]())).
				Row(ct.ID.Set(7), ct.Name.Set(cktype.NullValue[string]()), ct.Score.Set(cktype.SomeNullable(int32(95)))).
				ToSQL(query.WithTarget(drv.CompileTarget()))
			if err != nil {
				t.Fatalf("compile coalescing insert: %v", err)
			}
			if _, err := ckexec.Run(ctx, drv, p1); err != nil {
				t.Fatalf("insert coalescing rows: %v", err)
			}

			cRes, err := ckexec.ScanStructs[coalRow](ctx, drv,
				query.From(ct).
					Pipe(query.Final).
					Select(ct.ID, ct.Name, ct.Score).
					OrderBy(ct.ID.Asc()),
			)
			if err != nil || len(cRes.Rows) != 1 || cRes.Rows[0].ID != 7 ||
				!cRes.Rows[0].Name.Valid || cRes.Rows[0].Name.Val != "alice" ||
				!cRes.Rows[0].Score.Valid || cRes.Rows[0].Score.Val != 95 {
				t.Fatalf("CoalescingMergeTree FINAL = (%+v, %v), want (7, alice, 95)", cRes.Rows, err)
			}
		})
	})
}

func TestDialectArrayJoinBeforeLeftJoin(t *testing.T) {
	type ordersTable struct {
		schema.Table[ordersTable, schema.CapMergeTree]
		ID   schema.Col[uint64]
		Tags schema.Col[[]string]
	}
	type tagMetaTable struct {
		schema.Table[tagMetaTable, schema.CapMergeTree]
		Tag      schema.Col[string]
		Category schema.Col[string]
	}
	type joinedRow struct {
		ID  uint64 `ch:"id"`
		Tag string `ch:"t"`
		Cat string `ch:"cat"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		orders := schema.Define(uniqueIdent("dial_aj_orders"), func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Tags = d.Col("tags", schema.Array(schema.String()))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		tagMeta := schema.Define(uniqueIdent("dial_aj_meta"), func(t *tagMetaTable, d *schema.Def[schema.CapMergeTree]) {
			t.Tag = d.Col("tag", schema.String())
			t.Category = d.Col("category", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Tag)
		})
		createManagedTable(t, ctx, drv, orders)
		createManagedTable(t, ctx, drv, tagMeta)

		insOrders, err := query.InsertInto(orders).
			Row(orders.ID.Set(1), orders.Tags.Set([]string{"vip", "organic"})).
			Row(orders.ID.Set(2), orders.Tags.Set([]string{"promo"})).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, insOrders); err != nil {
			t.Fatal(err)
		}

		insMeta, err := query.InsertInto(tagMeta).
			Row(tagMeta.Tag.Set("vip"), tagMeta.Category.Set("loyalty")).
			Row(tagMeta.Tag.Set("promo"), tagMeta.Category.Set("marketing")).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, insMeta); err != nil {
			t.Fatal(err)
		}

		arrItem, tagElem := query.ArrayElem(orders.Tags, "t")
		q := query.From(orders).
			ArrayJoin(arrItem).
			LeftJoin(tagMeta, tagElem.EqExpr(tagMeta.Tag)).
			Select(orders.ID, tagElem, expr.IfNull(tagMeta.Category, "unclassified").As("cat")).
			OrderBy(orders.ID.Asc(), tagElem.Asc())

		res, err := ckexec.ScanStructs[joinedRow](ctx, drv, q)
		want := []joinedRow{
			{ID: 1, Tag: "organic", Cat: "unclassified"},
			{ID: 1, Tag: "vip", Cat: "loyalty"},
			{ID: 2, Tag: "promo", Cat: "marketing"},
		}
		if err != nil || !slices.Equal(res.Rows, want) {
			t.Fatalf("ARRAY JOIN before LEFT JOIN = (%+v, %v), want %+v", res.Rows, err, want)
		}
	})
}

func TestDialectAsofLeftJoinNullsAndDefaults(t *testing.T) {
	type tradesTable struct {
		schema.Table[tradesTable, schema.CapMergeTree]
		TradeID schema.Col[uint64]
		Symbol  schema.Col[string]
		TradeTS schema.Col[time.Time]
	}
	type quotesTable struct {
		schema.Table[quotesTable, schema.CapMergeTree]
		Symbol  schema.Col[string]
		QuoteTS schema.Col[time.Time]
		Bid     schema.Col[float64]
		Venue   schema.Col[string]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		trades := schema.Define(uniqueIdent("dial_trades"), func(t *tradesTable, d *schema.Def[schema.CapMergeTree]) {
			t.TradeID = d.Col("trade_id", schema.UInt64())
			t.Symbol = d.Col("symbol", schema.LowCardinality(schema.String()))
			t.TradeTS = d.Col("trade_ts", schema.DateTime64(3, "UTC"))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Symbol, t.TradeTS, t.TradeID)
		})
		quotes := schema.Define(uniqueIdent("dial_quotes"), func(t *quotesTable, d *schema.Def[schema.CapMergeTree]) {
			t.Symbol = d.Col("symbol", schema.LowCardinality(schema.String()))
			t.QuoteTS = d.Col("quote_ts", schema.DateTime64(3, "UTC"))
			t.Bid = d.Col("bid", schema.Float64())
			t.Venue = d.Col("venue", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Symbol, t.QuoteTS)
		})
		createManagedTable(t, ctx, drv, trades)
		createManagedTable(t, ctx, drv, quotes)

		base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		insTrades, err := query.InsertInto(trades).
			Row(trades.TradeID.Set(1), trades.Symbol.Set("AAPL"), trades.TradeTS.Set(base.Add(5*time.Second))).
			Row(trades.TradeID.Set(2), trades.Symbol.Set("AAPL"), trades.TradeTS.Set(base.Add(15*time.Second))).
			Row(trades.TradeID.Set(3), trades.Symbol.Set("GOOG"), trades.TradeTS.Set(base.Add(20*time.Second))).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, insTrades); err != nil {
			t.Fatal(err)
		}

		insQuotes, err := query.InsertInto(quotes).
			Row(quotes.Symbol.Set("AAPL"), quotes.QuoteTS.Set(base.Add(10*time.Second)), quotes.Bid.Set(150.5), quotes.Venue.Set("NASDAQ")).
			Row(quotes.Symbol.Set("AAPL"), quotes.QuoteTS.Set(base.Add(25*time.Second)), quotes.Bid.Set(152.0), quotes.Venue.Set("NYSE")).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, insQuotes); err != nil {
			t.Fatal(err)
		}

		asofOn := trades.Symbol.EqExpr(quotes.Symbol).And(trades.TradeTS.GteExpr(quotes.QuoteTS))

		type nullsRow struct {
			TradeID  uint64                   `ch:"trade_id"`
			QuoteBid cktype.Nullable[float64] `ch:"quote_bid"`
			Venue    string                   `ch:"venue"`
		}
		resNulls, err := ckexec.ScanStructs[nullsRow](ctx, drv,
			query.From(trades).
				AsofLeftJoin(quotes, asofOn).
				Select(
					trades.TradeID,
					expr.Nullable(quotes.Bid).As("quote_bid"),
					expr.IfNull(quotes.Venue, "NONE").As("venue"),
				).
				OrderBy(trades.TradeID.Asc()),
		)
		wantNulls := []nullsRow{
			{TradeID: 1, QuoteBid: cktype.NullValue[float64](), Venue: "NONE"},
			{TradeID: 2, QuoteBid: cktype.SomeNullable(150.5), Venue: "NASDAQ"},
			{TradeID: 3, QuoteBid: cktype.NullValue[float64](), Venue: "NONE"},
		}
		if err != nil || !slices.Equal(resNulls.Rows, wantNulls) {
			t.Fatalf("ASOF LEFT JOIN (join_use_nulls=1) = (%+v, %v), want %+v", resNulls.Rows, err, wantNulls)
		}

		type defaultsRow struct {
			TradeID uint64  `ch:"trade_id"`
			Bid     float64 `ch:"bid"`
			Venue   string  `ch:"venue"`
		}
		resDefaults, err := ckexec.ScanStructs[defaultsRow](ctx, drv,
			query.From(trades).
				AsofLeftJoin(quotes, asofOn).
				JoinUseDefaults().
				Select(trades.TradeID, quotes.Bid, quotes.Venue).
				OrderBy(trades.TradeID.Asc()),
		)
		wantDefaults := []defaultsRow{
			{TradeID: 1, Bid: 0, Venue: ""},
			{TradeID: 2, Bid: 150.5, Venue: "NASDAQ"},
			{TradeID: 3, Bid: 0, Venue: ""},
		}
		if err != nil || !slices.Equal(resDefaults.Rows, wantDefaults) {
			t.Fatalf("ASOF LEFT JOIN .JoinUseDefaults() = (%+v, %v), want %+v", resDefaults.Rows, err, wantDefaults)
		}
	})
}

func TestDialectGroupByRollupGroupingAndTotals(t *testing.T) {
	type salesTable struct {
		schema.Table[salesTable, schema.CapMergeTree]
		Tenant schema.Col[string]
		Region schema.Col[string]
		Env    schema.Col[string]
		Amount schema.Col[int64]
	}
	type rollupRow struct {
		Tenant   string `ch:"tenant"`
		Region   string `ch:"region"`
		Env      string `ch:"env"`
		GrpMask  uint64 `ch:"grp_mask"`
		TotalAmt int64  `ch:"total_amt"`
	}
	type totalsRow struct {
		Tenant   string `ch:"tenant"`
		Region   string `ch:"region"`
		TotalAmt int64  `ch:"total_amt"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		sales := schema.Define(uniqueIdent("dial_sales"), func(t *salesTable, d *schema.Def[schema.CapMergeTree]) {
			t.Tenant = d.Col("tenant", schema.String())
			t.Region = d.Col("region", schema.String())
			t.Env = d.Col("env", schema.String())
			t.Amount = d.Col("amount", schema.Int64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Tenant, t.Region, t.Env)
		})
		createManagedTable(t, ctx, drv, sales)

		ins, err := query.InsertInto(sales).
			Row(sales.Tenant.Set("acme"), sales.Region.Set("us"), sales.Env.Set("prod"), sales.Amount.Set(40)).
			Row(sales.Tenant.Set("acme"), sales.Region.Set("us"), sales.Env.Set("dev"), sales.Amount.Set(10)).
			Row(sales.Tenant.Set("acme"), sales.Region.Set("eu"), sales.Env.Set("prod"), sales.Amount.Set(25)).
			Row(sales.Tenant.Set("beta"), sales.Region.Set("us"), sales.Env.Set("prod"), sales.Amount.Set(25)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// Partial ROLLUP(a, b) with expr.Grouping.
		rRes, err := ckexec.ScanStructs[rollupRow](ctx, drv,
			query.From(sales).
				Select(
					sales.Tenant,
					sales.Region,
					sales.Env,
					expr.Grouping(sales.Region, sales.Env).As("grp_mask"),
					expr.Sum(sales.Amount).As("total_amt"),
				).
				GroupBy(sales.Tenant, query.Rollup(sales.Region, sales.Env)).
				OrderBy(sales.Tenant.Asc(), expr.Grouping(sales.Region, sales.Env).Asc(), sales.Region.Asc(), sales.Env.Asc()),
		)
		if err != nil {
			t.Fatalf("ROLLUP query failed: %v", err)
		}
		// acme: 3 details (mask=0), 2 regions (mask=1), 1 tenant-all (mask=3) = 6
		// beta: 1 detail (mask=0), 1 region (mask=1), 1 tenant-all (mask=3) = 3 => total 9 rows.
		if len(rRes.Rows) != 9 {
			t.Fatalf("ROLLUP row count = %d, want 9: %+v", len(rRes.Rows), rRes.Rows)
		}
		var sawAcmeAll, sawAcmeUS bool
		for _, r := range rRes.Rows {
			if r.Tenant == "acme" && r.Region == "us" && r.Env == "" && r.GrpMask == 1 && r.TotalAmt == 50 {
				sawAcmeUS = true
			}
			if r.Tenant == "acme" && r.Region == "" && r.Env == "" && r.GrpMask == 3 && r.TotalAmt == 75 {
				sawAcmeAll = true
			}
		}
		if !sawAcmeUS || !sawAcmeAll {
			t.Fatalf("ROLLUP missing expected partial aggregates: %+v", rRes.Rows)
		}

		// WITH TOTALS verification on BOTH HTTP (JSON format) and Native.
		tRes, err := ckexec.ScanStructs[totalsRow](ctx, drv,
			query.From(sales).
				Select(sales.Tenant, sales.Region, expr.Sum(sales.Amount).As("total_amt")).
				GroupBy(sales.Tenant, sales.Region).
				WithTotals().
				OrderBy(sales.Tenant.Asc(), sales.Region.Asc()),
		)
		if err != nil || len(tRes.Rows) != 3 || len(tRes.Totals) != 1 || tRes.Totals[0].TotalAmt != 100 {
			t.Fatalf("WITH TOTALS = (rows=%+v, totals=%+v, err=%v), want 3 rows & grand total=100", tRes.Rows, tRes.Totals, err)
		}

		// Verify combined ROLLUP + WITH TOTALS when supported by server version.
		rtRes, rtErr := ckexec.ScanStructs[rollupRow](ctx, drv,
			query.From(sales).
				Select(
					sales.Tenant,
					sales.Region,
					sales.Env,
					expr.Grouping(sales.Region, sales.Env).As("grp_mask"),
					expr.Sum(sales.Amount).As("total_amt"),
				).
				GroupBy(sales.Tenant, query.Rollup(sales.Region, sales.Env)).
				WithTotals(),
		)
		if rtErr != nil {
			if ce, ok := ckexec.AsClickHouseError(rtErr); ok && (ce.ClickHouseCode == 48 || ce.ClickHouseCode == 36) {
				t.Logf("server does not combine ROLLUP with WITH TOTALS (%s)", ce.ClickHouseName)
			} else {
				t.Fatalf("ROLLUP + WITH TOTALS unexpected error: %v", rtErr)
			}
		} else if len(rtRes.Totals) != 1 {
			t.Fatalf("ROLLUP + WITH TOTALS totals len = %d, want 1 (%+v)", len(rtRes.Totals), rtRes.Totals)
		}
	})
}

func TestDialectLimitByFillInterpolateRangeWindowQualify(t *testing.T) {
	type metricTable struct {
		schema.Table[metricTable, schema.CapMergeTree]
		Group    schema.Col[string]
		TS       schema.Col[time.Time]
		Temp     schema.Col[float64]
		Pressure schema.Col[float64]
	}
	type fillRow struct {
		Bucket   time.Time `ch:"bucket"`
		Temp     float64   `ch:"temp"`
		Pressure float64   `ch:"pressure"`
	}
	type winRow struct {
		Group string  `ch:"grp"`
		Temp  float64 `ch:"temp"`
		MAvg  float64 `ch:"mavg"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("dial_ts"), func(t *metricTable, d *schema.Def[schema.CapMergeTree]) {
			t.Group = d.Col("grp", schema.String())
			t.TS = d.Col("ts", schema.DateTime("UTC"))
			t.Temp = d.Col("temp", schema.Float64())
			t.Pressure = d.Col("pressure", schema.Float64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Group, t.TS)
		})
		createManagedTable(t, ctx, drv, tbl)

		origin := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
		ins, err := query.InsertInto(tbl).
			Row(tbl.Group.Set("g1"), tbl.TS.Set(origin), tbl.Temp.Set(20.0), tbl.Pressure.Set(100.0)).
			Row(tbl.Group.Set("g1"), tbl.TS.Set(origin.Add(10*time.Minute)), tbl.Temp.Set(30.0), tbl.Pressure.Set(102.0)).
			Row(tbl.Group.Set("g1"), tbl.TS.Set(origin.Add(20*time.Minute)), tbl.Temp.Set(50.0), tbl.Pressure.Set(104.0)).
			Row(tbl.Group.Set("g2"), tbl.TS.Set(origin), tbl.Temp.Set(15.0), tbl.Pressure.Set(99.0)).
			Row(tbl.Group.Set("g2"), tbl.TS.Set(origin.Add(2*time.Minute)), tbl.Temp.Set(45.0), tbl.Pressure.Set(101.0)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// 1. LIMIT BY and LIMIT BY OFFSET.
		type limRow struct {
			Group string  `ch:"grp"`
			Temp  float64 `ch:"temp"`
		}
		top2, err := ckexec.ScanStructs[limRow](ctx, drv,
			query.From(tbl).
				Select(tbl.Group, tbl.Temp).
				OrderBy(tbl.Group.Asc(), tbl.Temp.Desc()).
				LimitBy(2, tbl.Group),
		)
		if err != nil || len(top2.Rows) != 4 {
			t.Fatalf("LIMIT 2 BY grp = (%+v, %v), want 4 rows", top2.Rows, err)
		}
		secondPerGroup, err := ckexec.ScanStructs[limRow](ctx, drv,
			query.From(tbl).
				Select(tbl.Group, tbl.Temp).
				OrderBy(tbl.Group.Asc(), tbl.Temp.Desc()).
				LimitByOffset(1, 1, tbl.Group),
		)
		wantSecond := []limRow{{Group: "g1", Temp: 30.0}, {Group: "g2", Temp: 15.0}}
		if err != nil || !slices.Equal(secondPerGroup.Rows, wantSecond) {
			t.Fatalf("LIMIT 1, 1 BY grp = (%+v, %v), want %+v", secondPerGroup.Rows, err, wantSecond)
		}

		// 2. WITH FILL FROM/TO/STEP + INTERPOLATE (bare Carry LOCF + InterpolateAs),
		//    plus separate WITH FILL STEP + STALENESS (ClickHouse forbids combining FROM and STALENESS).
		bucket := expr.ToStartOfInterval(
			tbl.TS,
			cktype.MustNewInterval(5, cktype.Minute),
			expr.Origin(expr.Param(schema.DateTime("UTC"), origin)),
		).As("bucket")
		tempAvg := expr.Avg(tbl.Temp).As("temp")
		pressAvg := expr.Avg(tbl.Pressure).As("pressure")

		fillRes, err := ckexec.ScanStructs[fillRow](ctx, drv,
			query.From(tbl).
				Select(bucket, tempAvg, pressAvg).
				Where(tbl.Group.Eq("g1"), tbl.TS.Lte(origin.Add(10*time.Minute))).
				GroupBy(bucket).
				OrderBy(bucket.Asc().WithFill(
					expr.FillFrom(expr.Param(schema.DateTime("UTC"), origin)),
					expr.FillTo(expr.Param(schema.DateTime("UTC"), origin.Add(15*time.Minute))),
					expr.FillStep(expr.Interval(5, cktype.Minute)),
				)).
				Interpolate(
					query.Carry(tempAvg),
					query.InterpolateAs(pressAvg, expr.Lit(schema.Float64(), 101.5)),
				),
		)
		if err != nil || len(fillRes.Rows) != 3 {
			t.Fatalf("WITH FILL INTERPOLATE = (%+v, %v), want 3 buckets", fillRes.Rows, err)
		}
		if fillRes.Rows[1].Temp != 20.0 || fillRes.Rows[1].Pressure != 101.5 {
			t.Fatalf("interpolated gap bucket = %+v, want temp=20.0 (LOCF) pressure=101.5", fillRes.Rows[1])
		}

		staleRes, err := ckexec.ScanStructs[fillRow](ctx, drv,
			query.From(tbl).
				Select(bucket, tempAvg, pressAvg).
				Where(tbl.Group.Eq("g1"), tbl.TS.Lte(origin.Add(10*time.Minute))).
				GroupBy(bucket).
				OrderBy(bucket.Asc().WithFill(
					expr.FillStep(expr.Interval(5, cktype.Minute)),
					expr.FillStaleness(expr.Interval(15, cktype.Minute)),
				)).
				Interpolate(
					query.Carry(tempAvg),
					query.InterpolateAs(pressAvg, expr.Lit(schema.Float64(), 101.5)),
				),
		)
		if err != nil || len(staleRes.Rows) != 5 || staleRes.Rows[1].Temp != 20.0 || staleRes.Rows[4].Temp != 30.0 {
			t.Fatalf("WITH FILL STALENESS = (%+v, %v), want 5 buckets (00:00..00:20) with LOCF temps 20.0 / 30.0", staleRes.Rows, err)
		}

		// 3. RANGE BETWEEN 300 PRECEDING (5 minutes on DateTime) + QUALIFY.
		win5m := expr.WindowDef().
			PartitionBy(tbl.Group).
			OrderBy(tbl.TS.Asc()).
			RangeBetween(expr.Preceding(300), expr.CurrentRow())
		mavg := expr.Avg(tbl.Temp).OverNamed("w5m").As("mavg")
		winRes, err := ckexec.ScanStructs[winRow](ctx, drv,
			query.From(tbl).
				Select(tbl.Group, tbl.Temp, mavg).
				Window("w5m", win5m).
				Qualify(mavg.Gt(29.0)).
				OrderBy(tbl.Group.Asc(), tbl.TS.Asc()),
		)
		wantWin := []winRow{
			{Group: "g1", Temp: 30.0, MAvg: 30.0},
			{Group: "g1", Temp: 50.0, MAvg: 50.0},
			{Group: "g2", Temp: 45.0, MAvg: 30.0},
		}
		if err != nil || !slices.Equal(winRes.Rows, wantWin) {
			t.Fatalf("RANGE BETWEEN INTERVAL + QUALIFY = (%+v, %v), want %+v", winRes.Rows, err, wantWin)
		}
	})
}

func TestDialectCTEScalarRecursiveAndSelfJoin(t *testing.T) {
	type spansTable struct {
		schema.Table[spansTable, schema.CapMergeTree]
		SpanID    schema.Col[string]
		ParentID  schema.Col[string]
		DurMS     schema.Col[uint32]
		CreatedAt schema.Col[time.Time]
	}
	type spanTreeCTE struct {
		query.RecursiveTable
		SpanID   expr.Expr[string]
		ParentID expr.Expr[string]
		Depth    expr.Expr[uint32]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		spans := schema.Define(uniqueIdent("dial_spans"), func(t *spansTable, d *schema.Def[schema.CapMergeTree]) {
			t.SpanID = d.Col("span_id", schema.String())
			t.ParentID = d.Col("parent_id", schema.String())
			t.DurMS = d.Col("dur_ms", schema.UInt32())
			t.CreatedAt = d.Col("created_at", schema.DateTime("UTC"))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.SpanID)
		})
		createManagedTable(t, ctx, drv, spans)

		now := time.Now().UTC().Truncate(time.Second)
		ins, err := query.InsertInto(spans).
			Row(spans.SpanID.Set("s1"), spans.ParentID.Set(""), spans.DurMS.Set(120), spans.CreatedAt.Set(now.Add(-5*time.Minute))).
			Row(spans.SpanID.Set("s2"), spans.ParentID.Set("s1"), spans.DurMS.Set(80), spans.CreatedAt.Set(now.Add(-4*time.Minute))).
			Row(spans.SpanID.Set("s3"), spans.ParentID.Set("s2"), spans.DurMS.Set(25), spans.CreatedAt.Set(now.Add(-3*time.Minute))).
			Row(spans.SpanID.Set("s_old"), spans.ParentID.Set(""), spans.DurMS.Set(10), spans.CreatedAt.Set(now.Add(-3*time.Hour))).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// 1. Auto-hoisted TableCTE.
		rootsCTE := query.CTE("roots",
			query.From(spans).
				Select(spans.SpanID, spans.DurMS).
				Where(spans.ParentID.Eq("")),
		)
		type rootRow struct {
			SpanID string `ch:"span_id"`
			DurMS  uint32 `ch:"dur_ms"`
		}
		rootsRes, err := ckexec.ScanStructs[rootRow](ctx, drv,
			query.FromCTE(rootsCTE).
				Select(rootsCTE.Col(spans.SpanID), rootsCTE.Col(spans.DurMS)).
				OrderBy(rootsCTE.Col(spans.SpanID).Asc()),
		)
		if err != nil || len(rootsRes.Rows) != 2 || rootsRes.Rows[0].SpanID != "s1" {
			t.Fatalf("auto-hoisted TableCTE = (%+v, %v)", rootsRes.Rows, err)
		}

		// 2. Auto-hoisted ScalarCTE + zero-reflect self-join .As("parent") / .As("child").
		cutoff := query.ScalarCTE("cutoff", expr.SubInterval(expr.Now("UTC"), cktype.MustNewInterval(1, cktype.Hour)))
		parent, child := spans.As("parent"), spans.As("child")
		type edgeRow struct {
			ParentSpan string `ch:"parent_span"`
			ChildSpan  string `ch:"child_span"`
		}
		edgeRes, err := ckexec.ScanStructs[edgeRow](ctx, drv,
			query.From(parent).
				LeftJoin(child, parent.SpanID.EqExpr(child.ParentID)).
				Select(parent.SpanID.As("parent_span"), expr.IfNull(child.SpanID, "leaf").As("child_span")).
				Where(parent.CreatedAt.GteExpr(cutoff)).
				OrderBy(parent.SpanID.Asc()),
		)
		wantEdges := []edgeRow{
			{ParentSpan: "s1", ChildSpan: "s2"},
			{ParentSpan: "s2", ChildSpan: "s3"},
			{ParentSpan: "s3", ChildSpan: "leaf"},
		}
		if err != nil || !slices.Equal(edgeRes.Rows, wantEdges) {
			t.Fatalf("ScalarCTE + self-join = (%+v, %v), want %+v", edgeRes.Rows, err, wantEdges)
		}

		// 3. Pointer-promoted RecursiveCTE trace waterfall.
		tree := query.RecursiveCTE("span_tree",
			func(t *spanTreeCTE, d *query.RecursiveDef) {
				t.SpanID = d.Col("span_id", schema.String())
				t.ParentID = d.Col("parent_id", schema.String())
				t.Depth = d.Col("depth", schema.UInt32())
			},
			func(t spanTreeCTE) query.AnyQuery {
				base := query.From(spans).
					Select(
						spans.SpanID,
						spans.ParentID,
						expr.Lit(schema.UInt32(), 0).Cast(schema.UInt32()).As("depth"),
					).
					Where(spans.ParentID.Eq(""), spans.CreatedAt.Gte(now.Add(-1*time.Hour)))
				step := query.From(spans).
					InnerJoin(t, spans.ParentID.EqExpr(t.SpanID)).
					Select(
						spans.SpanID,
						spans.ParentID,
						expr.Add(t.Depth, expr.Lit(schema.UInt32(), 1)).Cast(schema.UInt32()).As("depth"),
					)
				return base.UnionAll(step)
			},
		)
		type wfRow struct {
			SpanID string `ch:"span_id"`
			Depth  uint32 `ch:"depth"`
		}
		wfRes, err := ckexec.ScanStructs[wfRow](ctx, drv,
			query.FromCTE(tree).
				Select(tree.SpanID, tree.Depth).
				OrderBy(tree.Depth.Asc(), tree.SpanID.Asc()),
		)
		wantWF := []wfRow{
			{SpanID: "s1", Depth: 0},
			{SpanID: "s2", Depth: 1},
			{SpanID: "s3", Depth: 2},
		}
		if err != nil || !slices.Equal(wfRes.Rows, wantWF) {
			t.Fatalf("RecursiveCTE trace waterfall = (%+v, %v), want %+v", wfRes.Rows, err, wantWF)
		}
	})
}

func TestDialectArraySortWindowFunnelAndKeyset(t *testing.T) {
	type streamTable struct {
		schema.Table[streamTable, schema.CapMergeTree]
		UserID     schema.Col[uint64]
		TS         schema.Col[time.Time]
		Event      schema.Col[string]
		Events     schema.Col[[]string]
		Timestamps schema.Col[[]time.Time]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("dial_funnel"), func(t *streamTable, d *schema.Def[schema.CapMergeTree]) {
			t.UserID = d.Col("user_id", schema.UInt64())
			t.TS = d.Col("ts", schema.DateTime64(3, "UTC"))
			t.Event = d.Col("event", schema.String())
			t.Events = d.Col("events", schema.Array(schema.String()))
			t.Timestamps = d.Col("timestamps", schema.Array(schema.DateTime64(3, "UTC")))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.UserID, t.TS)
		})
		createManagedTable(t, ctx, drv, tbl)

		t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		ins, err := query.InsertInto(tbl).
			Row(
				tbl.UserID.Set(1), tbl.TS.Set(t0), tbl.Event.Set("view"),
				tbl.Events.Set([]string{"buy", "view", "cart"}),
				tbl.Timestamps.Set([]time.Time{t0.Add(30 * time.Second), t0, t0.Add(10 * time.Second)}),
			).
			Row(
				tbl.UserID.Set(1), tbl.TS.Set(t0.Add(10*time.Second)), tbl.Event.Set("cart"),
				tbl.Events.Set([]string{"view"}), tbl.Timestamps.Set([]time.Time{t0}),
			).
			Row(
				tbl.UserID.Set(1), tbl.TS.Set(t0.Add(30*time.Second)), tbl.Event.Set("buy"),
				tbl.Events.Set([]string{"cart"}), tbl.Timestamps.Set([]time.Time{t0}),
			).
			Row(
				tbl.UserID.Set(2), tbl.TS.Set(t0), tbl.Event.Set("view"),
				tbl.Events.Set([]string{"view"}), tbl.Timestamps.Set([]time.Time{t0}),
			).
			Row(
				tbl.UserID.Set(2), tbl.TS.Set(t0.Add(10*time.Second)), tbl.Event.Set("buy"),
				tbl.Events.Set([]string{"buy"}), tbl.Timestamps.Set([]time.Time{t0}),
			).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// 1. Multi-array ArraySort with LambdaParam + Lambda2.
		ep := expr.LambdaParam("e", schema.String())
		tp := expr.LambdaParam("t", schema.DateTime64(3, "UTC"))
		sortedEvents := expr.ArraySort(expr.Lambda2(ep, tp, tp), tbl.Events, tbl.Timestamps).As("ordered_events")
		type sortRow struct {
			OrderedEvents []string `ch:"ordered_events"`
		}
		sRes, err := ckexec.ScanStructs[sortRow](ctx, drv,
			query.From(tbl).
				Select(sortedEvents).
				Where(tbl.UserID.Eq(1), tbl.Event.Eq("view")),
		)
		if err != nil || len(sRes.Rows) != 1 || !slices.Equal(sRes.Rows[0].OrderedEvents, []string{"view", "cart", "buy"}) {
			t.Fatalf("multi-array ArraySort = (%+v, %v), want [view cart buy]", sRes.Rows, err)
		}

		// 2. WindowFunnel with Modes (ClickHouse requires DateTime / Date / UInt* timestamp).
		funnel := expr.WindowFunnel(3600, expr.ToDateTime(tbl.TS, "UTC"),
			tbl.Event.Eq("view"),
			tbl.Event.Eq("cart"),
			tbl.Event.Eq("buy"),
		).Modes(expr.FunnelStrictOrder, expr.FunnelStrictDeduplication).As("step")
		type funnelRow struct {
			UserID uint64 `ch:"user_id"`
			Step   uint64 `ch:"step"`
		}
		fRes, err := ckexec.ScanStructs[funnelRow](ctx, drv,
			query.From(tbl).
				Select(tbl.UserID, funnel).
				GroupBy(tbl.UserID).
				OrderBy(tbl.UserID.Asc()),
		)
		wantFunnel := []funnelRow{{UserID: 1, Step: 3}, {UserID: 2, Step: 1}}
		if err != nil || !slices.Equal(fRes.Rows, wantFunnel) {
			t.Fatalf("WindowFunnel.Modes = (%+v, %v), want %+v", fRes.Rows, err, wantFunnel)
		}

		// 3. OR-expanded KeysetLt2 descending cursor pagination.
		type pageRow struct {
			UserID uint64    `ch:"user_id"`
			TS     time.Time `ch:"ts"`
			Event  string    `ch:"event"`
		}
		p1, err := ckexec.ScanStructs[pageRow](ctx, drv,
			query.From(tbl).
				Select(tbl.UserID, tbl.TS, tbl.Event).
				OrderBy(tbl.TS.Desc(), tbl.UserID.Desc()).
				Limit(2),
		)
		if err != nil || len(p1.Rows) != 2 {
			t.Fatalf("keyset page 1 = (%+v, %v)", p1.Rows, err)
		}
		last := p1.Rows[len(p1.Rows)-1]
		p2, err := ckexec.ScanStructs[pageRow](ctx, drv,
			query.From(tbl).
				Select(tbl.UserID, tbl.TS, tbl.Event).
				Where(expr.KeysetLt2(tbl.TS, last.TS, tbl.UserID, last.UserID)).
				OrderBy(tbl.TS.Desc(), tbl.UserID.Desc()).
				Limit(5),
		)
		if err != nil || len(p2.Rows) != 3 {
			t.Fatalf("keyset page 2 = (%+v, %v), want remaining 3 rows", p2.Rows, err)
		}
	})
}

func TestDialectJSONOtelMapAndQuantiles(t *testing.T) {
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
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("dial_otel_json"), func(t *telemetryTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Service = d.Col("service", schema.String())
			t.Attrs = d.Col("attrs", schema.Map(schema.String(), schema.String()))
			t.Payload = d.Col("payload", schema.JSON("max_dynamic_paths=256"))
			t.LatencyMS = d.Col("latency_ms", schema.Float64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		spec, err := query.InsertInto(tbl).BatchSpec()
		if err != nil {
			t.Fatalf("BatchSpec: %v", err)
		}
		ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
		if err != nil {
			t.Fatalf("NewInsertBlock: %v", err)
		}
		defer func() { _ = ib.Close() }()

		wID, _ := ib.Col(tbl.ID)
		wSvc, _ := ib.Col(tbl.Service)
		wAttr, _ := ib.Col(tbl.Attrs)
		wPay, _ := ib.Col(tbl.Payload)
		wLat, _ := ib.Col(tbl.LatencyMS)

		wID.AppendSlice([]uint64{1, 2, 3})
		wSvc.AppendSlice([]string{"api", "api", "api"})
		wAttr.AppendSlice([]map[string]string{
			{"env": "prod", "region": "us"},
			{"env": "prod"},
			{"region": "eu"},
		})
		wPay.AppendSlice([]cktype.JSONDoc{
			cktype.MustParseJSONDoc([]byte(`{"attributes":{"http.response.status_code":200},"span":"root"}`)),
			cktype.MustParseJSONDoc([]byte(`{"attributes":{"http.response.status_code":503},"span":"db"}`)),
			cktype.MustParseJSONDoc([]byte(`{"attributes":{"method":"POST"}}`)),
		})
		wLat.AppendSlice([]float64{10.0, 50.0, 90.0})
		if err := ib.Commit(ctx); err != nil {
			t.Fatalf("Commit JSON telemetry rows: %v", err)
		}

		// Nested + dotted OTel JSON path + MapAt + MapContains.
		statusPath := expr.JSONPath(tbl.Payload, schema.Int64(), "attributes", "http.response.status_code").As("http_status")
		type pathRow struct {
			ID         uint64                 `ch:"id"`
			HTTPStatus cktype.Nullable[int64] `ch:"http_status"`
			Env        string                 `ch:"env"`
			HasEnv     bool                   `ch:"has_env"`
		}
		pRes, err := ckexec.ScanStructs[pathRow](ctx, drv,
			query.From(tbl).
				Select(
					tbl.ID,
					statusPath,
					expr.MapAt(tbl.Attrs, "env").As("env"),
					expr.MapContains(tbl.Attrs, "env").As("has_env"),
				).
				OrderBy(tbl.ID.Asc()),
		)
		wantPaths := []pathRow{
			{ID: 1, HTTPStatus: cktype.SomeNullable(int64(200)), Env: "prod", HasEnv: true},
			{ID: 2, HTTPStatus: cktype.SomeNullable(int64(503)), Env: "prod", HasEnv: true},
			{ID: 3, HTTPStatus: cktype.NullValue[int64](), Env: "", HasEnv: false},
		}
		if err != nil || !slices.Equal(pRes.Rows, wantPaths) {
			t.Fatalf("JSONPath + MapAt/MapContains = (%+v, %v), want %+v", pRes.Rows, err, wantPaths)
		}

		// QuantilesTDigest returns Array(Float32) -> hydrated cleanly into typed []float64 on Native and HTTP.
		type quantRow struct {
			Service   string    `ch:"service"`
			Quantiles []float64 `ch:"qs"`
		}
		qRes, err := ckexec.ScanStructs[quantRow](ctx, drv,
			query.From(tbl).
				Select(tbl.Service, expr.QuantilesTDigest([]float64{0.5, 0.95}, tbl.LatencyMS).As("qs")).
				GroupBy(tbl.Service),
		)
		if err != nil || len(qRes.Rows) != 1 || len(qRes.Rows[0].Quantiles) != 2 {
			t.Fatalf("QuantilesTDigest = (%+v, %v)", qRes.Rows, err)
		}
		q50 := qRes.Rows[0].Quantiles[0]
		if q50 < 40.0 || q50 > 60.0 {
			t.Fatalf("median quantile = %v, want ~50.0", q50)
		}
	})
}
