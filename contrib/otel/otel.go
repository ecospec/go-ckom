// Package otel connects ckom query instrumentation to OpenTelemetry.
package otel

import (
	"context"
	"slices"
	"sync"

	ckom "github.com/MunMunMiao/go-ckom"
	ckotel "github.com/MunMunMiao/go-ckom/otel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

type Options = ckotel.Options
type Option = ckotel.Option

func WithIncludeStatement(v bool) Option { return ckotel.WithIncludeStatement(v) }
func WithIncludeRowCount(v bool) Option  { return ckotel.WithIncludeRowCount(v) }
func WithIncludeErrorDiagnostics(v bool) Option {
	return ckotel.WithIncludeErrorDiagnostics(v)
}
func WithPropagateTraceContext(v bool) Option { return ckotel.WithPropagateTraceContext(v) }
func WithMaxDiagnosticBytes(n int) Option     { return ckotel.WithMaxDiagnosticBytes(n) }

// WithAttributes accepts scalar OTel attributes. OTel stringers arrive as strings.
func WithAttributes(attrs ...attribute.KeyValue) Option {
	out := make([]ckotel.Attribute, 0, len(attrs))
	for _, a := range attrs {
		key := string(a.Key)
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
	return ckotel.WithAttributes(out...)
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

const instrumentationName = "github.com/MunMunMiao/go-ckom"

func NewTracingPlugin(tracer trace.Tracer, opts ...Option) (ckom.QueryPlugin, error) {
	return NewPlugin(tracer, nil, opts...)
}

func NewPlugin(tracer trace.Tracer, meter metric.Meter, opts ...Option) (ckom.QueryPlugin, error) {
	metrics, err := NewMetrics(meter)
	if err != nil {
		return nil, err
	}
	if tracer == nil {
		tracer = otel.GetTracerProvider().Tracer(instrumentationName)
	}
	if metrics != nil {
		opts = append(slices.Clone(opts), ckotel.WithMetrics(metrics))
	}
	return ckotel.Plugin(NewTracer(tracer), opts...), nil
}

type tracingAdapter struct{ tracer trace.Tracer }

type tracingSpan struct {
	span trace.Span
	once sync.Once
}

func NewTracer(tracer trace.Tracer) ckotel.Tracer {
	if tracer == nil {
		return nil
	}
	return tracingAdapter{tracer: tracer}
}

func (a tracingAdapter) Start(ctx context.Context, start ckotel.SpanStart) (context.Context, ckotel.Span) {
	opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(otelAttributes(start.Attributes)...)}
	if !start.StartTime.IsZero() {
		opts = append(opts, trace.WithTimestamp(start.StartTime))
	}
	ctx, span := a.tracer.Start(ctx, start.Name, opts...)
	return ctx, &tracingSpan{span: span}
}

func (s *tracingSpan) TraceContext() ckom.TraceContext {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(trace.ContextWithSpan(context.Background(), s.span), carrier)
	tc, _ := ckom.ParseTraceContext(carrier["traceparent"], carrier["tracestate"])
	return tc
}

func (s *tracingSpan) Finish(result ckotel.SpanResult) {
	s.once.Do(func() {
		defer s.span.End()
		s.span.SetAttributes(otelAttributes(result.Attributes)...)
		switch result.Status {
		case ckotel.StatusError:
			if result.Error != nil {
				s.span.RecordError(result.Error)
			} else {
				s.span.AddEvent("exception", trace.WithAttributes(attribute.String("exception.type", result.ErrorType)))
			}
			s.span.SetStatus(codes.Error, result.StatusMessage)
		case ckotel.StatusOK:
			s.span.SetStatus(codes.Ok, "")
		}
	})
}
