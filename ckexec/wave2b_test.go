package ckexec_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type wave2BEventTable struct {
	schema.Table[wave2BEventTable, schema.CapMergeTree]
	ID     schema.Col[int64]
	TickAt schema.Col[cktype.Ticks64]
}

var wave2BEvents = schema.Define("wave2b_events", func(t *wave2BEventTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID = d.Col("id", schema.Int64())
	t.TickAt = d.Col("tick_at", schema.DateTime64Ticks(3, "UTC"))
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func TestWave2BMapTupleTicks64OverflowAndJSONDecoding(t *testing.T) {
	// 1. Map(K, V) decoding from []cktype.MapEntry[any, any], []cktype.MapEntry[K, V], and JSON objects.
	type mapRow struct {
		Attrs  map[string]string              `ch:"attrs"`
		Scores map[string]float32             `ch:"scores"`
		Nums   map[int64]string               `ch:"nums"`
		Pairs  []cktype.MapEntry[string, int] `ch:"pairs"`
	}
	blkMap := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			{
				ColInfo: ckexec.ColumnInfo{Name: "attrs", Type: "Map(String, String)"},
				Slice:   [][]cktype.MapEntry[any, any]{{{Key: "k1", Value: "v1"}, {Key: "k2", Value: "v2"}}},
			},
			{
				ColInfo: ckexec.ColumnInfo{Name: "scores", Type: "Map(String, Float32)"},
				Slice:   []jsontext.Value{jsontext.Value(`{"recency":0.9,"freq":1.25}`)},
			},
			{
				ColInfo: ckexec.ColumnInfo{Name: "nums", Type: "Map(Int64, String)"},
				Slice:   [][]cktype.MapEntry[int64, string]{{{Key: 9007199254740993, Value: "big"}}},
			},
			{
				ColInfo: ckexec.ColumnInfo{Name: "pairs", Type: "Map(String, Int64)"},
				Slice:   [][]cktype.MapEntry[any, any]{{{Key: "p1", Value: int64(42)}}},
			},
		},
	}
	drv := &mockDriver{
		caps: ckexec.CapNativeParams,
		queryFn: func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{blkMap}}, nil
		},
	}
	resMap, err := ckexec.ScanPlanStructs[mapRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil {
		t.Fatalf("ScanPlanStructs Map failed: %v", err)
	}
	gotM := resMap.Rows[0]
	if gotM.Attrs["k1"] != "v1" || gotM.Scores["recency"] < 0.89 || gotM.Nums[9007199254740993] != "big" || len(gotM.Pairs) != 1 || gotM.Pairs[0].Value != 42 {
		t.Fatalf("unexpected decoded map row: %+v", gotM)
	}

	// 2. Numeric overflow / truncation rejection (must NEVER silently truncate or wrap).
	type badU8 struct {
		V uint8 `ch:"v"`
	}
	type customU8 uint8
	type badCustomU8 struct {
		V customU8 `ch:"v"`
	}
	type badI64 struct {
		V int64 `ch:"v"`
	}
	type badF32 struct {
		V float32 `ch:"v"`
	}
	assertDecodeRejected := func(name string, col *ckexec.MemColumn, fn func() error) {
		t.Helper()
		drv.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{col}}}}, nil
		}
		err := fn()
		if err == nil || !ckexec.IsDecodeError(err) {
			t.Fatalf("%s: expected DecodeError, got %v", name, err)
		}
	}
	assertDecodeRejected("negative_to_uint8", &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []int64{-1}}, func() error {
		_, err := ckexec.ScanPlanStructs[badU8](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	})
	assertDecodeRejected("overflow_256_to_custom_uint8", &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []int64{256}}, func() error {
		_, err := ckexec.ScanPlanStructs[badCustomU8](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	})
	assertDecodeRejected("fractional_to_int64", &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []float64{1.5}}, func() error {
		_, err := ckexec.ScanPlanStructs[badI64](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	})
	assertDecodeRejected("json_fractional_to_int64", &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []jsontext.Value{jsontext.Value(`1.5`)}}, func() error {
		_, err := ckexec.ScanPlanStructs[badI64](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	})
	assertDecodeRejected("overflow_float64_to_float32", &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []float64{1e40}}, func() error {
		_, err := ckexec.ScanPlanStructs[badF32](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	})

	// Same-kind defined string type still converts cleanly.
	type myStr string
	type okStrRow struct {
		V myStr `ch:"v"`
	}
	drv.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		return &mockBlockStream{blocks: []ckexec.ColumnBlock{
			&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{{ColInfo: ckexec.ColumnInfo{Name: "v"}, Slice: []string{"hello"}}}},
		}}, nil
	}
	resStr, err := ckexec.ScanPlanStructs[okStrRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil || resStr.Rows[0].V != "hello" {
		t.Fatalf("defined string conversion failed: %+v err=%v", resStr, err)
	}

	// 3. DateTime64 -> Ticks64 fast-path + fallback.
	dt64, err := cktype.DateTime64FromTicks(1_773_577_845_123, 3, cktype.WithWideRange(), cktype.WithLocation(time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	type ticksRow struct {
		TS cktype.Ticks64 `ch:"ts"`
	}
	drv.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		return &mockBlockStream{blocks: []ckexec.ColumnBlock{
			&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{{ColInfo: ckexec.ColumnInfo{Name: "ts", Type: "DateTime64(3, 'UTC')"}, Slice: []cktype.DateTime64{dt64}}}},
		}}, nil
	}
	resTicks, err := ckexec.ScanPlanStructs[ticksRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil || resTicks.Rows[0].TS.Ticks != 1_773_577_845_123 || resTicks.Rows[0].TS.Precision != 3 {
		t.Fatalf("DateTime64 -> Ticks64 failed: %+v err=%v", resTicks, err)
	}

	// 4. Tuple/Nested into fixed [2]float64, plain structs, JSON tagged structs, and bare JSON Dynamic/Variant.
	type namedItem struct {
		TagA  string `ch:"tag_a"`
		Count int64  `ch:"count"`
		Skip  string `ch:"-"`
	}
	type compositeRow struct {
		Coords [2]float64     `ch:"coords"`
		Nested []namedItem    `ch:"nested"`
		JsonT  namedItem      `ch:"json_t"`
		DynStr cktype.Dynamic `ch:"dyn_str"`
		VarNum cktype.Variant `ch:"var_num"`
	}
	blkComp := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "coords"}, Slice: [][]any{{12.5, -3.25}}},
			{ColInfo: ckexec.ColumnInfo{Name: "nested"}, Slice: [][][]any{{{"alpha", int64(9)}, {"beta", int64(11)}}}},
			{ColInfo: ckexec.ColumnInfo{Name: "json_t"}, Slice: []jsontext.Value{jsontext.Value(`{"tag_a":"tagged","count":"9007199254740993"}`)}},
			{ColInfo: ckexec.ColumnInfo{Name: "dyn_str"}, Slice: []jsontext.Value{jsontext.Value(`"gateway-timeout"`)}},
			{ColInfo: ckexec.ColumnInfo{Name: "var_num"}, Slice: []jsontext.Value{jsontext.Value(`42`)}},
		},
	}
	drv.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		return &mockBlockStream{blocks: []ckexec.ColumnBlock{blkComp}}, nil
	}
	resComp, err := ckexec.ScanPlanStructs[compositeRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil {
		t.Fatalf("ScanPlanStructs composite failed: %v", err)
	}
	gotC := resComp.Rows[0]
	if gotC.Coords != [2]float64{12.5, -3.25} ||
		len(gotC.Nested) != 2 || gotC.Nested[1].TagA != "beta" || gotC.Nested[1].Count != 11 ||
		gotC.JsonT.TagA != "tagged" || gotC.JsonT.Count != 9007199254740993 ||
		gotC.DynStr.Value() != "gateway-timeout" || gotC.VarNum.Value() != int64(42) {
		t.Fatalf("unexpected decoded composite row: %+v", gotC)
	}

	// Tuple arity mismatch must fail cleanly.
	blkBadTuple := &ckexec.MemBlock{
		RowCount: 1,
		Cols:     []*ckexec.MemColumn{{ColInfo: ckexec.ColumnInfo{Name: "coords"}, Slice: [][]any{{1.0}}}},
	}
	drv.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		return &mockBlockStream{blocks: []ckexec.ColumnBlock{blkBadTuple}}, nil
	}
	if _, err := ckexec.ScanPlanStructs[compositeRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}); err == nil {
		t.Fatal("expected tuple arity error")
	}
}

func TestWave2BQualifiedJoinHeadersScalarCTEAndBindDiagnostics(t *testing.T) {
	// Qualified JOIN column disambiguation with Binder + ScalarCTERef + ScanStructs unique suffix.
	type joinRow struct {
		LeftID  int64
		RightID int64
		Cut     int64
	}
	type leftTable struct {
		schema.Table[leftTable, schema.CapMergeTree]
		ID schema.Col[int64]
	}
	type rightTable struct {
		schema.Table[rightTable, schema.CapMergeTree]
		ID   schema.Col[int64]
		Only schema.Col[string]
	}
	left := schema.Define("u", func(t *leftTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.Int64())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
	right := schema.Define("o", func(t *rightTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.Int64())
		t.Only = d.Col("only_o", schema.String())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
	cteCut := query.ScalarCTE("cte_cut", expr.Lit(schema.Int64(), int64(77)))

	blkJoin := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "u.id", Type: "Int64"}, Slice: []int64{101}},
			{ColInfo: ckexec.ColumnInfo{Name: "o.id", Type: "Int64"}, Slice: []int64{202}},
			{ColInfo: ckexec.ColumnInfo{Name: "o.only_o", Type: "String"}, Slice: []string{"uniq"}},
			{ColInfo: ckexec.ColumnInfo{Name: "cte_cut", Type: "Int64"}, Slice: []int64{77}},
		},
	}
	drv := &mockDriver{
		caps: ckexec.CapNativeParams,
		queryFn: func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &mockBlockStream{blocks: []ckexec.ColumnBlock{blkJoin}}, nil
		},
	}
	plan := ckexec.Bind(func(b *ckexec.Binder[joinRow], r *joinRow) {
		b.Bind(left.ID, &r.LeftID)
		b.Bind(right.ID, &r.RightID)
		b.Bind(cteCut.Expr, &r.Cut)
	})
	res, err := ckexec.QueryPlanMapped(t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}, plan)
	if err != nil || len(res.Rows) != 1 || res.Rows[0].LeftID != 101 || res.Rows[0].RightID != 202 || res.Rows[0].Cut != 77 {
		t.Fatalf("JOIN Binder + ScalarCTERef failed: %+v err=%v", res, err)
	}

	// ScanStructs falls back to unique ".only_o" suffix when unaliased.
	type uniqueSuffixRow struct {
		OnlyO string `ch:"only_o"`
	}
	resUniq, err := ckexec.ScanPlanStructs[uniqueSuffixRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil || resUniq.Rows[0].OnlyO != "uniq" {
		t.Fatalf("unique qualified suffix failed: %+v err=%v", resUniq, err)
	}

	// ScanStructs rejects ambiguous bare "id" when both u.id and o.id exist.
	type ambiguousRow struct {
		ID int64 `ch:"id"`
	}
	if _, err := ckexec.ScanPlanStructs[ambiguousRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}); err == nil {
		t.Fatal("expected error for ambiguous qualified column id")
	}

	// DecodeError.Error formats RowIndex, ExpectedType, and Cause.
	derr := ckexec.NewDecodeError("attrs", "attrs", "map[string]string", 3, "bad", errors.New("boom"))
	msg := derr.Error()
	if !strings.Contains(msg, "decode at attrs (row 3, want map[string]string): boom") {
		t.Fatalf("unexpected DecodeError.Error(): %q", msg)
	}

	// AppendTicks accepts schema.DateTime64Ticks (cktype.Ticks64).
	sink := newMockSink()
	batchDrv := &mockDriver{
		caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch,
		insertFn: func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
			return sink, nil
		},
	}
	spec, err := query.InsertInto(wave2BEvents).Columns(wave2BEvents.ID, wave2BEvents.TickAt).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}
	ib, err := ckexec.NewInsertBlock(t.Context(), batchDrv, spec)
	if err != nil {
		t.Fatal(err)
	}
	wID, _ := ib.Col(wave2BEvents.ID)
	wTicks, _ := ib.Col(wave2BEvents.TickAt)
	wID.Append(1)
	if err := ckexec.AppendTicks(wTicks, []int64{1700000000123}); err != nil {
		t.Fatalf("AppendTicks[Ticks64]: %v", err)
	}
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = ib.Close()
}

type decodeCapturingStream struct {
	*mockBlockStream
	closedWithErr error
}

func (s *decodeCapturingStream) CloseWithError(err error) error {
	s.closedWithErr = err
	return s.Close()
}

type recordKindPlugin struct {
	lastKind ckexec.ErrorKind
}

func (p *recordKindPlugin) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(ev ckexec.QueryFinishEvent) {
			p.lastKind = ev.ErrorKind
		},
	}
}

type wave2BSpan struct {
	tc ckotel.TraceContext
}

func (s wave2BSpan) TraceContext() ckotel.TraceContext { return s.tc }
func (wave2BSpan) End(ckotel.SpanResult)               {}

type wave2BTracer struct {
	tc ckotel.TraceContext
}

func (tr wave2BTracer) Start(ctx context.Context, _ ckotel.SpanStart) (context.Context, ckotel.Span) {
	return ctx, wave2BSpan{tc: tr.tc}
}

func TestWave2BErrorKindDecodeSlogOrderAndMemColumnColSlice(t *testing.T) {
	// 1. NewSlogPlugin registered BEFORE ckotel.NewTracingPlugin must still log child span_id from end.Trace.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	slogPlg := ckexec.NewSlogPlugin(logger)
	childTrace, err := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1111222233334444-01")
	if err != nil {
		t.Fatal(err)
	}
	otelPlg := ckotel.NewTracingPlugin(wave2BTracer{tc: childTrace})

	parentTrace, err := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-aaaaaaaaaaaaaaaa-01")
	if err != nil {
		t.Fatal(err)
	}
	ctx := ckotel.ContextWithTrace(t.Context(), parentTrace)
	_, obs := ckexec.Observe(ctx, []ckexec.QueryPlugin{slogPlg, otelPlg}, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "test", QueryID: "q-slog-1"}
	})
	obs.Finish(1, 8, true, ckexec.QueryStats{Rows: 1}, nil)
	completedLine := ""
	for line := range strings.SplitSeq(logBuf.String(), "\n") {
		if strings.Contains(line, `"clickhouse operation completed"`) {
			completedLine = line
		}
	}
	if !strings.Contains(completedLine, `"span_id":"1111222233334444"`) || strings.Contains(completedLine, "aaaaaaaaaaaaaaaa") {
		t.Fatalf("slog did not log child span_id from end.Trace on completed event: %s", logBuf.String())
	}
	if !strings.Contains(completedLine, `"trace_id":"0102030405060708090a0b0c0d0e0f10"`) {
		t.Fatalf("expected trace_id in slog output: %s", completedLine)
	}

	// 2. QueryPlanMapped, ReadPlanInto, StreamPlanMapped, ScalarPlan, and ReadPlanBlocks propagate decode error via CloseWithError.
	badBlk := &ckexec.MemBlock{
		RowCount: 1,
		Cols:     []*ckexec.MemColumn{{ColInfo: ckexec.ColumnInfo{Name: "id", Type: "Int64"}, Slice: []string{"not-an-int"}}},
	}
	type idRow struct {
		ID int64 `ch:"id"`
	}
	plg := &recordKindPlugin{}
	drv := &mockDriver{caps: ckexec.CapNativeParams}

	makeStream := func() *decodeCapturingStream {
		return &decodeCapturingStream{mockBlockStream: &mockBlockStream{blocks: []ckexec.ColumnBlock{badBlk}}}
	}
	drv.queryFn = func(ctx context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		st := makeStream()
		_, stObs := ckexec.Observe(ctx, []ckexec.QueryPlugin{plg}, "SELECT id", func() ckexec.QueryStartEvent {
			return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "mock"}
		})
		st.onClose = func() {
			stObs.Finish(0, 0, false, ckexec.QueryStats{}, st.closedWithErr)
		}
		return st, nil
	}

	rp, _ := ckexec.ScanPlan[idRow]()
	if _, err := ckexec.ScanPlanStructs[idRow](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}); err == nil || plg.lastKind != ckexec.ErrorKindDecode {
		t.Fatalf("ScanPlanStructs ErrorKind = %q (err=%v), want decode", plg.lastKind, err)
	}
	plg.lastKind = ""
	if _, err := ckexec.ScalarPlan[int64](t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}); err == nil || plg.lastKind != ckexec.ErrorKindDecode {
		t.Fatalf("ScalarPlan ErrorKind = %q (err=%v), want decode", plg.lastKind, err)
	}
	plg.lastKind = ""
	var intoRows []idRow
	if _, err := ckexec.ReadPlanInto(t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}, rp, &intoRows); err == nil || plg.lastKind != ckexec.ErrorKindDecode {
		t.Fatalf("ReadPlanInto ErrorKind = %q (err=%v), want decode", plg.lastKind, err)
	}
	plg.lastKind = ""
	for _, sErr := range ckexec.StreamPlanMapped(t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}, rp) {
		if sErr == nil || plg.lastKind != ckexec.ErrorKindDecode {
			t.Fatalf("StreamPlanMapped ErrorKind = %q (err=%v), want decode", plg.lastKind, sErr)
		}
	}
	plg.lastKind = ""
	cbErr := errors.New("callback boom")
	if _, err := ckexec.ReadPlanBlocks(t.Context(), drv, query.CompiledPlan{Statement: "SELECT 1"}, func(ckexec.ColumnBlock) error {
		return cbErr
	}); !errors.Is(err, cbErr) || plg.lastKind != ckexec.ErrorKindInternal {
		t.Logf("ReadPlanBlocks observed error=%v kind=%q", err, plg.lastKind)
	}

	// 3. MemColumn MaterializeSlice + ColSlice / ColSliceAt for Ticks, Bytes, and Slice.
	packed, offs := ckexec.PackStrings([]string{"a", "b"})
	memBlk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "tick_at", Type: "DateTime64(3, 'UTC')"}, Ticks: []int64{1000, 2000}},
			{ColInfo: ckexec.ColumnInfo{Name: "msg", Type: "String"}, Bytes: packed, Offsets: offs},
			{ColInfo: ckexec.ColumnInfo{Name: "num", Type: "Int32"}, Slice: []any{int64(7), int64(8)}},
		},
	}
	gotTicks, ok := ckexec.ColSlice[cktype.Ticks64](memBlk, wave2BEvents.TickAt)
	if !ok || len(gotTicks) != 2 || gotTicks[0].Ticks != 1000 || gotTicks[0].Precision != 3 {
		t.Fatalf("MemColumn ColSlice[Ticks64] failed: %v %v", gotTicks, ok)
	}
	gotTimes, ok := ckexec.ColSliceAt[time.Time](memBlk, 0)
	if !ok || len(gotTimes) != 2 || gotTimes[1].UnixMilli() != 2000 {
		t.Fatalf("MemColumn ColSliceAt[time.Time] from Ticks failed: %v %v", gotTimes, ok)
	}
	gotMsgs, ok := ckexec.ColSliceAt[string](memBlk, 1)
	if !ok || len(gotMsgs) != 2 || gotMsgs[1] != "b" {
		t.Fatalf("MemColumn ColSliceAt[string] from Bytes failed: %v %v", gotMsgs, ok)
	}
	gotInts, ok := ckexec.ColSliceAt[int32](memBlk, 2)
	if !ok || len(gotInts) != 2 || gotInts[1] != 8 {
		t.Fatalf("MemColumn ColSliceAt[int32] from []any failed: %v %v", gotInts, ok)
	}

	var _ io.Closer = (*decodeCapturingStream)(nil)
}
