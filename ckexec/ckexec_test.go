package ckexec_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probeTable struct {
	schema.Table[probeTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Score      schema.Col[int64]
	Note       schema.Col[cktype.Nullable[string]]
}

var probes = schema.Define("probes", func(t *probeTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	t.Score = d.Col("score", schema.Int64())
	t.Note = d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	d.OrderBy(t.ProbeID, t.RecordedAt)
})

type tempStageTable struct {
	schema.Table[tempStageTable, schema.CapPlain]
	ID schema.Col[int64]
}

var tempStage = schema.DefineTemporary("tmp_stage", func(t *tempStageTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.Int64())
	d.Engine(schema.Memory())
})

type mockBlockStream struct {
	blocks   []ckexec.ColumnBlock
	totals   ckexec.ColumnBlock
	extremes ckexec.ColumnBlock
	stats    ckexec.QueryStats
	idx      int
	errAt    int
	termErr  error
	closed   atomic.Bool
	onClose  func()
}

func (s *mockBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.termErr != nil && s.idx == s.errAt {
		err := s.termErr
		s.termErr = nil
		return nil, err
	}
	if s.idx >= len(s.blocks) {
		return nil, io.EOF
	}
	b := s.blocks[s.idx]
	s.idx++
	return b, nil
}

func (s *mockBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}
func (s *mockBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	return s.extremes, s.extremes != nil && s.extremes.Rows() > 0
}
func (s *mockBlockStream) Stats() ckexec.QueryStats { return s.stats }
func (s *mockBlockStream) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

type mockSink struct {
	flushedBlocks [][]any
	curSlices     map[int]any
	curTicks      map[int][]int64
	curBytes      map[int]struct {
		data []byte
		offs []uint32
	}
	committed bool
	aborted   bool
	closed    bool
	flushCnt  int
}

func newMockSink() *mockSink {
	return &mockSink{
		curSlices: make(map[int]any),
		curTicks:  make(map[int][]int64),
		curBytes: make(map[int]struct {
			data []byte
			offs []uint32
		}),
	}
}

func (s *mockSink) AppendColumnSlice(colIdx int, slice any) error {
	s.curSlices[colIdx] = slice
	return nil
}
func (s *mockSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	s.curTicks[colIdx] = append([]int64(nil), ticks...)
	return nil
}
func (s *mockSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	s.curBytes[colIdx] = struct {
		data []byte
		offs []uint32
	}{data: append([]byte(nil), data...), offs: append([]uint32(nil), offsets...)}
	return nil
}
func (s *mockSink) Flush(_ context.Context) error {
	s.flushCnt++
	snap := []any{len(s.curSlices), len(s.curTicks), len(s.curBytes)}
	s.flushedBlocks = append(s.flushedBlocks, snap)
	s.Reset()
	return nil
}
func (s *mockSink) Reset() {
	clear(s.curSlices)
	clear(s.curTicks)
	clear(s.curBytes)
}
func (s *mockSink) Commit(_ context.Context) error { s.committed = true; return nil }
func (s *mockSink) Abort(_ context.Context) error  { s.aborted = true; return nil }
func (s *mockSink) Close() error                   { s.closed = true; return nil }

type mockDriver struct {
	caps      ckexec.DriverCap
	queryFn   func(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error)
	execFn    func(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error)
	insertFn  func(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error)
	sessionFn func(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error)
}

func (d *mockDriver) Capabilities() ckexec.DriverCap      { return d.caps }
func (d *mockDriver) CompileTarget() query.CompileTarget  { return query.DefaultTarget() }
func (d *mockDriver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return d.queryFn(ctx, plan, opts...)
}
func (d *mockDriver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return d.execFn(ctx, plan, opts...)
}
func (d *mockDriver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return d.insertFn(ctx, spec, opts...)
}
func (d *mockDriver) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return d.sessionFn(ctx, cfg)
}

func sampleProbeBlock(t *testing.T) *ckexec.MemBlock {
	t.Helper()
	d1, _ := cktype.ParseDecimal("12.34500")
	d2, _ := cktype.ParseDecimal("67.89000")
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 123_000_000, time.UTC)
	t2 := time.Date(2026, 12, 1, 11, 0, 0, 456_000_000, time.UTC)
	return &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("probe_id", []string{"p1", "p2"}),
			{ColInfo: ckexec.ColumnInfo{Name: "signal", Type: "Decimal(20, 5)"}, Slice: []cktype.Decimal{d1, d2}},
			{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{t1, t2}, Ticks: []int64{t1.UnixMilli(), t2.UnixMilli()}},
			{ColInfo: ckexec.ColumnInfo{Name: "score", Type: "Int64"}, Slice: []int64{100, 200}},
			{ColInfo: ckexec.ColumnInfo{Name: "note", Type: "Nullable(String)"}, Slice: []any{"ok", nil}},
		},
	}
}

func TestFiveTierReadStack(t *testing.T) {
	blk := sampleProbeBlock(t)
	totDec, _ := cktype.ParseDecimal("80.23500")
	totTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	totalsBlk := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("probe_id", []string{"ALL"}),
			{ColInfo: ckexec.ColumnInfo{Name: "signal", Type: "Decimal(20, 5)"}, Slice: []cktype.Decimal{totDec}},
			{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{totTime}},
			{ColInfo: ckexec.ColumnInfo{Name: "score", Type: "Int64"}, Slice: []int64{300}},
			{ColInfo: ckexec.ColumnInfo{Name: "note", Type: "Nullable(String)"}, Slice: []any{nil}},
		},
	}
	extBlk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("probe_id", []string{"p1", "p2"}),
			{ColInfo: ckexec.ColumnInfo{Name: "signal", Type: "Decimal(20, 5)"}, Slice: []cktype.Decimal{totDec, totDec}},
			{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{totTime, totTime}},
			{ColInfo: ckexec.ColumnInfo{Name: "score", Type: "Int64"}, Slice: []int64{100, 200}},
			{ColInfo: ckexec.ColumnInfo{Name: "note", Type: "Nullable(String)"}, Slice: []any{"ok", "ok"}},
		},
	}

	drv := &mockDriver{
		caps: ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapExtremes | ckexec.CapStreaming,
		queryFn: func(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{
				blocks:   []ckexec.ColumnBlock{blk},
				totals:   totalsBlk,
				extremes: extBlk,
				stats:    ckexec.QueryStats{Rows: 2, ReadRows: 2, BlocksRead: 1},
			}, nil
		},
	}

	q := query.From(probes).Select(probes.ProbeID, probes.Signal, probes.RecordedAt, probes.Score, probes.Note)

	// Tier 1: Scalar
	v, err := ckexec.Scalar[string](t.Context(), drv, q)
	if err != nil || v != "p1" {
		t.Fatalf("Scalar got (%q, %v), want (p1, nil)", v, err)
	}

	// Tier 1: Scalar ErrNoRows
	emptyDrv := &mockDriver{
		caps: ckexec.CapStreaming,
		queryFn: func(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{}, nil
		},
	}
	if _, err := ckexec.Scalar[int64](t.Context(), emptyDrv, q); !errors.Is(err, ckexec.ErrNoRows) {
		t.Fatalf("expected ErrNoRows, got %v", err)
	}

	// Tier 2: ScanStructs (ch tag, db tag, embedded value struct, Nullable, Optional, Totals, Extremes)
	type EmbeddedMeta struct {
		Score int64 `db:"score"`
	}
	type ProbeRow struct {
		EmbeddedMeta
		ID         string                   `ch:"probe_id"`
		Signal     cktype.Decimal           `ch:"signal"`
		RecordedAt time.Time                // snake_case -> recorded_at
		Note       cktype.Nullable[string]  `ch:"note"`
		Ignored    string                   `ch:"-"`
	}
	res, err := ckexec.ScanStructs[ProbeRow](t.Context(), drv, q)
	if err != nil {
		t.Fatalf("ScanStructs: %v", err)
	}
	if len(res.Rows) != 2 || res.Rows[0].ID != "p1" || res.Rows[0].Score != 100 || !res.Rows[0].Note.Valid || res.Rows[0].Note.Val != "ok" {
		t.Fatalf("unexpected row 0: %+v", res.Rows[0])
	}
	if res.Rows[1].Note.Valid {
		t.Fatalf("expected row 1 Note NULL, got %+v", res.Rows[1].Note)
	}
	if len(res.Totals) != 1 || res.Totals[0].ID != "ALL" || res.Totals[0].Score != 300 {
		t.Fatalf("unexpected totals: %+v", res.Totals)
	}
	if len(res.Extremes) != 2 {
		t.Fatalf("unexpected extremes count: %d", len(res.Extremes))
	}

	// Tier 2 with 3-state Optional[string]
	type OptRow struct {
		ID   string                  `db:"probe_id"`
		Note cktype.Optional[string] `db:"note"`
	}
	optRes, err := ckexec.ScanStructs[OptRow](t.Context(), drv, q)
	if err != nil {
		t.Fatalf("ScanStructs Optional: %v", err)
	}
	if !optRes.Rows[0].Note.IsPresent() || !optRes.Rows[1].Note.IsNull() {
		t.Fatalf("unexpected Optional states: %+v", optRes.Rows)
	}

	// Tier 3: Bind + QueryMapped + ReadInto + StreamMapped
	plan := ckexec.Bind(func(b *ckexec.Binder[ProbeRow], r *ProbeRow) {
		b.Bind(probes.ProbeID, &r.ID)
		b.Bind(probes.Signal, &r.Signal)
		b.Bind(probes.RecordedAt, &r.RecordedAt)
		b.Bind(probes.Score, &r.Score)
		b.Bind(probes.Note, &r.Note)
	})
	if err := plan.Err(); err != nil {
		t.Fatalf("Bind failed: %v", err)
	}
	mapped, err := ckexec.QueryMapped(t.Context(), drv, q, plan)
	if err != nil || len(mapped.Rows) != 2 || mapped.Rows[1].Score != 200 {
		t.Fatalf("QueryMapped: %+v, %v", mapped, err)
	}

	buf := make([]ProbeRow, 0, 8)
	stats, err := ckexec.ReadInto(t.Context(), drv, q, plan, &buf)
	if err != nil || len(buf) != 2 || stats.BlocksRead != 1 {
		t.Fatalf("ReadInto: len=%d stats=%+v err=%v", len(buf), stats, err)
	}

	// Tier 3c: StreamMapped early break closes stream while ctx is still live (enabling
	// orderly cancel-drain and pinned session preservation), then cancels streamCtx on return.
	var streamClosed atomic.Bool
	var canceledDuringClose atomic.Bool
	var capturedStreamCtx context.Context
	multiDrv := &mockDriver{
		caps: ckexec.CapStreaming,
		queryFn: func(ctx context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			capturedStreamCtx = ctx
			return &mockBlockStream{
				blocks: []ckexec.ColumnBlock{blk, blk, blk},
				onClose: func() {
					streamClosed.Store(true)
					if ctx.Err() != nil {
						canceledDuringClose.Store(true)
					}
				},
			}, nil
		},
	}
	seen := 0
	for row, err := range ckexec.StreamMapped(t.Context(), multiDrv, q, plan) {
		if err != nil {
			t.Fatalf("StreamMapped err: %v", err)
		}
		seen++
		if row.ID != "p1" {
			t.Fatalf("expected p1, got %q", row.ID)
		}
		break
	}
	if seen != 1 || !streamClosed.Load() || canceledDuringClose.Load() || capturedStreamCtx == nil || capturedStreamCtx.Err() == nil {
		t.Fatalf("early stop invariant failed: seen=%d closed=%v canceledDuringClose=%v postErr=%v",
			seen, streamClosed.Load(), canceledDuringClose.Load(), capturedStreamCtx.Err())
	}

	// StreamMapped terminal error delivered after valid prefix rows
	termErr := errors.New("mid-stream boom")
	errDrv := &mockDriver{
		caps: ckexec.CapStreaming,
		queryFn: func(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{blk}, errAt: 1, termErr: termErr}, nil
		},
	}
	prefixRows := 0
	var gotTerm error
	for _, err := range ckexec.StreamMapped(t.Context(), errDrv, q, plan) {
		if err != nil {
			gotTerm = err
			break
		}
		prefixRows++
	}
	if prefixRows != 2 || !errors.Is(gotTerm, termErr) {
		t.Fatalf("expected 2 prefix rows + terminal error, got rows=%d err=%v", prefixRows, gotTerm)
	}

	// Tier 4: ReadBlocks + ColSlice (schema.Col AND aliased expr.Expr) + ColTicks + ColBytes
	totalSig := expr.Sum(probes.Signal).As("total_sig")
	aliasedBlk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("probe_id", []string{"p1", "p2"}),
			{ColInfo: ckexec.ColumnInfo{Name: "total_sig", Type: "Decimal(38, 5)"}, Slice: []cktype.Decimal{totDec, totDec}},
			{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Ticks: []int64{1000, 2000}},
		},
	}
	aliasDrv := &mockDriver{
		caps: ckexec.CapStreaming,
		queryFn: func(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{aliasedBlk}}, nil
		},
	}
	_, err = ckexec.ReadBlocks(t.Context(), aliasDrv, query.From(probes).Select(probes.ProbeID, totalSig, probes.RecordedAt), func(b ckexec.ColumnBlock) error {
		ids, ok := ckexec.ColSlice(b, probes.ProbeID)
		if !ok || len(ids) != 2 || ids[0] != "p1" {
			return fmt.Errorf("ColSlice schema.Col failed: %v %v", ids, ok)
		}
		sigs, ok := ckexec.ColSlice(b, totalSig)
		if !ok || len(sigs) != 2 || sigs[0].String() != "80.23500" {
			return fmt.Errorf("ColSlice aliased expr failed: %v %v", sigs, ok)
		}
		ticks, ok := ckexec.ColTicks(b, probes.RecordedAt)
		if !ok || len(ticks) != 2 || ticks[1] != 2000 {
			return fmt.Errorf("ColTicks failed: %v %v", ticks, ok)
		}
		rawBytes, offs, ok := ckexec.ColBytes(b, probes.ProbeID)
		if !ok || string(rawBytes[:offs[0]]) != "p1" || string(rawBytes[offs[0]:offs[1]]) != "p2" {
			return fmt.Errorf("ColBytes failed")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ReadBlocks: %v", err)
	}

	// Tier 5: QueryDynamic
	cur, err := ckexec.QueryDynamic(t.Context(), drv, q)
	if err != nil {
		t.Fatalf("QueryDynamic: %v", err)
	}
	defer cur.Close()
	if len(cur.Columns()) != 5 {
		t.Fatalf("expected 5 columns, got %d", len(cur.Columns()))
	}
	dynRows := 0
	for cur.Next(t.Context()) {
		row, err := cur.Row()
		if err != nil || len(row) != 5 {
			t.Fatalf("DynamicCursor.Row: %v %v", row, err)
		}
		if id, ok := cur.Get("probe_id"); !ok || (dynRows == 0 && id != "p1") {
			t.Fatalf("DynamicCursor.Get: %v %v", id, ok)
		}
		dynRows++
	}
	if dynRows != 2 || cur.Err() != nil {
		t.Fatalf("DynamicCursor rows=%d err=%v", dynRows, cur.Err())
	}
	if tot, ok := cur.Totals(); !ok || tot[0] != "ALL" {
		t.Fatalf("DynamicCursor.Totals: %v %v", tot, ok)
	}
	if cur.Stats().ReadRows != 2 {
		t.Fatalf("DynamicCursor.Stats: %+v", cur.Stats())
	}
}

func TestBindSafetyMandate(t *testing.T) {
	type Inner struct {
		A int64
	}
	type BadEmbeddedPtr struct {
		*Inner
		B string
	}
	rp := ckexec.Bind(func(b *ckexec.Binder[BadEmbeddedPtr], r *BadEmbeddedPtr) {
		b.BindName("b", &r.B)
	})
	if !errors.Is(rp.Err(), ckexec.ErrEmbeddedPointerField) {
		t.Fatalf("expected ErrEmbeddedPointerField from Bind, got %v", rp.Err())
	}
	if _, err := ckexec.ScanPlan[BadEmbeddedPtr](); !errors.Is(err, ckexec.ErrEmbeddedPointerField) {
		t.Fatalf("expected ErrEmbeddedPointerField from ScanPlan, got %v", err)
	}

	// Non-struct R rejected
	if _, err := ckexec.ScanPlan[int64](); err == nil {
		t.Fatal("expected non-struct ScanPlan to fail")
	}

	// External stack pointer rejected
	type Good struct {
		ID string
	}
	var external string
	rpExt := ckexec.Bind(func(b *ckexec.Binder[Good], _ *Good) {
		b.BindName("id", &external)
	})
	if rpExt.Err() == nil {
		t.Fatal("expected external pointer binding to fail")
	}

	// Duplicate binding rejected
	rpDup := ckexec.Bind(func(b *ckexec.Binder[Good], r *Good) {
		b.BindName("id", &r.ID)
		b.BindName("id2", &r.ID)
	})
	if rpDup.Err() == nil {
		t.Fatal("expected duplicate field binding to fail")
	}
}

func TestWriteStackInsertBlockAndRun(t *testing.T) {
	spec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt, probes.Score).BatchSpec()
	if err != nil {
		t.Fatalf("BatchSpec: %v", err)
	}
	sink := newMockSink()
	var ranSQL string
	drv := &mockDriver{
		caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch,
		execFn: func(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
			ranSQL = plan.Statement
			return ckexec.ExecSummary{QueryID: "q1", WrittenRows: 1}, nil
		},
		insertFn: func(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
			return sink, nil
		},
	}

	// Run ckadmin plan
	delPlan, err := ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).ToSQL()
	if err != nil {
		t.Fatalf("LightweightDelete: %v", err)
	}
	sum, err := ckexec.Run(t.Context(), drv, delPlan)
	if err != nil || !strings.Contains(ranSQL, "DELETE FROM `probes`") || sum.QueryID != "q1" {
		t.Fatalf("Run failed: sum=%+v sql=%q err=%v", sum, ranSQL, err)
	}

	// InsertBlock multi-chunk Flush + Reset + Commit + AppendTicks + AppendBytes
	ib, err := ckexec.NewInsertBlock(t.Context(), drv, spec)
	if err != nil {
		t.Fatalf("NewInsertBlock: %v", err)
	}
	idW, err := ib.Col(probes.ProbeID)
	if err != nil {
		t.Fatalf("Col(ProbeID): %v", err)
	}
	tsW, err := ib.Col(probes.RecordedAt)
	if err != nil {
		t.Fatalf("Col(RecordedAt): %v", err)
	}
	scW, err := ib.Col(probes.Score)
	if err != nil {
		t.Fatalf("Col(Score): %v", err)
	}

	if err := ckexec.AppendBytes(idW, [][]byte{[]byte("a"), []byte("bb")}); err != nil {
		t.Fatalf("AppendBytes: %v", err)
	}
	if err := ckexec.AppendTicks(tsW, []int64{1000, 2000}); err != nil {
		t.Fatalf("AppendTicks: %v", err)
	}
	scW.AppendSlice([]int64{10, 20})

	if ib.Rows() != 2 || ib.Bytes() <= 0 {
		t.Fatalf("unexpected Rows=%d Bytes=%d", ib.Rows(), ib.Bytes())
	}
	if err := ib.Flush(t.Context()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if ib.Rows() != 0 || sink.flushCnt != 1 {
		t.Fatalf("post-Flush rows=%d flushCnt=%d", ib.Rows(), sink.flushCnt)
	}

	// Second chunk reusing capacity then Commit
	_ = ckexec.AppendBytes(idW, [][]byte{[]byte("ccc")})
	_ = ckexec.AppendTicks(tsW, []int64{3000})
	scW.Append(30)
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !sink.committed || sink.aborted {
		t.Fatalf("expected committed=true aborted=false")
	}
	// Close after Commit is idempotent and does not abort.
	if err := ib.Close(); err != nil || sink.aborted {
		t.Fatalf("Close after Commit failed: err=%v aborted=%v", err, sink.aborted)
	}

	// Uncommitted Close auto-aborts safely.
	sink2 := newMockSink()
	drv.insertFn = func(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
		return sink2, nil
	}
	ib2, _ := ckexec.NewInsertBlock(t.Context(), drv, spec)
	if err := ib2.Close(); err != nil || !sink2.aborted || !sink2.closed {
		t.Fatalf("uncommitted Close should abort+close: err=%v aborted=%v closed=%v", err, sink2.aborted, sink2.closed)
	}

	// InsertStructs
	type InRow struct {
		ProbeID    string    `ch:"probe_id"`
		RecordedAt time.Time `db:"recorded_at"`
		Score      int64     `ch:"score"`
	}
	sink3 := newMockSink()
	drv.insertFn = func(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
		return sink3, nil
	}
	err = ckexec.InsertStructs(t.Context(), drv, spec, []InRow{
		{ProbeID: "x", RecordedAt: time.Now().UTC(), Score: 42},
	})
	if err != nil || !sink3.committed {
		t.Fatalf("InsertStructs: err=%v committed=%v", err, sink3.committed)
	}
}

type mockSessionHandle struct {
	id       string
	caps     ckexec.DriverCap
	mu       sync.Mutex
	execLog  []string
	execErrs map[string]error
	retired  atomic.Bool
	closed   atomic.Bool
	sink     *mockSink
}

func (h *mockSessionHandle) SessionID() string            { return h.id }
func (h *mockSessionHandle) Capabilities() ckexec.DriverCap { return h.caps }
func (h *mockSessionHandle) CompileTarget() query.CompileTarget {
	return query.DefaultTarget()
}
func (h *mockSessionHandle) QueryBlocks(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	h.mu.Lock()
	h.execLog = append(h.execLog, plan.Statement)
	h.mu.Unlock()
	return &mockBlockStream{}, nil
}
func (h *mockSessionHandle) ExecPlan(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	h.mu.Lock()
	h.execLog = append(h.execLog, plan.Statement)
	err := h.execErrs[plan.Statement]
	h.mu.Unlock()
	return ckexec.ExecSummary{}, err
}
func (h *mockSessionHandle) OpenInsert(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if h.sink == nil {
		h.sink = newMockSink()
	}
	return h.sink, nil
}
func (h *mockSessionHandle) Retire() error { h.retired.Store(true); return nil }
func (h *mockSessionHandle) Close() error  { h.closed.Store(true); return nil }

func TestPinnedSessionLIFOAndTransactions(t *testing.T) {
	var lastHandle *mockSessionHandle
	drv := &mockDriver{
		caps: ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapNativeParams,
		sessionFn: func(_ context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
			h := &mockSessionHandle{
				id:       cfg.ID,
				caps:     ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapNativeParams,
				execErrs: make(map[string]error),
			}
			lastHandle = h
			return h, nil
		},
	}

	// 1. LIFO temp table cleanup preserving primary error + nested ancestor ID rejection
	primaryErr := errors.New("primary callback failure")
	var cleanupHookErrs []error
	_, err := ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		if err := s.CreateTemporaryTable(ctx, tempStage); err != nil {
			return struct{}{}, err
		}
		if err := s.CreateTemporaryTableRaw(ctx, "tmp_second", "CREATE TEMPORARY TABLE `tmp_second` (`x` Int64) ENGINE = Memory"); err != nil {
			return struct{}{}, err
		}
		// Reject nested session reusing ancestor session ID
		_, nestedErr := ckexec.RunInSession(ctx, s, func(_ context.Context, _ *ckexec.Session) (struct{}, error) {
			return struct{}{}, nil
		}, ckexec.WithSessionID(s.ID()))
		if nestedErr == nil {
			t.Fatal("expected nested ancestor session ID reuse to fail")
		}
		// Inject a cleanup failure on the first drop to verify primary error preservation
		lastHandle.mu.Lock()
		lastHandle.execErrs["DROP TEMPORARY TABLE IF EXISTS `tmp_second`"] = errors.New("drop failed")
		lastHandle.mu.Unlock()
		return struct{}{}, primaryErr
	}, ckexec.WithSessionID("sess_parent"), ckexec.WithSessionOnCleanupError(func(errs []error, _ string) {
		cleanupHookErrs = errs
	}))
	if !errors.Is(err, primaryErr) {
		t.Fatalf("expected primaryErr preserved, got %v", err)
	}
	if len(cleanupHookErrs) != 1 {
		t.Fatalf("expected 1 cleanup hook error, got %v", cleanupHookErrs)
	}
	// Verify LIFO drop order: tmp_second BEFORE tmp_stage
	log := lastHandle.execLog
	if len(log) < 4 || log[len(log)-2] != "DROP TEMPORARY TABLE IF EXISTS `tmp_second`" || log[len(log)-1] != "DROP TEMPORARY TABLE IF EXISTS `tmp_stage`" {
		t.Fatalf("expected LIFO cleanup order, got %v", log)
	}

	// 2. RunInTx commit + InsertBlock + WithTxSnapshot
	_, err = ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			spec, _ := query.InsertInto(probes).Columns(probes.ProbeID).BatchSpec()
			ib, err := ckexec.NewInsertBlock(ctx, tx, spec)
			if err != nil {
				return err
			}
			w, _ := ib.Col(probes.ProbeID)
			w.Append("in_tx")
			return ib.Commit(ctx)
		}, ckexec.WithTxSnapshot(99))
	})
	if err != nil {
		t.Fatalf("RunInTx commit failed: %v", err)
	}
	if strings.Join(lastHandle.execLog, ";") != "BEGIN TRANSACTION;SET TRANSACTION SNAPSHOT 99;COMMIT" {
		t.Fatalf("unexpected tx SQL log: %v", lastHandle.execLog)
	}

	// 3. RunInTx error auto-rollback
	txBoom := errors.New("business validation failed")
	_, err = ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(_ context.Context, _ *ckexec.Tx) error {
			return txBoom
		})
	})
	if !errors.Is(err, txBoom) {
		t.Fatalf("expected txBoom, got %v", err)
	}
	if strings.Join(lastHandle.execLog, ";") != "BEGIN TRANSACTION;ROLLBACK" {
		t.Fatalf("expected rollback on error, got %v", lastHandle.execLog)
	}

	// 4. RunInTx panic auto-rollback and re-panic
	func() {
		defer func() {
			r := recover()
			if r != "tx-panic" {
				t.Fatalf("expected re-panic tx-panic, got %v", r)
			}
		}()
		_, _ = ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
			return struct{}{}, s.RunInTx(ctx, func(_ context.Context, _ *ckexec.Tx) error {
				panic("tx-panic")
			})
		})
	}()
	if strings.Join(lastHandle.execLog, ";") != "BEGIN TRANSACTION;ROLLBACK" {
		t.Fatalf("expected rollback on panic, got %v", lastHandle.execLog)
	}

	// 5. Mid-flight disconnect marks ExecutionStateUnknown and retires physical lease
	_, err = ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			lastHandle.mu.Lock()
			lastHandle.execErrs["COMMIT"] = errors.New("connection reset by peer")
			lastHandle.mu.Unlock()
			return nil
		})
	})
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.ExecutionState != ckexec.ExecutionStateUnknown || !lastHandle.retired.Load() {
		t.Fatalf("expected ExecutionStateUnknown + retired lease, got err=%v retired=%v", err, lastHandle.retired.Load())
	}

	// 6. ClickHouse server rejection (e.g. experimental transactions disabled) passed through faithfully
	chReject := &ckexec.Error{
		Kind:           ckexec.ErrorKindRequestFailed,
		ExecutionState: ckexec.ExecutionStateRejected,
		ClickHouseCode: 48,
		ClickHouseName: "NOT_IMPLEMENTED",
	}
	_, err = ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		lastHandle.mu.Lock()
		lastHandle.execErrs["BEGIN TRANSACTION"] = chReject
		lastHandle.mu.Unlock()
		return struct{}{}, s.RunInTx(ctx, func(_ context.Context, _ *ckexec.Tx) error { return nil })
	})
	ce2, ok := ckexec.AsClickHouseError(err)
	if !ok || ce2.ClickHouseCode != 48 || ce2.ExecutionState != ckexec.ExecutionStateRejected || lastHandle.retired.Load() {
		t.Fatalf("expected faithful server rejection without retiring lease, got err=%v retired=%v", err, lastHandle.retired.Load())
	}
}

func TestSessionQueueFIFOAndCancel(t *testing.T) {
	var q ckexec.SessionQueue
	rel1, err := q.Acquire(t.Context(), "s1", 1)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}

	var order []int
	var mu sync.Mutex
	var wg sync.WaitGroup

	// Enqueue waiter 2 (will be canceled before release!)
	ctx2, cancel2 := context.WithCancel(t.Context())
	wg.Add(1)
	err2Ch := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, err := q.Acquire(ctx2, "s1", 1)
		err2Ch <- err
	}()
	time.Sleep(15 * time.Millisecond)

	// Enqueue waiter 3 (should acquire right after rel1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		rel3, err := q.Acquire(t.Context(), "s1", 1)
		if err != nil {
			t.Errorf("Acquire 3: %v", err)
			return
		}
		mu.Lock()
		order = append(order, 3)
		mu.Unlock()
		rel3()
	}()
	time.Sleep(15 * time.Millisecond)

	cancel2()
	if err := <-err2Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected waiter 2 canceled, got %v", err)
	}
	rel1()
	wg.Wait()
	if len(order) != 1 || order[0] != 3 {
		t.Fatalf("expected waiter 3 to succeed after waiter 2 canceled, got %v", order)
	}
}

type orderPlugin struct {
	name  string
	panic bool
	log   *[]string
}

func (p orderPlugin) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	*p.log = append(*p.log, "start:"+p.name)
	if p.panic {
		panic("plugin start boom")
	}
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(_ ckexec.QueryFinishEvent) {
			*p.log = append(*p.log, "finish:"+p.name)
		},
	}
}

func TestObservabilityPluginsSlogAndClassifyError(t *testing.T) {
	// Zero-alloc unobserved fast path
	built := false
	ctx, obs := ckexec.Observe(t.Context(), nil, "SELECT 1", func() ckexec.QueryStartEvent {
		built = true
		return ckexec.QueryStartEvent{}
	})
	if built || obs != nil || ctx == nil {
		t.Fatal("expected zero-overhead fast path when plugins is empty")
	}
	obs.Finish(0, 0, false, ckexec.QueryStats{}, nil) // nil-safe

	// Start in registration order, finish in reverse order exactly once, panic isolated
	var events []string
	plugins := []ckexec.QueryPlugin{
		orderPlugin{name: "A", log: &events},
		orderPlugin{name: "P", panic: true, log: &events},
		orderPlugin{name: "B", log: &events},
	}
	_, obs = ckexec.Observe(t.Context(), plugins, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "native"}
	})
	obs.Finish(10, 128, true, ckexec.QueryStats{}, nil)
	obs.Finish(10, 128, true, ckexec.QueryStats{}, nil) // idempotent second call
	want := "start:A,start:P,start:B,finish:B,finish:A"
	if strings.Join(events, ",") != want {
		t.Fatalf("plugin lifecycle got %q, want %q", strings.Join(events, ","), want)
	}

	// NewSlogPlugin: safe low-cardinality fields + trace_id/span_id + no raw SQL/secrets by default
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tc, err := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	if err != nil {
		t.Fatalf("ParseTraceparent: %v", err)
	}
	tctx := ckexec.ContextWithTrace(t.Context(), tc)
	slogPlug := ckexec.NewSlogPlugin(logger)
	_, obs2 := ckexec.Observe(tctx, []ckexec.QueryPlugin{slogPlug}, "SELECT * FROM users WHERE password='supersecretpassword'", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "http", QueryID: "qid-42"}
	})
	chErr := &ckexec.Error{
		Kind:           ckexec.ErrorKindRequestFailed,
		ExecutionState: ckexec.ExecutionStateRejected,
		ClickHouseCode: 60,
		Message:        "Table default.secret failed password=supersecretpassword",
	}
	obs2.Finish(0, 0, true, ckexec.QueryStats{}, chErr)

	out := buf.String()
	for _, mustContain := range []string{"op=SELECT", "transport=http", "query_id=qid-42", "trace_id=0102030405060708090a0b0c0d0e0f10", "span_id=1112131415161718", "ch_code=60", "error_kind=request_failed", "execution_state=rejected"} {
		if !strings.Contains(out, mustContain) {
			t.Fatalf("slog output missing %q:\n%s", mustContain, out)
		}
	}
	if strings.Contains(out, "supersecretpassword") {
		t.Fatalf("slog leaked secret/raw SQL by default:\n%s", out)
	}

	// Opt-in redacted diagnostics scrubs credentials cleanly
	buf.Reset()
	diagPlug := ckexec.NewSlogPlugin(logger, ckexec.WithSlogUnsafeErrorDiagnostics(true), ckexec.WithSlogMaxDiagnosticBytes(120))
	_, obs3 := ckexec.Observe(tctx, []ckexec.QueryPlugin{diagPlug}, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "http", QueryID: "qid-43"}
	})
	obs3.Finish(0, 0, false, ckexec.QueryStats{}, errors.New("connect https://alice:mysecret@host:8443/db bearer tok_123 password=pw_456"))
	if strings.Contains(buf.String(), "mysecret") || strings.Contains(buf.String(), "tok_123") || strings.Contains(buf.String(), "pw_456") {
		t.Fatalf("redacted slog diagnostic leaked credentials:\n%s", buf.String())
	}

	// ClassifyError using internal/errcodes
	cls := ckexec.ClassifyError(chErr)
	if cls.ErrorType != "UNKNOWN_TABLE" || cls.ClickHouseCode != 60 || cls.StatusCode != "60" {
		t.Fatalf("unexpected ClassifyError: %+v", cls)
	}
	derr := ckexec.NewDecodeError("row.signal", "signal", "Decimal(20,5)", 3, "bad", errors.New("parse"))
	if _, ok := ckexec.AsDecodeError(derr); !ok {
		t.Fatal("expected AsDecodeError true")
	}
	if ce, ok := ckexec.AsClickHouseError(derr); !ok || ce.Kind != ckexec.ErrorKindDecode {
		t.Fatalf("expected DecodeError to unwrap as ClickHouseError: %+v %v", ce, ok)
	}
}

func TestNullableOptionalNumericTimeBindAtAndInsertBlockLifecycle(t *testing.T) {
	// Exercise BindAt (positional), Optional (3-state), Nullable (2-state),
	// JSON numeric coercion (float64 -> int64/uint32/float32), and ClickHouse timestamp strings.
	type RichRow struct {
		ID    int64
		Count uint32
		Ratio float32
		TS    time.Time
		Opt   cktype.Option[string]
		Null  cktype.Nullable[int64]
	}

	rawBlk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "id", Type: "Int64"}, Slice: []any{float64(10), float64(20)}},
			{ColInfo: ckexec.ColumnInfo{Name: "count", Type: "UInt32"}, Slice: []any{float64(3), float64(4)}},
			{ColInfo: ckexec.ColumnInfo{Name: "ratio", Type: "Float32"}, Slice: []any{float64(1.25), float64(2.5)}},
			{ColInfo: ckexec.ColumnInfo{Name: "ts", Type: "DateTime64(3, 'UTC')"}, Slice: []any{"2026-05-01 12:34:56.789", "2026-05-02 00:00:00"}},
			{ColInfo: ckexec.ColumnInfo{Name: "opt", Type: "Nullable(String)"}, Slice: []any{"present", nil}},
			{ColInfo: ckexec.ColumnInfo{Name: "nul", Type: "Nullable(Int64)"}, Slice: []any{float64(99), nil}},
		},
	}
	drv := &mockDriver{
		caps: ckexec.CapNativeParams,
		queryFn: func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{rawBlk}}, nil
		},
	}

	plan := ckexec.Bind(func(b *ckexec.Binder[RichRow], r *RichRow) {
		b.BindAt(0, &r.ID)
		b.BindAt(1, &r.Count)
		b.BindAt(2, &r.Ratio)
		b.BindAt(3, &r.TS)
		b.BindAt(4, &r.Opt)
		b.BindAt(5, &r.Null)
	})

	res, err := ckexec.QueryPlanMapped(t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}, plan)
	if err != nil {
		t.Fatalf("QueryPlanMapped BindAt: %v", err)
	}
	rows := res.Rows
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0].ID != 10 || rows[0].Count != 3 || rows[0].Ratio != 1.25 || rows[0].TS.Year() != 2026 {
		t.Fatalf("unexpected row[0]: %+v", rows[0])
	}
	optVal, optOK := rows[0].Opt.Get()
	if rows[0].Opt.State() != cktype.Present || !optOK || optVal != "present" || rows[1].Opt.State() != cktype.NullState {
		t.Fatalf("unexpected Option states: %+v %+v", rows[0].Opt, rows[1].Opt)
	}
	if rows[0].Null.IsNull() || rows[0].Null.Val != 99 || !rows[1].Null.IsNull() {
		t.Fatalf("unexpected Nullable states: %+v %+v", rows[0].Null, rows[1].Null)
	}

	// InsertBlock Reset, Abort, ColWriter.Len, and idempotent Close on uncommitted block.
	sink := newMockSink()
	batchDrv := &mockDriver{
		caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch,
		insertFn: func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
			return sink, nil
		},
	}
	spec, err := query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt, probes.Score).BatchSpec()
	if err != nil {
		t.Fatalf("BatchSpec: %v", err)
	}
	ib, err := ckexec.NewInsertBlock(t.Context(), batchDrv, spec)
	if err != nil {
		t.Fatalf("NewInsertBlock: %v", err)
	}
	wID, err := ib.Col(probes.ProbeID)
	if err != nil {
		t.Fatal(err)
	}
	wTS, err := ib.Col(probes.RecordedAt)
	if err != nil {
		t.Fatal(err)
	}
	wScore, err := ib.Col(probes.Score)
	if err != nil {
		t.Fatal(err)
	}
	if err := ckexec.AppendBytes(wID, [][]byte{[]byte("a"), []byte("b")}); err != nil {
		t.Fatalf("AppendBytes: %v", err)
	}
	if err := ckexec.AppendTicks(wTS, []int64{1000, 2000}); err != nil {
		t.Fatalf("AppendTicks: %v", err)
	}
	wScore.AppendSlice([]int64{1, 2})
	if wID.Len() != 2 || wTS.Len() != 2 || wScore.Len() != 2 || ib.Rows() != 2 {
		t.Fatalf("unexpected lengths: id=%d ts=%d score=%d rows=%d", wID.Len(), wTS.Len(), wScore.Len(), ib.Rows())
	}
	ib.Reset()
	if ib.Rows() != 0 || wID.Len() != 0 {
		t.Fatalf("expected 0 rows after Reset, got %d", ib.Rows())
	}
	if err := ib.Abort(t.Context()); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if err := ib.Close(); err != nil {
		t.Fatalf("Close after Abort: %v", err)
	}
	if !sink.aborted || !sink.closed {
		t.Fatalf("expected sink aborted & closed: aborted=%v closed=%v", sink.aborted, sink.closed)
	}

	// Uncommitted Close auto-aborts safely.
	sink2 := newMockSink()
	batchDrv.insertFn = func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
		return sink2, nil
	}
	ib2, err := ckexec.NewInsertBlock(t.Context(), batchDrv, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := ib2.Close(); err != nil {
		t.Fatalf("uncommitted Close: %v", err)
	}
	if !sink2.aborted || !sink2.closed {
		t.Fatalf("expected uncommitted Close to abort sink: %+v", sink2)
	}

	// TraceContext helpers: FormatTraceparent / Traceparent / Tracestate / IsSampled.
	tc, err := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	if err != nil {
		t.Fatal(err)
	}
	tc.TraceState = "vendor=1"
	if !tc.IsSampled() || tc.Traceparent() != "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01" || tc.Tracestate() != "vendor=1" {
		t.Fatalf("unexpected TraceContext methods: %+v", tc)
	}
}
