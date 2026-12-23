package otel_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	otelcontrib "github.com/ecospec/go-ckom/contrib/otel"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type eventTable struct {
	schema.Table[eventTable, schema.CapPlain]
	N schema.Col[int32]
}

var events = schema.Define("events", func(t *eventTable, d *schema.Def[schema.CapPlain]) {
	t.N = d.Col("n", schema.Int32())
	d.Engine(schema.Memory())
})

type mockExecutor struct {
	plugins []ckexec.QueryPlugin
	traces  []ckexec.TraceContext
	onPlan  func(ctx context.Context, mode string, cfg ckexec.ExecConfig) (ckexec.BlockStream, uint64, uint64, bool, ckexec.QueryStats, error)
}

func (m *mockExecutor) Capabilities() ckexec.DriverCap {
	return ckexec.CapNativeParams | ckexec.CapStreaming | ckexec.CapColumnarBatch
}
func (m *mockExecutor) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

func (m *mockExecutor) startObs(ctx context.Context, mode, sql, qid string) (context.Context, *ckexec.Observation) {
	op, _, _ := strings.Cut(strings.TrimSpace(sql), " ")
	ctx, obs := ckexec.Observe(ctx, m.plugins, sql, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation: strings.ToUpper(op), Transport: "native", Mode: mode,
			QueryID: qid, SessionID: "test-session", Database: "warehouse", Table: "events",
			ServerAddress: "ch.internal", ServerPort: 9000,
		}
	})
	tc, _ := ckexec.TraceFromContext(ctx)
	m.traces = append(m.traces, tc)
	return ctx, obs
}

func (m *mockExecutor) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	ctx, obs := m.startObs(ctx, "query", plan.Statement, cfg.QueryID)
	stream, rows, b, hasRows, stats, err := m.onPlan(ctx, "query", cfg)
	if err != nil {
		obs.Finish(rows, b, hasRows, stats, err)
		return nil, err
	}
	return &obsStream{BlockStream: stream, obs: obs, rows: rows, bytes: b, hasRows: hasRows, stats: stats}, nil
}

func (m *mockExecutor) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	ctx, obs := m.startObs(ctx, "exec", plan.Statement, cfg.QueryID)
	_, rows, b, hasRows, stats, err := m.onPlan(ctx, "exec", cfg)
	obs.Finish(rows, b, hasRows, stats, err)
	return ckexec.ExecSummary{QueryID: cfg.QueryID}, err
}

func (m *mockExecutor) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	_, obs := m.startObs(ctx, "insert", spec.Statement, cfg.QueryID)
	return &obsSink{obs: obs}, nil
}

type obsStream struct {
	ckexec.BlockStream
	obs         *ckexec.Observation
	rows, bytes uint64
	hasRows     bool
	stats       ckexec.QueryStats
}

func (s *obsStream) Close() error {
	err := s.BlockStream.Close()
	s.obs.Finish(s.rows, s.bytes, s.hasRows, s.stats, err)
	return err
}

type obsSink struct {
	obs         *ckexec.Observation
	rows, bytes uint64
}

func (s *obsSink) AppendColumnSlice(_ int, slice any) error {
	if ns, ok := slice.([]int32); ok {
		s.rows += uint64(len(ns))
		s.bytes += uint64(len(ns) * 4)
	}
	return nil
}
func (*obsSink) AppendColumnTicks(int, []int64) error          { return nil }
func (*obsSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (*obsSink) Flush(context.Context) error                   { return nil }
func (s *obsSink) Reset()                                      { s.rows, s.bytes = 0, 0 }
func (s *obsSink) Commit(context.Context) error                { s.obs.Finish(s.rows, s.bytes, false, ckexec.QueryStats{}, nil); return nil }
func (s *obsSink) Abort(context.Context) error                 { s.obs.Finish(0, 0, false, ckexec.QueryStats{}, nil); return nil }
func (*obsSink) Close() error                                  { return nil }

type singleBlockStream struct {
	blk  ckexec.ColumnBlock
	sent bool
}

func (s *singleBlockStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return s.blk, nil
}
func (*singleBlockStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (*singleBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (*singleBlockStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{} }
func (*singleBlockStream) Close() error                         { return nil }

func traceRecorder(t *testing.T, sampler sdktrace.Sampler) (trace.Tracer, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	p := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p.Tracer("test"), rec
}

func wantAttr(t *testing.T, set attribute.Set, key string, want any) {
	t.Helper()
	got, ok := set.Value(attribute.Key(key))
	if !ok || got.AsInterface() != want {
		t.Fatalf("%q = %v (ok=%v), want %v", key, got.AsInterface(), ok, want)
	}
}

func TestSpansMetricsAndSlogCorrelation(t *testing.T) {
	tracer, spans := traceRecorder(t, sdktrace.AlwaysSample())
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	plugins, err := otelcontrib.NewPlugins(
		tracer, provider.Meter("test"),
		otelcontrib.WithIncludeStatement(true),
		otelcontrib.WithAttributes(
			attribute.String("suite", "integration"),
			attribute.Int64("attempt", 3),
			attribute.Bool("enabled", true),
			attribute.Float64("ratio", 1.25),
			attribute.String("db.injected", "private"),
			attribute.String("error.type", "forged"),
			attribute.Float64("infinite", math.Inf(1)),
			attribute.StringSlice("unsupported_slice", []string{"private"}),
		),
	)
	if err != nil || len(plugins) != 2 {
		t.Fatalf("NewPlugins: %v (len=%d)", err, len(plugins))
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	allPlugins := append(plugins, ckexec.NewSlogPlugin(logger))

	blk := &ckexec.MemBlock{RowCount: 2, Cols: []*ckexec.MemColumn{{ColInfo: ckexec.ColumnInfo{Name: "n", Type: "Int32"}, Slice: []int32{1, 2}}}}
	stats := ckexec.QueryStats{Elapsed: 8 * time.Millisecond, Rows: 2, ReadRows: 5, ReadBytes: 120, BlocksRead: 1, HasRowsBeforeLimit: true, RowsBeforeLimitAtLeast: 9}
	drv := &mockExecutor{
		plugins: allPlugins,
		onPlan: func(ctx context.Context, mode string, cfg ckexec.ExecConfig) (ckexec.BlockStream, uint64, uint64, bool, ckexec.QueryStats, error) {
			if !trace.SpanContextFromContext(ctx).IsSampled() {
				t.Error("expected sampled span context")
			}
			if mode == "query" {
				return &singleBlockStream{blk: blk}, 2, 64, true, stats, nil
			}
			if cfg.QueryID == "failed" {
				return nil, 0, 0, false, ckexec.QueryStats{}, &ckexec.Error{
					Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected,
					ClickHouseCode: 60, ClickHouseName: "UNKNOWN_TABLE", Message: "Table missing password=super-secret",
				}
			}
			return nil, 0, 32, false, ckexec.QueryStats{Elapsed: time.Millisecond}, nil
		},
	}

	type row struct {
		N int32 `ch:"n"`
	}
	ctx := t.Context()
	if res, err := ckexec.ScanStructs[row](ctx, drv, query.From(events).Select(events.N), ckexec.WithQueryID("eager")); err != nil || len(res.Rows) != 2 {
		t.Fatalf("ScanStructs: %v", err)
	}
	delPlan, _ := ckadmin.LightweightDelete(events, events.N.Eq(1)).ToSQL()
	if _, err := ckexec.Run(ctx, drv, delPlan, ckexec.WithQueryID("command")); err != nil {
		t.Fatal(err)
	}
	spec, _ := query.InsertInto(events).BatchSpec()
	if err := ckexec.InsertStructs(ctx, drv, spec, []row{{N: 10}, {N: 20}}, ckexec.WithQueryID("insert")); err != nil {
		t.Fatal(err)
	}
	optPlan, _ := ckadmin.Optimize(events).ToSQL()
	if _, err := ckexec.Run(ctx, drv, optPlan, ckexec.WithQueryID("failed")); err == nil {
		t.Fatal("expected execution error")
	}

	ended := spans.Ended()
	if len(ended) != 4 {
		t.Fatalf("ended spans = %d, want 4", len(ended))
	}
	set0 := attribute.NewSet(ended[0].Attributes()...)
	wantAttr(t, set0, "db.system.name", "clickhouse")
	wantAttr(t, set0, "db.operation.name", "SELECT")
	wantAttr(t, set0, "db.namespace", "warehouse")
	wantAttr(t, set0, "suite", "integration")
	wantAttr(t, set0, "db.response.returned_rows", int64(2))
	wantAttr(t, set0, "ckom.read.rows", int64(5))
	for _, banned := range []string{"db.injected", "infinite", "unsupported_slice"} {
		if _, ok := set0.Value(attribute.Key(banned)); ok {
			t.Fatalf("unexpected banned attr %q", banned)
		}
	}
	set3 := attribute.NewSet(ended[3].Attributes()...)
	wantAttr(t, set3, "error.type", "UNKNOWN_TABLE")
	wantAttr(t, set3, "db.response.status_code", "60")
	if ended[3].Status().Code != codes.Error || ended[3].Status().Description != "" {
		t.Fatalf("unexpected error span status: %+v", ended[3].Status())
	}

	sc0 := ended[0].SpanContext()
	if !strings.Contains(logBuf.String(), "trace_id="+sc0.TraceID().String()) || !strings.Contains(logBuf.String(), "span_id="+sc0.SpanID().String()) {
		t.Fatalf("slog missing trace correlation: %s", logBuf.String())
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, inst := range rm.ScopeMetrics[0].Metrics {
		names = append(names, inst.Name)
	}
	slices.Sort(names)
	wantNames := []string{"ckom.client.error.count", "ckom.client.operation.bytes", "ckom.client.operation.count", "ckom.client.operation.rows", "db.client.operation.duration"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("metrics = %v, want %v", names, wantNames)
	}
}

func TestDiagnosticsRedactionPropagationAndRegistrationFailure(t *testing.T) {
	// 1. Error diagnostic redaction and UTF-8-safe truncation.
	tracer, rec := traceRecorder(t, sdktrace.AlwaysSample())
	plugin := otelcontrib.NewTracingPlugin(tracer, otelcontrib.WithIncludeErrorDiagnostics(true), otelcontrib.WithMaxDiagnosticBytes(85))
	_, obs := ckexec.Observe(t.Context(), []ckexec.QueryPlugin{plugin}, "SELECT 'secret'", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Mode: "query"}
	})
	obs.Finish(0, 0, false, ckexec.QueryStats{}, &ckexec.Error{
		Kind: ckexec.ErrorKindTimeout, ExecutionState: ckexec.ExecutionStateUnknown, HTTPStatus: 504,
		Message: "https://user:secret@ch/ Authorization: Bearer bearer-secret password=pwd-secret " + strings.Repeat("雪", 60),
	})
	msg := rec.Ended()[0].Status().Description
	if len(msg) > 85 || !utf8.ValidString(msg) || strings.Contains(msg, "secret") || !strings.HasSuffix(msg, "...") {
		t.Fatalf("bad redacted diagnostic: %q", msg)
	}

	// 2. W3C TraceContext propagation (sampled vs unsampled vs disabled) without leaking baggage.
	tid, _ := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	pid, _ := trace.SpanIDFromHex("0123456789abcdef")
	ts, _ := trace.ParseTraceState("vendor=value")
	mem, _ := baggage.NewMember("secret", "value")
	bag, _ := baggage.New(mem)
	for _, tc := range []struct {
		sampler sdktrace.Sampler
		enable  bool
		want    bool
	}{
		{sdktrace.AlwaysSample(), false, false},
		{sdktrace.AlwaysSample(), true, true},
		{sdktrace.NeverSample(), true, false},
	} {
		tr, _ := traceRecorder(t, tc.sampler)
		plg := otelcontrib.NewTracingPlugin(tr, otelcontrib.WithPropagateTraceContext(tc.enable))
		parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: pid, TraceState: ts, Remote: true})
		ctx := baggage.ContextWithBaggage(trace.ContextWithRemoteSpanContext(t.Context(), parent), bag)
		scoped, o := ckexec.Observe(ctx, []ckexec.QueryPlugin{plg}, "SELECT 1", func() ckexec.QueryStartEvent { return ckexec.QueryStartEvent{Operation: "SELECT"} })
		gotTC, ok := ckexec.TraceFromContext(scoped)
		o.Finish(0, 0, false, ckexec.QueryStats{}, nil)
		if ok != tc.want || (tc.want && (gotTC.Tracestate() != "vendor=value" || strings.Contains(gotTC.Tracestate(), "secret"))) {
			t.Fatalf("propagation ok=%v tc=%+v want=%v", ok, gotTC, tc.want)
		}
	}

	// 3. Nil meter no-op + instrument registration error propagation.
	if mp, err := otelcontrib.NewMetricsPlugin(nil); err != nil || mp == nil {
		t.Fatalf("NewMetricsPlugin(nil) = (%v, %v)", mp, err)
	}
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	cause := errors.New("boom")
	if _, err := otelcontrib.NewMetricsPlugin(failingMeter{Meter: provider.Meter("m"), err: cause}); !errors.Is(err, cause) {
		t.Fatalf("expected registration error, got %v", err)
	}
}

type failingMeter struct {
	metric.Meter
	err error
}

func (m failingMeter) Float64Histogram(string, ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return nil, m.err
}
