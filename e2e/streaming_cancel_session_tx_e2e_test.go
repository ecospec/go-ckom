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
			t.ID = d.Col("id", schema.UInt64())
			t.Label = d.Col("label", schema.String())
			t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
			t.EphNote = d.Ephemeral("eph_note", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		// 1. Multi-chunk reusable InsertBlock (Col, Append, AppendSlice, AppendTicks, AppendBytes, Flush, Reset, Commit).
		spec, err := query.InsertInto(tbl).Columns(tbl.ID, tbl.Label, tbl.CreatedAt, tbl.EphNote).BatchSpec()
		if err != nil {
			t.Fatalf("BatchSpec: %v", err)
		}
		ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
		if err != nil {
			t.Fatalf("NewInsertBlock: %v", err)
		}
		defer func() { _ = ib.Close() }()

		wID, err := ib.Col(tbl.ID)
		if err != nil {
			t.Fatal(err)
		}
		wLbl, err := ib.Col(tbl.Label)
		if err != nil {
			t.Fatal(err)
		}
		wTS, err := ib.Col(tbl.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		wEph, err := ib.Col(tbl.EphNote)
		if err != nil {
			t.Fatal(err)
		}

		// Populate temporary buffered rows and verify Reset() discards them before Flush.
		wID.Append(999)
		wLbl.Append("discarded")
		wTS.Append(time.Unix(1700000000, 0).UTC())
		wEph.Append("discarded")
		if ib.Rows() != 1 || ib.Bytes() == 0 {
			t.Fatalf("InsertBlock buffered rows=%d bytes=%d before Reset", ib.Rows(), ib.Bytes())
		}
		ib.Reset()
		if ib.Rows() != 0 {
			t.Fatalf("InsertBlock rows=%d after Reset, want 0", ib.Rows())
		}

		// Chunk 1 via AppendSlice + AppendBytes + AppendTicks.
		baseMS := int64(1766361600_000) // ms precision ticks
		wID.AppendSlice([]uint64{1, 2})
		if err := ckexec.AppendBytes(wLbl, [][]byte{[]byte("alpha"), []byte("beta")}); err != nil {
			t.Fatal(err)
		}
		if err := ckexec.AppendTicks(wTS, []int64{baseMS, baseMS + 10}); err != nil {
			t.Fatal(err)
		}
		wEph.AppendSlice([]string{"eph1", "eph2"})
		if err := ib.Flush(ctx); err != nil {
			t.Fatalf("InsertBlock Flush chunk 1: %v", err)
		}

		// Chunk 2 via scalar Append + Commit.
		wID.Append(3)
		wLbl.Append("gamma")
		wTS.Append(time.UnixMilli(baseMS + 20).UTC())
		wEph.Append("eph3")
		if err := ib.Commit(ctx); err != nil {
			t.Fatalf("InsertBlock Commit chunk 2: %v", err)
		}

		// Abort + Close on an uncommitted InsertBlock writes zero rows.
		ibAbort, err := ckexec.NewInsertBlock(ctx, drv, spec)
		if err != nil {
			t.Fatal(err)
		}
		aID, _ := ibAbort.Col(tbl.ID)
		aLbl, _ := ibAbort.Col(tbl.Label)
		aTS, _ := ibAbort.Col(tbl.CreatedAt)
		aEph, _ := ibAbort.Col(tbl.EphNote)
		aID.Append(888)
		aLbl.Append("aborted")
		aTS.Append(time.UnixMilli(baseMS).UTC())
		aEph.Append("aborted")
		if err := ibAbort.Abort(ctx); err != nil {
			t.Fatalf("InsertBlock Abort: %v", err)
		}
		if err := ibAbort.Close(); err != nil {
			t.Fatalf("InsertBlock Close after Abort: %v", err)
		}

		// 2. InsertStructs writes row 4 cleanly.
		structSpec, err := query.InsertInto(tbl).Columns(tbl.ID, tbl.Label, tbl.CreatedAt).BatchSpec()
		if err != nil {
			t.Fatal(err)
		}
		err = ckexec.InsertStructs(ctx, drv, structSpec, []mappedRow{
			{ID: 4, Label: "delta", CreatedAt: time.UnixMilli(baseMS + 30).UTC()},
		})
		if err != nil {
			t.Fatalf("InsertStructs: %v", err)
		}

		// Tier 1: Scalar
		cnt, err := ckexec.Scalar[uint64](ctx, drv, query.From(tbl).Select(expr.Count()))
		if err != nil || cnt != 4 {
			t.Fatalf("Tier 1 Scalar count = (%d, %v), want 4", cnt, err)
		}

		selQ := query.From(tbl).Select(tbl.ID, tbl.Label, tbl.CreatedAt).OrderBy(tbl.ID.Asc())

		// Tier 2: ScanStructs
		t2, err := ckexec.ScanStructs[mappedRow](ctx, drv, selQ)
		if err != nil || len(t2.Rows) != 4 || t2.Rows[3].Label != "delta" {
			t.Fatalf("Tier 2 ScanStructs = (%+v, %v)", t2.Rows, err)
		}

		// Tier 3a/3b/3c: Bind + QueryMapped + ReadInto (reusing slice capacity) + StreamMapped.
		rp := ckexec.Bind(func(b *ckexec.Binder[mappedRow], r *mappedRow) {
			b.Bind(tbl.ID, &r.ID)
			b.BindName("label", &r.Label)
			b.BindAt(2, &r.CreatedAt)
		})
		if err := rp.Err(); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		t3, err := ckexec.QueryMapped(ctx, drv, selQ, rp)
		if err != nil || len(t3.Rows) != 4 || t3.Rows[0].ID != 1 {
			t.Fatalf("Tier 3 QueryMapped = (%+v, %v)", t3.Rows, err)
		}
		buf := make([]mappedRow, 0, 8)
		if _, err := ckexec.ReadInto(ctx, drv, selQ, rp, &buf); err != nil || len(buf) != 4 || buf[2].Label != "gamma" {
			t.Fatalf("Tier 3 ReadInto = (%+v, %v)", buf, err)
		}
		var streamed []uint64
		for row, err := range ckexec.StreamMapped(ctx, drv, selQ, rp) {
			if err != nil {
				t.Fatalf("Tier 3 StreamMapped: %v", err)
			}
			streamed = append(streamed, row.ID)
		}
		if !slices.Equal(streamed, []uint64{1, 2, 3, 4}) {
			t.Fatalf("StreamMapped IDs = %v, want [1 2 3 4]", streamed)
		}

		// Tier 4: ReadBlocks + ColSlice + ColTicks + ColBytes.
		var gotIDs []uint64
		var gotTicks []int64
		var gotStrings []string
		_, err = ckexec.ReadBlocks(ctx, drv, selQ, func(blk ckexec.ColumnBlock) error {
			ids, okID := ckexec.ColSlice(blk, tbl.ID)
			ticks, okTK := ckexec.ColTicks(blk, tbl.CreatedAt)
			raw, offs, okBY := ckexec.ColBytes(blk, tbl.Label)
			if !okID || !okTK || !okBY || len(ids) != blk.Rows() || len(ticks) != blk.Rows() || len(offs) != blk.Rows() {
				t.Fatalf("ReadBlocks column mismatch ok=(%t,%t,%t) rows=%d", okID, okTK, okBY, blk.Rows())
			}
			gotIDs = append(gotIDs, ids...)
			gotTicks = append(gotTicks, ticks...)
			var prev uint32
			for _, end := range offs {
				gotStrings = append(gotStrings, string(raw[prev:end]))
				prev = end
			}
			return nil
		})
		if err != nil || !slices.Equal(gotIDs, []uint64{1, 2, 3, 4}) ||
			!slices.Equal(gotStrings, []string{"alpha", "beta", "gamma", "delta"}) ||
			len(gotTicks) != 4 || gotTicks[0] != baseMS || gotTicks[3] != baseMS+30 {
			t.Fatalf("Tier 4 ReadBlocks = (ids=%v, strs=%v, ticks=%v, err=%v)", gotIDs, gotStrings, gotTicks, err)
		}

		// Tier 5: QueryDynamic.
		dyn, err := ckexec.QueryDynamic(ctx, drv, selQ)
		if err != nil {
			t.Fatalf("Tier 5 QueryDynamic: %v", err)
		}
		defer func() { _ = dyn.Close() }()
		var dynCount int
		for dyn.Next(ctx) {
			dynCount++
		}
		if dyn.Err() != nil || dynCount != 4 {
			t.Fatalf("Tier 5 QueryDynamic count=%d err=%v", dynCount, dyn.Err())
		}

		// Bounded early break on single-slot/single-conn pool releases connection cleanly.
		var single e2eExec
		sessID := ckexec.CreateSessionID()
		if kind == transportNative {
			single = openNativeClient(t, func(cfg *native.Config) {
				cfg.MaxOpenConns = 1
				cfg.MaxIdleConns = 1
			})
		} else {
			single = openHTTPClient(t, func(cfg *ckhttp.Config) {
				cfg.SessionID = sessID
				cfg.SessionMaxConcurrentRequests = 1
			})
		}
		var prefix []uint64
		for row, err := range ckexec.StreamMapped(ctx, single, selQ, rp) {
			if err != nil {
				t.Fatalf("early-break StreamMapped: %v", err)
			}
			prefix = append(prefix, row.ID)
			if len(prefix) == 2 {
				break
			}
		}
		if len(prefix) != 2 {
			t.Fatalf("early-break prefix=%v", prefix)
		}
		if err := single.Ping(ctx); err != nil {
			t.Fatalf("follow-up Ping after early StreamMapped break failed: %v", err)
		}
	})
}

func TestStreamingLoadBoundedHeapMillionRows(t *testing.T) {
	if os.Getenv("CKOM_E2E_LOAD") != "1" {
		t.Skip("set CKOM_E2E_LOAD=1 to run 1M-row streaming heap check")
	}
	const (
		totalRows = 1_000_000
		chunkRows = 50_000
	)
	type loadTable struct {
		schema.Table[loadTable, schema.CapMergeTree]
		ID schema.Col[uint64]
	}
	type loadRow struct {
		ID uint64 `ch:"id"`
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()
		tbl := schema.Define(uniqueIdent("st_load_1m"), func(t *loadTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		var baseline, sample runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&baseline)
		peakHeap := baseline.HeapAlloc

		spec, err := query.InsertInto(tbl).Columns(tbl.ID).BatchSpec()
		if err != nil {
			t.Fatal(err)
		}
		ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ib.Close() }()
		wID, _ := ib.Col(tbl.ID)

		vals := make([]uint64, chunkRows)
		for offset := 0; offset < totalRows; offset += chunkRows {
			for i := range vals {
				vals[i] = uint64(offset + i + 1)
			}
			wID.AppendSlice(vals)
			if err := ib.Flush(ctx); err != nil {
				t.Fatalf("Flush at %d: %v", offset, err)
			}
			runtime.ReadMemStats(&sample)
			peakHeap = max(peakHeap, sample.HeapAlloc)
		}
		if err := ib.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		rp, err := ckexec.ScanPlan[loadRow]()
		if err != nil {
			t.Fatal(err)
		}
		var count uint64
		for row, err := range ckexec.StreamMapped(ctx, drv, query.From(tbl).Select(tbl.ID), rp,
			ckexec.WithSettings(query.Setting("max_block_size", 4096))) {
			if err != nil {
				t.Fatalf("StreamMapped 1M: %v", err)
			}
			if row.ID == 0 {
				t.Fatal("unexpected zero row ID")
			}
			count++
			if count%chunkRows == 0 {
				runtime.ReadMemStats(&sample)
				peakHeap = max(peakHeap, sample.HeapAlloc)
			}
		}
		if count != totalRows {
			t.Fatalf("streamed %d rows, want %d", count, totalRows)
		}
		if peakHeap > baseline.HeapAlloc && peakHeap-baseline.HeapAlloc > 200<<20 {
			t.Fatalf("heap grew by %d bytes, limit 200 MiB", peakHeap-baseline.HeapAlloc)
		}
	})
}

func TestStreamingCancellationAndKillQuery(t *testing.T) {
	forEachTransport(t, func(t *testing.T, kind transportKind, _ e2eExec) {
		var drv e2eExec
		if kind == transportNative {
			drv = openNativeClient(t, func(cfg *native.Config) {
				cfg.MaxOpenConns = 1
				cfg.MaxIdleConns = 1
			})
		} else {
			drv = openHTTPClient(t, func(cfg *ckhttp.Config) {
				cfg.Compression = ckhttp.CompressionNone
			})
		}
		admin := openAdminClient(t, kind)

		// 1. Cancel long sleepEachRow via ctx and verify client pool remains healthy.
		t.Run("ctx_cancel_inflight", func(t *testing.T) {
			qid := uniqueIdent("cancel_inflight")
			qCtx, cancel := context.WithCancel(t.Context())
			defer cancel()

			settings := []query.SettingKV{
				query.Setting("max_block_size", 1),
				query.Setting("max_threads", 1),
				query.Setting("max_execution_time", 15),
			}
			if kind == transportHTTP {
				settings = append(settings,
					query.Setting("http_response_buffer_size", 1024),
					query.Setting("cancel_http_readonly_queries_on_client_close", 1),
				)
			}
			const slowSQL = "SELECT number, repeat('x', 8192) AS pad FROM numbers(200) WHERE (number % 20 = 0) + sleepEachRow(0.05) = 1"
			stream, err := drv.QueryBlocks(qCtx, query.CompiledPlan{Statement: slowSQL},
				ckexec.WithQueryID(qid),
				ckexec.WithSettings(settings...),
			)
			if err != nil {
				t.Fatalf("QueryBlocks: %v", err)
			}
			defer func() { _ = stream.Close() }()

			blk, err := stream.NextBlock(qCtx)
			if err != nil || blk == nil || blk.Rows() == 0 {
				t.Fatalf("first streaming block = (%v, %v)", blk, err)
			}

			// Verify active in system.processes, then cancel via context.
			procPlan, _ := cksql.SQL("SELECT count() FROM system.processes WHERE query_id = ?", qid).
				ToSQL(query.WithTarget(admin.CompileTarget()))
			active, err := ckexec.ScalarPlan[uint64](t.Context(), admin, procPlan)
			if err != nil || active != 1 {
				t.Fatalf("active query in system.processes = (%d, %v), want 1", active, err)
			}
			cancel()

			for {
				_, nextErr := stream.NextBlock(qCtx)
				if nextErr != nil {
					ce, ok := ckexec.AsClickHouseError(nextErr)
					if !ok || ce.Kind != ckexec.ErrorKindAborted || !errors.Is(nextErr, context.Canceled) {
						t.Fatalf("canceled stream ended with (%#v, %v), want ErrorKindAborted/context.Canceled", ce, nextErr)
					}
					break
				}
			}
			_ = stream.Close()

			// Same single-conn / client pool must stay healthy.
			mustCheckConn(t, t.Context(), drv)
		})

		// 2. Server-side termination via ckadmin.KillQuery(id).Sync().
		t.Run("ckadmin_kill_query_sync", func(t *testing.T) {
			qid := uniqueIdent("kill_target")
			qCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			errCh := make(chan error, 1)
			go func() {
				_, err := ckexec.ScalarPlan[uint8](qCtx, drv, query.CompiledPlan{Statement: "SELECT sleep(2.5)"}, ckexec.WithQueryID(qid))
				errCh <- err
			}()

			procPlan, _ := cksql.SQL("SELECT count() FROM system.processes WHERE query_id = ?", qid).
				ToSQL(query.WithTarget(admin.CompileTarget()))
			probeCtx, stopProbe := context.WithTimeout(t.Context(), 4*time.Second)
			defer stopProbe()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()

			for {
				cnt, err := ckexec.ScalarPlan[uint64](probeCtx, admin, procPlan)
				if err == nil && cnt == 1 {
					break
				}
				select {
				case <-probeCtx.Done():
					t.Fatalf("query %s did not appear in system.processes in time", qid)
				case <-ticker.C:
				}
			}

			killPlan, err := ckadmin.KillQuery(qid).Sync().ToSQL(query.WithTarget(admin.CompileTarget()))
			if err != nil {
				t.Fatalf("KillQuery ToSQL: %v", err)
			}
			if _, err := ckexec.Run(t.Context(), admin, killPlan); err != nil {
				t.Fatalf("KillQuery Sync exec: %v", err)
			}

			targetErr := <-errCh
			if targetErr == nil {
				t.Fatal("killed query succeeded, expected server cancellation error")
			}
			mustCheckConn(t, t.Context(), drv)
		})
	})
}

func TestPinnedSessionTempTablesAndFIFOWaiters(t *testing.T) {
	type tmpRowTable struct {
		schema.Table[tmpRowTable, schema.CapPlain]
		ID   schema.Col[uint64]
		Name schema.Col[string]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		t.Run("lifo_temp_table_and_nested_id_rejection", func(t *testing.T) {
			tmpA := schema.DefineTemporary(uniqueIdent("sess_tmp_a"), func(t *tmpRowTable, d *schema.Def[schema.CapPlain]) {
				t.ID = d.Col("id", schema.UInt64())
				t.Name = d.Col("name", schema.String())
				d.Engine(schema.Memory())
			})
			rawName := uniqueIdent("sess_tmp_raw")
			sessID := ckexec.CreateSessionID()

			_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
				if err := s.CreateTemporaryTable(ctx, tmpA); err != nil {
					return struct{}{}, err
				}
				if err := s.CreateTemporaryTableRaw(ctx, rawName, "CREATE TEMPORARY TABLE "+rawName+" (id UInt64)"); err != nil {
					return struct{}{}, err
				}

				ins, err := query.InsertInto(tmpA).
					Row(tmpA.ID.Set(1), tmpA.Name.Set("one")).
					Row(tmpA.ID.Set(2), tmpA.Name.Set("two")).
					ToSQL(query.WithTarget(s.CompileTarget()))
				if err != nil {
					return struct{}{}, err
				}
				if _, err := ckexec.Run(ctx, s, ins); err != nil {
					return struct{}{}, err
				}

				cnt, err := ckexec.Scalar[uint64](ctx, s, query.From(tmpA).Select(expr.Count()))
				if err != nil || cnt != 2 {
					t.Fatalf("temp table row count = (%d, %v), want 2", cnt, err)
				}

				// Exists inside session.
				exPlan, _ := cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tmpA.TableName())).ToSQL(query.WithTarget(s.CompileTarget()))
				exists, err := ckexec.ScalarPlan[uint8](ctx, s, exPlan)
				if err != nil || exists != 1 {
					t.Fatalf("EXISTS TEMPORARY TABLE inside session = (%d, %v), want 1", exists, err)
				}

				// Nested RunInSession reusing ancestor session ID MUST be rejected.
				_, nestErr := ckexec.RunInSession(ctx, s, func(context.Context, *ckexec.Session) (struct{}, error) {
					return struct{}{}, nil
				}, ckexec.WithSessionID(s.ID()))
				if ce, ok := ckexec.AsClickHouseError(nestErr); !ok || ce.Kind != ckexec.ErrorKindSession {
					t.Fatalf("nested ancestor session ID = (%#v, %v), want ErrorKindSession", ce, nestErr)
				}
				return struct{}{}, nil
			}, ckexec.WithSessionID(sessID), ckexec.WithSessionTimeout(30))
			if err != nil {
				t.Fatalf("RunInSession: %v", err)
			}

			// Verify LIFO cleanup removed temp tables / stateless check sees 0.
			exAfterPlan, _ := cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tmpA.TableName())).ToSQL(query.WithTarget(drv.CompileTarget()))
			existsAfter, err := ckexec.ScalarPlan[uint8](ctx, drv, exAfterPlan)
			if err != nil || existsAfter != 0 {
				t.Fatalf("EXISTS TEMPORARY TABLE after session exit = (%d, %v), want 0", existsAfter, err)
			}
		})

		t.Run("concurrent_fifo_waiter_timeout_and_release", func(t *testing.T) {
			sessID := ckexec.CreateSessionID()
			_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
				stream, err := s.QueryBlocks(ctx, query.CompiledPlan{Statement: "SELECT number FROM numbers(1000)"},
					ckexec.WithSettings(query.Setting("max_block_size", 10)),
				)
				if err != nil {
					return struct{}{}, err
				}
				defer func() { _ = stream.Close() }()

				blk, err := stream.NextBlock(ctx)
				if err != nil || blk == nil || blk.Rows() == 0 {
					t.Fatalf("open stream first block = (%v, %v)", blk, err)
				}

				// Hold session FIFO slot open; a second waiter on the same session must respect deadline with ExecutionStateNotSent.
				waitCtx, waitCancel := context.WithTimeout(ctx, 150*time.Millisecond)
				_, waitErr := ckexec.ScalarPlan[uint8](waitCtx, s, query.CompiledPlan{Statement: "SELECT 1"})
				waitCancel()
				if ce, ok := ckexec.AsClickHouseError(waitErr); !ok ||
					ce.ExecutionState != ckexec.ExecutionStateNotSent ||
					!errors.Is(waitErr, context.DeadlineExceeded) {
					_ = stream.Close()
					t.Fatalf("queued session waiter = (%#v, %v), want pre-send DeadlineExceeded", ce, waitErr)
				}

				// Drain stream to EOF before closing so pinned Native TCP sockets stay healthy
				// (abandoning an in-flight Native stream intentionally retires the pinned lease).
				for {
					_, drainErr := stream.NextBlock(ctx)
					if errors.Is(drainErr, io.EOF) {
						break
					}
					if drainErr != nil {
						return struct{}{}, drainErr
					}
				}
				if err := stream.Close(); err != nil {
					return struct{}{}, err
				}

				var wg sync.WaitGroup
				errs := make(chan error, 3)
				for i := range 3 {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						got, gErr := ckexec.ScalarPlan[uint8](ctx, s, query.CompiledPlan{Statement: "SELECT 1"})
						if gErr != nil || got != 1 {
							errs <- gErr
						}
						_ = idx
					}(i)
				}
				wg.Wait()
				close(errs)
				for e := range errs {
					if e != nil {
						t.Fatalf("concurrent session call failed: %v", e)
					}
				}
				return struct{}{}, nil
			}, ckexec.WithSessionID(sessID))
			if err != nil {
				t.Fatalf("session FIFO test: %v", err)
			}
		})
	})
}

func TestTransactionSessionCommitRollbackOrServerPassthrough(t *testing.T) {
	type txTable struct {
		schema.Table[txTable, schema.CapMergeTree]
		ID   schema.Col[uint64]
		Note schema.Col[string]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("st_tx"), func(t *txTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Note = d.Col("note", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		if !e2eCapabilities.Transactions {
			// Verify explicit ClickHouse server error passthrough when allow_experimental_transactions is disabled.
			_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
				return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
					_, e := ckexec.ScalarPlan[uint8](ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
					return e
				})
			})
			ce, ok := ckexec.AsClickHouseError(err)
			if !ok || ce.Kind != ckexec.ErrorKindRequestFailed || ce.ExecutionState != ckexec.ExecutionStateRejected || ce.ClickHouseCode == 0 {
				t.Fatalf("expected ClickHouse server error passthrough when transactions disabled, got %#v (%v)", ce, err)
			}
			t.Logf("experimental transactions disabled on server (%s: %d %s); verified explicit error passthrough",
				e2eCapabilities.Version, ce.ClickHouseCode, ce.ClickHouseName)
			return
		}

		// Commit path.
		_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
			return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
				ins, err := query.InsertInto(tbl).
					Row(tbl.ID.Set(1), tbl.Note.Set("committed")).
					ToSQL(query.WithTarget(tx.CompileTarget()))
				if err != nil {
					return err
				}
				if _, err := ckexec.Run(ctx, tx, ins); err != nil {
					return err
				}
				cnt, err := ckexec.Scalar[uint64](ctx, tx, query.From(tbl).Select(expr.Count()))
				if err != nil || cnt != 1 {
					t.Fatalf("inside commit tx count = (%d, %v), want 1", cnt, err)
				}
				return nil
			})
		})
		if err != nil {
			t.Fatalf("RunInTx commit failed: %v", err)
		}

		// Rollback path.
		sentinel := errors.New("abort transaction intentionally")
		_, err = ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
			return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
				ins, err := query.InsertInto(tbl).
					Row(tbl.ID.Set(2), tbl.Note.Set("rolled_back")).
					ToSQL(query.WithTarget(tx.CompileTarget()))
				if err != nil {
					return err
				}
				if _, err := ckexec.Run(ctx, tx, ins); err != nil {
					return err
				}
				return sentinel
			})
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("RunInTx rollback err = %v, want %v", err, sentinel)
		}

		ids, err := ckexec.ScanStructs[struct {
			ID uint64 `ch:"id"`
		}](ctx, drv, query.From(tbl).Select(tbl.ID).OrderBy(tbl.ID.Asc()))
		if err != nil || len(ids.Rows) != 1 || ids.Rows[0].ID != 1 {
			t.Fatalf("post-tx rows = (%+v, %v), want only committed id=1", ids.Rows, err)
		}
	})
}

func TestCkadminMutationsOptimizeAndDropPartition(t *testing.T) {
	type partTable struct {
		schema.Table[partTable, schema.CapFinalizable]
		ID        schema.Col[uint64]
		Status    schema.Col[string]
		TS        schema.Col[time.Time]
		Ver       schema.Col[uint64]
		IsDeleted schema.Col[uint8]
	}

	forEachTransport(t, func(t *testing.T, _ transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("st_admin"), func(t *partTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Status = d.Col("status", schema.String())
			t.TS = d.Col("ts", schema.DateTime("UTC"))
			t.Ver = d.Col("ver", schema.UInt64())
			t.IsDeleted = d.Col("is_deleted", schema.UInt8())
			d.Engine(schema.ReplacingMergeTree(t.Ver, t.IsDeleted))
			d.PartitionBy(expr.ToYYYYMM(t.TS))
			d.OrderBy(t.ID)
			d.Settings(schema.Setting("allow_experimental_replacing_merge_with_cleanup", 1))
		})
		createManagedTable(t, ctx, drv, tbl)

		nov := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
		dec := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
		ins, err := query.InsertInto(tbl).
			Row(tbl.ID.Set(1), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
			Row(tbl.ID.Set(2), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
			Row(tbl.ID.Set(3), tbl.Status.Set("open"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
			Row(tbl.ID.Set(4), tbl.Status.Set("dup"), tbl.TS.Set(dec), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
			Row(tbl.ID.Set(4), tbl.Status.Set("dup"), tbl.TS.Set(dec), tbl.Ver.Set(2), tbl.IsDeleted.Set(1)).
			Row(tbl.ID.Set(5), tbl.Status.Set("old_part"), tbl.TS.Set(nov), tbl.Ver.Set(1), tbl.IsDeleted.Set(0)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		runAdmin := func(label string, planFn func(...query.CompileOption) (query.CompiledPlan, error)) {
			t.Helper()
			p, err := planFn(query.WithTarget(drv.CompileTarget()))
			if err != nil {
				t.Fatalf("%s compile: %v", label, err)
			}
			if _, err := ckexec.Run(ctx, drv, p); err != nil {
				t.Fatalf("%s exec: %v", label, err)
			}
		}

		// LightweightDelete row 1.
		runAdmin("LightweightDelete", ckadmin.LightweightDelete(tbl, tbl.ID.Eq(1)).LightweightDeletesSync(1).ToSQL)
		// AlterUpdate row 2 status -> archived.
		runAdmin("AlterUpdate", ckadmin.AlterUpdate(tbl, []schema.Assignment{tbl.Status.Set("archived")}, tbl.ID.Eq(2)).MutationsSync(1).ToSQL)
		// AlterDelete row 3.
		runAdmin("AlterDelete", ckadmin.AlterDelete(tbl, tbl.ID.Eq(3)).MutationsSync(1).ToSQL)
		// Optimize FINAL CLEANUP merges duplicates and physically purges is_deleted=1 (row 4).
		runAdmin("OptimizeFinalCleanup", ckadmin.Optimize(tbl, ckadmin.OptimizeOptions{Final: true, Cleanup: true, Sync: true}).ToSQL)
		// DropPartition 202611 removes row 5.
		runAdmin("DropPartition", ckadmin.DropPartition(tbl, "202611").Sync().ToSQL)

		type finalRow struct {
			ID     uint64 `ch:"id"`
			Status string `ch:"status"`
		}
		res, err := ckexec.ScanStructs[finalRow](ctx, drv,
			query.From(tbl).
				Select(tbl.ID, tbl.Status).
				OrderBy(tbl.ID.Asc()),
		)
		want := []finalRow{{ID: 2, Status: "archived"}}
		if err != nil || !slices.Equal(res.Rows, want) {
			t.Fatalf("post-ckadmin rows = (%+v, %v), want %+v", res.Rows, err, want)
		}
	})
}
