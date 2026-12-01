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

func advReadRows[T any](t *testing.T, client *ckom.Client, query ckom.Fragment, scan func(*ckom.RawRows, *T) error) []T {
	t.Helper()
	rows, err := client.RawQueryFragment(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []T
	for rows.Next() {
		var row T
		if err := scan(rows, &row); err != nil {
			t.Fatal(err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAdvancedClickHouseSQL(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		t.Run("scalar_with_and_array_join", func(t *testing.T) {
			var count uint64
			query := cksql.Raw("WITH 10 AS min_user_id SELECT count() AS total FROM users WHERE id > min_user_id")
			if err := scanOne(t.Context(), client, query, &count); err != nil || count != 4990 {
				t.Fatalf("scalar WITH count = %d, want 4990 (error: %v)", count, err)
			}

			type tagRow struct {
				eventID uint64
				tag     string
			}
			rows := advReadRows(t, client, cksql.Raw(`
				SELECT event_id, tag FROM web_events ARRAY JOIN tags AS tag
				WHERE event_id = 1 ORDER BY tag`), func(rows *ckom.RawRows, row *tagRow) error {
				return rows.ScanRow(&row.eventID, &row.tag)
			})
			if want := []tagRow{{1, "segment_0"}, {1, "tag_0"}}; !slices.Equal(rows, want) {
				t.Fatalf("ARRAY JOIN rows = %+v, want %+v", rows, want)
			}
		})

		t.Run("window_functions", func(t *testing.T) {
			type windowRow struct {
				id       int32
				tier     string
				rank     uint64
				previous int32
			}
			rows := advReadRows(t, client, cksql.Raw(`
				SELECT id, tier,
					row_number() OVER (PARTITION BY tier ORDER BY id) AS rank_in_tier,
					lag(id, 1, 0) OVER (PARTITION BY tier ORDER BY id) AS previous_id
				FROM users WHERE id <= 10 ORDER BY tier, id`), func(rows *ckom.RawRows, row *windowRow) error {
				return rows.ScanRow(&row.id, &row.tier, &row.rank, &row.previous)
			})
			want := []windowRow{
				{4, "standard", 1, 0}, {7, "standard", 2, 4}, {10, "standard", 3, 7},
				{2, "trial", 1, 0}, {3, "trial", 2, 2}, {5, "trial", 3, 3},
				{6, "trial", 4, 5}, {9, "trial", 5, 6}, {1, "vip", 1, 0}, {8, "vip", 2, 1},
			}
			if !slices.Equal(rows, want) {
				t.Fatalf("window rows = %+v, want %+v", rows, want)
			}
		})

		t.Run("asof_time_series", func(t *testing.T) {
			rows := asofSeededRows(t, client)
			want := []struct {
				id          uint64
				symbol, bid string
			}{{1, "EURUSD", "1.10000"}, {2, "XAUUSD", "2350.00100"}, {3, "BTCUSD", "65000.00200"}}
			if len(rows) != len(want) {
				t.Fatalf("ASOF rows = %+v, want %d rows", rows, len(want))
			}
			for i, row := range rows {
				bid, ok := row.V3.Get()
				if row.V1 != want[i].id || row.V2 != want[i].symbol || !ok || bid.String() != want[i].bid {
					t.Errorf("ASOF row %d = %+v, want %+v", i, row, want[i])
				}
			}
		})

		t.Run("cte_report_and_insert_select", func(t *testing.T) {
			type tierRow struct {
				tier        string
				count, rank uint64
			}
			report := advReadRows(t, client, cksql.Raw(`
				WITH scoped_users AS (
					SELECT id, tier FROM users WHERE id <= 6
				), tier_totals AS (
					SELECT tier, count() AS cnt FROM scoped_users GROUP BY tier
				), ranked AS (
					SELECT tier, cnt, row_number() OVER (ORDER BY cnt DESC, tier ASC) AS rank
					FROM tier_totals
				)
				SELECT tier, cnt, rank FROM ranked ORDER BY rank`), func(rows *ckom.RawRows, row *tierRow) error {
				return rows.ScanRow(&row.tier, &row.count, &row.rank)
			})
			if want := []tierRow{{"trial", 4, 1}, {"standard", 1, 2}, {"vip", 1, 3}}; !slices.Equal(report, want) {
				t.Fatalf("tier report = %+v, want %+v", report, want)
			}

			target := cksql.Identifier(uniqueTempName("adv_daily_summary"))
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := client.ExecFragment(ctx, cksql.Build("DROP TABLE IF EXISTS ", target)); err != nil {
					t.Error(err)
				}
			})
			if err := client.ExecFragment(t.Context(), cksql.Format("CREATE TABLE ? AS user_daily_summary", target)); err != nil {
				t.Fatal(err)
			}

			const summary = `SELECT toDate(viewed_at) AS day, user_id, count() AS total_events,
				CAST(sum(revenue) AS Decimal(18, 2)) AS total_revenue
				FROM web_events WHERE user_id <= 3 GROUP BY day, user_id`
			type summaryRow struct {
				day     cktype.Date
				userID  int32
				events  uint64
				revenue cktype.Decimal
			}
			scan := func(rows *ckom.RawRows, row *summaryRow) error {
				return rows.ScanRow(&row.day, &row.userID, &row.events, &row.revenue)
			}
			want := advReadRows(t, client, cksql.Raw(summary+" ORDER BY day, user_id"), scan)
			insert := cksql.Build("INSERT INTO ", target, " ", summary)
			if err := client.ExecFragment(t.Context(), insert, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				t.Fatal(err)
			}
			got := advReadRows(t, client, cksql.Format(`
				SELECT day, user_id, total_events, total_revenue FROM ? ORDER BY day, user_id`, target), scan)
			if len(want) == 0 || !slices.EqualFunc(got, want, func(a, b summaryRow) bool {
				return a.day == b.day && a.userID == b.userID && a.events == b.events && a.revenue.String() == b.revenue.String()
			}) {
				t.Fatalf("materialized summary = %+v, want %+v", got, want)
			}
		})
	})
}
