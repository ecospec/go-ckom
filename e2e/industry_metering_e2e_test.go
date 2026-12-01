//go:build e2e

package e2e_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"math"
	"math/big"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryMetering(t *testing.T) {
	const maxCoefficient int64 = 999_999_999_999_999_999
	rateCost := func(units uint32, rate int64) (cktype.Decimal, error) {
		n := int64(units)
		if rate < -maxCoefficient || rate > maxCoefficient ||
			n != 0 && (rate < -maxCoefficient/n || rate > maxCoefficient/n) {
			return cktype.Decimal{}, fmt.Errorf("%d units at rate coefficient %d exceed Decimal(18, 6)", units, rate)
		}
		return cktype.NewDecimal(n*rate, 6)
	}

	t.Run("checked_decimal_multiplication", func(t *testing.T) {
		for _, tc := range []struct {
			units      uint32
			rate, want int64
			overflow   bool
		}{
			{units: 7, rate: 3, want: 21},
			{units: 1, rate: -maxCoefficient, want: -maxCoefficient},
			{units: 1, rate: maxCoefficient, want: maxCoefficient},
			{units: 2, rate: maxCoefficient, overflow: true},
			{units: math.MaxUint32, rate: -maxCoefficient, overflow: true},
			{rate: maxCoefficient + 1, overflow: true},
		} {
			got, err := rateCost(tc.units, tc.rate)
			if tc.overflow {
				if err == nil {
					t.Errorf("accepted out-of-range multiplication %d * %d", tc.units, tc.rate)
				}
			} else if err != nil || got.Scale() != 6 || got.Coefficient().Cmp(big.NewInt(tc.want)) != 0 {
				t.Errorf("%d * %d = %v, %v; want coefficient %d at scale 6", tc.units, tc.rate, got, err, tc.want)
			}
		}
	})

	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		db := os.Getenv("CKOM_E2E_DATABASE")
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		cleanup := func(t *testing.T, query ckom.Fragment) {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := client.ExecFragment(ctx, query); err != nil {
					t.Errorf("metering cleanup: %v", err)
				}
			})
		}
		granularity := []ckom.Setting{ckom.SettingKV("index_granularity", 8192)}
		eventsBuilder := ckom.NewTableBuilderIn(db, uniqueTempName("meter_events"), ckom.NewMergeTree())
		eventTenant := addColumn(eventsBuilder, "tenant", ckom.String())
		eventMeter := addColumn(eventsBuilder, "meter", ckom.LowCardinality(ckom.String()))
		eventID := addColumn(eventsBuilder, "event_id", ckom.UInt64())
		ts := ckom.AddColumn(eventsBuilder, ckom.Column("ts", ckom.DateTime64(6, "UTC")).
			Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		eventUnits := addColumn(eventsBuilder, "units", ckom.UInt32())
		eventRate := addColumn(eventsBuilder, "rate", ckom.Decimal(18, 6))
		eventCost := addColumn(eventsBuilder, "cost", ckom.Decimal(18, 6))
		events := eventsBuilder.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(ts)},
			OrderBy:     []ckom.AnyExpr{eventTenant, eventMeter, ts, eventID},
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 365 DAY"), ckom.DateTime("UTC"))},
			Settings:    granularity,
			Indices:     []ckom.IndexDef{ckom.Index("meter_bf", eventMeter, "bloom_filter", 2, ckom.LiteralAny(0.01))},
		})

		rollupBuilder := ckom.NewTableBuilderIn(db, uniqueTempName("meter_minute"), ckom.NewSummingMergeTree("units", "cost"))
		tenant := addColumn(rollupBuilder, "tenant", ckom.String())
		meter := addColumn(rollupBuilder, "meter", ckom.LowCardinality(ckom.String()))
		bucket := addColumn(rollupBuilder, "bucket", ckom.DateTime("UTC"))
		units := addColumn(rollupBuilder, "units", ckom.UInt64())
		wideCost := ckom.Decimal(38, 6)
		cost := addColumn(rollupBuilder, "cost", wideCost)
		rollup := rollupBuilder.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(bucket)},
			OrderBy:     []ckom.AnyExpr{tenant, meter, bucket},
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("bucket + INTERVAL 400 DAY"), ckom.DateTime("UTC"))},
			Settings:    granularity,
		})

		viewName := uniqueTempName("meter_mv")
		source := events.As("e")
		minute := fn.ToDateTime(fn.ToStartOfMinute(ckom.ColFrom(source, ts)), "UTC")
		cost128 := ckom.TypedFuncExpr[cktype.Decimal]("toDecimal128", wideCost.TypeInfo(),
			ckom.ColFrom(source, eventCost), ckom.LiteralAny(6))
		sumCost := func(expr ckom.Expr[cktype.Decimal]) ckom.Expr[cktype.Decimal] {
			return ckom.TypedFuncExpr[cktype.Decimal]("sum", wideCost.TypeInfo(), expr)
		}
		view := ckom.NewMaterializedViewIn(db, viewName, ckom.MaterializedViewOptions{
			To: rollup,
			Select: ckom.From(source).Select(ckom.As(ckom.ColFrom(source, eventTenant), "tenant"),
				ckom.As(ckom.ColFrom(source, eventMeter), "meter"), ckom.As(minute, "bucket"),
				ckom.As(fn.Sum[uint64](ckom.ColFrom(source, eventUnits)), "units"), ckom.As(sumCost(cost128), "cost")).
				GroupBy(ckom.ColFrom(source, eventTenant), ckom.ColFrom(source, eventMeter), minute),
		})

		cleanup(t, cksql.Build("DROP TABLE IF EXISTS ", events, " SYNC"))
		must(client.CreateTable(ctx, events))
		cleanup(t, cksql.Build("DROP TABLE IF EXISTS ", rollup, " SYNC"))
		must(client.CreateTable(ctx, rollup))
		cleanup(t, cksql.Build("SYSTEM START MERGES ", rollup))
		must(client.ExecFragment(ctx, cksql.Build("SYSTEM STOP MERGES ", rollup)))
		cleanup(t, cksql.Build("DROP TABLE IF EXISTS ", view, " SYNC"))
		must(client.CreateMaterializedView(ctx, view))

		var now time.Time
		must(scanOne(ctx, client, cksql.Raw("SELECT now('UTC')"), &now))
		from := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
		apiEnd, to := from.Add(time.Minute), from.Add(2*time.Minute)
		type usage struct {
			tenant, meter string
			id            uint64
			at            time.Time
			units         uint32
			rate          int64
		}
		fixture := []usage{
			{"a", "api", 1, from, 3, 3},
			{"a", "api", 2, apiEnd.Add(-time.Microsecond), 7, 3},
			{"b", "api", 3, from, 1, 1_000_000},
			{"a", "storage", 4, apiEnd, 4, 250_000},
			{"a", "api", 5, to, 99, 3},
			{"a", "api", 6, from.Add(-time.Microsecond), 101, 3},
		}
		insert := func(t *testing.T, e usage) {
			t.Helper()
			cost, err := rateCost(e.units, e.rate)
			if err != nil {
				t.Fatal(err)
			}
			at, err := cktype.NewDateTime64(e.at, 6, cktype.WithExactSubseconds())
			if err != nil {
				t.Fatal(err)
			}
			err = ckom.Insert(events).Values(ckom.Value(eventTenant, e.tenant), ckom.Value(eventMeter, e.meter),
				ckom.Value(eventID, e.id), ckom.Value(ts, at), ckom.Value(eventUnits, e.units),
				ckom.Value(eventRate, fixtureDecimal(e.rate, 6)), ckom.Value(eventCost, cost)).
				Exec(t.Context(), client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0, "insert_deduplicate": 0}))
			if err != nil {
				t.Fatalf("insert event %d: %v", e.id, err)
			}
		}
		for _, event := range fixture {
			insert(t, event)
		}

		var parts uint64
		must(scanOne(ctx, client, cksql.Build("SELECT uniqExact(_part) FROM ", rollup,
			" WHERE tenant = 'a' AND meter = 'api' AND bucket = ", cksql.Param(ckom.DateTime("UTC"), from)), &parts))
		if parts != 2 {
			t.Fatalf("api rollup has %d active parts at the inclusive boundary; want 2", parts)
		}

		type bill struct {
			units  uint64
			micros int64
		}
		checkBill := func(t *testing.T, label string, gotUnits uint64, gotCost cktype.Decimal, want bill) {
			t.Helper()
			if gotUnits != want.units || gotCost.Scale() != 6 || gotCost.Coefficient().Cmp(big.NewInt(want.micros)) != 0 {
				t.Errorf("%s = %d units, %s (scale %d); want %d units, %s (scale 6)", label, gotUnits, gotCost,
					gotCost.Scale(), want.units, fixtureDecimal(want.micros, 6))
			}
		}
		rawWindow := func(end time.Time) ckom.Fragment {
			return cksql.Build(" WHERE tenant = ", cksql.Param(ckom.String(), "a"), " AND ts >= ",
				cksql.Param(ckom.DateTime("UTC"), from), " AND ts < ", cksql.Param(ckom.DateTime("UTC"), end))
		}
		checkBilling := func(t *testing.T, end time.Time, eventsIngested []usage, wantTotal bill) {
			t.Helper()
			byMeter := make(map[string]bill)
			var oracle bill
			for _, event := range eventsIngested {
				if event.tenant == "a" && !event.at.Before(from) && event.at.Before(end) {
					micros := int64(event.units) * event.rate
					b := byMeter[event.meter]
					b.units += uint64(event.units)
					b.micros += micros
					byMeter[event.meter] = b
					oracle.units += uint64(event.units)
					oracle.micros += micros
				}
			}
			if oracle != wantTotal {
				t.Fatalf("fixture oracle = %+v; want %+v", oracle, wantTotal)
			}
			got, err := ckom.From(rollup).Where(ckom.Eq(tenant, "a"), ckom.Gte(bucket, from), ckom.Lt(bucket, end)).
				GroupBy(meter).WithTotals().OrderBy(ckom.Asc(meter)).
				Select3(meter, ckom.As(fn.Sum[uint64](units), "billable_units"), ckom.As(sumCost(cost), "rated_cost")).
				AllWithTotals(t.Context(), client)
			if err != nil {
				t.Fatal(err)
			}
			if !got.HasTotals || got.Totals.V1 != "" {
				t.Fatalf("expected a separate totals row with a default meter, got HasTotals=%t meter=%q", got.HasTotals, got.Totals.V1)
			}
			checkBill(t, "rollup totals", got.Totals.V2, got.Totals.V3, oracle)
			wantMeters := slices.Sorted(maps.Keys(byMeter))
			if len(got.Rows) != len(wantMeters) {
				t.Fatalf("got %d rollup rows; want meters %v", len(got.Rows), wantMeters)
			}
			for i, row := range got.Rows {
				if row.V1 != wantMeters[i] {
					t.Fatalf("meter row %d = %q; want %q", i, row.V1, wantMeters[i])
				}
				checkBill(t, row.V1, row.V2, row.V3, byMeter[row.V1])
			}
			var rawUnits uint64
			var rawCost cktype.Decimal
			if err := scanOne(t.Context(), client, cksql.Build("SELECT sum(units), sum(toDecimal128(cost, 6)) FROM ",
				events, rawWindow(end)), &rawUnits, &rawCost); err != nil {
				t.Fatal(err)
			}
			checkBill(t, "raw totals", rawUnits, rawCost, oracle)
		}
		t.Run("api_minute", func(t *testing.T) { checkBilling(t, apiEnd, fixture, bill{10, 30}) })
		t.Run("multiple_meters", func(t *testing.T) { checkBilling(t, to, fixture, bill{14, 1_000_030}) })

		for _, control := range []struct {
			tenant string
			at     time.Time
			want   bill
		}{{"a", to, bill{99, 297}}, {"b", from, bill{1, 1_000_000}}} {
			var gotUnits uint64
			var gotCost cktype.Decimal
			must(scanOne(ctx, client, cksql.Build("SELECT sum(units), sum(cost) FROM ", rollup,
				" WHERE meter = 'api' AND tenant = ", cksql.Param(ckom.String(), control.tenant),
				" AND bucket = ", cksql.Param(ckom.DateTime("UTC"), control.at)), &gotUnits, &gotCost))
			checkBill(t, fmt.Sprintf("tenant %s bucket %s", control.tenant, control.at), gotUnits, gotCost, control.want)
		}

		t.Run("timezone_boundaries", func(t *testing.T) {
			for _, zone := range []string{"UTC", "Asia/Shanghai", "America/New_York"} {
				loc, err := time.LoadLocation(zone)
				if err != nil {
					t.Fatal(err)
				}
				tz := cksql.Param(ckom.String(), zone)
				for _, event := range []usage{fixture[5], fixture[0], fixture[1], fixture[3], fixture[4]} {
					var micros int64
					var day cktype.Date
					var minuteEpoch uint32
					var wallMinute string
					query := cksql.Build("WITH toTimeZone(ts, ", tz, ") AS local_ts, toStartOfMinute(local_ts) AS minute ",
						"SELECT toUnixTimestamp64Micro(ts), toDate(local_ts), toUnixTimestamp(minute), ",
						"formatDateTime(minute, '%F %H:%i') FROM ", events, " WHERE event_id = ", event.id)
					if err := scanOne(t.Context(), client, query, &micros, &day, &minuteEpoch, &wallMinute); err != nil {
						t.Fatal(err)
					}
					wantDay, wantMinute := event.at.In(loc).Format(time.DateOnly), event.at.Truncate(time.Minute).Unix()
					wantWallMinute := event.at.In(loc).Format("2006-01-02 15:04")
					if micros != event.at.UnixMicro() || day.String() != wantDay || int64(minuteEpoch) != wantMinute || wallMinute != wantWallMinute {
						t.Errorf("%s event %d got micros=%d day=%s minute=%d (%s); want %d, %s, %d (%s)",
							zone, event.id, micros, day, minuteEpoch, wallMinute, event.at.UnixMicro(), wantDay, wantMinute, wantWallMinute)
					}
				}
			}
		})

		t.Run("duplicate_delivery", func(t *testing.T) {
			// The incremental MV bills both deliveries. Reconciliation can collapse identical replays by tenant/event_id.
			insert(t, fixture[0])
			checkBilling(t, apiEnd, append(slices.Clone(fixture), fixture[0]), bill{13, 39})
			var dedupUnits uint64
			var dedupCost cktype.Decimal
			query := cksql.Build("SELECT sum(event_units), sum(event_cost) FROM (SELECT any(units) AS event_units, ",
				"any(toDecimal128(cost, 6)) AS event_cost FROM ", events, rawWindow(apiEnd), " GROUP BY event_id)")
			if err := scanOne(t.Context(), client, query, &dedupUnits, &dedupCost); err != nil {
				t.Fatal(err)
			}
			checkBill(t, "event-ID replay reconciliation", dedupUnits, dedupCost, bill{10, 30})
		})

		t.Run("tenant_row_policy", func(t *testing.T) {
			ctx := t.Context()
			exec := func(query ckom.Fragment) {
				t.Helper()
				if err := client.ExecFragment(ctx, query); err != nil {
					t.Fatal(err)
				}
			}
			checkTenants := func(reader *ckom.Client, want []string) {
				t.Helper()
				var got []string
				if err := scanOne(ctx, reader, cksql.Build("SELECT arraySort(groupUniqArray(tenant)) FROM ", rollup), &got); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Fatalf("visible tenants = %v; want %v", got, want)
				}
			}
			checkTenants(client, []string{"a", "b"})

			userName := uniqueTempName("metering_tenant")
			user := cksql.Identifier(userName)
			policy := cksql.Identifier(uniqueTempName("metering_policy"))
			password := rand.Text()
			hash := fmt.Sprintf("'%x'", sha256.Sum256([]byte(password)))
			cleanup(t, cksql.Build("DROP USER IF EXISTS ", user))
			exec(cksql.Build("CREATE USER ", user, " IDENTIFIED WITH sha256_hash BY ", hash))
			cleanup(t, cksql.Build("DROP ROW POLICY IF EXISTS ", policy, " ON ", rollup))
			exec(cksql.Build("CREATE ROW POLICY ", policy, " ON ", rollup, " FOR SELECT USING tenant = 'a' TO ", user))
			exec(cksql.Build("GRANT SELECT ON ", rollup, " TO ", user))
			cfg := baseConfig(protocol, db)
			cfg.Auth = ckom.Auth{Username: userName, Password: password}
			tenantClient := openClient(t, cfg)
			checkTenants(tenantClient, []string{"a"})
		})
	})
}
