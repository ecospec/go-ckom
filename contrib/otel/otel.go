// Package otel connects ckexec and ckexec/ckotel to the OpenTelemetry Go SDK.
package otel

import (
	"cmp"
	"context"
	"math"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "github.com/ecospec/go-ckom"

// Option configures tracing and metrics plugins created by this package.
type Option func(*config)

type config struct {
	tracingOpts []ckotel.TracingOption
	metricsOpts []ckotel.MetricsOption
}

func resolveConfig(opts []Option) config {
	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// WithIncludeStatement opts in to attaching bounded, redacted SQL to db.query.text.
func WithIncludeStatement(enable bool) Option {
	return func(c *config) {
		c.tracingOpts = append(c.tracingOpts, ckotel.WithIncludeStatement(enable))
	}
}

// WithIncludeErrorDiagnostics opts in to attaching bounded, redacted error text to span status and exception events.
func WithIncludeErrorDiagnostics(enable bool) Option {
	return func(c *config) {
		c.tracingOpts = append(c.tracingOpts, ckotel.WithIncludeErrorDiagnostics(enable))
	}
}

// WithPropagateTraceContext controls whether span trace context is injected into ctx for downstream propagation.
func WithPropagateTraceContext(enable bool) Option {
	return func(c *config) {
		c.tracingOpts = append(c.tracingOpts, ckotel.WithPropagateTraceContext(enable))
	}
}

// WithMaxDiagnosticBytes caps redacted SQL statement and error diagnostic strings (default 1024, max 4096).
func WithMaxDiagnosticBytes(n int) Option {
	return func(c *config) {
		c.tracingOpts = append(c.tracingOpts, ckotel.WithMaxDiagnosticBytes(n))
	}
}

// WithAttributes attaches scalar OpenTelemetry attributes to both spans and metrics
// (skipping reserved db.* and error.type keys and non-finite/slice values).
func WithAttributes(attrs ...attribute.KeyValue) Option {
	converted := toCKOTelAttrs(attrs)
	return func(c *config) {
		if len(converted) == 0 {
			return
		}
		c.tracingOpts = append(c.tracingOpts, ckotel.WithTracingAttributes(converted...))
		c.metricsOpts = append(c.metricsOpts, ckotel.WithMetricsAttributes(converted...))
	}
}

// WithTracingAttributes attaches extra scalar OpenTelemetry attributes to emitted spans.
func WithTracingAttributes(attrs ...attribute.KeyValue) Option {
	converted := toCKOTelAttrs(attrs)
	return func(c *config) {
		if len(converted) > 0 {
			c.tracingOpts = append(c.tracingOpts, ckotel.WithTracingAttributes(converted...))
		}
	}
}

// WithMetricsAttributes attaches extra low-cardinality scalar OpenTelemetry attributes to emitted metrics.
func WithMetricsAttributes(attrs ...attribute.KeyValue) Option {
	converted := toCKOTelAttrs(attrs)
	return func(c *config) {
		if len(converted) > 0 {
			c.metricsOpts = append(c.metricsOpts, ckotel.WithMetricsAttributes(converted...))
		}
	}
}

func toCKOTelAttrs(attrs []attribute.KeyValue) []ckotel.Attribute {
	out := make([]ckotel.Attribute, 0, len(attrs))
	for _, a := range attrs {
		key := string(a.Key)
		if key == "" {
			continue
		}
		switch a.Value.Type() {
		case attribute.STRING:
			out = append(out, ckotel.StringAttr(key, a.Value.AsString()))
		case attribute.INT64:
			out = append(out, ckotel.Int64Attr(key, a.Value.AsInt64()))
		case attribute.FLOAT64:
			out = append(out, ckotel.Float64Attr(key, a.Value.AsFloat64()))
		case attribute.BOOL:
			out = append(out, ckotel.BoolAttr(key, a.Value.AsBool()))
		}
	}
	return out
}

func otelAttributes(attrs []ckotel.Attribute) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		if !a.Valid() {
			continue
		}
		switch a.Kind {
		case ckotel.AttrString:
			out = append(out, attribute.String(a.Key, a.Str))
		case ckotel.AttrInt64:
			out = append(out, attribute.Int64(a.Key, a.Int64))
		case ckotel.AttrFloat64:
			out = append(out, attribute.Float64(a.Key, a.Float64))
		case ckotel.AttrBool:
			out = append(out, attribute.Bool(a.Key, a.Bool))
		}
	}
	return out
}

func otelSpanKind(kind ckotel.SpanKind) trace.SpanKind {
	switch kind {
	case ckotel.SpanKindInternal:
		return trace.SpanKindInternal
	case ckotel.SpanKindServer:
		return trace.SpanKindServer
	case ckotel.SpanKindClient:
		return trace.SpanKindClient
	case ckotel.SpanKindProducer:
		return trace.SpanKindProducer
	case ckotel.SpanKindConsumer:
		return trace.SpanKindConsumer
	default:
		return trace.SpanKindClient
	}
}

func clampUint64(v uint64) int64 {
	return int64(min(v, math.MaxInt64))
}

// NewTracer wraps an OpenTelemetry SDK trace.Tracer as a ckotel.Tracer.
func NewTracer(tracer trace.Tracer) ckotel.Tracer {
	if tracer == nil {
		return nil
	}
	return tracingAdapter{tracer: tracer}
}

// NewTracingPlugin returns a ckexec.QueryPlugin emitting OpenTelemetry spans and
// propagating W3C TraceContext through context.Context. If tracer is nil, the
// global otel.GetTracerProvider() tracer is used.
func NewTracingPlugin(tracer trace.Tracer, opts ...Option) ckexec.QueryPlugin {
	if tracer == nil {
		tracer = otel.GetTracerProvider().Tracer(instrumentationName)
	}
	cfg := resolveConfig(opts)
	return ckotel.NewTracingPlugin(NewTracer(tracer), cfg.tracingOpts...)
}

// NewMetricsPlugin returns a ckexec.QueryPlugin recording ClickHouse operation
// metrics on meter. If meter is nil, it returns a no-op plugin and nil error.
func NewMetricsPlugin(meter metric.Meter, opts ...Option) (ckexec.QueryPlugin, error) {
	rec, err := NewMetrics(meter)
	if err != nil {
		return nil, err
	}
	cfg := resolveConfig(opts)
	return ckotel.NewMetricsPlugin(rec, cfg.metricsOpts...), nil
}

// NewPlugins constructs both tracing and metrics plugins sharing opts.
// If meter is nil, only the tracing plugin is returned.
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

type tracingAdapter struct {
	tracer trace.Tracer
}

func (a tracingAdapter) Start(ctx context.Context, start ckotel.SpanStart) (context.Context, ckotel.Span) {
	attrs := otelAttributes(start.Attributes)
	if start.ExecutionID != "" {
		attrs = append(attrs, attribute.String("ckom.execution_id", start.ExecutionID))
	}
	if start.Transport != "" {
		attrs = append(attrs, attribute.String("ckom.transport", start.Transport))
	}
	if start.Mode != "" {
		attrs = append(attrs, attribute.String("db.query.mode", start.Mode))
	}
	opts := []trace.SpanStartOption{
		trace.WithSpanKind(otelSpanKind(start.Kind)),
		trace.WithAttributes(attrs...),
	}
	if !start.StartTime.IsZero() {
		opts = append(opts, trace.WithTimestamp(start.StartTime))
	}
	ctx, span := a.tracer.Start(ctx, start.Name, opts...)
	return ctx, &tracingSpan{span: span}
}

type tracingSpan struct {
	span trace.Span
	once sync.Once
}

func (s *tracingSpan) TraceContext() ckotel.TraceContext {
	if s == nil || s.span == nil || !s.span.SpanContext().IsSampled() {
		return ckotel.TraceContext{}
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(trace.ContextWithSpan(context.Background(), s.span), carrier)
	tc, err := ckotel.ParseTraceparent(carrier["traceparent"], carrier["tracestate"])
	if err != nil {
		return ckotel.TraceContext{}
	}
	return tc
}

func (s *tracingSpan) End(result ckotel.SpanResult) {
	s.once.Do(func() {
		defer s.span.End()
		attrs := otelAttributes(result.Attributes)
		if result.HasRows {
			attrs = append(attrs, attribute.Int64("ckom.result.rows", clampUint64(result.Rows)))
		}
		if result.HasRows || result.Bytes > 0 {
			attrs = append(attrs, attribute.Int64("ckom.result.bytes", clampUint64(result.Bytes)))
		}
		if result.Stats.ReadRows > 0 {
			attrs = append(attrs, attribute.Int64("ckom.read.rows", clampUint64(result.Stats.ReadRows)))
		}
		if result.Stats.ReadBytes > 0 {
			attrs = append(attrs, attribute.Int64("ckom.read.bytes", clampUint64(result.Stats.ReadBytes)))
		}
		if result.Stats.BlocksRead > 0 {
			attrs = append(attrs, attribute.Int64("ckom.blocks_read", clampUint64(result.Stats.BlocksRead)))
		}
		if result.Stats.Elapsed > 0 {
			attrs = append(attrs, attribute.Float64("ckom.server.elapsed_ms", float64(result.Stats.Elapsed)/float64(time.Millisecond)))
		}
		if result.Stats.HasRowsBeforeLimit {
			attrs = append(attrs, attribute.Int64("ckom.rows_before_limit_at_least", clampUint64(result.Stats.RowsBeforeLimitAtLeast)))
		}
		if result.Status == ckotel.StatusError {
			if result.ErrorKind != "" {
				attrs = append(attrs, attribute.String("ckom.error.kind", result.ErrorKind))
			}
			if result.ExecutionState != "" {
				attrs = append(attrs, attribute.String("ckom.execution_state", result.ExecutionState))
			}
		}
		if len(attrs) > 0 {
			s.span.SetAttributes(attrs...)
		}
		switch result.Status {
		case ckotel.StatusError:
			excType := cmp.Or(result.ErrorType, result.ErrorKind, "Error")
			excAttrs := []attribute.KeyValue{attribute.String("exception.type", excType)}
			if result.StatusMessage != "" {
				excAttrs = append(excAttrs, attribute.String("exception.message", result.StatusMessage))
			}
			s.span.AddEvent("exception", trace.WithAttributes(excAttrs...))
			s.span.SetStatus(codes.Error, result.StatusMessage)
		case ckotel.StatusOK:
			s.span.SetStatus(codes.Ok, "")
		}
	})
}
