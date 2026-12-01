package otel

import (
	"context"
	"errors"
	"strings"
	"testing"

	ckom "github.com/MunMunMiao/go-ckom"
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

type traceKey struct{}

func TestClientStatementAndTraceGates(t *testing.T) {
	const parent = "00-0123456789abcdef0123456789abcdef-f123456789abcdef-01"
	sampled, err := ckom.ParseTraceContext(parent, "vendor=value")
	must(t, err)
	unsampled, err := ckom.ParseTraceContext(strings.TrimSuffix(parent, "01")+"00", "vendor=value")
	must(t, err)
	for _, tc := range []struct {
		name                 string
		clientSQL, pluginSQL bool
		propagate            bool
		trace, wantTrace     ckom.TraceContext
		contextReturned      bool
		wantStatement        bool
		wantTraceCalls       int
	}{
		{name: "client gated", pluginSQL: true, trace: sampled, contextReturned: true},
		{name: "plugin gated", clientSQL: true, trace: sampled, propagate: true, wantTrace: sampled, wantTraceCalls: 1},
		{name: "both enabled", clientSQL: true, pluginSQL: true, trace: sampled, propagate: true, contextReturned: true, wantStatement: true, wantTrace: sampled, wantTraceCalls: 1},
		{name: "unsampled", trace: unsampled, propagate: true, contextReturned: true, wantTraceCalls: 1},
		{name: "invalid trace", propagate: true, contextReturned: true, wantTraceCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var start SpanStart
			var ends, traceCalls int
			tracer := traceFunc(func(ctx context.Context, s SpanStart) (context.Context, Span) {
				start = s
				var next context.Context
				if tc.contextReturned {
					next = context.WithValue(ctx, traceKey{}, "tracer value")
				}
				return next, &testSpan{
					trace: func() ckom.TraceContext { traceCalls++; return tc.trace },
					end:   func(r SpanResult) { ends++; equal(t, r.Status, StatusOK) },
				}
			})
			tr := transportFunc(func(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				fromCtx, hasTrace := ckom.TraceContextFromContext(ctx)
				equal(t, hasTrace, tc.wantTrace.Valid())
				equal(t, fromCtx, tc.wantTrace)
				equal(t, req.Trace, tc.wantTrace)
				equal(t, req.Trace.Traceparent(), tc.wantTrace.Traceparent())
				equal(t, req.Trace.Tracestate(), tc.wantTrace.Tracestate())
				value, ok := ctx.Value(traceKey{}).(string)
				equal(t, ok, tc.contextReturned)
				if ok {
					equal(t, value, "tracer value")
				}
				return ckom.TransportResponse{}, nil
			})
			client, err := ckom.OpenDSN("http://local.test", ckom.WithTransport(tr), ckom.WithPlugins(
				Plugin(tracer, WithIncludeStatement(tc.pluginSQL), WithPropagateTraceContext(tc.propagate),
					WithAttributes(StringAttr("suite", "client")))),
				func(c *ckom.Config) { c.UnsafeIncludeStatement = tc.clientSQL })
			must(t, err)
			t.Cleanup(func() { must(t, client.Close()) })
			must(t, client.Exec(t.Context(), "SELECT\n  'private'"))
			equal(t, ends, 1)
			equal(t, traceCalls, tc.wantTraceCalls)
			attrs := attrMap(t, start.Attributes)
			equal(t, attrs["suite"], any("client"))
			for _, key := range []string{"db.statement", "db.query.text"} {
				v, ok := attrs[key]
				equal(t, ok, tc.wantStatement)
				if ok {
					equal(t, v, any("SELECT 'private'"))
				}
			}
		})
	}
}

func TestClientFinishesOnErrorAndStreamExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fails  bool
		panics bool
	}{
		{name: "transport error", fails: true},
		{name: "early close"},
		{name: "consumer panic", panics: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var results []SpanResult
			var metricCalls int
			tracer := traceFunc(func(ctx context.Context, _ SpanStart) (context.Context, Span) {
				return ctx, &testSpan{end: func(r SpanResult) { results = append(results, r) }}
			})
			tr := transportFunc(func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				equal(t, req.Mode, "stream")
				if tc.fails {
					return ckom.TransportResponse{}, errors.New("transport error")
				}
				return ckom.TransportResponse{
					Columns: []ckom.TransportColumn{{Name: "n", Type: ckom.Int32().TypeInfo()}},
					Rows:    [][]any{{int32(1)}, {int32(2)}},
				}, nil
			})
			client, err := ckom.Open(ckom.Config{Transport: tr, Plugins: []ckom.QueryPlugin{Plugin(tracer,
				WithMetrics(metricsFunc(func(context.Context, LatencySample) { metricCalls++ })))}})
			must(t, err)
			t.Cleanup(func() { must(t, client.Close()) })
			const consumerPanic = "consumer panic"
			func() {
				defer func() {
					r := recover()
					if tc.panics {
						equal(t, r, any(consumerPanic))
					} else {
						equal(t, r, nil)
					}
				}()
				for n, err := range ckom.Select().Select1(ckom.As(ckom.Literal(ckom.Int32(), 1), "n")).Stream(t.Context(), client) {
					equal(t, err != nil, tc.fails)
					if !tc.fails {
						equal(t, n, int32(1))
					}
					if tc.panics {
						panic(consumerPanic)
					}
					break
				}
			}()
			equal(t, len(results), 1)
			equal(t, metricCalls, 1)
			if tc.fails {
				equal(t, results[0].Status, StatusError)
			} else {
				equal(t, results[0].Status, StatusOK)
				equal(t, results[0].Rows, uint64(1))
			}
		})
	}
}
