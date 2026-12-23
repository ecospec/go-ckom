// Package ckotel provides zero-dependency OpenTelemetry tracing, metrics, and
// W3C Trace Context contracts and ckexec.QueryPlugin adapters conforming to
// OpenTelemetry Database Semantic Conventions.
//
// For full OpenTelemetry Go SDK integration, use the separate contrib/otel module.
package ckotel

import (
	"cmp"
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
)

// OpenTelemetry Database Semantic Conventions attribute names and constant values.
const (
	AttrDBSystemName           = "db.system.name"
	DBSystemClickHouse         = "clickhouse"
	AttrDBOperationName        = "db.operation.name"
	AttrDBNamespace            = "db.namespace"
	AttrDBQuerySummary         = "db.query.summary"
	AttrDBQueryText            = "db.query.text"
	AttrDBResponseStatusCode   = "db.response.status_code"
	AttrDBResponseReturnedRows = "db.response.returned_rows"
	AttrNetworkPeerAddress     = "network.peer.address"
	AttrNetworkPeerPort        = "network.peer.port"
	AttrErrorType              = "error.type"
)

// TraceContext aliases ckexec.TraceContext so W3C trace propagation shares a single
// context key across ckotel, ckexec.NewSlogPlugin, ckexec/native, and ckexec/ckhttp.
type TraceContext = ckexec.TraceContext

// FormatTraceparent formats a valid TraceContext into a W3C traceparent header value.
func FormatTraceparent(tc TraceContext) string { return ckexec.FormatTraceparent(tc) }

// ParseTraceparent parses a W3C traceparent string and optional tracestate value.
func ParseTraceparent(traceparent string, tracestate ...string) (TraceContext, error) {
	return ckexec.ParseTraceparent(traceparent, tracestate...)
}

// ContextWithTrace attaches a W3C TraceContext to ctx.
func ContextWithTrace(ctx context.Context, tc TraceContext) context.Context {
	return ckexec.ContextWithTrace(ctx, tc)
}

// TraceFromContext extracts a valid W3C TraceContext from ctx, if present.
func TraceFromContext(ctx context.Context) (TraceContext, bool) {
	return ckexec.TraceFromContext(ctx)
}

// SpanKind identifies the role of a span in a distributed trace.
type SpanKind uint8

const (
	SpanKindUnspecified SpanKind = iota
	SpanKindInternal
	SpanKindServer
	SpanKindClient
	SpanKindProducer
	SpanKindConsumer
)

func (k SpanKind) String() string {
	switch k {
	case SpanKindInternal:
		return "internal"
	case SpanKindServer:
		return "server"
	case SpanKindClient:
		return "client"
	case SpanKindProducer:
		return "producer"
	case SpanKindConsumer:
		return "consumer"
	default:
		return "unspecified"
	}
}

// SpanStatus represents the terminal OpenTelemetry status of a span or observation.
type SpanStatus uint8

const (
	StatusUnset SpanStatus = iota
	StatusOK
	StatusError
)

func (s SpanStatus) String() string {
	switch s {
	case StatusOK:
		return "ok"
	case StatusError:
		return "error"
	default:
		return "unset"
	}
}

// AttributeKind discriminates the typed value held by an Attribute.
type AttributeKind uint8

const (
	AttrString AttributeKind = iota + 1
	AttrInt64
	AttrFloat64
	AttrBool
)

// Attribute is a zero-allocation typed telemetry key-value pair.
type Attribute struct {
	Key     string
	Kind    AttributeKind
	Str     string
	Int64   int64
	Float64 float64
	Bool    bool
}

func StringAttr(k, v string) Attribute   { return Attribute{Key: k, Kind: AttrString, Str: v} }
func IntAttr(k string, v int) Attribute  { return Int64Attr(k, int64(v)) }
func Int64Attr(k string, v int64) Attribute { return Attribute{Key: k, Kind: AttrInt64, Int64: v} }
func Float64Attr(k string, v float64) Attribute {
	return Attribute{Key: k, Kind: AttrFloat64, Float64: v}
}
func BoolAttr(k string, v bool) Attribute { return Attribute{Key: k, Kind: AttrBool, Bool: v} }

// Valid reports whether a has a non-empty key, recognized kind, and finite numeric value.
func (a Attribute) Valid() bool {
	if a.Key == "" || a.Kind < AttrString || a.Kind > AttrBool {
		return false
	}
	if a.Kind == AttrFloat64 && (math.IsNaN(a.Float64) || math.IsInf(a.Float64, 0)) {
		return false
	}
	return true
}

// Value returns the boxed Go value of a.
func (a Attribute) Value() any {
	switch a.Kind {
	case AttrString:
		return a.Str
	case AttrInt64:
		return a.Int64
	case AttrFloat64:
		return a.Float64
	case AttrBool:
		return a.Bool
	default:
		return nil
	}
}

// SpanStart carries initial OpenTelemetry database span metadata.
type SpanStart struct {
	Name            string
	Kind            SpanKind
	Operation       string
	Transport       string
	Mode            string
	QueryID         string
	SessionID       string
	ExecutionID     string
	Database        string
	Table           string
	ServerAddress   string
	ServerPort      int
	Format          string
	FingerprintHash string
	StartTime       time.Time
	Attributes      []Attribute
}

// SpanResult carries terminal OpenTelemetry span outcome metadata.
type SpanResult struct {
	Status         SpanStatus
	StatusMessage  string
	Duration       time.Duration
	Rows           uint64
	Bytes          uint64
	HasRows        bool
	Stats          ckexec.QueryStats
	ErrorType      string
	ErrorKind      string
	ExecutionState string
	StatusCode     string
	Attributes     []Attribute
}

// Span is a zero-dependency span handle returned by Tracer.Start.
type Span interface {
	TraceContext() TraceContext
	End(SpanResult)
}

// Tracer creates client spans for ClickHouse operations.
type Tracer interface {
	Start(ctx context.Context, start SpanStart) (context.Context, Span)
}

// MetricObservation carries strictly low-cardinality query metrics (never raw SQL or IDs).
type MetricObservation struct {
	Operation      string
	Transport      string
	Mode           string
	Database       string
	ServerAddress  string
	ServerPort     int
	Duration       time.Duration
	Rows           uint64
	Bytes          uint64
	HasRows        bool
	Stats          ckexec.QueryStats
	Status         SpanStatus
	ErrorType      string
	ErrorKind      string
	ExecutionState string
	StatusCode     string
	Attributes     []Attribute
}

// MetricsRecorder records completed ClickHouse operations as OpenTelemetry metrics.
type MetricsRecorder interface {
	RecordQuery(ctx context.Context, obs MetricObservation)
}

// TracingOption configures NewTracingPlugin.
type TracingOption func(*tracingPlugin)

type tracingPlugin struct {
	tracer             Tracer
	includeStatement   bool
	includeDiagnostics bool
	propagateTrace     bool
	maxDiagBytes       int
	attrs              []Attribute
}

// WithIncludeStatement opts in to attaching bounded, redacted SQL to db.query.text.
func WithIncludeStatement(enable bool) TracingOption {
	return func(p *tracingPlugin) { p.includeStatement = enable }
}

// WithIncludeErrorDiagnostics opts in to attaching bounded, redacted error text to StatusMessage.
func WithIncludeErrorDiagnostics(enable bool) TracingOption {
	return func(p *tracingPlugin) { p.includeDiagnostics = enable }
}

// WithPropagateTraceContext controls whether span.TraceContext() is injected into ctx for wire propagation (default true).
func WithPropagateTraceContext(enable bool) TracingOption {
	return func(p *tracingPlugin) { p.propagateTrace = enable }
}

// WithMaxDiagnosticBytes caps redacted diagnostic strings (default 1024, max 4096).
func WithMaxDiagnosticBytes(n int) TracingOption {
	return func(p *tracingPlugin) { p.maxDiagBytes = n }
}

// WithTracingAttributes attaches extra custom attributes to emitted spans.
func WithTracingAttributes(attrs ...Attribute) TracingOption {
	cloned := slices.Clone(attrs)
	return func(p *tracingPlugin) { p.attrs = append(p.attrs, cloned...) }
}

// NewTracingPlugin builds a ckexec.QueryPlugin emitting OpenTelemetry client spans
// following Database Semantic Conventions and propagating W3C TraceContext.
func NewTracingPlugin(tracer Tracer, opts ...TracingOption) ckexec.QueryPlugin {
	p := &tracingPlugin{
		tracer:         tracer,
		propagateTrace: true,
		maxDiagBytes:   1024,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	if p.maxDiagBytes <= 0 {
		p.maxDiagBytes = 1024
	}
	p.maxDiagBytes = min(p.maxDiagBytes, 4096)
	p.attrs = filterCustomAttrs(p.attrs)
	if isNilIface(p.tracer) {
		p.tracer = nil
	}
	return p
}

func (p *tracingPlugin) IncludeUnsafeStatement() bool   { return p.includeStatement }
func (p *tracingPlugin) IncludeUnsafeDiagnostics() bool { return p.includeDiagnostics }

func (p *tracingPlugin) Start(ctx context.Context, event ckexec.QueryStartEvent) ckexec.QueryScope {
	if p.tracer == nil {
		return ckexec.QueryScope{}
	}
	op := strings.ToUpper(strings.TrimSpace(event.Operation))
	if op == "" {
		op = "QUERY"
	}
	summary := op
	if event.Table != "" {
		summary += " " + event.Table
	}

	attrs := buildBaseAttrs(event, op)
	attrs = append(attrs, StringAttr(AttrDBQuerySummary, summary))
	if event.FingerprintHash != "" {
		attrs = append(attrs, StringAttr("db.statement.hash", event.FingerprintHash))
	}
	if event.QueryID != "" {
		attrs = append(attrs, StringAttr("db.query.id", event.QueryID))
	}
	if event.SessionID != "" {
		attrs = append(attrs, StringAttr("db.session.id", event.SessionID))
	}
	if event.Table != "" {
		attrs = append(attrs, StringAttr("db.collection.name", event.Table))
	}
	if p.includeStatement && event.UnsafeStatement != "" {
		stmt := ckexec.RedactDiagnostic(ckexec.CompactStatement(event.UnsafeStatement), p.maxDiagBytes)
		attrs = append(attrs, StringAttr(AttrDBQueryText, stmt))
	}

	var scope ckexec.QueryScope
	var span Span
	isolate(func() {
		scope.Context, span = p.tracer.Start(ctx, SpanStart{
			Name:            spanName(op, event.Table),
			Kind:            SpanKindClient,
			Operation:       op,
			Transport:       event.Transport,
			Mode:            event.Mode,
			QueryID:         event.QueryID,
			SessionID:       event.SessionID,
			ExecutionID:     event.ExecutionID,
			Database:        event.Database,
			Table:           event.Table,
			ServerAddress:   event.ServerAddress,
			ServerPort:      event.ServerPort,
			Format:          event.Format,
			FingerprintHash: event.FingerprintHash,
			StartTime:       event.StartTime,
			Attributes:      mergeAttrs(p.attrs, attrs),
		})
	})
	if isNilIface(span) {
		return scope
	}
	if p.propagateTrace {
		isolate(func() {
			if tc := span.TraceContext(); tc.Valid() {
				scope.Context = ContextWithTrace(cmp.Or(scope.Context, ctx), tc)
			}
		})
	}
	var once sync.Once
	scope.Finish = func(end ckexec.QueryFinishEvent) {
		once.Do(func() {
			res := buildSpanResult(end, p.includeDiagnostics, p.maxDiagBytes)
			isolate(func() { span.End(res) })
		})
	}
	return scope
}

// MetricsOption configures NewMetricsPlugin.
type MetricsOption func(*metricsPlugin)

type metricsPlugin struct {
	rec   MetricsRecorder
	attrs []Attribute
}

// WithMetricsAttributes attaches extra low-cardinality attributes to metric observations.
func WithMetricsAttributes(attrs ...Attribute) MetricsOption {
	cloned := slices.Clone(attrs)
	return func(p *metricsPlugin) { p.attrs = append(p.attrs, cloned...) }
}

// NewMetricsPlugin builds a ckexec.QueryPlugin that records low-cardinality OpenTelemetry
// database metrics for every completed ClickHouse operation.
func NewMetricsPlugin(rec MetricsRecorder, opts ...MetricsOption) ckexec.QueryPlugin {
	p := &metricsPlugin{rec: rec}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	p.attrs = filterCustomAttrs(p.attrs)
	if isNilIface(p.rec) {
		p.rec = nil
	}
	return p
}

func (p *metricsPlugin) Start(ctx context.Context, event ckexec.QueryStartEvent) ckexec.QueryScope {
	if p.rec == nil {
		return ckexec.QueryScope{}
	}
	op := strings.ToUpper(strings.TrimSpace(event.Operation))
	if op == "" {
		op = "QUERY"
	}
	baseAttrs := buildBaseAttrs(event, op)
	var once sync.Once
	return ckexec.QueryScope{
		Finish: func(end ckexec.QueryFinishEvent) {
			once.Do(func() {
				dur := max(end.Duration, 0)
				status := StatusOK
				attrs := mergeAttrs(p.attrs, baseAttrs)
				if end.Error.ErrorType != "" {
					status = StatusError
					attrs = append(attrs, StringAttr(AttrErrorType, end.Error.ErrorType))
					if end.Error.StatusCode != "" {
						attrs = append(attrs, StringAttr(AttrDBResponseStatusCode, end.Error.StatusCode))
					}
				}
				obs := MetricObservation{
					Operation:      op,
					Transport:      event.Transport,
					Mode:           event.Mode,
					Database:       event.Database,
					ServerAddress:  event.ServerAddress,
					ServerPort:     event.ServerPort,
					Duration:       dur,
					Rows:           end.Rows,
					Bytes:          end.Bytes,
					HasRows:        end.HasRows,
					Stats:          end.Stats,
					Status:         status,
					ErrorType:      end.Error.ErrorType,
					ErrorKind:      end.Error.Kind,
					ExecutionState: end.Error.ExecutionState,
					StatusCode:     end.Error.StatusCode,
					Attributes:     attrs,
				}
				isolate(func() { p.rec.RecordQuery(ctx, obs) })
			})
		},
	}
}

func spanName(op, table string) string {
	if table != "" {
		return op + " " + table
	}
	return DBSystemClickHouse + " " + op
}

func buildBaseAttrs(event ckexec.QueryStartEvent, op string) []Attribute {
	attrs := []Attribute{
		StringAttr(AttrDBSystemName, DBSystemClickHouse),
		StringAttr(AttrDBOperationName, op),
	}
	if event.Database != "" {
		attrs = append(attrs, StringAttr(AttrDBNamespace, event.Database))
	}
	if event.ServerAddress != "" {
		attrs = append(attrs, StringAttr(AttrNetworkPeerAddress, event.ServerAddress))
	}
	if event.ServerPort > 0 {
		attrs = append(attrs, IntAttr(AttrNetworkPeerPort, event.ServerPort))
	}
	return attrs
}

func buildSpanResult(end ckexec.QueryFinishEvent, includeDiag bool, maxDiag int) SpanResult {
	dur := max(end.Duration, 0)
	res := SpanResult{
		Status:   StatusOK,
		Duration: dur,
		Rows:     end.Rows,
		Bytes:    end.Bytes,
		HasRows:  end.HasRows,
		Stats:    end.Stats,
	}
	if end.HasRows {
		res.Attributes = append(res.Attributes, Int64Attr(AttrDBResponseReturnedRows, int64(min(end.Rows, math.MaxInt64))))
	}
	if end.Error.ErrorType == "" {
		return res
	}
	res.Status = StatusError
	res.ErrorType = end.Error.ErrorType
	res.ErrorKind = end.Error.Kind
	res.ExecutionState = end.Error.ExecutionState
	res.StatusCode = end.Error.StatusCode
	res.Attributes = append(res.Attributes, StringAttr(AttrErrorType, end.Error.ErrorType))
	if end.Error.StatusCode != "" {
		res.Attributes = append(res.Attributes, StringAttr(AttrDBResponseStatusCode, end.Error.StatusCode))
	}
	if includeDiag && end.UnsafeErr != nil {
		isolate(func() {
			res.StatusMessage = ckexec.RedactDiagnostic(end.UnsafeErr.Error(), maxDiag)
		})
	}
	return res
}

func filterCustomAttrs(attrs []Attribute) []Attribute {
	return slices.DeleteFunc(slices.Clone(attrs), func(a Attribute) bool {
		return !a.Valid() || strings.HasPrefix(a.Key, "db.") || a.Key == AttrErrorType
	})
}

func mergeAttrs(custom, builtIn []Attribute) []Attribute {
	out := make([]Attribute, 0, len(custom)+len(builtIn))
	idx := make(map[string]int, len(custom)+len(builtIn))
	for _, group := range [][]Attribute{custom, builtIn} {
		for _, a := range group {
			if i, ok := idx[a.Key]; ok {
				out[i] = a
			} else {
				idx[a.Key] = len(out)
				out = append(out, a)
			}
		}
	}
	return out
}

func isolate(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

func isNilIface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return rv.IsNil()
	default:
		return false
	}
}
