package otel

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	ckom "github.com/MunMunMiao/go-ckom"
	ckotel "github.com/MunMunMiao/go-ckom/otel"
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

type transportFunc func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error)

func (f transportFunc) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	return f(ctx, req)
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

func openClient(t *testing.T, cfg ckom.Config, plugin ckom.QueryPlugin) *ckom.Client {
	t.Helper()
	cfg.Plugins = []ckom.QueryPlugin{plugin}
	c, err := ckom.Open(cfg)
	must(t, err)
	t.Cleanup(func() { must(t, c.Close()) })
	return c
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

type testStream struct {
	visited, closed int
}

func (*testStream) Columns() []ckom.TransportColumn {
	return []ckom.TransportColumn{{Name: "n", Type: ckom.Int32().TypeInfo()}}
}

func (s *testStream) Next() bool {
	s.visited++
	return s.visited <= 2
}

func (s *testStream) Row() []any { return []any{int32(s.visited)} }
func (*testStream) Err() error   { return nil }

func (s *testStream) Close() error {
	s.closed++
	return nil
}

func TestClientSpansAndMetrics(t *testing.T) {
	tracer, spans := traceRecorder(t, sdktrace.AlwaysSample())
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { must(t, provider.Shutdown(context.Background())) })
	plugin, err := NewPlugin(tracer, provider.Meter("test"), WithIncludeStatement(true), WithAttributes(
		attribute.String("suite", "integration"), attribute.Int64("attempt", 3), attribute.Bool("enabled", true),
		attribute.Float64("ratio", 1.25), attribute.Stringer("description", time.Second),
		attribute.String("db.injected", "private"), attribute.Float64("infinite", math.Inf(1)),
		attribute.StringSlice("unsupported_slice", []string{"private"}), attribute.KeyValue{Key: "empty_value"},
		attribute.String("ckom.execution_id", "forged"), attribute.Int("server.port", 99),
	))
	must(t, err)
	var modes []string
	stream := &testStream{}
	transport := transportFunc(func(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		modes = append(modes, req.Mode)
		equal(t, trace.SpanContextFromContext(ctx).IsSampled(), true)
		equal(t, req.Trace.Valid(), false)
		stats := ckom.QueryStatistics{Elapsed: 8 * time.Millisecond, Rows: 2, RowsRead: 5, BytesRead: 120, HasRowsBeforeLimit: true, RowsBeforeLimitAtLeast: 9}
		switch req.Mode {
		case "stream":
			return ckom.TransportResponse{Stream: stream, Statistics: stats}, nil
		case "query":
			return ckom.TransportResponse{
				Columns: []ckom.TransportColumn{{Name: "n", Type: ckom.Int32().TypeInfo()}},
				Rows:    [][]any{{int32(1)}, {int32(2)}}, Statistics: stats,
			}, nil
		case "insert":
			equal(t, req.Table, "events")
			return ckom.TransportResponse{}, nil
		default:
			if req.QueryID == "failed" {
				return ckom.TransportResponse{}, &ckom.Error{Kind: ckom.ErrorKindRequestFailed, ExecutionState: ckom.ExecutionStateRejected, ClickHouseCode: 60, Message: "private server text"}
			}
			return ckom.TransportResponse{}, nil
		}
	})
	client := openClient(t, ckom.Config{Transport: transport, UnsafeIncludeStatement: true,
		UnsafeIncludeErrorDiagnostics: true, Database: "warehouse"}, plugin)
	ctx := t.Context()
	selectRows := ckom.From(ckom.NewTable("events", ckom.NewMemory())).Select1(ckom.As(ckom.Literal(ckom.Int32(), 1), "n"))
	rows, err := selectRows.All(ctx, client, ckom.WithQueryID("eager"), ckom.WithExecSessionID("test-session"))
	must(t, err)
	equal(t, len(rows), 2)
	for n, err := range selectRows.Stream(ctx, client, ckom.WithQueryID("early")) {
		must(t, err)
		equal(t, n, int32(1))
		break
	}
	equal(t, stream.visited, 1)
	equal(t, stream.closed, 1)
	must(t, client.Exec(ctx, "ALTER TABLE events ADD COLUMN n Int32", ckom.WithQueryID("command")))
	must(t, ckom.InsertJSONEachRow(ctx, client, ckom.TableRef{Name: "events"}, []map[string]any{{"n": 1}}, ckom.WithQueryID("insert")))
	if err := client.Exec(ctx, "DROP TABLE events", ckom.WithQueryID("failed")); err == nil {
		t.Fatal("expected transport error")
	}
	equal(t, strings.Join(modes, ","), "query,stream,command,insert,command")
	ended := spans.Ended()
	equal(t, len(ended), 5)
	for i, s := range ended {
		set := attribute.NewSet(s.Attributes()...)
		equal(t, s.SpanKind(), trace.SpanKindClient)
		equal(t, s.EndTime().Before(s.StartTime()), false)
		attr(t, set, "db.query.mode", modes[i])
		attr(t, set, "db.system.name", "clickhouse")
		attr(t, set, "db.namespace", "warehouse")
		attr(t, set, "suite", "integration")
		attr(t, set, "attempt", int64(3))
		attr(t, set, "enabled", true)
		attr(t, set, "ratio", 1.25)
		attr(t, set, "description", "1s")
		attr(t, set, "server.port", int64(8123))
		absent(t, set, "db.injected", "infinite", "unsupported_slice", "empty_value")
		id, ok := set.Value("ckom.execution_id")
		if !ok || id.AsString() == "" || id.AsString() == "forged" {
			t.Fatalf("invalid execution ID %v", id)
		}
		if _, ok := set.Value("db.query.text"); !ok {
			t.Fatal("expected SQL with both switches enabled")
		}
		switch i {
		case 0:
			equal(t, s.Name(), "clickhouse QUERY")
			attr(t, set, "db.query.summary", "SELECT events")
			attr(t, set, "db.session.id", "test-session")
			attr(t, set, "ckom.session_id", "test-session")
			attr(t, set, "db.response.returned_rows", int64(2))
			attr(t, set, "ckom.server.elapsed_ms", float64(8))
			attr(t, set, "ckom.read.rows", int64(5))
			attr(t, set, "ckom.read.bytes", int64(120))
			attr(t, set, "ckom.result.rows", int64(2))
			attr(t, set, "ckom.rows_before_limit_at_least", int64(9))
		case 1:
			equal(t, s.Name(), "clickhouse QUERY")
			absent(t, set, "db.response.returned_rows")
		case 2:
			equal(t, s.Name(), "clickhouse ALTER")
		case 3:
			equal(t, s.Name(), "clickhouse INSERT")
		case 4:
			equal(t, s.Name(), "clickhouse DROP")
			equal(t, s.Status().Code, codes.Error)
			equal(t, s.Status().Description, "")
			attr(t, set, "error.type", "UNKNOWN_TABLE")
			attr(t, set, "ckom.error.kind", "request_failed")
			attr(t, set, "ckom.execution_state", "rejected")
			attr(t, set, "db.response.status_code", "60")
			equal(t, len(s.Events()), 1)
			equal(t, s.Events()[0].Name, "exception")
			exception := attribute.NewSet(s.Events()[0].Attributes...)
			equal(t, exception.Len(), 1)
			attr(t, exception, "exception.type", "UNKNOWN_TABLE")
			continue
		}
		equal(t, s.Status().Code, codes.Ok)
		equal(t, len(s.Events()), 0)
	}
	var rm metricdata.ResourceMetrics
	must(t, reader.Collect(ctx, &rm))
	equal(t, len(rm.ScopeMetrics), 1)
	instruments := rm.ScopeMetrics[0].Metrics
	equal(t, len(instruments), 3)
	checkLabels := func(labels attribute.Set) {
		t.Helper()
		attr(t, labels, "db.system", "clickhouse")
		attr(t, labels, "db.namespace", "warehouse")
		attr(t, labels, "suite", "integration")
		attr(t, labels, "server.port", int64(8123))
		absent(t, labels, "ckom.execution_id", "db.query.id", "ckom.query_id", "db.session.id", "ckom.session_id",
			"db.statement", "db.query.text", "db.statement.hash", "ckom.statement.hash", "db.query.summary", "db.table")
	}
	for _, inst := range instruments {
		switch inst.Name {
		case "db.client.operation.duration":
			equal(t, inst.Unit, "s")
			data := inst.Data.(metricdata.Histogram[float64]).DataPoints
			equal(t, len(data), 5)
			for _, point := range data {
				checkLabels(point.Attributes)
				equal(t, point.Count, uint64(1))
				if point.Sum <= 0 {
					t.Fatalf("duration sum = %v", point.Sum)
				}
			}
		case "ckom.client.operation.count":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(data), 5)
			for _, point := range data {
				checkLabels(point.Attributes)
				equal(t, point.Value, int64(1))
				if operation, _ := point.Attributes.Value("db.operation"); operation.AsString() == "DROP" {
					attr(t, point.Attributes, "error.type", "UNKNOWN_TABLE")
					attr(t, point.Attributes, "db.response.status_code", "60")
				}
			}
		case "ckom.client.operation.rows":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, len(data), 2)
			for _, point := range data {
				checkLabels(point.Attributes)
				mode, _ := point.Attributes.Value("db.query.mode")
				want := int64(1)
				if mode.AsString() == "query" {
					want = 2
				}
				equal(t, point.Value, want)
			}
		default:
			t.Fatalf("unexpected metric %q", inst.Name)
		}
	}
}

func TestClientDiagnosticsRequireBothOptIns(t *testing.T) {
	for _, tc := range []struct {
		name           string
		client, plugin bool
	}{
		{"neither", false, false}, {"client only", true, false}, {"plugin only", false, true}, {"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, recorder := traceRecorder(t, sdktrace.AlwaysSample())
			plugin, err := NewTracingPlugin(tracer, WithIncludeErrorDiagnostics(tc.plugin), WithMaxDiagnosticBytes(85),
				WithIncludeStatement(false), WithIncludeRowCount(false))
			must(t, err)
			transport := transportFunc(func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				return ckom.TransportResponse{}, &ckom.Error{
					Kind: ckom.ErrorKindTimeout, ExecutionState: ckom.ExecutionStateUnknown, HTTPStatus: 504,
					Message: "https://name:credential@db/ Authorization: Bearer bearer-secret password=pwd-secret " + strings.Repeat("雪", 60),
				}
			})
			client := openClient(t, ckom.Config{Transport: transport, UnsafeIncludeStatement: true, UnsafeIncludeErrorDiagnostics: tc.client}, plugin)
			if err := client.Exec(t.Context(), "SELECT 'private SQL'"); err == nil {
				t.Fatal("expected transport error")
			}
			ended := recorder.Ended()
			equal(t, len(ended), 1)
			s := ended[0]
			set := attribute.NewSet(s.Attributes()...)
			attr(t, set, "db.response.status_code", "504")
			absent(t, set, "db.statement", "db.query.text", "db.response.row_count")
			equal(t, s.Status().Code, codes.Error)
			equal(t, len(s.Events()), 1)
			equal(t, s.Events()[0].Name, "exception")
			exception := attribute.NewSet(s.Events()[0].Attributes...)
			message := s.Status().Description
			if !tc.client || !tc.plugin {
				equal(t, message, "")
				equal(t, exception.Len(), 1)
				attr(t, exception, "exception.type", "timeout")
				return
			}
			for _, secret := range []string{"name:", "credential", "bearer-secret", "pwd-secret"} {
				equal(t, strings.Contains(message, secret), false)
			}
			equal(t, strings.Contains(message, "https://***@db/"), true)
			equal(t, strings.HasSuffix(message, "..."), true)
			equal(t, utf8.ValidString(message), true)
			if len(message) > 85 {
				t.Fatalf("diagnostic too long: %d", len(message))
			}
			attr(t, exception, "exception.message", message)
			attr(t, exception, "exception.type", "*otel.DiagnosticError")
		})
	}
}

func TestClientSampledTracePropagation(t *testing.T) {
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
		name         string
		sampler      sdktrace.Sampler
		enable, want bool
	}{
		{"disabled", sdktrace.AlwaysSample(), false, false},
		{"sampled", sdktrace.AlwaysSample(), true, true},
		{"unsampled", sdktrace.NeverSample(), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer, recorder := traceRecorder(t, tc.sampler)
			plugin, err := NewTracingPlugin(tracer, WithPropagateTraceContext(tc.enable))
			must(t, err)
			parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: traceID, SpanID: parentID, TraceState: state, Remote: true})
			var request ckom.TransportRequest
			transport := transportFunc(func(ctx context.Context, r ckom.TransportRequest) (ckom.TransportResponse, error) {
				request = r
				tcFromCtx, ok := ckom.TraceContextFromContext(ctx)
				equal(t, ok, tc.want)
				equal(t, tcFromCtx, r.Trace)
				equal(t, r.Headers.Get("baggage"), "")
				return ckom.TransportResponse{}, nil
			})
			client := openClient(t, ckom.Config{Transport: transport}, plugin)
			ctx := baggage.ContextWithBaggage(trace.ContextWithRemoteSpanContext(t.Context(), parent), bag)
			must(t, client.Exec(ctx, "SELECT 1"))
			equal(t, request.Trace.Valid(), tc.want)
			if !tc.want {
				equal(t, request.Trace.Traceparent(), "")
				equal(t, request.Trace.Tracestate(), "")
				return
			}
			equal(t, len(recorder.Ended()), 1)
			sc := recorder.Ended()[0].SpanContext()
			equal(t, request.Trace.Traceparent(), "00-"+traceID.String()+"-"+sc.SpanID().String()+"-01")
			equal(t, request.Trace.Tracestate(), "vendor=value")
			equal(t, request.Trace.IsSampled(), true)
		})
	}
}

func TestTracerStartTimeAndFinishOnce(t *testing.T) {
	tracer, recorder := traceRecorder(t, sdktrace.AlwaysSample())
	start := time.Now().Add(-time.Second)
	ctx, span := NewTracer(tracer).Start(t.Context(), ckotel.SpanStart{Name: "direct", StartTime: start})
	equal(t, trace.SpanContextFromContext(ctx).IsSampled(), true)
	span.Finish(ckotel.SpanResult{Status: ckotel.StatusUnset})
	span.Finish(ckotel.SpanResult{Status: ckotel.StatusError, Error: errors.New("ignored")})
	spans := recorder.Ended()
	equal(t, len(spans), 1)
	equal(t, spans[0].Status().Code, codes.Unset)
	equal(t, spans[0].StartTime().Equal(start), true)
	equal(t, NewTracer(nil), nil)

	_, invalid := NewTracer(noop.NewTracerProvider().Tracer("noop")).Start(t.Context(), ckotel.SpanStart{Name: "invalid"})
	equal(t, invalid.TraceContext(), ckom.TraceContext{})
	invalid.Finish(ckotel.SpanResult{})
	plugin, err := NewPlugin(nil, nil)
	must(t, err)
	client := openClient(t, ckom.Config{Transport: transportFunc(func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		return ckom.TransportResponse{}, nil
	})}, plugin)
	must(t, client.Exec(t.Context(), "SELECT 1"))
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
	for _, name := range []string{"db.client.operation.duration", "ckom.client.operation.count", "ckom.client.operation.rows"} {
		t.Run(name, func(t *testing.T) {
			p, err := NewPlugin(nil, failingMeter{Meter: meter, fail: name, err: cause})
			equal(t, errors.Is(err, cause), true)
			equal(t, p, nil)
		})
	}
	m, err := NewMetrics(nil)
	must(t, err)
	equal(t, m, nil)
}

func TestMetricRowsClamp(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { must(t, provider.Shutdown(context.Background())) })
	m, err := NewMetrics(provider.Meter("clamp"))
	must(t, err)
	m.ObserveQuery(t.Context(), ckotel.LatencySample{HasRows: true, Rows: math.MaxUint64, Duration: 1500 * time.Millisecond,
		Attributes: []ckotel.Attribute{{Key: "invalid", Kind: 255}}})
	var rm metricdata.ResourceMetrics
	must(t, reader.Collect(t.Context(), &rm))
	instruments := rm.ScopeMetrics[0].Metrics
	equal(t, len(instruments), 3)
	for _, inst := range instruments {
		switch inst.Name {
		case "db.client.operation.duration":
			data := inst.Data.(metricdata.Histogram[float64]).DataPoints
			equal(t, data[0].Sum, 1.5)
			equal(t, data[0].Attributes.Len(), 0)
		case "ckom.client.operation.rows":
			data := inst.Data.(metricdata.Sum[int64]).DataPoints
			equal(t, data[0].Value, int64(math.MaxInt64))
		}
	}
}
