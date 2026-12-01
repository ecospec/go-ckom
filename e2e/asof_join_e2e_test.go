//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

const asofSeededSQL = `
	SELECT f.trade_id, f.symbol, q.bid
	FROM (
		SELECT trade_id, symbol, filled_at FROM trade_fills
		WHERE trade_id IN (1, 2, 3) ORDER BY symbol, filled_at
	) AS f
	ASOF LEFT JOIN (
		SELECT symbol, quote_time, bid FROM quote_snapshots ORDER BY symbol, quote_time
	) AS q
	ON f.symbol = q.symbol AND f.filled_at >= q.quote_time
	ORDER BY f.trade_id SETTINGS join_use_nulls = 1`

type asofSeededRow = ckom.Row3[uint64, string, cktype.Option[cktype.Decimal]]

func asofSeededRows(t *testing.T, client *ckom.Client) []asofSeededRow {
	t.Helper()
	return advReadRows(t, client, cksql.Raw(asofSeededSQL), func(rows *ckom.RawRows, row *asofSeededRow) error {
		return rows.ScanRow(&row.V1, &row.V2, &row.V3)
	})
}

func TestAsofJoin(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		t.Run("seeded_builder_matches_raw", func(t *testing.T) {
			f, q := tradeFillsTable, quoteSnapshotsTable
			query, scope := ckom.From(f.Table).AsofLeftJoinScoped(q.Table,
				ckom.And(ckom.EqExpr(f.Symbol, q.Symbol), ckom.GteExpr(f.FilledAt, q.QuoteTime)))
			built, err := query.Where(ckom.In(f.TradeID, []uint64{1, 2, 3})).OrderBy(ckom.Asc(f.TradeID)).
				Select3(f.TradeID, f.Symbol, ckom.JoinedNullable(scope, q.Bid)).All(t.Context(), client)
			if err != nil {
				t.Fatal(err)
			}
			raw := asofSeededRows(t, client)
			if len(raw) != 3 || !slices.EqualFunc(built, raw, func(a, b asofSeededRow) bool {
				av, bv := a.V3, b.V3
				ad, _ := av.Get()
				bd, _ := bv.Get()
				return a.V1 == b.V1 && a.V2 == b.V2 && av.State() == bv.State() && ad.String() == bd.String()
			}) {
				t.Fatalf("builder rows = %+v, raw rows = %+v", built, raw)
			}
		})

		tradeName, quoteName := uniqueTempName("asof_trades"), uniqueTempName("asof_quotes")
		tradeBuilder := ckom.NewTableBuilder(tradeName, ckom.NewMemory())
		tradeID := addColumn(tradeBuilder, "trade_id", ckom.UInt32())
		tradeSymbol := addColumn(tradeBuilder, "symbol", ckom.String())
		tradeTime := addColumn(tradeBuilder, "trade_time", ckom.DateTime64(3, "UTC"))
		trades := tradeBuilder.Build(ckom.TableOptions{})
		quoteBuilder := ckom.NewTableBuilder(quoteName, ckom.NewMemory())
		quoteSymbol := addColumn(quoteBuilder, "symbol", ckom.String())
		quoteTime := addColumn(quoteBuilder, "quote_time", ckom.DateTime64(3, "UTC"))
		price := addColumn(quoteBuilder, "price", ckom.Decimal(20, 5))
		quotes := quoteBuilder.Build(ckom.TableOptions{})

		// Keep the fixture usable after a server-side JOIN rejection.
		for _, table := range []ckom.AnyTable{trades, quotes} {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := client.DropTable(ctx, table, ckom.DropOptions{IfExists: true}); err != nil {
					t.Error(err)
				}
			})
			if err := client.CreateTable(t.Context(), table); err != nil {
				t.Fatal(err)
			}
		}
		write := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
		tradeInsert := ckom.Insert(trades)
		for _, row := range []struct {
			id     uint32
			symbol string
			second int
		}{
			{6, "BTCUSD", -1}, {4, "ETHUSD", 5}, {2, "BTCUSD", 5}, {8, "ETHUSD", 10},
			{5, "DOGEUSD", 20}, {1, "BTCUSD", 0}, {7, "BTCUSD", 30}, {3, "BTCUSD", 10},
		} {
			tradeInsert = tradeInsert.Values(ckom.Value(tradeID, row.id), ckom.Value(tradeSymbol, row.symbol),
				ckom.Value(tradeTime, fixtureTime(time.January, 36000+row.second)))
		}
		if err := tradeInsert.Exec(t.Context(), client, write); err != nil {
			t.Fatal(err)
		}
		quoteInsert := ckom.Insert(quotes)
		for _, row := range []struct {
			symbol string
			second int
			price  string
		}{
			{"BTCUSD", 60, "99999.99999"}, {"ETHUSD", 10, "3510.54321"}, {"BTCUSD", 0, "65000.00001"},
			{"ETHUSD", 3, "3500.12345"}, {"BTCUSD", 10, "65010.00002"},
		} {
			quoteInsert = quoteInsert.Values(ckom.Value(quoteSymbol, row.symbol),
				ckom.Value(quoteTime, fixtureTime(time.January, 36000+row.second)),
				ckom.Value(price, cktype.MustParseDecimal(row.price)))
		}
		if err := quoteInsert.Exec(t.Context(), client, write); err != nil {
			t.Fatal(err)
		}

		symbolsEqual := ckom.EqExpr(tradeSymbol, quoteSymbol)
		gte := ckom.GteExpr(tradeTime, quoteTime)
		lt := ckom.LtExpr(tradeTime, quoteTime)
		for _, tc := range []struct {
			name string
			cmp  ckom.BoolExpr
			want []string
		}{
			{">=", gte, []string{"65000.00001", "65000.00001", "65010.00002", "3500.12345", "", "", "65010.00002", "3510.54321"}},
			{">", ckom.GtExpr(tradeTime, quoteTime), []string{"", "65000.00001", "65000.00001", "3500.12345", "", "", "65010.00002", "3500.12345"}},
			{"<=", ckom.LteExpr(tradeTime, quoteTime), []string{"65000.00001", "65010.00002", "65010.00002", "3510.54321", "", "65000.00001", "99999.99999", "3510.54321"}},
			{"<", lt, []string{"65010.00002", "65010.00002", "99999.99999", "3510.54321", "", "65000.00001", "99999.99999", ""}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query, scope := ckom.From(trades).AsofLeftJoinScoped(quotes, ckom.And(symbolsEqual, tc.cmp))
				rows, err := query.OrderBy(ckom.Asc(tradeID)).
					Select2(tradeID, ckom.JoinedNullable(scope, price)).All(t.Context(), client)
				if err != nil || len(rows) != len(tc.want) {
					t.Fatalf("ASOF LEFT JOIN rows = %+v, want %d rows (error: %v)", rows, len(tc.want), err)
				}
				for i, row := range rows {
					want := tc.want[i]
					got, present := row.V2.Get()
					if row.V1 != uint32(i+1) || (want == "" && !row.V2.IsNull()) ||
						(want != "" && (!present || got.String() != want)) {
						t.Errorf("trade %d price = %+v, want trade %d price %q (empty means NULL)", row.V1, row.V2, i+1, want)
					}
				}
			})
		}

		t.Run("inner", func(t *testing.T) {
			ids, err := ckom.From(trades).AsofJoin(quotes, ckom.And(symbolsEqual, gte)).
				OrderBy(ckom.Asc(tradeID)).Select1(tradeID).All(t.Context(), client)
			if err != nil || !slices.Equal(ids, []uint32{1, 2, 3, 4, 7, 8}) {
				t.Fatalf("ASOF inner trade IDs = %v, want [1 2 3 4 7 8] (error: %v)", ids, err)
			}
		})
		t.Run("unmatched_defaults_without_join_use_nulls", func(t *testing.T) {
			// The builder always forces join_use_nulls=1 for outer joins.
			query := cksql.Format(`
				SELECT t.trade_id, q.price FROM ? AS t ASOF LEFT JOIN ? AS q
				ON t.symbol = q.symbol AND t.trade_time >= q.quote_time
				ORDER BY t.trade_id SETTINGS join_use_nulls = 0`, trades, quotes)
			type row struct {
				id    uint32
				price cktype.Decimal
			}
			rows := advReadRows(t, client, query, func(rows *ckom.RawRows, value *row) error {
				return rows.ScanRow(&value.id, &value.price)
			})
			if len(rows) != 8 || rows[4].id != 5 || rows[5].id != 6 ||
				!rows[4].price.IsZero() || !rows[5].price.IsZero() {
				t.Fatalf("expected zero prices for unpaired trades 5 and 6, got %+v", rows)
			}
		})
		for _, tc := range []struct {
			name string
			on   ckom.BoolExpr
		}{
			{"no_inequality", symbolsEqual},
			{"two_inequalities", ckom.And(symbolsEqual, gte, lt)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ckom.From(trades).AsofLeftJoin(quotes, tc.on).
					Select1(tradeID).All(t.Context(), client)
				chErr, ok := ckom.AsClickHouseError(err)
				if !ok || chErr.Kind != ckom.ErrorKindRequestFailed || chErr.ClickHouseName != "INVALID_JOIN_ON_EXPRESSION" {
					t.Fatalf("expected INVALID_JOIN_ON_EXPRESSION, got %v", err)
				}
			})
		}
	})
}
