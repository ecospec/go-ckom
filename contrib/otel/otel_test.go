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
	"github.com/ecospec/go-ckom/ckexec/ckotel"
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
	"go.opentelemetry.io/otel/trace/noop"
)

type eventTable struct {
	schema.Table[eventTable, schema.CapPlain]
	N schema.Col[int32]
}

var events = schema.Define("events", func(t *eventTable, d *schema.Def[schema.CapPlain]) {
	t.N = d.Col("n", schema.Int32())
	d.Engine(schema.Memory())
})

type observedCall struct {
	mode  string
	sql   string
	trace ckexec.TraceContext
	hasTC bool
}

type mockExecutor struct {
	plugins []ckexec.QueryPlugin
	calls   []observedCall
	onPlan  func(ctx context.Context, mode string, plan query.CompiledPlan, cfg ckexec.ExecConfig) (ckexec.BlockStream, ckexec.ExecSummary, uint64, uint64, bool, ckexec.QueryStats, error)
}

func (m *mockExecutor) Capabilities() ckexec.DriverCap {
	return ckexec.CapNativeParams | ckexec.CapStreaming | ckexec.CapColumnarBatch
}

func (m *mockExecutor) CompileTarget() query.CompileTarget {
	return query.DefaultTarget()
}

func (m *mockExecutor) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	ctx, obs := ckexec.Observe(ctx, m.plugins, plan.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:     planOperation(plan.Statement),
			Transport:     "native",
			Mode:          "query",
			QueryID:       cfg.QueryID,
			SessionID:     "test-session",
			Database:      "warehouse",
			Table:         "events",
			ServerAddress: "ch.internal",
			ServerPort:    9000,
		}
	})
	tc, hasTC := ckexec.TraceFromContext(ctx)
	m.calls = append(m.calls, observedCall{mode: "query", sql: plan.Statement, trace: tc, hasTC: hasTC})
	stream, _, rows, bytesCount, hasRows, stats, err := m.onPlan(ctx, "query", plan, cfg)
	if err != nil {
		obs.Finish(rows, bytesCount, hasRows, stats, err)
		return nil, err
	}
	return &observedStream{inner: stream, obs: obs, rows: rows, bytes: bytesCount, hasRows: hasRows, stats: stats}, nil
}

func (m *mockExecutor) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	ctx, obs := ckexec.Observe(ctx, m.plugins, plan.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:     planOperation(plan.Statement),
			Transport:     "native",
			Mode:          "exec",
			QueryID:       cfg.QueryID,
			SessionID:     "test-session",
			Database:      "warehouse",
			Table:         "events",
			ServerAddress: "ch.internal",
			ServerPort:    9000,
		}
	})
	tc, hasTC := ckexec.TraceFromContext(ctx)
	m.calls = append(m.calls, observedCall{mode: "exec", sql: plan.Statement, trace: tc, hasTC: hasTC})
	_, summary, rows, bytesCount, hasRows, stats, err := m.onPlan(ctx, "exec", plan, cfg)
	obs.Finish(rows, bytesCount, hasRows, stats, err)
	return summary, err
}

func (m *mockExecutor) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	cfg := ckexec.ResolveExecOptions(opts...)
	ctx, obs := ckexec.Observe(ctx, m.plugins, spec.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:     "INSERT",
			Transport:     "native",
			Mode:          "insert",
			QueryID:       cfg.QueryID,
			SessionID:     "test-session",
			Database:      "warehouse",
			Table:         spec.Table,
			ServerAddress: "ch.internal",
			ServerPort:    9000,
		}
	})
	tc, hasTC := ckexec.TraceFromContext(ctx)
	m.calls = append(m.calls, observedCall{mode: "insert", sql: spec.Statement, trace: tc, hasTC: hasTC})
	return &observedSink{obs: obs}, nil
}

type observedStream struct {
	inner       ckexec.BlockStream
	obs         *ckexec.Observation
	rows, bytes uint64
	hasRows     bool
	stats       ckexec.QueryStats
}

func (s *observedStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	return s.inner.NextBlock(ctx)
}

func (s *observedStream) Totals() (ckexec.ColumnBlock, bool)   { return s.inner.Totals() }
func (s *observedStream) Extremes() (ckexec.ColumnBlock, bool) { return s.inner.Extremes() }
func (s *observedStream) Stats() ckexec.QueryStats             { return s.inner.Stats() }
func (s *observedStream) Close() error {
	err := s.inner.Close()
	s.obs.Finish(s.rows, s.bytes, s.hasRows, s.stats, err)
	return err
}

type observedSink struct {
	obs   *ckexec.Observation
	rows  uint64
	bytes uint64
}

func (s *observedSink) AppendColumnSlice(_ int, slice any) error {
	if ns, ok := slice.([]int32); ok {
		s.rows += uint64(len(ns))
		s.bytes += uint64(len(ns) * 4)
	}
	return nil
}
func (*observedSink) AppendColumnTicks(int, []int64) error          { return nil }
func (*observedSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (*observedSink) Flush(context.Context) error                   { return nil }
func (s *observedSink) Reset()                                      { s.rows, s.bytes = 0, 0 }
func (s *observedSink) Commit(context.Context) error {
	s.obs.Finish(s.rows, s.bytes, false, ckexec.QueryStats{}, nil)
	return nil
}
func (s *observedSink) Abort(context.Context) error {
	s.obs.Finish(0, 0, false, ckexec.QueryStats{}, nil)
	return nil
}
func (*observedSink) Close() error { return nil }

type eofStream struct {
	blocks []ckexec.ColumnBlock
	idx    int
	stats  ckexec.QueryStats
	closed int
}

func (s *eofStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.idx >= len(s.blocks) {
		return nil, io.EOF
	}
	b := s.blocks[s.idx]
	s.idx++
	return b, nil
}
func (*eofStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (*eofStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *eofStream) Stats() ckexec.QueryStats             { return s.stats }
func (s *eofStream) Close() error                       { s.closed++; return nil }
func planOperation(sql string) string {
	op, _, _ := strings.Cut(strings.TrimSpace(sql), " ")
	if op == "" {
		return "QUERY"
	}
	return strings.ToUpper(op)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func traceRecorder(t *testing.T, sampler sdktrace.Sampler) (trace.Tracer, *tracetest.SpanRecorder) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	p := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler), sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { must(t, p.Shutdown(context.Background())) })
	return p.Tracer("test"), recorder
}

func attr(t *testing.T, set attribute.Set, key string, want any) {
	t.Helper()
	got, ok := set.Value(attribute.Key(key))
	if !ok || got.AsInterface() != want {
		t.Fatalf("%q = %v (present %v), want %v", key, got.AsInterface(), ok, want)
	}
}

func absent(t *testing.T, set attribute.Set, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, ok := set.Value(attribute.Key(key)); ok {
			t.Errorf("unexpected attribute %q", key)
		}
	}
}

func TestSpansMetricsAndSlogCorrelation(t *testing.T) {
	tracer, spans := traceRecorder(t, sdktrace.AlwaysSample())
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { must(t, provider.Shutdown(context.Background())) })

	plugins, err := otelcontrib.NewPlugins(
		tracer,
		provider.Meter("test"),
		otelcontrib.WithIncludeStatement(true),
		otelcontrib.WithAttributes(
			attribute.String("suite", "integration"),
			attribute.Int64("attempt", 3),
			attribute.Bool("enabled", true),
			attribute.Float64("ratio", 1.25),
			attribute.Stringer("description", time.Second),
			attribute.String("db.injected", "private"),
			attribute.String("error.type", "forged"),
			attribute.Float64("infinite", math.Inf(1)),
			attribute.StringSlice("unsupported_slice", []string{"private"}),
			attribute.KeyValue{Key: "empty_value"},
		),
	)
	must(t, err)
	equal(t, len(plugins), 2)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	allPlugins := append(plugins, ckexec.NewSlogPlugin(logger))

	blk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{{
			ColInfo: ckexec.ColumnInfo{Name: "n", Type: "Int32"},
			Slice:   []int32{1, 2},
		}},
	}
	stats := ckexec.QueryStats{
		Elapsed:                8 * time.Millisecond,
		Rows:                   2,
		ReadRows:               5,
		ReadBytes:              120,
		BlocksRead:             1,
		HasRowsBeforeLimit:     true,
		RowsBeforeLimitAtLeast: 9,
	}

	drv := &mockExecutor{
		plugins: allPlugins,
		onPlan: func(ctx context.Context, mode string, plan query.CompiledPlan, cfg ckexec.ExecConfig) (ckexec.BlockStream, ckexec.ExecSummary, uint64, uint64, bool, ckexec.QueryStats, error) {
			equal(t, trace.SpanContextFromContext(ctx).IsSampled(), true)
			switch mode {
			case "query":
				return &eofStream{blocks: []ckexec.ColumnBlock{blk}, stats: stats}, ckexec.ExecSummary{}, 2, 64, true, stats, nil
			default:
				if cfg.QueryID == "failed" {
					return nil, ckexec.ExecSummary{}, 0, 0, false, ckexec.QueryStats{}, &ckexec.Error{
						Kind:           ckexec.ErrorKindRequestFailed,
						ExecutionState: ckexec.ExecutionStateRejected,
						ClickHouseCode: 60,
						Message:        "Table warehouse.events missing password=super-secret",
					}
				}
				return nil, ckexec.ExecSummary{QueryID: cfg.QueryID}, 0, 32, false, ckexec.QueryStats{Elapsed: time.Millisecond}, nil
			}
		},
	}

	type row struct {
		N int32 `ch:"n"`
	}
	ctx := t.Context()
	sel := query.From(events).Select(events.N)
	res, err := ckexec.ScanStructs[row](ctx, drv, sel, ckexec.WithQueryID("eager"))
	must(t, err)
	equal(t, len(res.Rows), 2)

	delPlan, err := ckadmin.LightweightDelete(events, events.N.Eq(1)).ToSQL()
	must(t, err)
	_, err = ckexec.Run(ctx, drv, delPlan, ckexec.WithQueryID("command"))
	must(t, err)

	spec, err := query.InsertInto(events).BatchSpec()
	must(t, err)
	must(t, ckexec.InsertStructs(ctx, drv, spec, []row{{N: 10}, {N: 20}}, ckexec.WithQueryID("insert")))

	optimizePlan, err := ckadmin.Optimize(events).ToSQL()
	must(t, err)
	if _, err := ckexec.Run(ctx, drv, optimizePlan, ckexec.WithQueryID("failed")); err == nil {
		t.Fatal("expected execution error")
	}
	equal(t, len(drv.calls), 4)
	for _, call := range drv.calls {
		equal(t, call.hasTC, true)
		equal(t, call.trace.Valid(), true)
	}

	ended := spans.Ended()
	equal(t, len(ended), 4)
	expectedOps := []string{"SELECT", "DELETE", "INSERT", "OPTIMIZE"}
	for i, s := range ended {
		set := attribute.NewSet(s.Attributes()...)
		equal(t, s.SpanKind(), trace.SpanKindClient)
		equal(t, s.EndTime().Before(s.StartTime()), false)
		attr(t, set, ckotel.AttrDBSystemName, ckotel.DBSystemClickHouse)
		attr(t, set, ckotel.AttrDBOperationName, expectedOps[i])
		attr(t, set, ckotel.AttrDBNamespace, "warehouse")
		attr(t, set, ckotel.AttrNetworkPeerAddress, "ch.internal")
		attr(t, set, ckotel.AttrNetworkPeerPort, int64(9000))
		attr(t, set, "suite", "integration")
		attr(t, set, "attempt", int64(3))
		attr(t, set, "enabled", true)
		attr(t, set, "ratio", 1.25)
		attr(t, set, "description", "1s")
		absent(t, set, "db.injected", "infinite", "unsupported_slice", "empty_value")
		if id, ok := set.Value("ckom.execution_id"); !ok || id.AsString() == "" {
			t.Fatalf("missing ckom.execution_id on span %d", i)
		}
		if _, ok := set.Value(ckotel.AttrDBQueryText); !ok {
			t.Fatalf("expected db.query.text when WithIncludeStatement(true)")
		}
		switch i {
		case 0:
			equal(t, s.Name(), "SELECT events")
			attr(t, set, ckotel.AttrDBResponseReturnedRows, int64(2))
			attr(t, set, "ckom.result.rows", int64(2))
			attr(t, set, "ckom.result.bytes", int64(64))
			attr(t, set, "ckom.read.rows", int64(5))
			attr(t, set, "ckom.read.bytes", int64(120))
			attr(t, set, "ckom.blocks_read", int64(1))
			attr(t, set, "ckom.server.elapsed_ms", float64(8))
			attr(t, set, "ckom.rows_before_limit_at_least", int64(9))
			equal(t, s.Status().Code, codes.Ok)
		case 3:
			equal(t, s.Status().Code, codes.Error)
			equal(t, s.Status().Description, "")
			attr(t, set, ckotel.AttrErrorType, "UNKNOWN_TABLE")
			attr(t, set, ckotel.AttrDBResponseStatusCode, "60")
			attr(t, set, "ckom.error.kind", "request_failed")
			attr(t, set, "ckom.execution_state", "rejected")
			equal(t, len(s.Events()), 1)
			equal(t, s.Events()[0].Name, "exception")
			exc := attribute.NewSet(s.Events()[0].Attributes...)
			equal(t, exc.Len(), 1)
			attr(t, exc, "exception.type", "UNKNOWN_TABLE")
		default:
			equal(t, s.Status().Code, codes.Ok)
			equal(t, len(s.Events()), 0)
		}
	}

	// Verify slog correlated trace_id & span_id injected by TracingPlugin!
	logs := logBuf.String()
	firstSC := ended[0].SpanContext()
	if !strings.Contains(logs, "trace_id="+firstSC.TraceID().String()) ||
		!strings.Contains(logs, "span_id="+firstSC.SpanID().String()) {
		t.Fatalf("slog output missing correlated trace_id/span_id:\n%s", logs)
	}

	// Verify all 5 required metrics were recorded with low-cardinality labels.
	var rm metricdata.ResourceMetrics
	must(t, reader.Collect(ctx, &rm))
	equal(t, len(rm.ScopeMetrics), 1)
	instruments := rm.ScopeMetrics[0].Metrics
	var seenNames []string
	for _, inst := range instruments {
		seenNames = append(seenNames, inst.Name)
		switch inst.Name {
		case "db.client.operation.duration":
			equal(t, inst.Unit, "s")
			pts := inst.Data.(metricdata.Histogram[float64]).DataPoints
			equal(t, len(pts), 4)
			for _, pt := range pts {
				checkLowCardLabels(t, pt.Attributes)
				equal(t, pt.Count, uint64(1))
			}
		case "ckom.client.operation.count":
			pts := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(pts), 4)
			for _, pt := range pts {
				checkLowCardLabels(t, pt.Attributes)
				equal(t, pt.Value, int64(1))
			}
		case "ckom.client.operation.rows":
			pts := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(pts), 1)
			checkLowCardLabels(t, pts[0].Attributes)
			equal(t, pts[0].Value, int64(2))
		case "ckom.client.operation.bytes":
			pts := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(pts), 3) // query(64), exec(32), insert(8); failed OPTIMIZE had 0 bytes
			var sum int64
			for _, pt := range pts {
				checkLowCardLabels(t, pt.Attributes)
				sum += pt.Value
			}
			equal(t, sum, int64(104))
		case "ckom.client.error.count":
			pts := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(pts), 1)
			checkLowCardLabels(t, pts[0].Attributes)
			attr(t, pts[0].Attributes, ckotel.AttrErrorType, "UNKNOWN_TABLE")
			attr(t, pts[0].Attributes, ckotel.AttrDBResponseStatusCode, "60")
			equal(t, pts[0].Value, int64(1))
		default:
			t.Fatalf("unexpected metric instrument %q", inst.Name)
		}
	}
	slices.Sort(seenNames)
	wantNames := []string{
		"ckom.client.error.count",
		"ckom.client.operation.bytes",
		"ckom.client.operation.count",
		"ckom.client.operation.rows",
		"db.client.operation.duration",
	}
	if !slices.Equal(seenNames, wantNames) {
		t.Fatalf("recorded metrics = %v, want %v", seenNames, wantNames)
	}
}

func checkLowCardLabels(t *testing.T, set attribute.Set) {
	t.Helper()
	attr(t, set, ckotel.AttrDBSystemName, ckotel.DBSystemClickHouse)
	attr(t, set, ckotel.AttrDBNamespace, "warehouse")
	attr(t, set, "suite", "integration")
	absent(t, set, "ckom.execution_id", "db.query.id", "db.session.id",
		ckotel.AttrDBQueryText, "db.statement.hash", ckotel.AttrDBQuerySummary, "db.collection.name")
}

func TestErrorDiagnosticsRedactionAndTruncation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		pluginDiag     bool
		expectRedacted bool
	}{
		{"disabled", false, false},
		{"enabled", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, recorder := traceRecorder(t, sdktrace.AlwaysSample())
			plugin := otelcontrib.NewTracingPlugin(
				tracer,
				otelcontrib.WithIncludeErrorDiagnostics(tc.pluginDiag),
				otelcontrib.WithMaxDiagnosticBytes(85),
				otelcontrib.WithIncludeStatement(false),
				otelcontrib.WithTracingAttributes(attribute.String("scope", "diag")),
			)
			_, obs := ckexec.Observe(t.Context(), []ckexec.QueryPlugin{plugin}, "SELECT 'private SQL'", func() ckexec.QueryStartEvent {
				return ckexec.QueryStartEvent{Operation: "SELECT", Mode: "query"}
			})
			obs.Finish(0, 0, false, ckexec.QueryStats{}, &ckexec.Error{
				Kind:           ckexec.ErrorKindTimeout,
				ExecutionState: ckexec.ExecutionStateUnknown,
				HTTPStatus:     504,
				Message:        "https://user:secret@ch/ Authorization: Bearer bearer-secret password=pwd-secret " + strings.Repeat("雪", 60),
			})

			ended := recorder.Ended()
			equal(t, len(ended), 1)
			s := ended[0]
			set := attribute.NewSet(s.Attributes()...)
			attr(t, set, ckotel.AttrDBResponseStatusCode, "504")
			absent(t, set, ckotel.AttrDBQueryText, ckotel.AttrDBResponseReturnedRows)
			equal(t, s.Status().Code, codes.Error)
			equal(t, len(s.Events()), 1)
			exc := attribute.NewSet(s.Events()[0].Attributes...)
			msg := s.Status().Description
			if !tc.expectRedacted {
				equal(t, msg, "")
				equal(t, exc.Len(), 1)
				attr(t, exc, "exception.type", "timeout")
				return
			}
			for _, secret := range []string{"user:", "secret@", "bearer-secret", "pwd-secret"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("diagnostic message leaked secret %q: %q", secret, msg)
				}
			}
			equal(t, strings.Contains(msg, "https://***@ch/"), true)
			equal(t, strings.HasSuffix(msg, "..."), true)
			equal(t, utf8.ValidString(msg), true)
			if len(msg) > 85 {
				t.Fatalf("diagnostic exceeded max bytes: %d > 85", len(msg))
			}
			attr(t, exc, "exception.message", msg)
			attr(t, exc, "exception.type", "timeout")
		})
	}
}

func TestSampledW3CTracePropagation(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	must(t, err)
	parentID, err := trace.SpanIDFromHex("0123456789abcdef")
	must(t, err)
	state, err := trace.ParseTraceState("vendor=value")
	must(t, err)
	member, err := baggage.NewMember("secret", "value")
	must(t, err)
	bag, err := baggage.New(member)
	must(t, err)

	for _, tc := range []struct {
		name    string
		sampler sdktrace.Sampler
		enable  bool
		want    bool
	}{
		{"disabled", sdktrace.AlwaysSample(), false, false},
		{"sampled", sdktrace.AlwaysSample(), true, true},
		{"unsampled", sdktrace.NeverSample(), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, recorder := traceRecorder(t, tc.sampler)
			plugin := otelcontrib.NewTracingPlugin(tracer, otelcontrib.WithPropagateTraceContext(tc.enable))
			parent := trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: traceID, SpanID: parentID, TraceState: state, Remote: true,
			})
			ctx := baggage.ContextWithBaggage(trace.ContextWithRemoteSpanContext(t.Context(), parent), bag)

			scopedCtx, obs := ckexec.Observe(ctx, []ckexec.QueryPlugin{plugin}, "SELECT 1", func() ckexec.QueryStartEvent {
				return ckexec.QueryStartEvent{Operation: "SELECT", Mode: "exec"}
			})
			gotTC, ok := ckexec.TraceFromContext(scopedCtx)
			obs.Finish(0, 0, false, ckexec.QueryStats{}, nil)

			equal(t, ok, tc.want)
			equal(t, gotTC.Valid(), tc.want)
			if !tc.want {
				equal(t, gotTC.Traceparent(), "")
				equal(t, gotTC.Tracestate(), "")
				return
			}
			ended := recorder.Ended()
			equal(t, len(ended), 1)
			sc := ended[0].SpanContext()
			equal(t, gotTC.Traceparent(), "00-"+traceID.String()+"-"+sc.SpanID().String()+"-01")
			equal(t, gotTC.Tracestate(), "vendor=value")
			equal(t, gotTC.IsSampled(), true)
			if strings.Contains(gotTC.Tracestate(), "baggage") || strings.Contains(gotTC.Tracestate(), "secret") {
				t.Fatalf("baggage leaked into tracestate: %q", gotTC.Tracestate())
			}
		})
	}
}

func TestTracerStartTimeFinishOnceAndNoop(t *testing.T) {
	tracer, recorder := traceRecorder(t, sdktrace.AlwaysSample())
	start := time.Now().Add(-time.Second)
	ctx, span := otelcontrib.NewTracer(tracer).Start(t.Context(), ckotel.SpanStart{
		Name:      "direct",
		Kind:      ckotel.SpanKindClient,
		StartTime: start,
	})
	equal(t, trace.SpanContextFromContext(ctx).IsSampled(), true)
	span.End(ckotel.SpanResult{Status: ckotel.StatusUnset})
	span.End(ckotel.SpanResult{Status: ckotel.StatusError, StatusMessage: "ignored"})
	spans := recorder.Ended()
	equal(t, len(spans), 1)
	equal(t, spans[0].Status().Code, codes.Unset)
	equal(t, spans[0].StartTime().Equal(start), true)
	if otelcontrib.NewTracer(nil) != nil {
		t.Fatal("expected NewTracer(nil) == nil")
	}

	_, invalid := otelcontrib.NewTracer(noop.NewTracerProvider().Tracer("noop")).Start(t.Context(), ckotel.SpanStart{Name: "invalid"})
	equal(t, invalid.TraceContext(), ckotel.TraceContext{})
	invalid.End(ckotel.SpanResult{})

	mp, err := otelcontrib.NewMetricsPlugin(nil)
	must(t, err)
	plugins, err := otelcontrib.NewPlugins(nil, nil)
	must(t, err)
	equal(t, len(plugins), 1)
	_, obs := ckexec.Observe(t.Context(), append(plugins, mp), "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT"}
	})
	obs.Finish(0, 0, false, ckexec.QueryStats{}, nil)
}

type failingMeter struct {
	metric.Meter
	fail string
	err  error
}

func (m failingMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if name == m.fail {
		return nil, m.err
	}
	return m.Meter.Float64Histogram(name, opts...)
}

func (m failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == m.fail {
		return nil, m.err
	}
	return m.Meter.Int64Counter(name, opts...)
}

func TestMetricRegistrationFailure(t *testing.T) {
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { must(t, provider.Shutdown(context.Background())) })
	meter := provider.Meter("registration")
	cause := errors.New("instrument registration failed")
	for _, name := range []string{
		"db.client.operation.duration",
		"ckom.client.operation.count",
		"ckom.client.operation.rows",
		"ckom.client.operation.bytes",
		"ckom.client.error.count",
	} {
		t.Run(name, func(t *testing.T) {
			p, err := otelcontrib.NewMetricsPlugin(failingMeter{Meter: meter, fail: name, err: cause})
			equal(t, errors.Is(err, cause), true)
			equal(t, p, nil)

			ps, err := otelcontrib.NewPlugins(nil, failingMeter{Meter: meter, fail: name, err: cause})
			equal(t, errors.Is(err, cause), true)
			equal(t, len(ps), 0)
		})
	}
	m, err := otelcontrib.NewMetrics(nil)
	must(t, err)
	equal(t, m, nil)
}

func TestMetricRowsAndBytesClamp(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { must(t, provider.Shutdown(context.Background())) })
	m, err := otelcontrib.NewMetrics(provider.Meter("clamp"))
	must(t, err)
	m.RecordQuery(t.Context(), ckotel.MetricObservation{
		HasRows:    true,
		Rows:       math.MaxUint64,
		Bytes:      math.MaxUint64,
		Duration:   1500 * time.Millisecond,
		Status:     ckotel.StatusError,
		Attributes: []ckotel.Attribute{{Key: "invalid", Kind: 255}},
	})
	var rm metricdata.ResourceMetrics
	must(t, reader.Collect(t.Context(), &rm))
	instruments := rm.ScopeMetrics[0].Metrics
	equal(t, len(instruments), 5)
	for _, inst := range instruments {
		switch inst.Name {
		case "db.client.operation.duration":
			data := inst.Data.(metricdata.Histogram[float64]).DataPoints
			equal(t, data[0].Sum, 1.5)
			equal(t, data[0].Attributes.Len(), 0)
		case "ckom.client.operation.rows":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, data[0].Value, int64(math.MaxInt64))
		case "ckom.client.operation.bytes":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, data[0].Value, int64(math.MaxInt64))
		case "ckom.client.error.count":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, data[0].Value, int64(1))
		}
	}
}
