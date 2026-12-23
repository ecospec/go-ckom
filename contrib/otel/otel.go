// Package otel implements ckexec.QueryPlugin tracing and metrics directly on the OpenTelemetry Go SDK.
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

const instrumentationName = "github.com/ecospec/go-ckom"

// Option configures tracing and metrics plugins created by this package.
type Option func(*config)

type config struct {
	includeStatement bool
	includeErrorDiag bool
	propagateTrace   bool
	maxDiagBytes     int
	tracingAttrs     []attribute.KeyValue
	metricsAttrs     []attribute.KeyValue
}

func resolveConfig(opts []Option) config {
	cfg := config{propagateTrace: true, maxDiagBytes: 1024}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.maxDiagBytes <= 0 {
		cfg.maxDiagBytes = 1024
	} else if cfg.maxDiagBytes > 4096 {
		cfg.maxDiagBytes = 4096
	}
	return cfg
}

// WithIncludeStatement opts in to attaching bounded, redacted SQL to db.query.text.
func WithIncludeStatement(enable bool) Option {
	return func(c *config) { c.includeStatement = enable }
}

// WithIncludeErrorDiagnostics opts in to attaching bounded, redacted error text to span status and exception events.
func WithIncludeErrorDiagnostics(enable bool) Option {
	return func(c *config) { c.includeErrorDiag = enable }
}

// WithPropagateTraceContext controls whether span trace context is injected into ctx for downstream propagation.
func WithPropagateTraceContext(enable bool) Option {
	return func(c *config) { c.propagateTrace = enable }
}

// WithMaxDiagnosticBytes caps redacted SQL statement and error diagnostic strings (default 1024, max 4096).
func WithMaxDiagnosticBytes(n int) Option {
	return func(c *config) { c.maxDiagBytes = n }
}

// WithAttributes attaches scalar OpenTelemetry attributes to both spans and metrics
// (skipping reserved db.* and error.type keys and non-finite/slice values).
func WithAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) {
		c.tracingAttrs = append(c.tracingAttrs, f...)
		c.metricsAttrs = append(c.metricsAttrs, f...)
	}
}

// WithTracingAttributes attaches extra scalar OpenTelemetry attributes to emitted spans.
func WithTracingAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) { c.tracingAttrs = append(c.tracingAttrs, f...) }
}

// WithMetricsAttributes attaches extra low-cardinality scalar OpenTelemetry attributes to emitted metrics.
func WithMetricsAttributes(attrs ...attribute.KeyValue) Option {
	f := filterAttrs(attrs)
	return func(c *config) { c.metricsAttrs = append(c.metricsAttrs, f...) }
}

func filterAttrs(attrs []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		k := string(a.Key)
		if k == "" || k == "error.type" || strings.HasPrefix(k, "db.") {
			continue
		}
		switch a.Value.Type() {
		case attribute.STRING, attribute.INT64, attribute.BOOL:
			out = append(out, a)
		case attribute.FLOAT64:
			if v := a.Value.AsFloat64(); !math.IsNaN(v) && !math.IsInf(v, 0) {
				out = append(out, a)
			}
		}
	}
	return out
}

func clampUint64(v uint64) int64 { return int64(min(v, math.MaxInt64)) }

func opName(op string) string { return cmp.Or(strings.ToUpper(strings.TrimSpace(op)), "QUERY") }

func spanSummary(op, table string) string {
	if table != "" {
		return op + " " + table
	}
	return op
}

// NewTracingPlugin returns a ckexec.QueryPlugin emitting OpenTelemetry spans and
// propagating W3C TraceContext through context.Context. If tracer is nil, the
// global otel.GetTracerProvider() tracer is used.
func NewTracingPlugin(tracer trace.Tracer, opts ...Option) ckexec.QueryPlugin {
	if tracer == nil {
		tracer = otel.GetTracerProvider().Tracer(instrumentationName)
	}
	return &tracingPlugin{tracer: tracer, cfg: resolveConfig(opts)}
}

// NewMetricsPlugin returns a ckexec.QueryPlugin recording ClickHouse operation
// metrics on meter. If meter is nil, it returns a no-op plugin and nil error.
func NewMetricsPlugin(meter metric.Meter, opts ...Option) (ckexec.QueryPlugin, error) {
	if meter == nil {
		return noopPlugin{}, nil
	}
	duration, err := meter.Float64Histogram("db.client.operation.duration", metric.WithUnit("s"), metric.WithDescription("Duration of ClickHouse client operations."))
	if err != nil {
		return nil, err
	}
	count, err := meter.Int64Counter("ckom.client.operation.count", metric.WithUnit("{operation}"), metric.WithDescription("Number of ClickHouse client operations."))
	if err != nil {
		return nil, err
	}
	rows, err := meter.Int64Counter("ckom.client.operation.rows", metric.WithUnit("{row}"), metric.WithDescription("Number of rows read or written by ClickHouse client operations."))
	if err != nil {
		return nil, err
	}
	bytesCounter, err := meter.Int64Counter("ckom.client.operation.bytes", metric.WithUnit("By"), metric.WithDescription("Number of bytes read or written by ClickHouse client operations."))
	if err != nil {
		return nil, err
	}
	errorsCounter, err := meter.Int64Counter("ckom.client.error.count", metric.WithUnit("{error}"), metric.WithDescription("Number of failed ClickHouse client operations."))
	if err != nil {
		return nil, err
	}
	return &metricsPlugin{
		cfg:      resolveConfig(opts),
		duration: duration,
		count:    count,
		rows:     rows,
		bytes:    bytesCounter,
		errors:   errorsCounter,
	}, nil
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

type noopPlugin struct{}

func (noopPlugin) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}

type tracingPlugin struct {
	tracer trace.Tracer
	cfg    config
}

var _ ckexec.UnsafeDiagnosticPlugin = (*tracingPlugin)(nil)

func (p *tracingPlugin) IncludeUnsafeStatement() bool   { return p.cfg.includeStatement }
func (p *tracingPlugin) IncludeUnsafeDiagnostics() bool { return p.cfg.includeErrorDiag }

func (p *tracingPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	op := opName(ev.Operation)
	summary := spanSummary(op, ev.Table)
	attrs := make([]attribute.KeyValue, 0, len(p.cfg.tracingAttrs)+12)
	attrs = append(attrs,
		attribute.String("db.system.name", "clickhouse"),
		attribute.String("db.operation.name", op),
		attribute.String("db.query.summary", summary),
	)
	if ev.Database != "" {
		attrs = append(attrs, attribute.String("db.namespace", ev.Database))
	}
	if ev.Table != "" {
		attrs = append(attrs, attribute.String("db.collection.name", ev.Table))
	}
	if ev.ServerAddress != "" {
		attrs = append(attrs, attribute.String("network.peer.address", ev.ServerAddress))
	}
	if ev.ServerPort > 0 {
		attrs = append(attrs, attribute.Int64("network.peer.port", int64(ev.ServerPort)))
	}
	if ev.ExecutionID != "" {
		attrs = append(attrs, attribute.String("ckom.execution_id", ev.ExecutionID))
	}
	if ev.Transport != "" {
		attrs = append(attrs, attribute.String("ckom.transport", ev.Transport))
	}
	if ev.Mode != "" {
		attrs = append(attrs, attribute.String("db.query.mode", ev.Mode))
	}
	if p.cfg.includeStatement && ev.UnsafeStatement != "" {
		attrs = append(attrs, attribute.String("db.query.text", ckexec.RedactDiagnostic(ckexec.CompactStatement(ev.UnsafeStatement), p.cfg.maxDiagBytes)))
	}
	attrs = append(attrs, p.cfg.tracingAttrs...)

	startOpts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...)}
	if !ev.StartTime.IsZero() {
		startOpts = append(startOpts, trace.WithTimestamp(ev.StartTime))
	}
	ctx, span := p.tracer.Start(ctx, summary, startOpts...)
	if p.cfg.propagateTrace {
		if sc := span.SpanContext(); sc.IsSampled() {
			tc := ckexec.TraceContext{
				TraceID:    [16]byte(sc.TraceID()),
				SpanID:     [8]byte(sc.SpanID()),
				TraceFlags: byte(sc.TraceFlags()),
				TraceState: sc.TraceState().String(),
			}
			ctx = ckexec.ContextWithTrace(ctx, tc)
		}
	}

	var once sync.Once
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(fe ckexec.QueryFinishEvent) {
			once.Do(func() {
				defer span.End()
				var endAttrs []attribute.KeyValue
				if fe.HasRows {
					endAttrs = append(endAttrs,
						attribute.Int64("db.response.returned_rows", clampUint64(fe.Rows)),
						attribute.Int64("ckom.result.rows", clampUint64(fe.Rows)),
					)
				}
				if fe.HasRows || fe.Bytes > 0 {
					endAttrs = append(endAttrs, attribute.Int64("ckom.result.bytes", clampUint64(fe.Bytes)))
				}
				if fe.Stats.ReadRows > 0 {
					endAttrs = append(endAttrs, attribute.Int64("ckom.read.rows", clampUint64(fe.Stats.ReadRows)))
				}
				if fe.Stats.ReadBytes > 0 {
					endAttrs = append(endAttrs, attribute.Int64("ckom.read.bytes", clampUint64(fe.Stats.ReadBytes)))
				}
				if fe.Stats.BlocksRead > 0 {
					endAttrs = append(endAttrs, attribute.Int64("ckom.blocks_read", clampUint64(fe.Stats.BlocksRead)))
				}
				if fe.Stats.Elapsed > 0 {
					endAttrs = append(endAttrs, attribute.Float64("ckom.server.elapsed_ms", float64(fe.Stats.Elapsed)/float64(time.Millisecond)))
				}
				if fe.Stats.HasRowsBeforeLimit {
					endAttrs = append(endAttrs, attribute.Int64("ckom.rows_before_limit_at_least", clampUint64(fe.Stats.RowsBeforeLimitAtLeast)))
				}
				if fe.Error.ErrorType != "" {
					endAttrs = append(endAttrs, attribute.String("error.type", fe.Error.ErrorType))
					if fe.Error.StatusCode != "" {
						endAttrs = append(endAttrs, attribute.String("db.response.status_code", fe.Error.StatusCode))
					}
					if fe.ErrorKind != "" {
						endAttrs = append(endAttrs, attribute.String("ckom.error.kind", string(fe.ErrorKind)))
					}
					if fe.ExecutionState != "" {
						endAttrs = append(endAttrs, attribute.String("ckom.execution_state", string(fe.ExecutionState)))
					}
					span.SetAttributes(endAttrs...)
					var msg string
					if p.cfg.includeErrorDiag && fe.UnsafeErr != nil {
						msg = ckexec.RedactDiagnostic(fe.UnsafeErr.Error(), p.cfg.maxDiagBytes)
					}
					excAttrs := []attribute.KeyValue{attribute.String("exception.type", fe.Error.ErrorType)}
					if msg != "" {
						excAttrs = append(excAttrs, attribute.String("exception.message", msg))
					}
					span.AddEvent("exception", trace.WithAttributes(excAttrs...))
					span.SetStatus(codes.Error, msg)
					return
				}
				if len(endAttrs) > 0 {
					span.SetAttributes(endAttrs...)
				}
				span.SetStatus(codes.Ok, "")
			})
		},
	}
}

type metricsPlugin struct {
	cfg      config
	duration metric.Float64Histogram
	count    metric.Int64Counter
	rows     metric.Int64Counter
	bytes    metric.Int64Counter
	errors   metric.Int64Counter
}

func (p *metricsPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	op := opName(ev.Operation)
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(fe ckexec.QueryFinishEvent) {
			attrs := make([]attribute.KeyValue, 0, len(p.cfg.metricsAttrs)+8)
			attrs = append(attrs,
				attribute.String("db.system.name", "clickhouse"),
				attribute.String("db.operation.name", op),
			)
			if ev.Database != "" {
				attrs = append(attrs, attribute.String("db.namespace", ev.Database))
			}
			if ev.Mode != "" {
				attrs = append(attrs, attribute.String("db.query.mode", ev.Mode))
			}
			if ev.Transport != "" {
				attrs = append(attrs, attribute.String("ckom.transport", ev.Transport))
			}
			if fe.Error.ErrorType != "" {
				attrs = append(attrs, attribute.String("error.type", fe.Error.ErrorType))
				if fe.Error.StatusCode != "" {
					attrs = append(attrs, attribute.String("db.response.status_code", fe.Error.StatusCode))
				}
			}
			attrs = append(attrs, p.cfg.metricsAttrs...)
			labels := metric.WithAttributeSet(attribute.NewSet(attrs...))
			p.duration.Record(ctx, max(fe.Duration.Seconds(), 0), labels)
			p.count.Add(ctx, 1, labels)
			if fe.HasRows {
				p.rows.Add(ctx, clampUint64(fe.Rows), labels)
			}
			if fe.Bytes > 0 {
				p.bytes.Add(ctx, clampUint64(fe.Bytes), labels)
			}
			if fe.Error.ErrorType != "" {
				p.errors.Add(ctx, 1, labels)
			}
		},
	}
}
