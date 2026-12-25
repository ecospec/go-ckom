// Package otel implements ckexec.QueryPlugin tracing and metrics on the OpenTelemetry Go SDK.
package otel

import (
	"cmp"
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type (
	Option func(*config)
	config struct {
		includeStatement, includeErrorDiag, propagateTrace bool
		maxDiagBytes                                       int
		tracingAttrs, metricsAttrs                         []attribute.KeyValue
	}
	noopPlugin    struct{}
	tracingPlugin struct {
		tracer trace.Tracer
		cfg    config
	}
	metricsPlugin struct {
		cfg                        config
		duration                   metric.Float64Histogram
		count, rows, bytes, errors metric.Int64Counter
	}
)

var _ ckexec.UnsafeDiagnosticPlugin = (*tracingPlugin)(nil)

func resolveConfig(opts []Option) config {
	cfg := config{propagateTrace: true, maxDiagBytes: 1024}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	cfg.maxDiagBytes = min(cmp.Or(max(cfg.maxDiagBytes, 0), 1024), 4096)
	return cfg
}
func WithIncludeStatement(enable bool) Option { return func(c *config) { c.includeStatement = enable } }
func WithIncludeErrorDiagnostics(enable bool) Option {
	return func(c *config) { c.includeErrorDiag = enable }
}
func WithPropagateTraceContext(enable bool) Option {
	return func(c *config) { c.propagateTrace = enable }
}
func WithMaxDiagnosticBytes(n int) Option { return func(c *config) { c.maxDiagBytes = n } }
func WithTracingAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) { c.tracingAttrs = append(c.tracingAttrs, f...) }
}
func WithMetricsAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) { c.metricsAttrs = append(c.metricsAttrs, f...) }
}
func WithAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) {
		c.tracingAttrs, c.metricsAttrs = append(c.tracingAttrs, f...), append(c.metricsAttrs, f...)
	}
}

func filterAttrs(attrs []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		k, t := string(a.Key), a.Value.Type()
		if k != "" && k != "error.type" && !strings.HasPrefix(k, "db.") && (t == attribute.STRING || t == attribute.INT64 || t == attribute.BOOL || (t == attribute.FLOAT64 && !math.IsNaN(a.Value.AsFloat64()) && !math.IsInf(a.Value.AsFloat64(), 0))) {
			out = append(out, a)
		}
	}
	return out
}
func clampI64(v uint64) int64 { return int64(min(v, math.MaxInt64)) }
func opName(op string) string { return cmp.Or(strings.ToUpper(strings.TrimSpace(op)), "QUERY") }
func addStr(a *[]attribute.KeyValue, k, v string) {
	if v != "" {
		*a = append(*a, attribute.String(k, v))
	}
}
func addPos(a *[]attribute.KeyValue, k string, v uint64) {
	if v > 0 {
		*a = append(*a, attribute.Int64(k, clampI64(v)))
	}
}

func NewTracingPlugin(tracer trace.Tracer, opts ...Option) ckexec.QueryPlugin {
	if tracer == nil {
		tracer = otel.GetTracerProvider().Tracer("github.com/ecospec/go-ckom")
	}
	return &tracingPlugin{tracer, resolveConfig(opts)}
}
func NewMetricsPlugin(meter metric.Meter, opts ...Option) (ckexec.QueryPlugin, error) {
	if meter == nil {
		return noopPlugin{}, nil
	}
	p := &metricsPlugin{cfg: resolveConfig(opts)}
	var err error
	if p.duration, err = meter.Float64Histogram(
		"db.client.operation.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of ClickHouse client operations."),
	); err != nil {
		return nil, err
	}
	for _, c := range [4]struct {
		dst          *metric.Int64Counter
		name, u, dsc string
	}{
		{&p.count, "ckom.client.operation.count", "{operation}", "Total number of ClickHouse client operations executed."},
		{&p.rows, "ckom.client.operation.rows", "{row}", "Total number of rows returned or written by ClickHouse client operations."},
		{&p.bytes, "ckom.client.operation.bytes", "By", "Total number of payload bytes processed by ClickHouse client operations."},
		{&p.errors, "ckom.client.error.count", "{error}", "Total number of failed ClickHouse client operations."},
	} {
		if *c.dst, err = meter.Int64Counter(c.name, metric.WithUnit(c.u), metric.WithDescription(c.dsc)); err != nil {
			return nil, err
		}
	}
	return p, nil
}
func NewPlugins(tracer trace.Tracer, meter metric.Meter, opts ...Option) ([]ckexec.QueryPlugin, error) {
	plugins := []ckexec.QueryPlugin{NewTracingPlugin(tracer, opts...)}
	if meter != nil {
		mp, err := NewMetricsPlugin(meter, opts...)
		if err != nil {
			return nil, err
		}
		plugins = append(plugins, mp)
	}
	return plugins, nil
}

func (noopPlugin) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}
func (p *tracingPlugin) IncludeUnsafeStatement() bool   { return p.cfg.includeStatement }
func (p *tracingPlugin) IncludeUnsafeDiagnostics() bool { return p.cfg.includeErrorDiag }

func (p *tracingPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	op := opName(ev.Operation)
	summary := op
	if ev.Table != "" {
		summary += " " + ev.Table
	}
	attrs := append(make([]attribute.KeyValue, 0, len(p.cfg.tracingAttrs)+12),
		attribute.String("db.system.name", "clickhouse"), attribute.String("db.operation.name", op), attribute.String("db.query.summary", summary))
	for _, kv := range [6][2]string{{"db.namespace", ev.Database}, {"db.collection.name", ev.Table}, {"network.peer.address", ev.ServerAddress}, {"ckom.execution_id", ev.ExecutionID}, {"ckom.transport", ev.Transport}, {"db.query.mode", ev.Mode}} {
		addStr(&attrs, kv[0], kv[1])
	}
	if ev.ServerPort > 0 {
		attrs = append(attrs, attribute.Int64("network.peer.port", int64(ev.ServerPort)))
	}
	if p.cfg.includeStatement && ev.UnsafeStatement != "" {
		attrs = append(attrs, attribute.String("db.query.text", ckexec.RedactDiagnostic(ckexec.CompactStatement(ev.UnsafeStatement), p.cfg.maxDiagBytes)))
	}
	startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(append(attrs, p.cfg.tracingAttrs...)...)}
	if !ev.StartTime.IsZero() {
		startOpts = append(startOpts, trace.WithTimestamp(ev.StartTime))
	}
	ctx, span := p.tracer.Start(ctx, summary, startOpts...)
	if sc := span.SpanContext(); p.cfg.propagateTrace && sc.IsSampled() {
		ctx = ckexec.ContextWithTrace(ctx, ckexec.TraceContext{TraceID: [16]byte(sc.TraceID()), SpanID: [8]byte(sc.SpanID()), TraceFlags: byte(sc.TraceFlags()), TraceState: sc.TraceState().String()})
	}
	var once sync.Once
	return ckexec.QueryScope{Context: ctx, Finish: func(fe ckexec.QueryFinishEvent) {
		once.Do(func() {
			defer span.End()
			var endAttrs []attribute.KeyValue
			if fe.HasRows {
				endAttrs = append(endAttrs, attribute.Int64("db.response.returned_rows", clampI64(fe.Rows)), attribute.Int64("ckom.result.rows", clampI64(fe.Rows)))
			}
			if fe.HasRows || fe.Bytes > 0 {
				endAttrs = append(endAttrs, attribute.Int64("ckom.result.bytes", clampI64(fe.Bytes)))
			}
			addPos(&endAttrs, "ckom.read.rows", fe.Stats.ReadRows)
			addPos(&endAttrs, "ckom.read.bytes", fe.Stats.ReadBytes)
			addPos(&endAttrs, "ckom.blocks_read", fe.Stats.BlocksRead)
			if fe.Stats.Elapsed > 0 {
				endAttrs = append(endAttrs, attribute.Float64("ckom.server.elapsed_ms", float64(fe.Stats.Elapsed)/float64(time.Millisecond)))
			}
			if fe.Stats.HasRowsBeforeLimit {
				endAttrs = append(endAttrs, attribute.Int64("ckom.rows_before_limit_at_least", clampI64(fe.Stats.RowsBeforeLimitAtLeast)))
			}
			if fe.Error.ErrorType != "" {
				for _, kv := range [4][2]string{{"error.type", fe.Error.ErrorType}, {"db.response.status_code", fe.Error.StatusCode}, {"ckom.error.kind", string(fe.ErrorKind)}, {"ckom.execution_state", string(fe.ExecutionState)}} {
					addStr(&endAttrs, kv[0], kv[1])
				}
				span.SetAttributes(endAttrs...)
				var msg string
				if p.cfg.includeErrorDiag && fe.UnsafeErr != nil {
					raw := fe.UnsafeErr.Error()
					if ce, ok := ckexec.AsClickHouseError(fe.UnsafeErr); ok && ce.Exception != nil && ce.Exception.Message != "" {
						raw = ce.Exception.Message
					}
					msg = ckexec.RedactDiagnostic(raw, p.cfg.maxDiagBytes)
				}
				excAttrs := []attribute.KeyValue{attribute.String("exception.type", fe.Error.ErrorType)}
				addStr(&excAttrs, "exception.message", msg)
				span.AddEvent("exception", trace.WithAttributes(excAttrs...))
				span.SetStatus(codes.Error, msg)
				return
			}
			span.SetAttributes(endAttrs...)
			span.SetStatus(codes.Ok, "")
		})
	}}
}

func (p *metricsPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	op := opName(ev.Operation)
	return ckexec.QueryScope{Context: ctx, Finish: func(fe ckexec.QueryFinishEvent) {
		attrs := append(make([]attribute.KeyValue, 0, len(p.cfg.metricsAttrs)+8), attribute.String("db.system.name", "clickhouse"), attribute.String("db.operation.name", op))
		for _, kv := range [5][2]string{{"db.namespace", ev.Database}, {"db.query.mode", ev.Mode}, {"ckom.transport", ev.Transport}, {"error.type", fe.Error.ErrorType}, {"db.response.status_code", fe.Error.StatusCode}} {
			addStr(&attrs, kv[0], kv[1])
		}
		labels := metric.WithAttributeSet(attribute.NewSet(append(attrs, p.cfg.metricsAttrs...)...))
		p.duration.Record(ctx, max(fe.Duration.Seconds(), 0), labels)
		p.count.Add(ctx, 1, labels)
		if fe.HasRows {
			p.rows.Add(ctx, clampI64(fe.Rows), labels)
		}
		if fe.Bytes > 0 {
			p.bytes.Add(ctx, clampI64(fe.Bytes), labels)
		}
		if fe.Error.ErrorType != "" {
			p.errors.Add(ctx, 1, labels)
		}
	}}
}
