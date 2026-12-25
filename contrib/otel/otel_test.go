package otel_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/ckexec"
	otelcontrib "github.com/ecospec/go-ckom/contrib/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func traceRec(t *testing.T, s sdktrace.Sampler) (trace.Tracer, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	p := sdktrace.NewTracerProvider(sdktrace.WithSampler(s), sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	return p.Tracer("test"), rec
}

func TestOTelSpansMetricsRedactionAndPropagation(t *testing.T) {
	tracer, spans := traceRec(t, sdktrace.AlwaysSample())
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	plugins, err := otelcontrib.NewPlugins(tracer, mp.Meter("test"),
		otelcontrib.WithIncludeStatement(true), otelcontrib.WithIncludeErrorDiagnostics(true), otelcontrib.WithMaxDiagnosticBytes(85),
		otelcontrib.WithAttributes(attribute.String("suite", "int"), attribute.String("db.injected", "drop"), attribute.Float64("inf", math.Inf(1)), attribute.StringSlice("sl", []string{"drop"})),
	)
	if err != nil || len(plugins) != 2 {
		t.Fatalf("NewPlugins: %v %d", err, len(plugins))
	}
	var logBuf bytes.Buffer
	all := append(plugins, ckexec.NewSlogPlugin(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	ctx, obs := ckexec.Observe(t.Context(), all, "SELECT n FROM events", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "chgo", Mode: "query", Database: "wh", Table: "events", ServerAddress: "ch.local", ServerPort: 9000}
	})
	obs.Finish(2, 64, true, ckexec.QueryStats{Elapsed: 5 * time.Millisecond, ReadRows: 5, BlocksRead: 1, HasRowsBeforeLimit: true, RowsBeforeLimitAtLeast: 9}, nil)
	_, obsErr := ckexec.Observe(t.Context(), all, "SELECT 'secret'", func() ckexec.QueryStartEvent { return ckexec.QueryStartEvent{Operation: "SELECT", Mode: "query"} })
	obsErr.Finish(0, 0, false, ckexec.QueryStats{}, &ckexec.Error{
		Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, ClickHouseCode: 497, ClickHouseName: "ACCESS_DENIED",
		Message:   "ClickHouse exception 497 (ACCESS_DENIED)",
		Exception: &ckexec.ServerException{Code: 497, Name: "ACCESS_DENIED", Message: "dev_worker: Not enough privileges https://u:secret@ch/ password=pwd " + strings.Repeat("雪", 50)},
	})

	ended := spans.Ended()
	set0 := attribute.NewSet(ended[0].Attributes()...)
	v, okV := set0.Value("suite")
	_, leak1 := set0.Value("db.injected")
	_, leak2 := set0.Value("inf")
	msg := ended[1].Status().Description
	if len(ended) != 2 || !okV || v.AsString() != "int" || leak1 || leak2 || !strings.Contains(logBuf.String(), "trace_id="+ended[0].SpanContext().TraceID().String()) ||
		!trace.SpanContextFromContext(ctx).IsSampled() || ended[1].Status().Code != codes.Error || len(msg) > 85 || !utf8.ValidString(msg) || strings.Contains(msg, "secret") || !strings.Contains(msg, "Not enough privileges") {
		t.Fatalf("span/log/redact mismatch: %+v %s", ended[1].Status(), logBuf.String())
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range rm.ScopeMetrics[0].Metrics {
		if m.Description == "" {
			t.Fatalf("metric %q has empty Description", m.Name)
		}
		names = append(names, m.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"ckom.client.error.count", "ckom.client.operation.bytes", "ckom.client.operation.count", "ckom.client.operation.rows", "db.client.operation.duration"}) {
		t.Fatalf("metrics = %v", names)
	}

	tid, _ := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	pid, _ := trace.SpanIDFromHex("0123456789abcdef")
	ts, _ := trace.ParseTraceState("vendor=value")
	for _, tc := range []struct {
		s      sdktrace.Sampler
		en, ok bool
	}{{sdktrace.AlwaysSample(), false, false}, {sdktrace.AlwaysSample(), true, true}, {sdktrace.NeverSample(), true, false}} {
		tr, _ := traceRec(t, tc.s)
		p := otelcontrib.NewTracingPlugin(tr, otelcontrib.WithPropagateTraceContext(tc.en))
		parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: pid, TraceState: ts, Remote: true})
		c, o := ckexec.Observe(trace.ContextWithRemoteSpanContext(t.Context(), parent), []ckexec.QueryPlugin{p}, "SELECT 1", func() ckexec.QueryStartEvent { return ckexec.QueryStartEvent{Operation: "SELECT"} })
		got, ok := ckexec.TraceFromContext(c)
		o.Finish(0, 0, false, ckexec.QueryStats{}, nil)
		if ok != tc.ok || (tc.ok && got.Tracestate() != "vendor=value") {
			t.Fatalf("propagation ok=%v tc=%+v", ok, got)
		}
	}
	cause := errors.New("boom")
	if p, err := otelcontrib.NewMetricsPlugin(nil); err != nil || p == nil {
		t.Fatalf("nil meter: %v %v", p, err)
	}
	if _, err := otelcontrib.NewMetricsPlugin(failingMeter{mp.Meter("m"), cause}); !errors.Is(err, cause) {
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
