//go:build e2e

package e2e_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func rww_withDB(t *testing.T, slug string, poolSize int, run func(*testing.T, *ckom.Client)) {
	t.Helper()
	requireE2E(t)
	for _, transport := range []struct {
		name     string
		protocol ckom.Protocol
	}{
		{"http", ckom.ProtocolHTTP},
		{"native", ckom.ProtocolNative},
	} {
		t.Run(transport.name, func(t *testing.T) {
			db := uniqueTempName("ckom_rw_" + slug)
			admin := openClient(t, baseConfig(transport.protocol, "default"))
			name := cksql.Identifier(db)
			rww_must(t, admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", name)))
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", name, " SYNC")); err != nil {
					t.Error(err)
				}
			})
			cfg := baseConfig(transport.protocol, db)
			cfg.Pool.MaxOpenConns, cfg.Pool.MaxIdleConns = poolSize, poolSize
			cfg.Pool.MaxConnsPerHost, cfg.Pool.MaxIdleConnsPerHost = poolSize, poolSize
			client := openClient(t, cfg, func(cfg *ckom.Config) { cfg.Settings["async_insert"] = 0 })
			run(t, client)
		})
	}
}

func rww_must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rww_count(t *testing.T, client *ckom.Client, query ckom.QueryRows[uint64], want uint64) {
	t.Helper()
	got, err := query.One(t.Context(), client)
	if err != nil || got != want {
		t.Fatalf("row count = %d, want %d (error: %v)", got, want, err)
	}
}

func rww_rejected(t *testing.T, err error, code int, name string) {
	t.Helper()
	e, ok := errors.AsType[*ckom.Error](err)
	if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.ExecutionState != ckom.ExecutionStateRejected ||
		e.ClickHouseCode == 0 || (code != 0 && (e.ClickHouseCode != code || e.ClickHouseName != name)) {
		t.Fatalf("wanted server rejection (%d %s), got %#v (error: %v)", code, name, e, err)
	}
	if classification := ckom.ClassifyError(err); classification.ErrorType == "" {
		t.Fatalf("server rejection had no classification: %v", err)
	}
}

func rww_validation(t *testing.T, err error) {
	t.Helper()
	e, ok := errors.AsType[*ckom.Error](err)
	if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
		t.Fatalf("wanted pre-send validation error, got %v", err)
	}
}

func TestRealWorld25_BatchRejectedServerErrorNeverSilent(t *testing.T) {
	rww_withDB(t, "rejected", 1, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("check_values", ckom.Memory{})
		val := addColumn(b, "val", ckom.Int64())
		table := b.Build()
		rww_must(t, client.Exec(ctx, "CREATE TABLE check_values (val Int64, CONSTRAINT ck_pos CHECK val > 0) ENGINE = Memory"))
		rww_must(t, client.Exec(ctx, "CREATE TABLE missing_column (present Int64) ENGINE = Memory"))

		missing := ckom.NewTableBuilder("unknown_table", ckom.Memory{})
		addColumn(missing, "val", ckom.Int64())
		mismatch := ckom.NewTableBuilder("missing_column", ckom.Memory{})
		addColumn(mismatch, "val", ckom.Int64())

		for _, tc := range []struct {
			name   string
			table  ckom.Table[ckom.Memory]
			writer *ckom.Client
			value  int64
			code   int
			detail string
		}{
			{"unknown_table", missing.Build(), client, 1, 60, "UNKNOWN_TABLE"},
			{"constraint", table, client, -1, 0, ""},
			{"readonly", table, client.WithSettings(ckom.Settings{"readonly": 1}), 1, 164, "READONLY"},
			{"missing_column", mismatch.Build(), client, 1, 16, "NO_SUCH_COLUMN_IN_TABLE"},
		} {
			for _, flush := range []bool{false, true} {
				mode := "send"
				if flush {
					mode = "flush_then_send"
				}
				t.Run(tc.name+"/"+mode, func(t *testing.T) {
					ctx := t.Context()
					t.Cleanup(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						if err := checkConnection(ctx, client); err != nil {
							t.Errorf("pool after rejection: %v", err)
						}
					})
					batch, err := ckom.Batch(ctx, tc.writer, tc.table)
					if err == nil {
						defer batch.Abort(ctx)
						rww_must(t, batch.AppendRow(tc.value))
						if flush {
							err = batch.Flush(ctx)
						}
						if err == nil {
							err = batch.Send(ctx)
						}
					}
					rww_rejected(t, err, tc.code, tc.detail)
				})
			}
		}
		rww_count(t, client, ckom.From(table).Where(ckom.Lte(val, 0)).CountRows(), 0)
		rww_must(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			return batch.AppendRow(int64(42))
		}))
		rww_count(t, client, ckom.From(table).CountRows(), 1)
	})
}

func TestRealWorld26_BatchEmptyCheckpointRollbackAndDoubleClose(t *testing.T) {
	rww_withDB(t, "checkpoint", 2, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("events", ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt32())
		label := addColumn(b, "label", ckom.String())
		table := b.Build()
		rww_must(t, client.CreateTable(ctx, table))
		count := ckom.From(table).CountRows()

		empty, err := ckom.Batch(ctx, client, table)
		rww_must(t, err)
		defer empty.Abort(ctx)
		rww_must(t, empty.Flush(ctx))
		rww_must(t, empty.Send(ctx))
		rww_count(t, client, count, 0)

		emptyTyped, err := ckom.NewTypedBatch(ctx, client, table)
		rww_must(t, err)
		defer emptyTyped.Abort(ctx)
		rww_must(t, emptyTyped.Flush(ctx))
		rww_must(t, emptyTyped.Send(ctx))
		rww_count(t, client, count, 0)

		typed, err := ckom.NewTypedBatch(ctx, client, table)
		rww_must(t, err)
		defer typed.Abort(ctx)
		ids, err := ckom.BindBatchColumn(typed, id)
		rww_must(t, err)
		labels, err := ckom.BindBatchColumn(typed, label)
		rww_must(t, err)

		cp := typed.Checkpoint()
		rww_must(t, ids.Append(900))
		rww_validation(t, typed.CommitRow(cp))
		rww_must(t, typed.Rollback(cp))
		rww_must(t, ids.Append(901))
		rww_must(t, labels.Append("discard"))
		rww_must(t, typed.CommitRow(cp))
		rww_must(t, typed.Rollback(cp))

		var next uint32 = 1
		for _, size := range []int{100, 150, 50} {
			stale := typed.Checkpoint()
			for range size {
				cp := typed.Checkpoint()
				rww_must(t, ids.Append(next))
				rww_must(t, labels.Append(fmt.Sprintf("row-%d", next)))
				rww_must(t, typed.CommitRow(cp))
				next++
			}
			if got := typed.Rows(); got != size {
				t.Fatalf("buffer has %d rows, want %d", got, size)
			}
			rww_must(t, typed.Flush(ctx))
			fresh := typed.Checkpoint()
			rww_must(t, ids.Append(905))
			rww_must(t, labels.Append("discard after flush"))
			rww_validation(t, typed.CommitRow(stale))
			rww_validation(t, typed.Rollback(stale))
			rww_must(t, typed.Rollback(fresh))
		}
		rww_must(t, typed.Send(ctx))
		rww_must(t, typed.Send(ctx))
		rww_must(t, typed.Abort(ctx))
		rww_validation(t, typed.Flush(ctx))
		rww_validation(t, empty.AppendRow(uint32(902), "sent"))
		rww_validation(t, empty.Flush(ctx))

		aborted, err := ckom.Batch(ctx, client, table)
		rww_must(t, err)
		defer aborted.Abort(ctx)
		rww_must(t, aborted.AppendRow(uint32(903), "aborted"))
		rww_must(t, aborted.Abort(ctx))
		rww_must(t, aborted.Abort(ctx))
		rww_validation(t, aborted.AppendRow(uint32(904), "closed"))
		if err := aborted.Flush(ctx); !ckom.IsClickHouseError(err) {
			t.Fatalf("Flush on an aborted batch returned %v, want a structured error", err)
		}

		saved, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select2(id, label).All(ctx, client)
		rww_must(t, err)
		if len(saved) != 300 {
			t.Fatalf("persisted %d rows, want 300", len(saved))
		}
		for i, row := range saved {
			if row.V1 != uint32(i+1) || row.V2 != fmt.Sprintf("row-%d", i+1) {
				t.Fatalf("row %d = %+v", i, row)
			}
		}
		rows, err := client.QueryRaw(ctx, "SELECT id FROM events ORDER BY id")
		rww_must(t, err)
		if !rows.Next() {
			t.Errorf("RawRows did not return the first row: %v", rows.Err())
		}
		rww_must(t, rows.Close())
		rww_must(t, rows.Close())
		rww_must(t, checkConnection(ctx, client))
	})
}

func TestRealWorld27_AsyncInsertSyncWaitAndDeduplication(t *testing.T) {
	rww_withDB(t, "async", 2, func(t *testing.T, client *ckom.Client) {
		for _, mode := range []string{"values", "json", "batch"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				b := ckom.NewTableBuilder("events_"+mode, ckom.NewMergeTree())
				id := addColumn(b, "id", ckom.UInt64())
				token := addColumn(b, "token", ckom.String())
				amount := addColumn(b, "amount", ckom.Int64())
				table := b.Build(ckom.TableOptions{
					OrderBy:  []ckom.AnyExpr{id},
					Settings: []ckom.Setting{ckom.SettingKV("non_replicated_deduplication_window", 100)},
				})
				rww_must(t, client.CreateTable(ctx, table))
				query := ckom.From(table).Select3(id, token, amount)
				for i, key := range []string{"tokA", "tokA", "tokB"} {
					settings := ckom.Settings{
						"async_insert": 1, "wait_for_async_insert": 1, "async_insert_deduplicate": 1,
						"insert_deduplication_token": key, "async_insert_busy_timeout_ms": 50,
					}
					switch mode {
					case "values":
						rww_must(t, ckom.Insert(table).Values(ckom.Value(id, 1), ckom.Value(token, "payload"),
							ckom.Value(amount, -42)).Exec(ctx, client, ckom.WithExecSettings(settings)))
					case "json":
						rww_must(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{
							{"id": uint64(1), "token": "payload", "amount": int64(-42)},
						}, ckom.WithExecSettings(settings)))
					case "batch":
						rww_must(t, seedBatch(ctx, client.WithSettings(settings), table, func(batch *ckom.BatchWriter) error {
							return batch.AppendRow(uint64(1), "payload", int64(-42))
						}))
					}
					rows, err := query.All(ctx, client)
					rww_must(t, err)
					want := []int{1, 1, 2}[i]
					if len(rows) != want {
						t.Fatalf("after token %q (attempt %d), immediately visible rows = %d, want %d", key, i+1, len(rows), want)
					}
					for _, row := range rows {
						if row.V1 != 1 || row.V2 != "payload" || row.V3 != -42 {
							t.Fatalf("stored row = %+v", row)
						}
					}
				}
			})
		}
	})
}

func TestRealWorld28_StructScanAndRowBinderZeroBleedAcrossNulls(t *testing.T) {
	rww_withDB(t, "nulls", 2, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("nullable_rows", ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt32())
		s := addColumn(b, "s", ckom.Nullable(ckom.String()))
		n := addColumn(b, "n", ckom.Nullable(ckom.Int64()))
		d := addColumn(b, "d", ckom.Nullable(ckom.Decimal(18, 4)))
		arr := addColumn(b, "arr", ckom.Array(ckom.String()))
		narr := addColumn(b, "narr", ckom.Array(ckom.Nullable(ckom.String())))
		mp := addColumn(b, "mp", ckom.Map(ckom.String(), ckom.Nullable(ckom.Int32())))
		lc := addColumn(b, "lc", ckom.LowCardinality(ckom.Nullable(ckom.String())))
		ts := addColumn(b, "ts", ckom.Nullable(ckom.DateTime64(3, "UTC")))
		table := b.Build()
		rww_must(t, client.CreateTable(ctx, table))

		type entries = []cktype.MapEntry[string, cktype.Option[int32]]
		amount := cktype.MustParseDecimal("-12345.6789")
		stamp := cktype.MustParseDateTime64("2026-06-01 12:34:56.789", 3)
		nullString := cktype.Null[string]()
		makeMap := func(i int) entries {
			return entries{{Key: "value", Value: cktype.Some(int32(i))}, {Key: "null", Value: cktype.Null[int32]()}}
		}
		rww_must(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for i := range 6 {
				if i%2 == 0 {
					label := fmt.Sprintf("present-%d", i)
					if err := batch.AppendRow(uint32(i), cktype.Some(label), cktype.Some(int64(-10-i)), cktype.Some(amount),
						[]string{label, "tail"}, []cktype.Option[string]{cktype.Some(label), nullString}, makeMap(i),
						cktype.Some("dictionary"), cktype.Some(stamp)); err != nil {
						return err
					}
				} else if err := batch.AppendRow(uint32(i), nullString, cktype.Null[int64](), cktype.Null[cktype.Decimal](),
					[]string{}, []cktype.Option[string]{}, entries{}, nullString, cktype.Null[cktype.DateTime64]()); err != nil {
					return err
				}
			}
			return nil
		}))

		type row struct {
			ID      uint32                  `db:"id"`
			String  *string                 `db:"s"`
			Number  *int64                  `db:"n"`
			Amount  *cktype.Decimal         `db:"d"`
			Array   []string                `db:"arr"`
			Nulls   []cktype.Option[string] `db:"narr"`
			Entries entries                 `db:"mp"`
			Mapping map[string]*int32       `db:"mapping"`
			Low     cktype.Option[string]   `db:"lc"`
			Time    *cktype.DateTime64      `db:"ts"`
		}
		check := func(t *testing.T, i int, got row) {
			t.Helper()
			if i >= 6 || got.ID != uint32(i) {
				t.Fatalf("row %d has id %d", i, got.ID)
			}
			if i%2 != 0 {
				if got.String != nil || got.Number != nil || got.Amount != nil || got.Time != nil || !got.Low.IsNull() ||
					len(got.Array)+len(got.Nulls)+len(got.Entries)+len(got.Mapping) != 0 {
					t.Fatalf("NULL row %d retained data: %+v", i, got)
				}
				return
			}
			label := fmt.Sprintf("present-%d", i)
			_, hasNullKey := got.Mapping["null"]
			if got.String == nil || *got.String != label || got.Number == nil || *got.Number != int64(-10-i) ||
				got.Amount == nil || !got.Amount.Equal(amount) || got.Amount.Scale() != 4 || got.Time == nil ||
				!got.Time.Equal(stamp) || got.Time.Precision() != 3 || got.Low != cktype.Some("dictionary") ||
				!slices.Equal(got.Array, []string{label, "tail"}) ||
				!slices.Equal(got.Nulls, []cktype.Option[string]{cktype.Some(label), nullString}) ||
				!slices.Equal(got.Entries, makeMap(i)) || len(got.Mapping) != 2 || !hasNullKey || got.Mapping["null"] != nil ||
				got.Mapping["value"] == nil || *got.Mapping["value"] != int32(i) {
				t.Fatalf("populated row %d decoded incorrectly: %+v", i, got)
			}
		}
		query := ckom.From(table).OrderBy(ckom.Asc(id))
		structs := query.ScanStructs[row](id, s, n, d, arr, narr, mp, ckom.As(mp, "mapping"), lc, ts)
		bound := query.SelectRow(func(b *ckom.RowBinder, r *row) {
			b.Bind(id, &r.ID)
			b.Bind(rww_decodeAs[*string](s), &r.String)
			b.Bind(rww_decodeAs[*int64](n), &r.Number)
			b.Bind(rww_decodeAs[*cktype.Decimal](d), &r.Amount)
			b.Bind(arr, &r.Array)
			b.Bind(narr, &r.Nulls)
			b.Bind(mp, &r.Entries)
			b.Bind(ckom.As(rww_decodeAs[map[string]*int32](mp), "mapping"), &r.Mapping)
			b.Bind(lc, &r.Low)
			b.Bind(rww_decodeAs[*cktype.DateTime64](ts), &r.Time)
		})
		for _, path := range []struct {
			name  string
			query ckom.QueryRows[row]
		}{{"structs", structs}, {"row_binder", bound}} {
			t.Run(path.name+"/all", func(t *testing.T) {
				rows, err := path.query.All(t.Context(), client)
				rww_must(t, err)
				if len(rows) != 6 {
					t.Fatalf("read %d rows, want 6", len(rows))
				}
				for i, row := range rows {
					check(t, i, row)
				}
			})
			t.Run(path.name+"/stream", func(t *testing.T) {
				i := 0
				for row, err := range path.query.Stream(t.Context(), client) {
					rww_must(t, err)
					check(t, i, row)
					i++
				}
				if i != 6 {
					t.Fatalf("streamed %d rows, want 6", i)
				}
			})
		}
		t.Run("raw_reused_destination", func(t *testing.T) {
			rows, err := client.QueryRaw(t.Context(), "SELECT id, s, n, d, arr, narr, mp, mp AS mapping, lc, ts FROM nullable_rows ORDER BY id")
			rww_must(t, err)
			defer rows.Close()
			var reused row
			i := 0
			for rows.Next() {
				rww_must(t, rows.ScanRow(&reused.ID, &reused.String, &reused.Number, &reused.Amount,
					&reused.Array, &reused.Nulls, &reused.Entries, &reused.Mapping, &reused.Low, &reused.Time))
				check(t, i, reused)
				i++
			}
			rww_must(t, rows.Err())
			if i != 6 {
				t.Fatalf("scanned %d rows, want 6", i)
			}
		})
	})
}

// RowBinder ties the destination type to its expression; preserve the SQL type while selecting a scan representation.
func rww_decodeAs[T any](expr ckom.AnyExpr) ckom.Expr[T] {
	typ, _ := ckom.ExprTypeInfo(expr)
	return ckom.RawExprWithTypeInfo[T](ckom.ExprFragment(expr), typ)
}

func TestRealWorld29_StreamEarlyBreakConnectionHealth(t *testing.T) {
	rww_withDB(t, "early_break", 2, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		number := ckom.RawExpr(cksql.Identifier("number"), ckom.UInt64())
		source := ckom.FromTableFn(fn.Numbers(50_000))
		payload := ckom.As(ckom.RawExpr(cksql.Raw("repeat('x', 256)"), ckom.String()), "payload")
		stream := source.Select2(number, payload)
		warm := ckom.FromTableFn(fn.Numbers(1)).Select1(number)
		n, err := warm.One(ctx, client)
		if err != nil || n != 0 {
			t.Fatalf("warm-up query = %d (error: %v)", n, err)
		}
		runtime.GC()
		baseline := runtime.NumGoroutine()

		for i := range 10 {
			var opts []ckom.ExecOption
			if i%2 == 0 {
				opts = []ckom.ExecOption{ckom.WithExecFormat("Native")}
			}
			seen := false
			for row, err := range stream.Stream(ctx, client, opts...) {
				rww_must(t, err)
				if row.V1 != 0 || row.V2 != strings.Repeat("x", 256) {
					t.Fatalf("stream %d returned unexpected first row: %+v", i, row)
				}
				seen = true
				break
			}
			if !seen {
				t.Fatalf("stream %d returned no rows", i)
			}
		}
		for i := range 20 {
			switch i % 3 {
			case 0:
				n, err := warm.One(ctx, client)
				if err != nil || n != 0 {
					t.Errorf("recovery One %d = %d (error: %v)", i, n, err)
				}
			case 1:
				q := ckom.FromTableFn(fn.Numbers(3)).OrderBy(ckom.Asc(number)).Select1(number)
				got, err := q.All(ctx, client)
				if err != nil || !slices.Equal(got, []uint64{0, 1, 2}) {
					t.Errorf("recovery All %d = %v (error: %v)", i, got, err)
				}
			case 2:
				if err := client.Exec(ctx, "SELECT throwIf(2 + 2 != 4)"); err != nil {
					t.Errorf("recovery Exec %d: %v", i, err)
				}
			}
		}
		// A two-socket HTTP pool may retain two read/write goroutine pairs.
		const slack = 4
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		for {
			runtime.GC()
			if got := runtime.NumGoroutine(); got <= baseline+slack {
				break
			}
			select {
			case <-tick.C:
			case <-deadline.C:
				t.Fatalf("goroutines after early breaks = %d, baseline %d, allowed growth %d", runtime.NumGoroutine(), baseline, slack)
			}
		}
	})
}

func TestRealWorld30_ContextCancelAndWatchdogPoolSafety(t *testing.T) {
	rww_withDB(t, "cancel", 4, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("events", ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt64())
		table := b.Build()
		rww_must(t, client.CreateTable(ctx, table))

		var wg sync.WaitGroup
		start := make(chan struct{})
		for worker := range 8 {
			wg.Go(func() {
				<-start
				for j := range 3 {
					i := worker*3 + j
					limit := time.Duration(1+i%15) * time.Millisecond
					opCtx, cancel := context.WithTimeout(ctx, limit)
					if i%4 < 2 {
						if i%4 == 0 {
							cancel()
						}
						err := client.Exec(opCtx, "SELECT sleepEachRow(0.01) FROM numbers(20)")
						if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("canceled SELECT %d: got %v, want context error", i, err)
						}
					} else {
						batch, err := ckom.Batch(opCtx, client, table)
						if err == nil {
							err = batch.AppendRow(uint64(i))
							if err == nil && i%4 == 2 {
								err = batch.Flush(opCtx)
								cancel()
							}
							if err == nil {
								err = batch.Send(opCtx)
							}
							_ = batch.Abort(ctx)
						}
						// A deadline-bound Send can finish before the timer fires.
						if (err != nil || i%4 == 2) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
							t.Errorf("canceled batch %d: got %v, want context error", i, err)
						}
					}
					cancel()
				}
			})
		}
		close(start)
		wg.Wait()

		clean := func(i int) {
			var n uint8
			if err := scanOne(ctx, client, cksql.Raw("SELECT toUInt8(7)"), &n); err != nil || n != 7 {
				t.Errorf("recovery SELECT %d = %d (error: %v)", i, n, err)
				return
			}
			want := uint64(100 + i)
			if err := seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error { return batch.AppendRow(want) }); err != nil {
				t.Errorf("recovery batch %d: %v", i, err)
				return
			}
			got, err := ckom.From(table).Where(ckom.Eq(id, want)).Select1(id).One(ctx, client)
			if err != nil || got != want {
				t.Errorf("recovery read %d = %d, want %d (error: %v)", i, got, want, err)
			}
		}
		for i := range 10 {
			clean(i)
		}
		for i := 10; i < 20; i++ {
			wg.Go(func() { clean(i) })
		}
		wg.Wait()
		rww_count(t, client, ckom.From(table).Where(ckom.Gte(id, 100)).CountRows(), 20)
	})
}

func TestRealWorld31_PerQuerySettingsNoPoolBleed(t *testing.T) {
	rww_withDB(t, "settings", 1, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("events", ckom.NewMergeTree())
		id := addColumn(b, "id", ckom.UInt64())
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		rww_must(t, client.CreateTable(ctx, table))
		zone := ckom.As(ckom.RawExpr(cksql.Raw("timezone()"), ckom.String()), "zone")
		// An epoch value keeps the instant unchanged when the session zone changes.
		wall := ckom.As(ckom.RawExpr(cksql.Raw("toString(toDateTime(toUInt32(1780272000)))"), ckom.String()), "wall")
		clock := ckom.FromTableFn(fn.Numbers(1)).Select2(zone, wall)
		checkClock := func(zone, wall string, opts ...ckom.ExecOption) {
			t.Helper()
			got, err := clock.One(ctx, client, opts...)
			if err != nil || got.V1 != zone || got.V2 != wall {
				t.Fatalf("timezone query = %+v, want (%s, %s) (error: %v)", got, zone, wall, err)
			}
		}
		checkClock("UTC", "2026-06-01 00:00:00")
		rww_must(t, client.Exec(ctx, "INSERT INTO events SELECT number + 1 FROM numbers(5)"))

		insert := ckom.Insert(table).Values(ckom.Value(id, 6))
		rww_rejected(t, insert.Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"readonly": 1})), 164, "READONLY")
		rww_must(t, insert.Exec(ctx, client))
		rww_count(t, client, ckom.From(table).CountRows(), 6)

		query := ckom.From(table).OrderBy(ckom.Asc(id)).Select1(id)
		_, err := query.All(ctx, client, ckom.WithExecSettings(ckom.Settings{"max_rows_to_read": 1, "read_overflow_mode": "throw"}))
		rww_rejected(t, err, 158, "TOO_MANY_ROWS")
		got, err := query.All(ctx, client)
		rww_must(t, err)
		if !slices.Equal(got, []uint64{1, 2, 3, 4, 5, 6}) {
			t.Fatalf("read after limit = %v, want IDs 1–6", got)
		}

		checkClock("Asia/Tokyo", "2026-06-01 09:00:00", ckom.WithExecSettings(ckom.Settings{"session_timezone": "Asia/Tokyo"}))
		checkClock("UTC", "2026-06-01 00:00:00")
	})
}

func TestRealWorld32_SqlCompatPreparedExecQueryAndNulls(t *testing.T) {
	rww_withDB(t, "sqlcompat", 1, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		db, err := sqlcompat.OpenDB(client, sqlcompat.WithSettings(ckom.Settings{"async_insert": 0}))
		rww_must(t, err)
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		_, err = db.ExecContext(ctx, "CREATE TABLE events (id UInt32, label Nullable(String), ts Nullable(DateTime64(3, 'UTC'))) ENGINE = Memory")
		rww_must(t, err)

		insert, err := db.PrepareContext(ctx, "INSERT INTO events SELECT ?, ?, ?")
		rww_must(t, err)
		defer insert.Close()
		stamp := time.Date(2026, 6, 1, 12, 34, 56, 789_000_000, time.UTC)
		alpha := sql.NullString{String: "alpha", Valid: true}
		timestamp := sql.NullTime{Time: stamp, Valid: true}
		_, err = insert.ExecContext(ctx, uint32(1), alpha, timestamp)
		rww_must(t, err)
		_, err = insert.ExecContext(ctx, uint32(2), sql.NullString{}, sql.NullTime{})
		rww_must(t, err)
		rww_must(t, insert.Close())

		query, err := db.PrepareContext(ctx, "SELECT id, label, ts FROM events WHERE id >= ? ORDER BY id")
		rww_must(t, err)
		defer query.Close()
		rows, err := query.QueryContext(ctx, uint32(1))
		rww_must(t, err)
		defer rows.Close()
		var id uint32
		var label sql.NullString
		var ts sql.NullTime
		for i := range 2 {
			if !rows.Next() {
				t.Fatalf("missing prepared row %d: %v", i+1, rows.Err())
			}
			rww_must(t, rows.Scan(&id, &label, &ts))
			if id != uint32(i+1) {
				t.Fatalf("row %d had id %d", i+1, id)
			}
			if i == 0 {
				if label != alpha || !ts.Valid || !ts.Time.Equal(stamp) || ts.Time.Location().String() != "UTC" {
					t.Fatalf("row 1 = (%+v, %+v), want (%+v, %+v)", label, ts, alpha, timestamp)
				}
			} else if label != (sql.NullString{}) || ts != (sql.NullTime{}) {
				t.Fatalf("row 2 retained values: (%+v, %+v)", label, ts)
			}
		}
		if rows.Next() {
			t.Fatal("unexpected extra row")
		}
		rww_must(t, rows.Err())
		rww_must(t, rows.Close())
		rww_must(t, query.Close())

		_, execErr := db.ExecContext(ctx, "SELECT 1; SELECT 2")
		bad, prepareErr := db.PrepareContext(ctx, "SELECT 1; DROP TABLE x")
		if bad != nil {
			rww_must(t, bad.Close())
		}
		for _, err := range []error{execErr, prepareErr} {
			if err == nil || !strings.Contains(err.Error(), "sqlcompat: SQL contains multiple statements") {
				t.Errorf("wanted sqlcompat pre-send rejection, got %v", err)
			}
		}
		rww_must(t, db.PingContext(ctx))
		for i := range 5 {
			var count uint64
			rww_must(t, db.QueryRowContext(ctx, "SELECT count() FROM events WHERE id >= ?", uint32(1)).Scan(&count))
			if count != 2 {
				t.Fatalf("recovery query %d count = %d, want 2", i, count)
			}
		}
	})
}

func TestRealWorld33_MutationsSyncLightweightDeleteAndPartitionSwap(t *testing.T) {
	rww_withDB(t, "mutations", 2, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		makeTable := func(name string) (ckom.Table[ckom.MergeTree], ckom.WritableCol[uint32], ckom.WritableCol[uint32], ckom.WritableCol[string]) {
			b := ckom.NewTableBuilder(name, ckom.NewMergeTree())
			p := addColumn(b, "p", ckom.UInt32())
			id := addColumn(b, "id", ckom.UInt32())
			label := addColumn(b, "label", ckom.String())
			return b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{p, id}, PartitionBy: []ckom.AnyExpr{p}}), p, id, label
		}
		table, p, id, label := makeTable("events")
		staging, stageP, stageID, stageLabel := makeTable("staging")
		rww_must(t, client.CreateTable(ctx, table))
		rww_must(t, client.CreateTable(ctx, staging))
		rww_must(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for i := range uint32(8) {
				if err := batch.AppendRow(i/4+1, i+1, "original"); err != nil {
					return err
				}
			}
			return nil
		}))
		source := ckom.From(table)
		deletion := ckom.Settings{"mutations_sync": 1}
		if _, ok := e2eCapabilities.DefaultSettings["lightweight_deletes_sync"]; ok {
			deletion["lightweight_deletes_sync"] = 1
		}
		rww_must(t, client.Exec(ctx, "DELETE FROM events WHERE id IN (2, 6)", ckom.WithExecSettings(deletion)))
		rww_count(t, client, source.Where(ckom.In(id, []uint32{2, 6})).CountRows(), 0)
		rww_count(t, client, source.CountRows(), 6)

		rww_must(t, client.Exec(ctx, "ALTER TABLE events UPDATE label = 'updated' WHERE id = 3 SETTINGS mutations_sync = 1"))
		got, err := source.Where(ckom.Eq(id, 3)).Select1(label).One(ctx, client)
		if err != nil || got != "updated" {
			t.Fatalf("updated label = %q (error: %v)", got, err)
		}

		replacementID := ckom.As(ckom.RawExpr(cksql.Build("toUInt32(if(", id, " = 5, 101, ", id, " + 95))"), ckom.UInt32()), "id")
		replacementLabel := ckom.As(ckom.Literal(ckom.String(), "replacement"), "label")
		replacement := source.Where(ckom.Eq(p, 2)).Select(p, replacementID, replacementLabel)
		rww_must(t, ckom.InsertFromSelect(staging, replacement, stageP, stageID, stageLabel).Exec(ctx, client))
		rww_must(t, client.Exec(ctx, "ALTER TABLE events REPLACE PARTITION 2 FROM staging"))
		rows, err := source.OrderBy(ckom.Asc(p), ckom.Asc(id)).Select3(p, id, label).All(ctx, client)
		rww_must(t, err)
		want := []ckom.Row3[uint32, uint32, string]{
			{V1: 1, V2: 1, V3: "original"}, {V1: 1, V2: 3, V3: "updated"}, {V1: 1, V2: 4, V3: "original"},
			{V1: 2, V2: 101, V3: "replacement"}, {V1: 2, V2: 102, V3: "replacement"}, {V1: 2, V2: 103, V3: "replacement"},
		}
		if !slices.Equal(rows, want) {
			t.Fatalf("after REPLACE PARTITION = %+v, want %+v", rows, want)
		}
	})
}

func TestRealWorld34_KeysetCursorPaginationUnderConcurrentWrites(t *testing.T) {
	rww_withDB(t, "keyset", 4, func(t *testing.T, client *ckom.Client) {
		ctx, cancel := context.WithCancel(t.Context())
		var writers sync.WaitGroup
		defer func() {
			cancel()
			writers.Wait()
		}()

		b := ckom.NewTableBuilder("events", ckom.NewMergeTree())
		ts := addColumn(b, "ts", ckom.DateTime64(3, "UTC"))
		id := addColumn(b, "id", ckom.UInt64())
		tag := addColumn(b, "tag", ckom.String())
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{ts, id}})
		rww_must(t, client.CreateTable(ctx, table))

		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		cutoff, err := cktype.NewDateTime64(start.Add(time.Hour), 3)
		rww_must(t, err)
		want := make([]ckom.Row3[cktype.DateTime64, uint64, string], 200)
		for i := range want {
			ts, err := cktype.NewDateTime64(start.Add(time.Duration(i/2*2)*time.Second), 3)
			rww_must(t, err)
			want[i] = ckom.Row3[cktype.DateTime64, uint64, string]{V1: ts, V2: uint64(i + 1), V3: fmt.Sprintf("history-%d", i)}
		}
		rww_must(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for _, row := range want {
				if err := batch.AppendRow(row.V1, row.V2, row.V3); err != nil {
					return err
				}
			}
			return nil
		}))

		const writerCount = 3
		startWrites, continueWrites := make(chan struct{}), make(chan struct{})
		firstWrites := make(chan error, writerCount)
		for worker := range writerCount {
			writers.Go(func() {
				select {
				case <-startWrites:
				case <-ctx.Done():
					return
				}
				for chunk := range 5 {
					err := seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
						for n := range 10 {
							futureID := uint64(201 + worker*50 + chunk*10 + n)
							if err := batch.AppendRow(cutoff, futureID, "future"); err != nil {
								return err
							}
						}
						return nil
					})
					if chunk == 0 {
						firstWrites <- err
						select {
						case <-continueWrites:
						case <-ctx.Done():
							return
						}
					}
					if err != nil {
						t.Errorf("writer %d chunk %d: %v", worker, chunk, err)
						return
					}
				}
			})
		}

		history := ckom.From(table).Where(ckom.Lt(ts, cutoff)).OrderBy(ckom.Asc(ts), ckom.Asc(id)).Limit(17)
		seen := 0
		page := history
		for pageIndex := 0; ; pageIndex++ {
			rows, err := page.Select3(ts, id, tag).All(ctx, client)
			rww_must(t, err)
			for _, row := range rows {
				if seen >= len(want) || !row.V1.Equal(want[seen].V1) || row.V2 != want[seen].V2 || row.V3 != want[seen].V3 {
					t.Fatalf("historical row at index %d = %+v", seen, row)
				}
				seen++
			}
			if pageIndex == 0 && len(rows) == 17 {
				// Commit new rows between pages, then keep the writers running as the reader advances.
				close(startWrites)
				for range writerCount {
					rww_must(t, <-firstWrites)
				}
				close(continueWrites)
			}
			if len(rows) < 17 {
				break
			}
			last := rows[len(rows)-1]
			page = history.Where(ckom.Or(ckom.Gt(ts, last.V1), ckom.And(ckom.Eq(ts, last.V1), ckom.Gt(id, last.V2))))
		}
		writers.Wait()
		if seen != len(want) {
			t.Fatalf("paginated %d historical rows, want %d", seen, len(want))
		}
		rww_count(t, client, ckom.From(table).Where(ckom.Gte(ts, cutoff)).CountRows(), 150)
	})
}

func TestRealWorld35_ConcurrentSessionsSameTempTableName(t *testing.T) {
	rww_withDB(t, "session", 20, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("staging", ckom.Memory{})
		tenant := addColumn(b, "tenant_id", ckom.UInt32())
		marker := addColumn(b, "marker", ckom.String())
		staging := b.Build()
		query := ckom.From(staging).OrderBy(ckom.Asc(marker)).Select2(tenant, marker)

		const sessions = 16
		ready, read := make(chan struct{}, sessions), make(chan struct{})
		var wg sync.WaitGroup
		for idx := range sessions {
			wg.Go(func() {
				reachedRead := false
				_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
					if err := session.CreateTemporaryTable(ctx, staging); err != nil {
						return struct{}{}, err
					}
					first, second := fmt.Sprintf("tenant-%02d-a", idx), fmt.Sprintf("tenant-%02d-b", idx)
					err := ckom.Insert(staging).
						Values(ckom.Value(tenant, uint32(idx)), ckom.Value(marker, first)).
						Values(ckom.Value(tenant, uint32(idx)), ckom.Value(marker, second)).Exec(ctx, session)
					if err != nil {
						return struct{}{}, err
					}
					reachedRead = true
					ready <- struct{}{}
					<-read
					got, err := query.All(ctx, session)
					if err != nil {
						return struct{}{}, err
					}
					want := []ckom.Row2[uint32, string]{{V1: uint32(idx), V2: first}, {V1: uint32(idx), V2: second}}
					if !slices.Equal(got, want) {
						return struct{}{}, fmt.Errorf("staging = %+v, want %+v", got, want)
					}
					return struct{}{}, nil
				}, ckom.WithSessionName(ckom.CreateSessionID()))
				if !reachedRead {
					ready <- struct{}{}
				}
				if err != nil {
					t.Errorf("session %d: %v", idx, err)
				}
			})
		}
		for range sessions {
			<-ready
		}
		close(read)
		wg.Wait()

		var exists uint8
		rww_must(t, scanOne(ctx, client, cksql.Raw("EXISTS TABLE staging"), &exists))
		if exists != 0 {
			t.Fatal("staging exists outside the sessions")
		}
	})
}

type rww_ckgenV1SelectRow struct {
	ID        uint64            `db:"id" json:"id"`
	Amount    cktype.Decimal    `db:"amount" json:"amount"`
	CreatedAt cktype.DateTime64 `db:"created_at" json:"created_at"`
	Status    string            `db:"status" json:"status"`
}

type rww_ckgenV1InsertRow rww_ckgenV1SelectRow

type rww_ckgenV2SelectRow struct {
	rww_ckgenV1SelectRow
	Note string   `db:"note" json:"note"`
	Tags []string `db:"tags" json:"tags"`
}

type rww_ckgenV2InsertRow struct {
	rww_ckgenV1InsertRow
	Note cktype.Option[string]   `db:"note" json:"note,omitzero"`
	Tags cktype.Option[[]string] `db:"tags" json:"tags,omitzero"`
}

type rww_ckgenColumns struct {
	id        ckom.WritableCol[uint64]
	amount    ckom.WritableCol[cktype.Decimal]
	createdAt ckom.WritableCol[cktype.DateTime64]
	status    ckom.WritableCol[string]
}

func rww_addCkgenColumns(b *ckom.TableBuilder[ckom.MergeTree]) rww_ckgenColumns {
	return rww_ckgenColumns{
		id:        ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()).RequiredOnInsert()),
		amount:    addColumn(b, "amount", ckom.Decimal(18, 4)),
		createdAt: addColumn(b, "created_at", ckom.DateTime64(3, "UTC")),
		status:    addColumn(b, "status", ckom.LowCardinality(ckom.String())),
	}
}

func (c rww_ckgenColumns) rww_bindRow(b *ckom.RowBinder, r *rww_ckgenV1SelectRow) {
	b.Bind(c.id, &r.ID)
	b.Bind(c.amount, &r.Amount)
	b.Bind(c.createdAt, &r.CreatedAt)
	b.Bind(c.status, &r.Status)
}

type rww_ckgenV1Batch struct {
	*ckom.TypedBatch
	id        ckom.BatchColumn[uint64]
	amount    ckom.BatchColumn[cktype.Decimal]
	createdAt ckom.BatchColumn[cktype.DateTime64]
	status    ckom.BatchColumn[string]
}

func rww_bindBatchColumn[T any](t *testing.T, batch *ckom.TypedBatch, col ckom.WritableCol[T]) ckom.BatchColumn[T] {
	t.Helper()
	bound, err := ckom.BindBatchColumn(batch, col)
	rww_must(t, err)
	return bound
}

func rww_newCkgenV1Batch(t *testing.T, client *ckom.Client, table ckom.Table[ckom.MergeTree], c rww_ckgenColumns) rww_ckgenV1Batch {
	t.Helper()
	batch, err := ckom.NewTypedBatch(t.Context(), client, table)
	rww_must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := batch.Abort(ctx); err != nil {
			t.Error(err)
		}
	})
	return rww_ckgenV1Batch{
		TypedBatch: batch,
		id:         rww_bindBatchColumn(t, batch, c.id),
		amount:     rww_bindBatchColumn(t, batch, c.amount),
		createdAt:  rww_bindBatchColumn(t, batch, c.createdAt),
		status:     rww_bindBatchColumn(t, batch, c.status),
	}
}

func (b rww_ckgenV1Batch) rww_appendFields(row rww_ckgenV1InsertRow) error {
	if err := b.id.Append(row.ID); err != nil {
		return err
	}
	if err := b.amount.Append(row.Amount); err != nil {
		return err
	}
	if err := b.createdAt.Append(row.CreatedAt); err != nil {
		return err
	}
	return b.status.Append(row.Status)
}

func (b rww_ckgenV1Batch) Append(row rww_ckgenV1InsertRow) (err error) {
	cp := b.Checkpoint()
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Rollback(cp))
		}
	}()
	if err := b.rww_appendFields(row); err != nil {
		return err
	}
	return b.CommitRow(cp)
}

type rww_ckgenV2Batch struct {
	rww_ckgenV1Batch
	note ckom.BatchColumn[string]
	tags ckom.BatchColumn[[]string]
}

func (b rww_ckgenV2Batch) Append(row rww_ckgenV2InsertRow) (err error) {
	cp := b.Checkpoint()
	defer func() {
		if err != nil {
			err = errors.Join(err, b.Rollback(cp))
		}
	}()
	if err := b.rww_appendFields(row.rww_ckgenV1InsertRow); err != nil {
		return err
	}
	note, ok := row.Note.Get()
	if !ok {
		return errors.New("selected column note requires a non-null value")
	}
	if err := b.note.Append(note); err != nil {
		return err
	}
	tags, ok := row.Tags.Get()
	if !ok {
		return errors.New("selected column tags requires a non-null value")
	}
	if err := b.tags.Append(tags); err != nil {
		return err
	}
	return b.CommitRow(cp)
}

func TestRealWorld36_CkgenTypedSchemaAndEvolutionE2E(t *testing.T) {
	rww_withDB(t, "ckgen", 2, func(t *testing.T, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("orders", ckom.NewMergeTree())
		v1 := rww_addCkgenColumns(b)
		tableV1 := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{v1.id}})
		schema := ckom.NewSchema()
		rww_must(t, schema.RegisterTable(tableV1))
		ddl, err := ckom.ExportDDL(schema, ckom.ExportOptions{Plain: true})
		rww_must(t, err)
		for _, clause := range []string{
			"CREATE TABLE `orders`", "`id` UInt64", "`amount` Decimal(18, 4)",
			"`created_at` DateTime64(3, 'UTC')", "`status` LowCardinality(String)", "ORDER BY `id`",
		} {
			if !strings.Contains(string(ddl), clause) {
				t.Errorf("exported DDL missing %q:\n%s", clause, ddl)
			}
		}
		rww_must(t, client.Exec(ctx, string(ddl)))

		want := make([]rww_ckgenV1SelectRow, 6)
		for i := range want {
			ts, err := cktype.NewDateTime64(time.Date(2026, 6, 1, 12, 0, i, 123_000_000, time.UTC), 3)
			rww_must(t, err)
			want[i] = rww_ckgenV1SelectRow{
				ID: uint64(i + 1), Amount: cktype.MustParseDecimal(fmt.Sprintf("%d.2345", i+10)),
				CreatedAt: ts, Status: fmt.Sprintf("status-%d", i+1),
			}
		}
		checkRow := func(t *testing.T, got, want rww_ckgenV1SelectRow) {
			t.Helper()
			if got.ID != want.ID || !got.Amount.Equal(want.Amount) || got.Amount.Scale() != 4 ||
				!got.CreatedAt.Equal(want.CreatedAt) || got.CreatedAt.Precision() != 3 || got.Status != want.Status {
				t.Fatalf("v1 fields = %+v, want %+v", got, want)
			}
		}
		readV1 := func(t *testing.T, count int) {
			t.Helper()
			base := ckom.From(tableV1).OrderBy(ckom.Asc(v1.id))
			for _, path := range []struct {
				name  string
				query ckom.QueryRows[rww_ckgenV1SelectRow]
			}{
				{"scan_structs", base.ScanStructs[rww_ckgenV1SelectRow](v1.id, v1.amount, v1.createdAt, v1.status)},
				{"row_binder", base.SelectRow(v1.rww_bindRow)},
			} {
				t.Run(path.name, func(t *testing.T) {
					got, err := path.query.All(t.Context(), client)
					rww_must(t, err)
					if len(got) != count {
						t.Fatalf("v1 read %d rows, want %d", len(got), count)
					}
					for i, row := range got {
						checkRow(t, row, want[i])
					}
				})
			}
		}

		batchV1 := rww_newCkgenV1Batch(t, client, tableV1, v1)
		for _, row := range want[:2] {
			rww_must(t, batchV1.Append(rww_ckgenV1InsertRow(row)))
		}
		rww_must(t, batchV1.Send(ctx))
		t.Run("v1_initial", func(t *testing.T) { readV1(t, 2) })

		rww_must(t, client.Exec(ctx, "ALTER TABLE orders ADD COLUMN note String DEFAULT 'v2-default', ADD COLUMN tags Array(String) DEFAULT []"))
		oldClientBatch := rww_newCkgenV1Batch(t, client, tableV1, v1)
		rww_must(t, oldClientBatch.Append(rww_ckgenV1InsertRow(want[2])))
		rww_must(t, oldClientBatch.Send(ctx))
		fourth := want[3]
		rww_must(t, ckom.Insert(tableV1).Values(ckom.Value(v1.id, fourth.ID), ckom.Value(v1.amount, fourth.Amount),
			ckom.Value(v1.createdAt, fourth.CreatedAt), ckom.Value(v1.status, fourth.Status)).Exec(ctx, client))
		t.Run("v1_after_evolution", func(t *testing.T) { readV1(t, 4) })

		b2 := ckom.NewTableBuilder("orders", ckom.NewMergeTree())
		v2 := rww_addCkgenColumns(b2)
		note := ckom.AddColumn(b2, ckom.Column("note", ckom.String()).Default("v2-default"))
		tags := ckom.AddColumn(b2, ckom.Column("tags", ckom.Array(ckom.String())).Default([]string{}))
		tableV2 := b2.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{v2.id}})
		allColumns := rww_newCkgenV1Batch(t, client, tableV2, v2)
		batchV2 := rww_ckgenV2Batch{
			rww_ckgenV1Batch: allColumns,
			note:             rww_bindBatchColumn(t, allColumns.TypedBatch, note),
			tags:             rww_bindBatchColumn(t, allColumns.TypedBatch, tags),
		}
		bad := rww_ckgenV2InsertRow{rww_ckgenV1InsertRow: rww_ckgenV1InsertRow(want[4]), Note: cktype.Some("discard")}
		if err := batchV2.Append(bad); err == nil || batchV2.Rows() != 0 {
			t.Fatalf("unset selected tags: buffered rows = %d (error: %v)", batchV2.Rows(), err)
		}
		for _, row := range want[4:] {
			rww_must(t, batchV2.Append(rww_ckgenV2InsertRow{
				rww_ckgenV1InsertRow: rww_ckgenV1InsertRow(row),
				Note:                 cktype.Some(row.Status),
				Tags:                 cktype.Some([]string{"new", row.Status}),
			}))
		}
		rww_must(t, batchV2.Send(ctx))
		t.Run("v1_after_v2_writes", func(t *testing.T) { readV1(t, len(want)) })

		base := ckom.From(tableV2).OrderBy(ckom.Asc(v2.id))
		for _, path := range []struct {
			name  string
			query ckom.QueryRows[rww_ckgenV2SelectRow]
		}{
			{"scan_structs", base.ScanStructs[rww_ckgenV2SelectRow](v2.id, v2.amount, v2.createdAt, v2.status, note, tags)},
			{"row_binder", base.SelectRow(func(b *ckom.RowBinder, r *rww_ckgenV2SelectRow) {
				v2.rww_bindRow(b, &r.rww_ckgenV1SelectRow)
				b.Bind(note, &r.Note)
				b.Bind(tags, &r.Tags)
			})},
		} {
			t.Run("v2/"+path.name, func(t *testing.T) {
				got, err := path.query.All(t.Context(), client)
				rww_must(t, err)
				if len(got) != len(want) {
					t.Fatalf("v2 read %d rows, want %d", len(got), len(want))
				}
				for i, row := range got {
					checkRow(t, row.rww_ckgenV1SelectRow, want[i])
					wantNote := "v2-default"
					var wantTags []string
					if i >= 4 {
						wantNote = want[i].Status
						wantTags = []string{"new", wantNote}
					}
					if row.Note != wantNote || !slices.Equal(row.Tags, wantTags) {
						t.Fatalf("row %d note=%q tags=%v, want %q %v", i+1, row.Note, row.Tags, wantNote, wantTags)
					}
				}
			})
		}
	})
}
