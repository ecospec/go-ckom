package ckotel_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
)

type fakeSpan struct {
	tc      ckotel.TraceContext
	ended   bool
	result  ckotel.SpanResult
	onEnd   func()
	panicOn bool
}

func (s *fakeSpan) TraceContext() ckotel.TraceContext { return s.tc }
func (s *fakeSpan) End(r ckotel.SpanResult) {
	if s.panicOn {
		panic("span end panic")
	}
	s.ended = true
	s.result = r
	if s.onEnd != nil {
		s.onEnd()
	}
}

type fakeTracer struct {
	starts []ckotel.SpanStart
	span   *fakeSpan
}

func (tr *fakeTracer) Start(ctx context.Context, start ckotel.SpanStart) (context.Context, ckotel.Span) {
	tr.starts = append(tr.starts, start)
	return ctx, tr.span
}

type fakeMetrics struct {
	obs []ckotel.MetricObservation
}

func (m *fakeMetrics) RecordQuery(_ context.Context, o ckotel.MetricObservation) {
	m.obs = append(m.obs, o)
}

func TestW3CTraceparentRoundTrip(t *testing.T) {
	raw := "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01"
	tc, err := ckotel.ParseTraceparent(raw, "vendor=abc")
	if err != nil {
		t.Fatalf("ParseTraceparent: %v", err)
	}
	if !tc.Valid() || !tc.IsSampled() {
		t.Fatalf("expected valid sampled trace: %+v", tc)
	}
	if got := ckotel.FormatTraceparent(tc); got != raw {
		t.Fatalf("FormatTraceparent got %q, want %q", got, raw)
	}
	if tc.Tracestate() != "vendor=abc" {
		t.Fatalf("unexpected tracestate %q", tc.Tracestate())
	}

	ctx := ckotel.ContextWithTrace(t.Context(), tc)
	got1, ok1 := ckotel.TraceFromContext(ctx)
	got2, ok2 := ckexec.TraceFromContext(ctx)
	if !ok1 || !ok2 || got1 != tc || got2 != tc {
		t.Fatalf("context trace interop failed: (%+v,%v) (%+v,%v)", got1, ok1, got2, ok2)
	}

	for _, bad := range []string{
		"",
		"ff-0102030405060708090a0b0c0d0e0f10-1112131415161718-01",
		"00-00000000000000000000000000000000-1112131415161718-01",
		"00-0102030405060708090a0b0c0d0e0f10-0000000000000000-01",
		"00-INVALID-1112131415161718-01",
	} {
		if _, err := ckotel.ParseTraceparent(bad); err == nil {
			t.Fatalf("expected error for invalid traceparent %q", bad)
		}
	}
}

func TestTracingMetricsAndSlogCorrelation(t *testing.T) {
	tc, err := ckotel.ParseTraceparent("00-aabbccddeeff00112233445566778899-0102030405060708-01")
	if err != nil {
		t.Fatal(err)
	}
	span := &fakeSpan{tc: tc}
	tracer := &fakeTracer{span: span}
	metrics := &fakeMetrics{}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	plugins := []ckexec.QueryPlugin{
		ckotel.NewTracingPlugin(tracer,
			ckotel.WithIncludeStatement(true),
			ckotel.WithIncludeErrorDiagnostics(true),
			ckotel.WithTracingAttributes(ckotel.StringAttr("service.tier", "prod"), ckotel.StringAttr("db.system.name", "blocked")),
		),
		ckotel.NewMetricsPlugin(metrics, ckotel.WithMetricsAttributes(ckotel.StringAttr("env", "test"))),
		ckexec.NewSlogPlugin(logger),
	}

	ctx, obs := ckexec.Observe(t.Context(), plugins, "SELECT * FROM events WHERE token='secret_val'", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:     "SELECT",
			Transport:     "native",
			Mode:          "query",
			QueryID:       "q-otel-1",
			Database:      "analytics",
			Table:         "events",
			ServerAddress: "ch.internal",
			ServerPort:    9000,
		}
	})
	// Trace must be propagated into ctx for downstream transports & slog!
	if gotTC, ok := ckexec.TraceFromContext(ctx); !ok || gotTC != tc {
		t.Fatalf("expected propagated trace in ctx, got (%+v, %v)", gotTC, ok)
	}

	chErr := &ckexec.Error{
		Kind:           ckexec.ErrorKindRequestFailed,
		ExecutionState: ckexec.ExecutionStateRejected,
		ClickHouseCode: 60,
		Message:        "Table analytics.events missing password=topsecret",
	}
	obs.Finish(5, 1024, true, ckexec.QueryStats{Rows: 5, ReadBytes: 1024}, chErr)

	// Verify Tracer SpanStart & SpanResult semconv attributes
	if len(tracer.starts) != 1 || tracer.starts[0].Kind != ckotel.SpanKindClient {
		t.Fatalf("unexpected SpanStart: %+v", tracer.starts)
	}
	attrMap := make(map[string]any)
	for _, a := range tracer.starts[0].Attributes {
		attrMap[a.Key] = a.Value()
	}
	if attrMap[ckotel.AttrDBSystemName] != ckotel.DBSystemClickHouse ||
		attrMap[ckotel.AttrDBOperationName] != "SELECT" ||
		attrMap[ckotel.AttrDBNamespace] != "analytics" ||
		attrMap[ckotel.AttrDBQuerySummary] != "SELECT events" ||
		attrMap[ckotel.AttrNetworkPeerAddress] != "ch.internal" ||
		attrMap["service.tier"] != "prod" {
		t.Fatalf("unexpected span attributes: %+v", attrMap)
	}
	if !span.ended || span.result.Status != ckotel.StatusError || span.result.ErrorType != "UNKNOWN_TABLE" {
		t.Fatalf("unexpected span result: %+v", span.result)
	}
	if strings.Contains(span.result.StatusMessage, "topsecret") {
		t.Fatalf("diagnostic message leaked password: %q", span.result.StatusMessage)
	}

	// Verify MetricsRecorder receives strictly low-cardinality attributes
	if len(metrics.obs) != 1 {
		t.Fatalf("expected 1 metric observation, got %d", len(metrics.obs))
	}
	mo := metrics.obs[0]
	if mo.Status != ckotel.StatusError || mo.ErrorType != "UNKNOWN_TABLE" || mo.Rows != 5 || mo.Bytes != 1024 {
		t.Fatalf("unexpected metric observation: %+v", mo)
	}
	for _, a := range mo.Attributes {
		if a.Key == ckotel.AttrDBQueryText || a.Key == "db.query.id" || a.Key == "db.session.id" {
			t.Fatalf("high-cardinality attribute %q leaked into metric", a.Key)
		}
	}

	// Verify slog automatically correlated trace_id & span_id from TracingPlugin!
	if !strings.Contains(logBuf.String(), "trace_id=aabbccddeeff00112233445566778899") ||
		!strings.Contains(logBuf.String(), "span_id=0102030405060708") {
		t.Fatalf("slog did not correlate trace from ckotel:\n%s", logBuf.String())
	}

	// Verify panic isolation in span.End
	panicSpan := &fakeSpan{tc: tc, panicOn: true}
	_, obsPanic := ckexec.Observe(t.Context(), []ckexec.QueryPlugin{ckotel.NewTracingPlugin(&fakeTracer{span: panicSpan})}, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT"}
	})
	obsPanic.Finish(0, 0, false, ckexec.QueryStats{}, errors.New("err"))
}
