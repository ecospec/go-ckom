//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryCDC(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		db := os.Getenv("CKOM_E2E_DATABASE")
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		cleanup := func(query ckom.Fragment) {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := client.ExecFragment(ctx, query); err != nil {
					t.Errorf("CDC cleanup: %v", err)
				}
			})
		}

		type changeColumns struct {
			tenant  ckom.WritableCol[string]
			id      ckom.WritableCol[uint64]
			day     ckom.WritableCol[cktype.Date]
			version ckom.WritableCol[uint64]
			deleted ckom.WritableCol[uint8]
			amount  ckom.WritableCol[cktype.Decimal]
		}
		amountType := ckom.Decimal(18, 2)
		ttl := cksql.Expr(cksql.Raw("order_day + INTERVAL 400 DAY"), ckom.Date())
		granularity := []ckom.Setting{ckom.SettingKV("index_granularity", 8192)}
		ordersBuilder := ckom.NewTableBuilderIn(db, uniqueTempName("orders_cdc"), ckom.NewReplacingMergeTree("_version", "_is_deleted"))
		o := changeColumns{
			tenant:  addColumn(ordersBuilder, "tenant", ckom.String()),
			id:      addColumn(ordersBuilder, "id", ckom.UInt64()),
			day:     addColumn(ordersBuilder, "order_day", ckom.Date()),
			version: addColumn(ordersBuilder, "_version", ckom.UInt64()),
			deleted: addColumn(ordersBuilder, "_is_deleted", ckom.UInt8()),
			amount:  ckom.AddColumn(ordersBuilder, ckom.Column("amount", amountType).Codec(ckom.CodecZSTD(1))),
		}
		orders := ordersBuilder.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(o.day)},
			OrderBy:     []ckom.AnyExpr{o.tenant, o.day, o.id},
			TTL:         []ckom.AnyExpr{ttl},
			Settings:    granularity,
			Indices:     []ckom.IndexDef{ckom.Index("order_day_mm", o.day, "minmax", 1)},
		})

		statesBuilder := ckom.NewTableBuilderIn(db, uniqueTempName("order_states"), ckom.NewAggregatingMergeTree())
		stateTenant := addColumn(statesBuilder, "tenant", ckom.String())
		stateDay := addColumn(statesBuilder, "order_day", ckom.Date())
		stateID := addColumn(statesBuilder, "id", ckom.UInt64())
		addColumn(statesBuilder, "latest", ckom.AggregateFunction[ckom.Pair[uint8, cktype.Decimal]](
			"argMax", ckom.Tuple2(ckom.UInt8(), amountType), ckom.UInt64()))
		states := statesBuilder.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(stateDay)},
			OrderBy:     []ckom.AnyExpr{stateTenant, stateDay, stateID},
			TTL:         []ckom.AnyExpr{ttl},
			Settings:    granularity,
		})
		view := ckom.NewMaterializedViewIn(db, uniqueTempName("order_states_mv"), ckom.MaterializedViewOptions{
			To: states,
			Select: ckom.From(orders).Select(o.tenant, o.day, o.id,
				ckom.As(fn.ArgMaxState(fn.Tuple2(o.deleted, o.amount), o.version), "latest")).
				GroupBy(o.tenant, o.day, o.id),
		})

		cleanup(cksql.Build("DROP TABLE IF EXISTS ", orders, " SYNC"))
		must(client.CreateTable(ctx, orders))
		// Keep physical versions available to raw argMax and to the duplicate-delivery assertion.
		cleanup(cksql.Build("SYSTEM START MERGES ", orders))
		must(client.ExecFragment(ctx, cksql.Build("SYSTEM STOP MERGES ", orders)))
		cleanup(cksql.Build("DROP TABLE IF EXISTS ", states, " SYNC"))
		must(client.CreateTable(ctx, states))
		cleanup(cksql.Build("DROP TABLE IF EXISTS ", view, " SYNC"))
		must(client.CreateMaterializedView(ctx, view))

		var day cktype.Date
		must(scanOne(ctx, client, cksql.Raw("SELECT toDate(now('UTC')) - 1"), &day))
		type orderKey struct {
			tenant string
			day    cktype.Date
			id     uint64
		}
		type change struct {
			key     orderKey
			version uint64
			deleted uint8
			cents   int64
		}
		writeRows := func(cols changeColumns, changes []change) [][]ckom.Assignment {
			rows := make([][]ckom.Assignment, 0, len(changes))
			for _, ch := range changes {
				rows = append(rows, []ckom.Assignment{
					ckom.Value(cols.tenant, ch.key.tenant), ckom.Value(cols.id, ch.key.id), ckom.Value(cols.day, ch.key.day),
					ckom.Value(cols.version, ch.version), ckom.Value(cols.deleted, ch.deleted),
					ckom.Value(cols.amount, fixtureDecimal(ch.cents, 2)),
				})
			}
			return rows
		}
		syncInsert := ckom.WithExecSettings(ckom.Settings{"async_insert": 0, "insert_deduplicate": 0})
		order1, order2, order3 := orderKey{"a", day, 1}, orderKey{"a", day, 2}, orderKey{"a", day, 3}
		control := orderKey{"b", day, 1}
		history := []change{{order1, 2, 0, 1_200}, {order2, 3, 1, 0}, {control, 9, 0, 9_900}}
		must(ckom.Insert(orders).ValuesRows(writeRows(o, history)...).Exec(ctx, client, syncInsert))

		reader := openClient(t, baseConfig(protocol, db))
		late := []change{{order1, 1, 0, 1_000}, {order2, 2, 0, 5_000}, {order3, 1, 0, 500}}
		_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
			stageBuilder := ckom.NewTableBuilder(uniqueTempName("cdc_staging"), ckom.NewMemory())
			stage := changeColumns{
				tenant:  addColumn(stageBuilder, "tenant", ckom.String()),
				id:      addColumn(stageBuilder, "id", ckom.UInt64()),
				day:     addColumn(stageBuilder, "order_day", ckom.Date()),
				version: addColumn(stageBuilder, "_version", ckom.UInt64()),
				deleted: addColumn(stageBuilder, "_is_deleted", ckom.UInt8()),
				amount:  addColumn(stageBuilder, "amount", amountType),
			}
			staging := stageBuilder.Build()
			if err := session.CreateTemporaryTable(ctx, staging); err != nil {
				return struct{}{}, fmt.Errorf("create staging: %w", err)
			}
			if err := ckom.Insert(staging).ValuesRows(writeRows(stage, late)...).Exec(ctx, session, syncInsert); err != nil {
				return struct{}{}, fmt.Errorf("write staging: %w", err)
			}
			count, err := ckom.From(staging).Select1(fn.Count()).One(ctx, session)
			if err != nil || count != uint64(len(late)) {
				return struct{}{}, fmt.Errorf("staging inside session: count=%d, err=%v; want %d rows", count, err, len(late))
			}
			err = scanOne(ctx, reader, cksql.Build("SELECT count() FROM ", staging), &count)
			if chErr, ok := ckom.AsClickHouseError(err); !ok || chErr.ClickHouseCode != 60 { // UNKNOWN_TABLE
				return struct{}{}, fmt.Errorf("staging on independent client: got %v, want UNKNOWN_TABLE", err)
			}
			backfill := ckom.From(staging).Select(stage.tenant, stage.id, stage.day, stage.version, stage.deleted, stage.amount)
			if err := ckom.InsertFromSelect(orders, backfill, o.tenant, o.id, o.day, o.version, o.deleted, o.amount).
				Exec(ctx, session, syncInsert); err != nil {
				return struct{}{}, fmt.Errorf("copy staging into CDC table: %w", err)
			}
			return struct{}{}, nil
		}, ckom.WithSessionCleanupTimeout(15*time.Second), ckom.WithSessionOnCleanupError(func(errs []error, _ string) {
			t.Errorf("CDC staging cleanup: %v", errs)
		}))
		must(err)
		history = append(history, late...)

		checkCurrent := func(t *testing.T, wantTenantACents int64) {
			t.Helper()
			latest := make(map[orderKey]change)
			for _, ch := range history {
				if prev, ok := latest[ch.key]; !ok || ch.version > prev.version {
					latest[ch.key] = ch
				} else if ch.version == prev.version && ch != prev {
					t.Fatalf("ambiguous fixture versions for %+v: %+v and %+v", ch.key, prev, ch)
				}
			}
			for _, scope := range []struct {
				tenant string
				cents  int64
			}{{"a", wantTenantACents}, {"b", 9_900}} {
				want := make(map[orderKey]int64)
				for key, ch := range latest {
					if key.tenant == scope.tenant && ch.deleted == 0 {
						want[key] = ch.cents
					}
				}
				predicate := cksql.Param(ckom.String(), scope.tenant)
				for _, read := range []struct {
					name  string
					query ckom.Fragment
				}{
					{"FINAL", cksql.Build("SELECT order_day, id, amount FROM ", orders,
						" FINAL WHERE tenant = ", predicate, " AND _is_deleted = 0 ORDER BY id, order_day")},
					{"raw argMax", cksql.Build("SELECT order_day, id, state.2 AS amount FROM (SELECT order_day, id, ",
						"argMax(tuple(_is_deleted, amount), _version) AS state FROM ", orders, " WHERE tenant = ", predicate,
						" GROUP BY tenant, order_day, id) WHERE state.1 = 0 ORDER BY id, order_day")},
					{"MV argMaxMerge", cksql.Build("SELECT order_day, id, state.2 AS amount FROM (SELECT order_day, id, ",
						"argMaxMerge(latest) AS state FROM ", states, " WHERE tenant = ", predicate,
						" GROUP BY tenant, order_day, id) WHERE state.1 = 0 ORDER BY id, order_day")},
				} {
					t.Run(scope.tenant+"/"+read.name, func(t *testing.T) {
						rows, err := reader.RawQueryFragment(t.Context(), read.query)
						if err != nil {
							t.Fatal(err)
						}
						defer rows.Close()
						got := make(map[orderKey]int64)
						var total int64
						for rows.Next() {
							key := orderKey{tenant: scope.tenant}
							var amount cktype.Decimal
							if err := rows.ScanRow(&key.day, &key.id, &amount); err != nil {
								t.Fatal(err)
							}
							if _, exists := got[key]; exists {
								t.Fatalf("duplicate logical order %+v", key)
							}
							coefficient := amount.Coefficient()
							if amount.Scale() != 2 || !coefficient.IsInt64() {
								t.Fatalf("order %+v amount %s has coefficient %s and scale %d", key, amount, coefficient, amount.Scale())
							}
							cents := coefficient.Int64()
							got[key] = cents
							total += cents
						}
						if err := rows.Err(); err != nil {
							t.Fatal(err)
						}
						if !maps.Equal(got, want) || total != scope.cents {
							t.Fatalf("orders in cents = %v, total %d; want %v, total %d", got, total, want, scope.cents)
						}
					})
				}
			}
		}
		t.Run("late_backfill", func(t *testing.T) { checkCurrent(t, 1_700) })

		resurrected := change{order2, 4, 0, 4_250}
		must(ckom.Insert(orders).ValuesRows(writeRows(o, []change{resurrected})...).Exec(ctx, client, syncInsert))
		history = append(history, resurrected)
		t.Run("higher_live_version", func(t *testing.T) { checkCurrent(t, 5_950) })

		must(ckom.Insert(orders).ValuesRows(writeRows(o, []change{resurrected})...).Exec(ctx, client, syncInsert))
		history = append(history, resurrected)
		var deliveries uint64
		must(scanOne(ctx, reader, cksql.Build("SELECT count() FROM ", orders,
			" WHERE tenant = 'a' AND id = 2 AND _version = 4"), &deliveries))
		if deliveries != 2 {
			t.Fatalf("version 4 has %d physical deliveries; want 2", deliveries)
		}
		t.Run("identical_replay", func(t *testing.T) { checkCurrent(t, 5_950) })
	})
}
