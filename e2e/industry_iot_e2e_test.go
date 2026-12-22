//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryIoT(t *testing.T) {
	native := newNativeClient(t, ckom.WithPool(ckom.PoolConfig{MaxOpenConns: 2, MaxIdleConns: 2}), ckom.WithRequestTimeout(90*time.Second))
	http := newHTTPClient(t)
	writer := native.WithSettings(ckom.Settings{"async_insert": 0, "materialized_views_ignore_errors": 0})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()

	var serverNow uint32
	if err := scanOne(ctx, native, cksql.Raw("SELECT toUnixTimestamp(now('UTC'))"), &serverNow); err != nil {
		t.Fatal(err)
	}
	previousHour := time.Unix(int64(serverNow), 0).UTC().Truncate(time.Hour).Add(-time.Hour)

	dropOnCleanup := func(t *testing.T, ref ckom.TableRef) {
		t.Helper()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := native.DropTableRef(ctx, ref, ckom.DropOptions{IfExists: true, Sync: true}); err != nil {
				t.Errorf("drop %s: %v", ref.Name, err)
			}
		})
	}

	b := ckom.NewTableBuilder(uniqueTempName("telemetry"), ckom.NewMergeTree())
	tenant := addColumn(b, "tenant", ckom.String())
	device := addColumn(b, "device", ckom.UInt32())
	seq := addColumn(b, "seq", ckom.UInt64())
	ts := ckom.AddColumn(b, ckom.Column("ts", ckom.DateTime64(6, "UTC")).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
	value := ckom.AddColumn(b, ckom.Column("value", ckom.Float64()).Codec(ckom.CodecGorilla(), ckom.CodecZSTD(1)))
	status := addColumn(b, "status", ckom.UInt8())
	raw := b.Build(ckom.TableOptions{
		PartitionBy: []ckom.AnyExpr{fn.ToYYYYMMDD(ts)},
		OrderBy:     []ckom.AnyExpr{tenant, device, ts, seq},
		TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 7 DAY"), ckom.DateTime())},
		Indices:     []ckom.IndexDef{ckom.Index("status_mm", status, "minmax", 1)},
		Settings:    []ckom.Setting{ckom.SettingKV("index_granularity", 8192)},
	})

	type rollup struct {
		table  ckom.Table[ckom.AggregatingMergeTree]
		tenant ckom.WritableCol[string]
		device ckom.WritableCol[uint32]
		bucket ckom.WritableCol[time.Time]
		n      ckom.WritableCol[cktype.AggState[uint64]]
		avg    ckom.WritableCol[cktype.AggState[float64]]
		max    ckom.WritableCol[cktype.AggState[float64]]
	}
	newRollup := func(prefix, ttl string) rollup {
		b := ckom.NewTableBuilder(uniqueTempName(prefix), ckom.NewAggregatingMergeTree())
		r := rollup{
			tenant: addColumn(b, "tenant", ckom.String()),
			device: addColumn(b, "device", ckom.UInt32()),
			bucket: addColumn(b, "bucket", ckom.DateTime("UTC")),
			n:      addColumn(b, "n", ckom.AggregateFunction[uint64]("count")),
			avg:    addColumn(b, "avg_v", ckom.AggregateFunction[float64]("avg", ckom.Float64())),
			max:    addColumn(b, "max_v", ckom.AggregateFunction[float64]("max", ckom.Float64())),
		}
		r.table = b.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(r.bucket)},
			OrderBy:     []ckom.AnyExpr{r.tenant, r.device, r.bucket},
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw(ttl), ckom.DateTime("UTC"))},
			Settings:    []ckom.Setting{ckom.SettingKV("index_granularity", 8192)},
		})
		return r
	}
	minute := newRollup("telemetry_min", "bucket + INTERVAL 30 DAY")
	hour := newRollup("telemetry_hour", "bucket + INTERVAL 365 DAY")
	for _, table := range []interface {
		ckom.AnyTable
		Ref() ckom.TableRef
	}{raw, minute.table, hour.table} {
		dropOnCleanup(t, table.Ref())
		if err := native.CreateTable(ctx, table); err != nil {
			t.Fatalf("create %s: %v", table.Ref().Name, err)
		}
	}

	m := minute.table.As("m")
	mTenant, mDevice, mBucket := ckom.ColFrom(m, minute.tenant), ckom.ColFrom(m, minute.device), ckom.ColFrom(m, minute.bucket)
	startOfHour := fn.ToStartOfHour(mBucket)
	hourView := func(prefix, bucketAlias string, to ckom.MaterializedViewTarget) ckom.MaterializedView {
		query := ckom.From(m).GroupBy(mTenant, mDevice, startOfHour).Select(
			ckom.As(mTenant, "tenant"), ckom.As(mDevice, "device"),
			ckom.As(fn.ToDateTime(startOfHour, "UTC"), bucketAlias),
			ckom.As(fn.CountMergeState(ckom.ColFrom(m, minute.n)), "n"),
			ckom.As(fn.AvgMergeState(ckom.ColFrom(m, minute.avg)), "avg_v"),
			ckom.As(fn.MaxMergeState(ckom.ColFrom(m, minute.max)), "max_v"),
		)
		return ckom.NewMaterializedView(uniqueTempName(prefix), ckom.MaterializedViewOptions{To: to, Select: query})
	}
	minuteQuery := ckom.From(raw).
		GroupBy(tenant, device, cksql.Expr(cksql.Raw("bucket"), ckom.DateTime("UTC"))).
		Select(tenant, device, ckom.As(fn.ToDateTime(fn.ToStartOfMinute(ts), "UTC"), "bucket"),
			ckom.As(fn.CountState(), "n"), ckom.As(fn.AvgState(value), "avg_v"), ckom.As(fn.MaxState(value), "max_v"))
	minuteView := ckom.NewMaterializedView(uniqueTempName("telemetry_min_mv"), ckom.MaterializedViewOptions{To: minute.table, Select: minuteQuery})
	for _, view := range []ckom.MaterializedView{hourView("telemetry_hour_mv", "bucket", hour.table), minuteView} {
		dropOnCleanup(t, view.Ref())
		if err := native.CreateMaterializedView(ctx, view); err != nil {
			t.Fatalf("create %s: %v", view.Ref().Name, err)
		}
	}

	type point struct {
		device uint32
		at     time.Time
		value  uint64
	}
	type key struct {
		device uint32
		bucket uint32
	}
	type stats struct {
		n, sumSeq, minSeq, maxSeq, sumValue, maxValue uint64
	}
	type oracle struct {
		all          stats
		minute, hour map[key]stats
	}
	accumulate := func(s stats, id, value uint64) stats {
		if s.n == 0 {
			s.minSeq = id
		}
		s.n++
		s.sumSeq += id
		s.minSeq = min(s.minSeq, id)
		s.maxSeq = max(s.maxSeq, id)
		s.sumValue += value
		s.maxValue = max(s.maxValue, value)
		return s
	}
	addPoint := func(o *oracle, id uint64, p point) {
		o.all = accumulate(o.all, id, p.value)
		m := key{p.device, uint32(p.at.Truncate(time.Minute).Unix())}
		h := key{p.device, uint32(p.at.Truncate(time.Hour).Unix())}
		o.minute[m] = accumulate(o.minute[m], id, p.value)
		o.hour[h] = accumulate(o.hour[h], id, p.value)
	}
	newOracle := func() oracle { return oracle{minute: map[key]stats{}, hour: map[key]stats{}} }

	stream := func(t *testing.T, ctx context.Context, lane string, firstSeq uint64, chunks []int, pointFor func(uint64) point, want *oracle, afterFirstFlush func()) {
		t.Helper()
		batch, err := ckom.Batch(ctx, writer, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer batch.Abort(ctx)
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		baseline, peak := mem.HeapAlloc, mem.HeapAlloc
		capacity := slices.Max(chunks)
		tenants := make([]string, capacity)
		for i := range tenants {
			tenants[i] = lane
		}
		devices := make([]uint32, capacity)
		ids := make([]uint64, capacity)
		timestamps := make([]cktype.DateTime64, capacity)
		values := make([]float64, capacity)
		statuses := make([]uint8, capacity)

		sampleHeap := func() {
			runtime.ReadMemStats(&mem)
			peak = max(peak, mem.HeapAlloc)
		}
		id := firstSeq
		for chunk, size := range chunks {
			for i := range size {
				p := pointFor(id)
				stamp, err := cktype.NewDateTime64(p.at, 6, cktype.WithExactSubseconds())
				if err != nil {
					t.Fatalf("point %d timestamp: %v", id, err)
				}
				devices[i], ids[i], timestamps[i], values[i], statuses[i] = p.device, id, stamp, float64(p.value), uint8(id%4)
				addPoint(want, id, p)
				id++
			}
			if err := errors.Join(
				ckom.AppendColumn(batch, tenant, tenants[:size]),
				ckom.AppendColumn(batch, device, devices[:size]),
				ckom.AppendColumn(batch, seq, ids[:size]),
				ckom.AppendColumn(batch, ts, timestamps[:size]),
				ckom.AppendColumn(batch, value, values[:size]),
				ckom.AppendColumn(batch, status, statuses[:size]),
			); err != nil {
				t.Fatalf("stage %s block %d: %v", lane, chunk, err)
			}
			if got := batch.Rows(); got != size {
				t.Fatalf("%s block %d staged %d rows, want %d", lane, chunk, got, size)
			}
			sampleHeap()
			if chunk == len(chunks)-1 {
				if err := batch.Send(ctx); err != nil {
					t.Fatalf("send %s: %v", lane, err)
				}
			} else {
				if err := batch.Flush(ctx); err != nil {
					t.Fatalf("flush %s block %d: %v", lane, chunk, err)
				}
				if got := batch.Rows(); got != 0 {
					t.Fatalf("%s block %d left %d staged rows after Flush", lane, chunk, got)
				}
				if chunk == 0 && afterFirstFlush != nil {
					afterFirstFlush()
				}
			}
			sampleHeap()
		}
		// The ceiling includes reusable staging, Native encoding, and Go runtime allocations.
		const maxHeapGrowth = 32 << 20
		if growth := peak - baseline; growth > maxHeapGrowth {
			t.Fatalf("%s sampled heap grew by %d bytes while streaming %d points, limit %d bytes", lane, growth, id-firstSeq, maxHeapGrowth)
		}
	}

	type observed struct {
		n, sumSeq, minSeq, maxSeq uint64
		sumValue, avg, max        float64
	}
	rawMetrics := "count(), sum(seq), min(seq), max(seq), sum(value), avg(value), max(value)"
	verify := func(t *testing.T, ctx context.Context, lane string, want oracle) {
		t.Helper()
		for _, reader := range []struct {
			name   string
			client *ckom.Client
		}{{"native", native}, {"http", http}} {
			t.Run(reader.name, func(t *testing.T) {
				checkRaw := func(label string, got observed, want stats) {
					t.Helper()
					expected := observed{want.n, want.sumSeq, want.minSeq, want.maxSeq,
						float64(want.sumValue), float64(want.sumValue) / float64(want.n), float64(want.maxValue)}
					if got != expected {
						t.Fatalf("%s %s: got %+v, want %+v", lane, label, got, expected)
					}
				}
				var total observed
				filter := cksql.Build(" FROM ", raw, " WHERE tenant = ", cksql.Param(ckom.String(), lane))
				if err := scanOne(ctx, reader.client, cksql.Build("SELECT ", rawMetrics, filter),
					&total.n, &total.sumSeq, &total.minSeq, &total.maxSeq, &total.sumValue, &total.avg, &total.max); err != nil {
					t.Fatalf("raw totals: %v", err)
				}
				checkRaw("raw totals", total, want.all)
				rows, err := reader.client.RawQueryFragment(ctx, cksql.Build("SELECT device, toUnixTimestamp(toStartOfMinute(ts)) AS bucket, ", rawMetrics,
					filter, " GROUP BY device, bucket"))
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				remaining := maps.Clone(want.minute)
				for rows.Next() {
					var k key
					var got observed
					if err := rows.ScanRow(&k.device, &k.bucket, &got.n, &got.sumSeq, &got.minSeq, &got.maxSeq, &got.sumValue, &got.avg, &got.max); err != nil {
						t.Fatal(err)
					}
					expected, ok := remaining[k]
					if !ok {
						t.Fatalf("unexpected or duplicate raw bucket %+v", k)
					}
					checkRaw(time.Unix(int64(k.bucket), 0).UTC().Format(time.RFC3339), got, expected)
					delete(remaining, k)
				}
				if err := rows.Err(); err != nil || len(remaining) != 0 {
					t.Fatalf("raw bucket readback: missing=%v err=%v", remaining, err)
				}

				for _, target := range []struct {
					rollup rollup
					want   map[key]stats
				}{{minute, want.minute}, {hour, want.hour}} {
					r := target.rollup
					rows, err := ckom.From(r.table).Where(ckom.Eq(r.tenant, lane)).GroupBy(r.device, r.bucket).
						Select5(r.device, ckom.As(fn.ToUnixTimestamp(r.bucket), "bucket_unix"),
							ckom.As(fn.CountMerge(r.n), "points"), ckom.As(fn.AvgMerge(r.avg), "mean"), ckom.As(fn.MaxMerge(r.max), "peak")).All(ctx, reader.client)
					if err != nil {
						t.Fatalf("read %s: %v", r.table.Name(), err)
					}
					remaining := maps.Clone(target.want)
					for _, row := range rows {
						k := key{row.V1, row.V2}
						want, ok := remaining[k]
						if !ok {
							t.Fatalf("%s returned unexpected or duplicate bucket %+v", r.table.Name(), k)
						}
						mean := float64(want.sumValue) / float64(want.n)
						if row.V3 != want.n || row.V4 != mean || row.V5 != float64(want.maxValue) {
							t.Fatalf("%s bucket %+v got count=%d avg=%g max=%g, want count=%d avg=%g max=%d",
								r.table.Name(), k, row.V3, row.V4, row.V5, want.n, mean, want.maxValue)
						}
						delete(remaining, k)
					}
					if len(remaining) != 0 {
						t.Fatalf("%s missing buckets: %v", r.table.Name(), remaining)
					}
				}
			})
		}
	}

	t.Run("stream_100000", func(t *testing.T) {
		want := newOracle()
		stream(t, ctx, "base", 0, []int{17_000, 33_000, 29_000, 21_000}, func(id uint64) point {
			at := previousHour.Add(time.Duration(7+id/50_000)*time.Minute + time.Duration(id%50_000)*time.Microsecond)
			return point{1, at, id % 10}
		}, &want, nil)
		if expected := (stats{100_000, 4_999_950_000, 0, 99_999, 450_000, 9}); want.all != expected || len(want.minute) != 2 || len(want.hour) != 1 {
			t.Fatalf("base oracle: total=%+v minute=%d hour=%d", want.all, len(want.minute), len(want.hour))
		}
		verify(t, ctx, "base", want)
	})

	t.Run("weighted_hours_and_concurrent_read", func(t *testing.T) {
		const lane = "weighted"
		anchor := previousHour.Add(-time.Hour)
		runs := []struct {
			count  uint64
			device uint32
			minute time.Duration
			value  uint64
		}{
			{1_000, 1, -1, 0},
			{26_000, 1, 0, 2},
			{8_000, 1, 1, 10},
			{12_000, 2, 59, 4},
			{20_000, 2, 60, 8},
			{8_000, 1, 61, 12},
			{4_000, 1, 1, 16}, // Arrives after points from the next hour.
			{21_000, 2, 59, 20},
			{3, 2, -1, 24}, // Arrives two hour boundaries late.
		}
		run, end := 0, runs[0].count
		pointFor := func(id uint64) point {
			if id == end {
				run++
				end += runs[run].count
			}
			r := runs[run]
			at := anchor.Add(r.minute*time.Minute + time.Duration(id%100_000)*time.Microsecond)
			return point{r.device, at, r.value}
		}
		want := newOracle()
		const committed = 67_000
		stream(t, ctx, lane, 0, []int{17_000, 28_000, 22_000}, pointFor, &want, nil)
		stream(t, ctx, lane, committed, []int{10_000, 13_000, 10_003}, pointFor, &want, func() {
			// Flush leaves the second Native insert active. The read borrows the other pool connection.
			var count uint64
			query := cksql.Build("SELECT count() FROM ", raw, " WHERE tenant = ", cksql.Param(ckom.String(), lane), " AND seq < ", cksql.Param(ckom.UInt64(), uint64(committed)))
			if err := scanOne(ctx, native, query, &count); err != nil || count != committed {
				t.Fatalf("read during second insert: committed count=%d, want %d, err=%v", count, committed, err)
			}
		})
		if want.all.n != 100_003 || len(want.hour) != 6 {
			t.Fatalf("weighted oracle: points=%d hourly buckets=%d", want.all.n, len(want.hour))
		}
		first := want.minute[key{1, uint32(anchor.Unix())}]
		second := want.minute[key{1, uint32(anchor.Add(time.Minute).Unix())}]
		merged := want.hour[key{1, uint32(anchor.Unix())}]
		unweighted := (float64(first.sumValue)/float64(first.n) + float64(second.sumValue)/float64(second.n)) / 2
		if merged.n != 38_000 || merged.sumValue != 196_000 || unweighted != 7 {
			t.Fatalf("weighted fixture lost its unequal minute controls: first=%+v second=%+v merged=%+v unweighted=%g", first, second, merged, unweighted)
		}
		verify(t, ctx, lane, want)
	})

	t.Run("cancellation_and_mv_target_alias", func(t *testing.T) {
		insertCtx, stop := context.WithCancel(ctx)
		defer stop()
		batch, err := ckom.Batch(insertCtx, writer, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer batch.Abort(ctx)
		stamp, err := cktype.NewDateTime64(previousHour, 6)
		if err != nil {
			t.Fatal(err)
		}
		if err := batch.AppendRow("cancelled", uint32(1), uint64(0), stamp, 1.0, uint8(0)); err != nil {
			t.Fatal(err)
		}
		if err := batch.Flush(insertCtx); err != nil {
			t.Fatalf("open cancellable Native insert: %v", err)
		}
		if err := batch.AppendRow("cancelled", uint32(1), uint64(1), stamp, 2.0, uint8(0)); err != nil {
			t.Fatal(err)
		}
		stop()
		if err := batch.Send(insertCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Send returned %v, want context.Canceled", err)
		}
		if err := batch.Abort(ctx); err != nil {
			t.Fatalf("abort cancelled batch: %v", err)
		}
		var buffered uint64
		q := cksql.Build("SELECT count() FROM ", raw, " WHERE tenant = 'cancelled' AND seq = 1")
		if err := scanOne(ctx, native, q, &buffered); err != nil || buffered != 0 {
			t.Fatalf("read after cancellation: buffered rows=%d, want zero, err=%v", buffered, err)
		}
		want := newOracle()
		stream(t, ctx, "recovered", 0, []int{1}, func(uint64) point { return point{1, previousHour, 3} }, &want, nil)
		verify(t, ctx, "recovered", want)

		if _, err := ckom.CompileCreateMaterializedView(hourView("telemetry_bad_hour_mv", "hour", hour.table)); err == nil || !strings.Contains(err.Error(), `"hour"`) {
			t.Fatalf("mismatched hour alias passed the schema check: %v", err)
		}
		// Without the target schema, only the server can report the mismatch.
		badView := hourView("telemetry_bad_hour_mv", "hour", hour.table.Ref())
		dropOnCleanup(t, badView.Ref())
		ddl, err := ckom.CompileCreateMaterializedView(badView)
		if err != nil {
			t.Fatalf("compile mismatched hourly view: %v", err)
		}
		err = native.Exec(ctx, ddl.Statement, ckom.WithExecSettings(ckom.Settings{"allow_materialized_view_with_bad_select": 0}))
		ckErr, ok := errors.AsType[*ckom.Error](err)
		if !ok || ckErr.ClickHouseCode != 8 || ckErr.ClickHouseName != "THERE_IS_NO_COLUMN" ||
			ckErr.Exception == nil || !strings.Contains(ckErr.Exception.Message, "'hour'") {
			t.Fatalf("mismatched hour alias: want ClickHouse code 8 (THERE_IS_NO_COLUMN) for 'hour', got %v", err)
		}
	})
}
