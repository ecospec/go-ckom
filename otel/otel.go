// Package otel adapts ckom query events to tracing and metrics interfaces
// without depending on a telemetry SDK.
package otel

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"math"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
)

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

type AttributeKind uint8

const (
	AttrString AttributeKind = iota + 1
	AttrInt64
	AttrFloat64
	AttrBool
)

type Attribute struct {
	Key     string
	Kind    AttributeKind
	Str     string
	Int64   int64
	Float64 float64
	Bool    bool
}

func StringAttr(k, v string) Attribute  { return Attribute{Key: k, Kind: AttrString, Str: v} }
func IntAttr(k string, v int) Attribute { return Int64Attr(k, int64(v)) }
func Int64Attr(k string, v int64) Attribute {
	return Attribute{Key: k, Kind: AttrInt64, Int64: v}
}
func Float64Attr(k string, v float64) Attribute {
	return Attribute{Key: k, Kind: AttrFloat64, Float64: v}
}
func BoolAttr(k string, v bool) Attribute { return Attribute{Key: k, Kind: AttrBool, Bool: v} }

func (a Attribute) Valid() bool {
	return a.Key != "" && a.Kind >= AttrString && a.Kind <= AttrBool &&
		(a.Kind != AttrFloat64 || !math.IsNaN(a.Float64) && !math.IsInf(a.Float64, 0))
}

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

type SpanStart struct {
	Name, Operation, Mode, Kind     string
	Fingerprint, FingerprintHash    string
	ExecutionID, QueryID, SessionID string
	Database, Table, ServerAddress  string
	ServerPort                      int
	Format                          string
	RequestTimeout                  time.Duration
	StartTime                       time.Time
	Attributes                      []Attribute
}

type SpanResult struct {
	Status                                           SpanStatus
	StatusMessage                                    string
	Duration                                         time.Duration
	Rows                                             uint64
	HasRows                                          bool
	Statistics                                       ckom.QueryStatistics
	ErrorType, ErrorKind, ExecutionState, StatusCode string
	Error                                            error
	Attributes                                       []Attribute
}

type Span interface {
	TraceContext() ckom.TraceContext
	Finish(SpanResult)
}

type Tracer interface {
	Start(context.Context, SpanStart) (context.Context, Span)
}

type LatencySample struct {
	Operation, Mode, Kind, Database, ServerAddress   string
	ServerPort                                       int
	Format                                           string
	Duration                                         time.Duration
	Rows                                             uint64
	HasRows                                          bool
	Statistics                                       ckom.QueryStatistics
	Status                                           SpanStatus
	ErrorType, ErrorKind, ExecutionState, StatusCode string
	Attributes                                       []Attribute
}

// Use the legacy nanosecond representation in both JSON packages, including
// durations in the nested query statistics.
type (
	spanStartJSON     SpanStart
	spanResultJSON    SpanResult
	latencySampleJSON LatencySample
)

// MarshalJSONTo encodes the span start with durations in nanoseconds.
func (s SpanStart) MarshalJSONTo(enc *jsontext.Encoder) error {
	return jsonv2.MarshalEncode(enc, spanStartJSON(s), json.FormatDurationAsNano(true))
}

// UnmarshalJSONFrom decodes the span start with durations in nanoseconds.
func (s *SpanStart) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return jsonv2.UnmarshalDecode(dec, (*spanStartJSON)(s), json.FormatDurationAsNano(true))
}

// MarshalJSONTo encodes the span result with durations in nanoseconds.
func (s SpanResult) MarshalJSONTo(enc *jsontext.Encoder) error {
	return jsonv2.MarshalEncode(enc, spanResultJSON(s), json.FormatDurationAsNano(true))
}

// UnmarshalJSONFrom decodes the span result with durations in nanoseconds.
func (s *SpanResult) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return jsonv2.UnmarshalDecode(dec, (*spanResultJSON)(s), json.FormatDurationAsNano(true))
}

// MarshalJSONTo encodes the latency sample with durations in nanoseconds.
func (s LatencySample) MarshalJSONTo(enc *jsontext.Encoder) error {
	return jsonv2.MarshalEncode(enc, latencySampleJSON(s), json.FormatDurationAsNano(true))
}

// UnmarshalJSONFrom decodes the latency sample with durations in nanoseconds.
func (s *LatencySample) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return jsonv2.UnmarshalDecode(dec, (*latencySampleJSON)(s), json.FormatDurationAsNano(true))
}

type Metrics interface {
	ObserveQuery(context.Context, LatencySample)
}

type Options struct {
	// Statement and error diagnostics also require the corresponding client opt-in.
	IncludeStatement        *bool
	IncludeRowCount         *bool
	IncludeErrorDiagnostics bool
	PropagateTraceContext   bool
	Attributes              []Attribute
	Metrics                 Metrics
	MaxDiagnosticBytes      int
}

type Option func(*Options)

func Bool(v bool) *bool { return new(v) }

func WithOptions(opts Options) Option { return func(o *Options) { *o = opts } }

func WithIncludeStatement(v bool) Option {
	return func(o *Options) { o.IncludeStatement = Bool(v) }
}

func WithIncludeRowCount(v bool) Option {
	return func(o *Options) { o.IncludeRowCount = Bool(v) }
}

func WithIncludeErrorDiagnostics(v bool) Option {
	return func(o *Options) { o.IncludeErrorDiagnostics = v }
}

func WithPropagateTraceContext(v bool) Option {
	return func(o *Options) { o.PropagateTraceContext = v }
}

func WithAttributes(attrs ...Attribute) Option {
	return func(o *Options) { o.Attributes = attrs }
}

func WithMetrics(metrics Metrics) Option { return func(o *Options) { o.Metrics = metrics } }

func WithMaxDiagnosticBytes(n int) Option {
	return func(o *Options) { o.MaxDiagnosticBytes = n }
}

// DiagnosticError contains the redacted diagnostic message and closed error type.
type DiagnosticError struct {
	Message string
	Type    string
}

func (e *DiagnosticError) Error() string { return e.Message }
