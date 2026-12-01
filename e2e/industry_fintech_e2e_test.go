//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestIndustryFintech(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		writer := client.WithSettings(ckom.Settings{"async_insert": 0})

		var now cktype.DateTime64
		if err := scanOne(ctx, client, cksql.Raw("SELECT now64(6, 'UTC')"), &now); err != nil {
			t.Fatal(err)
		}
		anchor := now.Time().UTC().Truncate(time.Second).Add(-time.Minute)
		at := func(micros int64) cktype.DateTime64 {
			ts, err := cktype.DateTime64FromTicks(anchor.UnixMicro()+123_456+micros, 6)
			if err != nil {
				t.Fatal(err)
			}
			return ts
		}

		type level = ckom.Pair[cktype.Decimal, uint32]
		tupleInfo, err := ckom.ParseTypeInfo("Tuple(price Decimal(18, 8), qty UInt32)")
		if err != nil {
			t.Fatal(err)
		}
		levelType, err := ckom.DataTypeFromInfo[level](tupleInfo)
		if err != nil {
			t.Fatal(err)
		}
		tsType, priceType := ckom.DateTime64(6, "UTC"), ckom.Decimal(18, 8)
		options := func(keys []ckom.AnyExpr, index ckom.IndexDef) ckom.TableOptions {
			return ckom.TableOptions{
				PartitionBy: []ckom.AnyExpr{cksql.Expr(cksql.Raw("toYYYYMM(ts)"), ckom.UInt32())},
				OrderBy:     keys,
				TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 90 DAY"), ckom.DateTime())},
				Indices:     []ckom.IndexDef{index},
				Settings:    []ckom.Setting{ckom.SettingKV("index_granularity", 8192)},
			}
		}

		qb := ckom.NewTableBuilder(uniqueTempName("fintech_quotes"), ckom.NewMergeTree())
		quoteSymbol := addColumn(qb, "symbol", ckom.LowCardinality(ckom.String()))
		quoteTS := ckom.AddColumn(qb, ckom.Column("ts", tsType).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		bid := addColumn(qb, "bid", priceType)
		addColumn(qb, "ask", priceType)
		levels := ckom.AddColumn(qb, ckom.Column("levels", ckom.Array(levelType)).Codec(ckom.CodecZSTD(1)))
		quotes := qb.Build(options([]ckom.AnyExpr{quoteSymbol, quoteTS}, ckom.Index("bid_minmax", bid, "minmax", 1)))

		fb := ckom.NewTableBuilder(uniqueTempName("fintech_fills"), ckom.NewMergeTree())
		fillSymbol := addColumn(fb, "symbol", ckom.LowCardinality(ckom.String()))
		fillTS := ckom.AddColumn(fb, ckom.Column("ts", tsType).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		fillID := addColumn(fb, "id", ckom.UInt64())
		addColumn(fb, "qty", ckom.UInt32())
		price := addColumn(fb, "price", priceType)
		fills := fb.Build(options([]ckom.AnyExpr{fillSymbol, fillTS, fillID}, ckom.Index("price_minmax", price, "minmax", 1)))

		for _, table := range []ckom.Table[ckom.MergeTree]{quotes, fills} {
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				if err := client.DropTable(cleanup, table, ckom.DropOptions{IfExists: true, Sync: true}); err != nil {
					t.Errorf("drop %s: %v", table.Name(), err)
				}
			})
			if err := client.CreateTable(ctx, table); err != nil {
				t.Fatalf("create %s: %v", table.Name(), err)
			}
		}

		type quote struct {
			symbol   string
			ts       cktype.DateTime64
			bid, ask cktype.Decimal
			levels   []level
		}
		type fill struct {
			symbol string
			ts     cktype.DateTime64
			id     uint64
			qty    uint32
			price  cktype.Decimal
		}
		decimal := cktype.MustParseDecimal
		firstBid, exactBid := decimal("100.12345678"), decimal("101.25000001")
		quoteFixture := []quote{
			{"BTCUSD", at(90), decimal("900.00000001"), decimal("901.00000001"), []level{{V1: decimal("900.00000001"), V2: 1}}},
			{"BTCUSD", at(30), exactBid, decimal("101.26000001"), []level{{V1: exactBid, V2: 11}, {V1: decimal("101.24999999"), V2: 13}}},
			{"ETHUSD", at(31), decimal("50.00000001"), decimal("50.01000001"), []level{{V1: decimal("50.00000001"), V2: 17}}},
			{"BTCUSD", at(10), firstBid, decimal("100.13345678"), []level{{V1: firstBid, V2: 7}, {V1: decimal("99.98765432"), V2: 9}}},
		}
		fillFixture := []fill{
			{"BTCUSD", at(30), 3, 7, decimal("101.24999999")},
			{"SOLUSD", at(20), 1, 2, decimal("1.00000003")},
			{"ETHUSD", at(40), 5, 5, decimal("50.00000006")},
			{"BTCUSD", at(20), 4, 4_000_000_000, decimal("102.00000001")},
			{"BTCUSD", at(30), 2, 11, exactBid},
		}
		if err := seedBatch(ctx, writer, quotes, func(batch *ckom.BatchWriter) error {
			for _, q := range quoteFixture {
				if err := batch.AppendRow(q.symbol, q.ts, q.bid, q.ask, q.levels); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("insert quotes: %v", err)
		}
		if err := seedBatch(ctx, writer, fills, func(batch *ckom.BatchWriter) error {
			for _, f := range fillFixture {
				if err := batch.AppendRow(f.symbol, f.ts, f.id, f.qty, f.price); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("insert fills: %v", err)
		}

		f, q := fills.As("f"), quotes.As("q")
		fSymbol, fTS, fID := ckom.ColFrom(f, fillSymbol), ckom.ColFrom(f, fillTS), ckom.ColFrom(f, fillID)
		qSymbol, qTS := ckom.ColFrom(q, quoteSymbol), ckom.ColFrom(q, quoteTS)
		align := func(quoteTime ckom.Expr[cktype.DateTime64]) (ckom.Query[ckom.MergeTree], ckom.JoinScope) {
			// A timestamp key is required to construct the orderbook join predicate.
			on := ckom.And()
			if quoteTime != nil {
				on = ckom.And(ckom.EqExpr(fSymbol, qSymbol), ckom.GteExpr(fTS, quoteTime))
			}
			return ckom.From(f).AsofLeftJoinScoped(q, on, ckom.WithMatchMarker("quote_present"))
		}
		t.Run("requires timestamp inequality", func(t *testing.T) {
			invalid, _ := align(nil)
			_, err := invalid.Select(fID).ToSQL()
			e, ok := ckom.AsClickHouseError(err)
			if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(e.Message, "ON predicate") {
				t.Fatalf("missing ASOF timestamp key: want client validation before dispatch, got %v", err)
			}
		})

		joined, scope := align(qTS)
		pnl := cksql.Expr(cksql.Raw("(toDecimal128(f.price, 8) - toDecimal128(q.bid, 8)) * toDecimal128(f.qty, 0)"),
			ckom.Nullable(ckom.Decimal(38, 8)))
		vwap := cksql.Expr(cksql.Raw(`divideDecimal(
			sum(toDecimal128(f.price, 8) * toDecimal128(f.qty, 0)) OVER w,
			toDecimal128(sum(f.qty) OVER w, 0), 8)`), ckom.Decimal256(8))
		compiled, err := joined.Select(fSymbol, ckom.As(fTS, "fill_ts"), fID,
			ckom.As(ckom.JoinedNullable(scope, qTS), "quote_ts"),
			ckom.JoinedNullable(scope, ckom.ColFrom(q, bid)), ckom.ColFrom(q, levels),
			ckom.As(scope.IsMatched(), "has_quote"), ckom.As(pnl, "pnl"), ckom.As(vwap, "vwap")).ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		if compiled.ForcedSettings["join_use_nulls"] != 1 || len(compiled.Params) != 0 {
			t.Fatalf("unexpected ASOF compilation settings or parameters: %+v", compiled)
		}

		// Add the named window to the parameter-free SELECT compiled by the join builder.
		sql := compiled.Statement + `
			WINDOW w AS (PARTITION BY f.symbol ORDER BY f.ts, f.id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
			ORDER BY f.symbol, f.ts, f.id`
		rows, err := client.QueryRaw(ctx, sql, ckom.WithExecSettings(compiled.ForcedSettings))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns := rows.Columns()
		if len(columns) != 9 || !columns[7].Type.Equal(ckom.Nullable(ckom.Decimal(38, 8)).TypeInfo()) {
			t.Fatalf("expected Nullable(Decimal(38, 8)) P&L projection, got %v", columns)
		}

		slices.SortFunc(fillFixture, func(a, b fill) int {
			return cmp.Or(cmp.Compare(a.symbol, b.symbol), cmp.Compare(a.ts.Ticks(), b.ts.Ticks()), cmp.Compare(a.id, b.id))
		})
		checkTime := func(label string, got, want cktype.DateTime64) {
			t.Helper()
			if got.Ticks() != want.Ticks() || got.Precision() != 6 || got.Location().String() != "UTC" {
				t.Errorf("%s = %s (%s, precision %d), want %s UTC at precision 6", label, got, got.Location(), got.Precision(), want)
			}
		}
		checkDecimal := func(id uint64, label string, got cktype.Decimal, want *big.Int) {
			t.Helper()
			if got.Scale() != 8 || got.Coefficient().Cmp(want) != 0 {
				t.Errorf("fill %d %s = %s (scale %d), want coefficient %s at scale 8", id, label, got, got.Scale(), want)
			}
		}

		var currentSymbol string
		var totalQty, totalValue big.Int
		for _, want := range fillFixture {
			if !rows.Next() {
				t.Fatalf("missing fill %d: %v", want.id, rows.Err())
			}
			var (
				gotSymbol      string
				gotTS          cktype.DateTime64
				gotID          uint64
				gotQuoteTS     *cktype.DateTime64
				gotBid, gotPnL *cktype.Decimal
				gotLevels      []level
				hasQuote       bool
				gotVWAP        cktype.Decimal
			)
			if err := rows.ScanRow(&gotSymbol, &gotTS, &gotID, &gotQuoteTS, &gotBid, &gotLevels, &hasQuote, &gotPnL, &gotVWAP); err != nil {
				t.Fatal(err)
			}
			if gotSymbol != want.symbol || gotID != want.id {
				t.Fatalf("fill key = (%s, %d), want (%s, %d)", gotSymbol, gotID, want.symbol, want.id)
			}
			checkTime("fill timestamp", gotTS, want.ts)

			var match *quote
			for i := range quoteFixture {
				candidate := &quoteFixture[i]
				if candidate.symbol == want.symbol && candidate.ts.Ticks() <= want.ts.Ticks() &&
					(match == nil || candidate.ts.Ticks() > match.ts.Ticks()) {
					match = candidate
				}
			}
			qty := big.NewInt(int64(want.qty))
			if currentSymbol != want.symbol {
				currentSymbol = want.symbol
				totalQty.SetInt64(0)
				totalValue.SetInt64(0)
			}
			totalQty.Add(&totalQty, qty)
			totalValue.Add(&totalValue, new(big.Int).Mul(want.price.Coefficient(), qty))
			checkDecimal(want.id, "VWAP", gotVWAP, new(big.Int).Quo(&totalValue, &totalQty))

			if match == nil {
				if hasQuote || gotQuoteTS != nil || gotBid != nil || gotPnL != nil || gotLevels == nil || len(gotLevels) != 0 {
					t.Errorf("fill %d: want unmatched marker, NULL quote fields and P&L, and empty levels; got %t, %v, %v, %v, %#v",
						want.id, hasQuote, gotQuoteTS, gotBid, gotPnL, gotLevels)
				}
				continue
			}
			if !hasQuote || gotQuoteTS == nil || gotBid == nil || gotPnL == nil {
				t.Fatalf("fill %d: missing matched quote or P&L: marker=%t ts=%v bid=%v pnl=%v", want.id, hasQuote, gotQuoteTS, gotBid, gotPnL)
			}
			checkTime("matched quote timestamp", *gotQuoteTS, match.ts)
			checkDecimal(want.id, "bid", *gotBid, match.bid.Coefficient())
			difference := new(big.Int).Sub(want.price.Coefficient(), match.bid.Coefficient())
			checkDecimal(want.id, "P&L", *gotPnL, difference.Mul(difference, qty))
			if !slices.EqualFunc(gotLevels, match.levels, func(got, want level) bool {
				return got.V1.Scale() == 8 && got.V1.Equal(want.V1) && got.V2 == want.V2
			}) {
				t.Errorf("fill %d levels = %+v, want %+v", want.id, gotLevels, match.levels)
			}
		}
		if rows.Next() {
			t.Fatal("ASOF query returned an extra fill")
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	})
}
