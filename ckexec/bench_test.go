package ckexec_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
)

type benchRow struct {
	ProbeID    string
	RecordedAt time.Time
	Signal     cktype.Decimal
	Score      int64
}

type benchStream struct {
	blk  ckexec.ColumnBlock
	sent bool
}

func (s *benchStream) NextBlock(_ context.Context) (ckexec.ColumnBlock, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return s.blk, nil
}
func (s *benchStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *benchStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *benchStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{Rows: uint64(s.blk.Rows()), BlocksRead: 1} }
func (s *benchStream) Close() error                         { return nil }

type benchDriver struct {
	blk    *ckexec.MemBlock
	stream benchStream
	sink   benchNoopSink
}

func (d *benchDriver) Capabilities() ckexec.DriverCap     { return ckexec.CapStreaming | ckexec.CapColumnarBatch }
func (d *benchDriver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *benchDriver) QueryBlocks(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.stream.blk = d.blk
	d.stream.sent = false
	return &d.stream, nil
}
func (d *benchDriver) ExecPlan(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return ckexec.ExecSummary{}, nil
}
func (d *benchDriver) OpenInsert(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return &d.sink, nil
}

type benchNoopSink struct{}

func (s *benchNoopSink) AppendColumnSlice(int, any) error           { return nil }
func (s *benchNoopSink) AppendColumnTicks(int, []int64) error       { return nil }
func (s *benchNoopSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (s *benchNoopSink) Flush(context.Context) error                { return nil }
func (s *benchNoopSink) Reset()                                     {}
func (s *benchNoopSink) Commit(context.Context) error               { return nil }
func (s *benchNoopSink) Abort(context.Context) error                { return nil }
func (s *benchNoopSink) Close() error                               { return nil }

func make100kBlock() *ckexec.MemBlock {
	const n = 100_000
	ids := make([]string, n)
	times := make([]time.Time, n)
	ticks := make([]int64, n)
	decs := make([]cktype.Decimal, n)
	scores := make([]int64, n)
	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d, _ := cktype.DecimalFromUnscaledInt64(1234500, 20, 5)
	for i := range n {
		ids[i] = "probe_001"
		times[i] = baseTime
		ticks[i] = 1796083200000 + int64(i)
		decs[i] = d
		scores[i] = int64(i)
	}
	return &ckexec.MemBlock{
		RowCount: n,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("probe_id", ids),
			{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: times, Ticks: ticks},
			{ColInfo: ckexec.ColumnInfo{Name: "signal", Type: "Decimal(20, 5)"}, Slice: decs},
			{ColInfo: ckexec.ColumnInfo{Name: "score", Type: "Int64"}, Slice: scores},
		},
	}
}

func BenchmarkReadInto100k(b *testing.B) {
	drv := &benchDriver{blk: make100kBlock()}
	plan := ckexec.Bind(func(bd *ckexec.Binder[benchRow], r *benchRow) {
		bd.Bind(probes.ProbeID, &r.ProbeID)
		bd.Bind(probes.RecordedAt, &r.RecordedAt)
		bd.Bind(probes.Signal, &r.Signal)
		bd.Bind(probes.Score, &r.Score)
	})
	qPlan, err := query.From(probes).Select(probes.ProbeID, probes.RecordedAt, probes.Signal, probes.Score).ToSQL()
	if err != nil {
		b.Fatal(err)
	}
	dst := make([]benchRow, 0, 100_000)
	ctx := b.Context()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ckexec.ReadPlanInto(ctx, drv, qPlan, plan, &dst); err != nil {
			b.Fatal(err)
		}
		if len(dst) != 100_000 {
			b.Fatalf("got %d rows", len(dst))
		}
	}
}

func BenchmarkReadBlocks100k(b *testing.B) {
	drv := &benchDriver{blk: make100kBlock()}
	qPlan, err := query.From(probes).Select(probes.ProbeID, probes.RecordedAt, probes.Signal, probes.Score).ToSQL()
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	var sinkSum int64

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err := ckexec.ReadPlanBlocks(ctx, drv, qPlan, func(blk ckexec.ColumnBlock) error {
			scores, ok := ckexec.ColSlice(blk, probes.Score)
			if !ok {
				b.Fatal("missing score slice")
			}
			var s int64
			for _, v := range scores {
				s += v
			}
			sinkSum = s
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	_ = sinkSum
}

func BenchmarkInsertBlockReuse100k(b *testing.B) {
	const n = 100_000
	drv := &benchDriver{}
	spec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt, probes.Signal, probes.Score).BatchSpec()
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
	if err != nil {
		b.Fatal(err)
	}
	defer ib.Close()

	idW, _ := ib.Col(probes.ProbeID)
	tsW, _ := ib.Col(probes.RecordedAt)
	sigW, _ := ib.Col(probes.Signal)
	scW, _ := ib.Col(probes.Score)

	idRows := make([][]byte, n)
	ticks := make([]int64, n)
	decs := make([]cktype.Decimal, n)
	scores := make([]int64, n)
	d, _ := cktype.DecimalFromUnscaledInt64(1234500, 20, 5)
	idBytes := []byte("probe_001")
	for i := range n {
		idRows[i] = idBytes
		ticks[i] = 1796083200000 + int64(i)
		decs[i] = d
		scores[i] = int64(i)
	}

	// Warm up backing buffers once.
	_ = ckexec.AppendBytes(idW, idRows)
	_ = ckexec.AppendTicks(tsW, ticks)
	sigW.AppendSlice(decs)
	scW.AppendSlice(scores)
	_ = ib.Flush(ctx)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := ckexec.AppendBytes(idW, idRows); err != nil {
			b.Fatal(err)
		}
		if err := ckexec.AppendTicks(tsW, ticks); err != nil {
			b.Fatal(err)
		}
		sigW.AppendSlice(decs)
		scW.AppendSlice(scores)
		if err := ib.Flush(ctx); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkObserveNoPlugins(b *testing.B) {
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		_, obs := ckexec.Observe(ctx, nil, "SELECT 1", func() ckexec.QueryStartEvent {
			return ckexec.QueryStartEvent{Operation: "SELECT"}
		})
		obs.Finish(0, 0, false, ckexec.QueryStats{}, nil)
	}
}
