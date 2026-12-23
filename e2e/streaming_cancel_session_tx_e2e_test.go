//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

func TestStreamingReadTiersAndInsertBlockLifecycle(t *testing.T) {
	type streamRowTable struct {
		schema.Table[streamRowTable, schema.CapMergeTree]
		ID        schema.Col[uint64]
		Label     schema.Col[string]
		CreatedAt schema.Col[time.Time]
		EphNote   schema.EphemeralCol[string]
	}
	type mappedRow struct {
		ID        uint64    `ch:"id"`
		Label     string    `ch:"label"`
		CreatedAt time.Time `ch:"created_at"`
	}
	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		ctx := t.Context()
		tbl := schema.Define(uniqueIdent("st_tiers"), func(t *streamRowTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID, t.Label = d.Col("id", schema.UInt64()), d.Col("label", schema.String())
			t.CreatedAt, t.EphNote = d.Col("created_at", schema.DateTime64(3, "UTC")), d.Ephemeral("eph_note", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createTable(t, drv, tbl)

		spec, err := query.InsertInto(tbl).Columns(tbl.ID, tbl.Label, tbl.CreatedAt, tbl.EphNote).BatchSpec()
		ib := newInsert(t, drv, spec, err)
		wID, wLbl, wTS, wEph := must(ib.Col(tbl.ID))(t), must(ib.Col(tbl.Label))(t), must(ib.Col(tbl.CreatedAt))(t), must(ib.Col(tbl.EphNote))(t)
		wID.Append(999)
		wLbl.Append("discarded")
		wTS.Append(time.Unix(1700000000, 0).UTC())
		wEph.Append("discarded")
		assert(t, ib.Rows() == 1 && ib.Bytes() > 0, "buffered rows=%d bytes=%d", ib.Rows(), ib.Bytes())
		ib.Reset()
		assert(t, ib.Rows() == 0, "rows=%d after Reset", ib.Rows())

		baseMS := int64(1766361600_000)
		wID.AppendSlice([]uint64{1, 2})
		mustOK(t, ckexec.AppendBytes(wLbl, [][]byte{[]byte("alpha"), []byte("beta")}))
		mustOK(t, ckexec.AppendTicks(wTS, []int64{baseMS, baseMS + 10}))
		wEph.AppendSlice([]string{"eph1", "eph2"})
		mustOK(t, ib.Flush(ctx))
		wID.Append(3)
		wLbl.Append("gamma")
		wTS.Append(time.UnixMilli(baseMS + 20).UTC())
		wEph.Append("eph3")
		mustOK(t, ib.Commit(ctx))

		ibAbort := newInsert(t, drv, spec, nil)
		must(ibAbort.Col(tbl.ID))(t).Append(888)
		must(ibAbort.Col(tbl.Label))(t).Append("aborted")
		must(ibAbort.Col(tbl.CreatedAt))(t).Append(time.UnixMilli(baseMS).UTC())
		must(ibAbort.Col(tbl.EphNote))(t).Append("aborted")
		mustOK(t, ibAbort.Abort(ctx))
		mustOK(t, ibAbort.Close())

		structSpec := must(query.InsertInto(tbl).Columns(tbl.ID, tbl.Label, tbl.CreatedAt).BatchSpec())(t)
		mustOK(t, ckexec.InsertStructs(ctx, drv, structSpec, []mappedRow{{4, "delta", time.UnixMilli(baseMS + 30).UTC()}}))

		assert(t, scalarQ[uint64](t, drv, query.From(tbl).Select(expr.Count())) == 4, "Tier 1 count != 4")
		selQ := query.From(tbl).Select(tbl.ID, tbl.Label, tbl.CreatedAt).OrderBy(tbl.ID.Asc())
		t2 := scanQ[mappedRow](t, drv, selQ)
		assert(t, len(t2.Rows) == 4 && t2.Rows[3].Label == "delta", "Tier 2 = %+v", t2.Rows)
		rp := ckexec.Bind(func(b *ckexec.Binder[mappedRow], r *mappedRow) {
			b.Bind(tbl.ID, &r.ID)
			b.BindName("label", &r.Label)
			b.BindAt(2, &r.CreatedAt)
		})
		mustOK(t, rp.Err())
		t3 := must(ckexec.QueryMapped(ctx, drv, selQ, rp))(t)
		assert(t, len(t3.Rows) == 4 && t3.Rows[0].ID == 1, "Tier 3 = %+v", t3.Rows)
		buf := make([]mappedRow, 0, 8)
		must(ckexec.ReadInto(ctx, drv, selQ, rp, &buf))(t)
		assert(t, len(buf) == 4 && buf[2].Label == "gamma", "ReadInto = %+v", buf)
		var streamed []uint64
		for row, err := range ckexec.StreamMapped(ctx, drv, selQ, rp) {
			mustOK(t, err)
			streamed = append(streamed, row.ID)
		}
		assert(t, slices.Equal(streamed, []uint64{1, 2, 3, 4}), "StreamMapped = %v", streamed)
		var gotIDs []uint64
		var gotTicks []int64
		var gotStrings []string
		must(ckexec.ReadBlocks(ctx, drv, selQ, func(blk ckexec.ColumnBlock) error {
			ids, ok1 := ckexec.ColSlice(blk, tbl.ID)
			ticks, ok2 := ckexec.ColTicks(blk, tbl.CreatedAt)
			raw, offs, ok3 := ckexec.ColBytes(blk, tbl.Label)
			assert(t, ok1 && ok2 && ok3 && len(ids) == blk.Rows() && len(ticks) == blk.Rows() && len(offs) == blk.Rows(), "ReadBlocks mismatch")
			gotIDs, gotTicks = append(gotIDs, ids...), append(gotTicks, ticks...)
			var prev uint32
			for _, end := range offs {
				gotStrings, prev = append(gotStrings, string(raw[prev:end])), end
			}
			return nil
		}))(t)
		assert(t, slices.Equal(gotIDs, []uint64{1, 2, 3, 4}) && slices.Equal(gotStrings, []string{"alpha", "beta", "gamma", "delta"}) &&
			len(gotTicks) == 4 && gotTicks[0] == baseMS && gotTicks[3] == baseMS+30, "Tier 4 = (%v, %v, %v)", gotIDs, gotStrings, gotTicks)

		dyn := must(ckexec.QueryDynamic(ctx, drv, selQ))(t)
		defer func() { _ = dyn.Close() }()
		dynCount := 0
		for dyn.Next(ctx) {
			dynCount++
		}
		assert(t, dyn.Err() == nil && dynCount == 4, "Tier 5 count=%d err=%v", dynCount, dyn.Err())

		var single e2eExec
		if kind == transportNative {
			single = openNativeClient(t, func(c *native.Config) { c.MaxOpenConns, c.MaxIdleConns = 1, 1 })
		} else {
			single = openHTTPClient(t, func(c *ckhttp.Config) { c.SessionID, c.SessionMaxConcurrentRequests = ckexec.CreateSessionID(), 1 })
		}
		var prefix []uint64
		for row, err := range ckexec.StreamMapped(ctx, single, selQ, rp) {
			mustOK(t, err)
			if prefix = append(prefix, row.ID); len(prefix) == 2 {
				break
			}
		}
		assert(t, len(prefix) == 2 && single.Ping(ctx) == nil, "early-break prefix=%v", prefix)
	})
}

func TestStreamingLoadBoundedHeapMillionRows(t *testing.T) {
	if os.Getenv("CKOM_E2E_LOAD") != "1" {
		t.Skip("set CKOM_E2E_LOAD=1 to run 1M-row streaming heap check")
	}
	const totalRows, chunkRows = 1_000_000, 50_000
	type loadTable struct {
		schema.Table[loadTable, schema.CapMergeTree]
		ID schema.Col[uint64]
	}
	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		tbl := schema.Define(uniqueIdent("st_load_1m"), func(t *loadTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createTable(t, drv, tbl)

		var baseline, sample runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&baseline)
		peakHeap := baseline.HeapAlloc
		spec, err := query.InsertInto(tbl).Columns(tbl.ID).BatchSpec()
		ib := newInsert(t, drv, spec, err)
		wID, vals := must(ib.Col(tbl.ID))(t), make([]uint64, chunkRows)
		for offset := 0; offset < totalRows; offset += chunkRows {
			for i := range vals {
				vals[i] = uint64(offset + i + 1)
			}
			wID.AppendSlice(vals)
			mustOK(t, ib.Flush(t.Context()))
			runtime.ReadMemStats(&sample)
			peakHeap = max(peakHeap, sample.HeapAlloc)
		}
		mustOK(t, ib.Commit(t.Context()))

		rp := must(ckexec.ScanPlan[struct {
			ID uint64 `ch:"id"`
		}]())(t)
		var count uint64
		for row, err := range ckexec.StreamMapped(t.Context(), drv, query.From(tbl).Select(tbl.ID), rp, ckexec.WithSettings(query.Setting("max_block_size", 4096))) {
			assert(t, err == nil && row.ID != 0, "StreamMapped 1M: %+v %v", row, err)
			if count++; count%chunkRows == 0 {
				runtime.ReadMemStats(&sample)
				peakHeap = max(peakHeap, sample.HeapAlloc)
			}
		}
		assert(t, count == totalRows && (peakHeap <= baseline.HeapAlloc || peakHeap-baseline.HeapAlloc <= 200<<20), "streamed=%d peakDelta=%d", count, peakHeap-baseline.HeapAlloc)
	})
}

func TestStreamingCancellationAndKillQuery(t *testing.T) {
	forEachTransport(t, func(t *testing.T, kind transportKind, _ e2eExec) {
		var drv e2eExec
		if kind == transportNative {
			drv = openNativeClient(t, func(c *native.Config) { c.MaxOpenConns, c.MaxIdleConns = 1, 1 })
		} else {
			drv = openHTTPClient(t, func(c *ckhttp.Config) { c.Compression = ckhttp.CompressionNone })
		}
		admin := openKind(t, kind, "default", "", "", nil)

		t.Run("ctx_cancel_inflight", func(t *testing.T) {
			qid := uniqueIdent("cancel_inflight")
			qCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			settings := []query.SettingKV{query.Setting("max_block_size", 1), query.Setting("max_threads", 1), query.Setting("max_execution_time", 15)}
			if kind == transportHTTP {
				settings = append(settings, query.Setting("http_response_buffer_size", 1024), query.Setting("cancel_http_readonly_queries_on_client_close", 1))
			}
			stream := must(drv.QueryBlocks(qCtx, query.CompiledPlan{Statement: "SELECT number, repeat('x', 8192) AS pad FROM numbers(200) WHERE (number % 20 = 0) + sleepEachRow(0.05) = 1"}, ckexec.WithQueryID(qid), ckexec.WithSettings(settings...)))(t)
			defer func() { _ = stream.Close() }()
			blk := must(stream.NextBlock(qCtx))(t)
			assert(t, blk != nil && blk.Rows() > 0, "empty first block")
			procPlan := must(cksql.SQL("SELECT count() FROM system.processes WHERE query_id = ?", qid).ToSQL(query.WithTarget(admin.CompileTarget())))(t)
			assert(t, must(ckexec.ScalarPlan[uint64](t.Context(), admin, procPlan))(t) == 1, "query not active in system.processes")
			cancel()
			for {
				if _, nextErr := stream.NextBlock(qCtx); nextErr != nil {
					ce, ok := ckexec.AsClickHouseError(nextErr)
					assert(t, ok && ce.Kind == ckexec.ErrorKindAborted && errors.Is(nextErr, context.Canceled), "canceled stream = (%#v, %v)", ce, nextErr)
					break
				}
			}
			_ = stream.Close()
			mustCheckConn(t, drv)
		})

		t.Run("ckadmin_kill_query_sync", func(t *testing.T) {
			qid := uniqueIdent("kill_target")
			qCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			errCh := make(chan error, 1)
			go func() {
				_, err := ckexec.ScalarPlan[uint8](qCtx, drv, query.CompiledPlan{Statement: "SELECT sleep(2.5)"}, ckexec.WithQueryID(qid))
				errCh <- err
			}()
			procPlan := must(cksql.SQL("SELECT count() FROM system.processes WHERE query_id = ?", qid).ToSQL(query.WithTarget(admin.CompileTarget())))(t)
			probeCtx, stop := context.WithTimeout(t.Context(), 4*time.Second)
			defer stop()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				if cnt, err := ckexec.ScalarPlan[uint64](probeCtx, admin, procPlan); err == nil && cnt == 1 {
					break
				}
				select {
				case <-probeCtx.Done():
					t.Fatalf("query %s missing in system.processes", qid)
				case <-ticker.C:
				}
			}
			execQ(t, admin, ckadmin.KillQuery(qid).Sync())
			assert(t, <-errCh != nil, "killed query succeeded")
			mustCheckConn(t, drv)
		})
	})
}

func TestPinnedSessionTxAndCkadmin(t *testing.T) {
	t.Run("session_temp_tables_and_fifo", func(t *testing.T) {
		type tmpRowTable struct {
			schema.Table[tmpRowTable, schema.CapPlain]
			ID   schema.Col[uint64]
			Name schema.Col[string]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			tmpA := schema.DefineTemporary(uniqueIdent("sess_tmp_a"), func(t *tmpRowTable, d *schema.Def[schema.CapPlain]) {
				t.ID, t.Name = d.Col("id", schema.UInt64()), d.Col("name", schema.String())
				d.Engine(schema.Memory())
			})
			rawName := uniqueIdent("sess_tmp_raw")
			mustOK(t, inSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) error {
				mustOK(t, s.CreateTemporaryTable(ctx, tmpA))
				mustOK(t, s.CreateTemporaryTableRaw(ctx, rawName, "CREATE TEMPORARY TABLE "+rawName+" (id UInt64)"))
				execQ(t, s, query.InsertInto(tmpA).Row(tmpA.ID.Set(1), tmpA.Name.Set("one")).Row(tmpA.ID.Set(2), tmpA.Name.Set("two")))
				assert(t, scalarQ[uint64](t, s, query.From(tmpA).Select(expr.Count())) == 2, "temp count != 2")
				exPlan := must(cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tmpA.TableName())).ToSQL(query.WithTarget(s.CompileTarget())))(t)
				assert(t, must(ckexec.ScalarPlan[uint8](ctx, s, exPlan))(t) == 1, "temp table missing")
				ce, ok := ckexec.AsClickHouseError(inSession(ctx, s, func(context.Context, *ckexec.Session) error { return nil }, ckexec.WithSessionID(s.ID())))
				assert(t, ok && ce.Kind == ckexec.ErrorKindSession, "nested session ID = %#v", ce)
				return nil
			}, ckexec.WithSessionID(ckexec.CreateSessionID()), ckexec.WithSessionTimeout(30)))
			exAfter := must(cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tmpA.TableName())).ToSQL(query.WithTarget(drv.CompileTarget())))(t)
			assert(t, must(ckexec.ScalarPlan[uint8](t.Context(), drv, exAfter))(t) == 0, "temp table leaked")

			mustOK(t, inSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) error {
				stream := must(s.QueryBlocks(ctx, query.CompiledPlan{Statement: "SELECT number FROM numbers(1000)"}, ckexec.WithSettings(query.Setting("max_block_size", 10))))(t)
				defer func() { _ = stream.Close() }()
				blk := must(stream.NextBlock(ctx))(t)
				assert(t, blk != nil && blk.Rows() > 0, "empty first block")
				waitCtx, waitCancel := context.WithTimeout(ctx, 150*time.Millisecond)
				_, waitErr := ckexec.ScalarPlan[uint8](waitCtx, s, query.CompiledPlan{Statement: "SELECT 1"})
				waitCancel()
				ce, ok := ckexec.AsClickHouseError(waitErr)
				assert(t, ok && ce.ExecutionState == ckexec.ExecutionStateNotSent && errors.Is(waitErr, context.DeadlineExceeded), "queued waiter = (%#v, %v)", ce, waitErr)
				for {
					if _, drainErr := stream.NextBlock(ctx); errors.Is(drainErr, io.EOF) {
						break
					} else if drainErr != nil {
						return drainErr
					}
				}
				mustOK(t, stream.Close())

				var wg sync.WaitGroup
				errs := make(chan error, 3)
				for range 3 {
					wg.Go(func() {
						if got, gErr := ckexec.ScalarPlan[uint8](ctx, s, query.CompiledPlan{Statement: "SELECT 1"}); gErr != nil || got != 1 {
							errs <- gErr
						}
					})
				}
				wg.Wait()
				close(errs)
				for e := range errs {
					mustOK(t, e)
				}
				return nil
			}, ckexec.WithSessionID(ckexec.CreateSessionID())))
		})
	})

	t.Run("tx_and_ckadmin", func(t *testing.T) {
		type partTable struct {
			schema.Table[partTable, schema.CapFinalizable]
			ID, Ver   schema.Col[uint64]
			Status    schema.Col[string]
			TS        schema.Col[time.Time]
			IsDeleted schema.Col[uint8]
		}
		forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
			tbl := schema.Define(uniqueIdent("st_admin"), func(t *partTable, d *schema.Def[schema.CapFinalizable]) {
				t.ID, t.Status, t.TS = d.Col("id", schema.UInt64()), d.Col("status", schema.String()), d.Col("ts", schema.DateTime("UTC"))
				t.Ver, t.IsDeleted = d.Col("ver", schema.UInt64()), d.Col("is_deleted", schema.UInt8())
				d.Engine(schema.ReplacingMergeTree(t.Ver, t.IsDeleted))
				d.PartitionBy(expr.ToYYYYMM(t.TS))
				d.OrderBy(t.ID)
				d.Settings(schema.Setting("allow_experimental_replacing_merge_with_cleanup", 1))
			})
			createTable(t, drv, tbl)

			nov, dec := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
			if !e2eCapabilities.Transactions {
				txErr := inTx(t.Context(), drv, func(ctx context.Context, tx *ckexec.Tx) error {
					_, e := ckexec.ScalarPlan[uint8](ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
					return e
				})
				ce, ok := ckexec.AsClickHouseError(txErr)
				assert(t, ok && ce.Kind == ckexec.ErrorKindRequestFailed && ce.ExecutionState == ckexec.ExecutionStateRejected && ce.ClickHouseCode != 0, "disabled tx = (%#v, %v)", ce, txErr)
			} else {
				mustOK(t, inTx(t.Context(), drv, func(ctx context.Context, tx *ckexec.Tx) error {
					execQ(t, tx, query.InsertInto(tbl).Row(tbl.ID.Set(99), tbl.Status.Set("tx"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)))
					assert(t, scalarQ[uint64](t, tx, query.From(tbl).Select(expr.Count())) == 1, "tx row not visible")
					return nil
				}))
				sentinel := errors.New("abort tx")
				rbErr := inTx(t.Context(), drv, func(ctx context.Context, tx *ckexec.Tx) error {
					execQ(t, tx, query.InsertInto(tbl).Row(tbl.ID.Set(100), tbl.Status.Set("rb"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)))
					return sentinel
				})
				assert(t, errors.Is(rbErr, sentinel) && scalarQ[uint64](t, drv, query.From(tbl).Select(expr.Count())) == 1, "tx rollback err=%v", rbErr)
				execQ(t, drv, ckadmin.LightweightDelete(tbl, tbl.ID.Eq(99)).LightweightDeletesSync(1))
			}

			execQ(t, drv, query.InsertInto(tbl).
				Row(tbl.ID.Set(1), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
				Row(tbl.ID.Set(2), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
				Row(tbl.ID.Set(3), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
				Row(tbl.ID.Set(4), tbl.Status.Set("dup"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
				Row(tbl.ID.Set(4), tbl.Status.Set("dup"), tbl.TS.Set(dec), tbl.Ver.Set(2), tbl.IsDeleted.Set(1)).
				Row(tbl.ID.Set(5), tbl.Status.Set("old_part"), tbl.TS.Set(nov), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)))
			execQ(t, drv, ckadmin.LightweightDelete(tbl, tbl.ID.Eq(1)).LightweightDeletesSync(1))
			execQ(t, drv, ckadmin.AlterUpdate(tbl, []schema.Assignment{tbl.Status.Set("archived")}, tbl.ID.Eq(2)).MutationsSync(1))
			execQ(t, drv, ckadmin.AlterDelete(tbl, tbl.ID.Eq(3)).MutationsSync(1))
			execQ(t, drv, ckadmin.Optimize(tbl, ckadmin.OptimizeOptions{Final: true, Cleanup: true, Sync: true}))
			execQ(t, drv, ckadmin.DropPartition(tbl, "202611").Sync())

			type finalRow struct {
				ID     uint64 `ch:"id"`
				Status string `ch:"status"`
			}
			res := scanQ[finalRow](t, drv, query.From(tbl).Select(tbl.ID, tbl.Status).OrderBy(tbl.ID.Asc()))
			assert(t, slices.Equal(res.Rows, []finalRow{{2, "archived"}}), "post-ckadmin = %+v", res.Rows)
		})
	})
}
