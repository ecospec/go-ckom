package otel

import (
	"cmp"
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type plugin struct {
	tracer Tracer
	opts   Options
}

// Plugin creates a query observer and snapshots its options.
func Plugin(tracer Tracer, opts ...Option) ckom.QueryPlugin {
	var config Options
	for _, opt := range opts {
		if opt != nil {
			opt(&config)
		}
	}
	config.Attributes = slices.DeleteFunc(slices.Clone(config.Attributes), func(a Attribute) bool {
		return !a.Valid() || strings.HasPrefix(a.Key, "db.") || terminalKey(a.Key)
	})
	if config.IncludeStatement != nil {
		config.IncludeStatement = Bool(*config.IncludeStatement)
	}
	if config.IncludeRowCount != nil {
		config.IncludeRowCount = Bool(*config.IncludeRowCount)
	}
	if config.MaxDiagnosticBytes <= 0 {
		config.MaxDiagnosticBytes = 1024
	}
	config.MaxDiagnosticBytes = min(config.MaxDiagnosticBytes, 4096)
	if isNil(tracer) {
		tracer = nil
	}
	if isNil(config.Metrics) {
		config.Metrics = nil
	}
	return &plugin{tracer: tracer, opts: config}
}

func isNil(v any) bool {
	switch value := reflect.ValueOf(v); value.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return value.IsZero()
	default:
		return false
	}
}

func isolate(f func()) {
	defer func() { _ = recover() }()
	f()
}

func (p *plugin) Start(ctx context.Context, event ckom.QueryStart) ckom.QueryScope {
	event.Operation = strings.ToUpper(strings.TrimSpace(event.Operation))
	common := commonAttributes(event)
	var scope ckom.QueryScope
	var span Span
	if p.tracer != nil {
		attrs, hash := spanAttributes(event, p.opts.IncludeStatement == nil || *p.opts.IncludeStatement, common)
		isolate(func() {
			scope.Context, span = p.tracer.Start(ctx, SpanStart{
				Name: spanName(event.Operation), Operation: event.Operation, Mode: event.Mode, Kind: event.Kind,
				Fingerprint: event.Fingerprint, FingerprintHash: hash, ExecutionID: event.ExecutionID,
				QueryID: event.QueryID, SessionID: event.SessionID, Database: event.Database, Table: event.Table,
				ServerAddress: event.ServerAddress, ServerPort: event.ServerPort, Format: event.Format,
				RequestTimeout: event.RequestTimeout, StartTime: event.StartTime,
				Attributes: mergeAttributes(p.opts.Attributes, attrs),
			})
		})
	}
	if isNil(span) {
		span = nil
	}
	if p.opts.PropagateTraceContext && span != nil {
		isolate(func() {
			if tc := span.TraceContext(); tc.Valid() && tc.IsSampled() {
				scope.Trace = tc
				scope.Context = ckom.WithTraceContext(cmp.Or(scope.Context, ctx), tc)
			}
		})
	}
	observeCtx := cmp.Or(scope.Context, ctx)
	var once sync.Once
	scope.Finish = func(end ckom.QueryEnd) {
		once.Do(func() {
			result, failure := p.result(event.Mode, end)
			if span != nil {
				isolate(func() { span.Finish(result) })
			}
			if p.opts.Metrics != nil {
				labels := mergeAttributes(p.opts.Attributes, common)
				labels = slices.DeleteFunc(labels, func(a Attribute) bool { return spanOnly(a.Key) })
				labels = append(labels, failure.attributes()...)
				isolate(func() {
					p.opts.Metrics.ObserveQuery(observeCtx, LatencySample{
						Operation: event.Operation, Mode: event.Mode, Kind: event.Kind, Database: event.Database,
						ServerAddress: event.ServerAddress, ServerPort: event.ServerPort, Format: event.Format,
						Duration: result.Duration, Rows: result.Rows, HasRows: result.HasRows, Statistics: result.Statistics,
						Status: result.Status, ErrorType: result.ErrorType, ErrorKind: result.ErrorKind,
						ExecutionState: result.ExecutionState, StatusCode: result.StatusCode, Attributes: labels,
					})
				})
			}
		})
	}
	return scope
}

func spanName(operation string) string {
	switch operation {
	case "", "SELECT", "QUERY":
		return "clickhouse QUERY"
	default:
		return "clickhouse " + operation
	}
}

func commonAttributes(s ckom.QueryStart) []Attribute {
	out := []Attribute{
		StringAttr("db.system", "clickhouse"), StringAttr("db.system.name", "clickhouse"),
		StringAttr("db.operation", s.Operation), StringAttr("db.operation.name", s.Operation),
		StringAttr("db.query.kind", s.Kind), StringAttr("db.query.mode", s.Mode),
	}
	out = appendStrings(out, s.Database, "db.name", "db.namespace")
	out = appendStrings(out, s.Format, "db.response.format")
	out = appendStrings(out, s.ServerAddress, "server.address")
	if s.ServerPort > 0 {
		out = append(out, IntAttr("server.port", s.ServerPort))
	}
	return out
}

func spanAttributes(s ckom.QueryStart, includeStatement bool, common []Attribute) ([]Attribute, string) {
	hash := s.FingerprintHash
	if sql := cmp.Or(s.UnsafeStatement, s.Fingerprint); hash == "" && sql != "" {
		hash = sqllex.StructuralFingerprintHash(sql)
	}
	summary := s.Operation
	if s.Table != "" {
		summary += " " + s.Table
	}
	attrs := append(slices.Clone(common),
		StringAttr("db.query.summary", summary), StringAttr("db.statement.hash", hash),
		StringAttr("ckom.execution_id", s.ExecutionID), StringAttr("ckom.query.kind", s.Kind),
		StringAttr("ckom.query.mode", s.Mode), StringAttr("ckom.statement.hash", hash),
	)
	attrs = appendStrings(attrs, s.QueryID, "db.query.id", "ckom.query_id")
	attrs = appendStrings(attrs, s.SessionID, "db.session.id", "ckom.session_id")
	attrs = appendStrings(attrs, s.Table, "db.table", "db.collection.name")
	attrs = appendStrings(attrs, s.Format, "ckom.format")
	if s.RequestTimeout > 0 {
		attrs = append(attrs, Float64Attr("ckom.request_timeout_ms", milliseconds(s.RequestTimeout)))
	}
	if includeStatement && s.UnsafeStatement != "" {
		statement := sqllex.CompactStatement(s.UnsafeStatement)
		attrs = append(attrs, StringAttr("db.statement", statement), StringAttr("db.query.text", statement))
	}
	return attrs, hash
}

func appendStrings(attrs []Attribute, value string, keys ...string) []Attribute {
	if value != "" {
		for _, key := range keys {
			attrs = append(attrs, StringAttr(key, value))
		}
	}
	return attrs
}

func mergeAttributes(custom, builtIn []Attribute) []Attribute {
	out := make([]Attribute, 0, len(custom)+len(builtIn))
	index := make(map[string]int, cap(out))
	for _, attrs := range [][]Attribute{custom, builtIn} {
		for _, a := range attrs {
			if i, ok := index[a.Key]; ok {
				out[i] = a
			} else {
				index[a.Key] = len(out)
				out = append(out, a)
			}
		}
	}
	return out
}

func terminalKey(key string) bool {
	switch key {
	case "error.type", "ckom.error.kind", "ckom.execution_state", "ckom.duration_ms",
		"ckom.server.elapsed_ms", "ckom.read.rows", "ckom.read.bytes", "ckom.result.rows", "ckom.rows_before_limit_at_least":
		return true
	}
	return false
}

func spanOnly(key string) bool {
	switch key {
	case "ckom.execution_id", "ckom.query_id", "ckom.session_id", "ckom.statement.hash",
		"ckom.query.kind", "ckom.query.mode", "ckom.format", "ckom.request_timeout_ms":
		return true
	}
	return false
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func attrCount(value uint64) int64 { return int64(min(value, math.MaxInt64)) }

func (p *plugin) result(mode string, end ckom.QueryEnd) (SpanResult, failure) {
	duration := max(end.Duration, 0)
	r := SpanResult{
		Status: StatusOK, Duration: duration, Rows: end.Rows, HasRows: end.HasRows, Statistics: end.Statistics,
		Attributes: []Attribute{
			Float64Attr("db.query.duration_ms", milliseconds(duration)), Float64Attr("ckom.duration_ms", milliseconds(duration)),
		},
	}
	includeRows := mode == "query"
	if p.opts.IncludeRowCount != nil {
		includeRows = *p.opts.IncludeRowCount
	}
	if includeRows && end.HasRows {
		rows := attrCount(end.Rows)
		r.Attributes = append(r.Attributes, Int64Attr("db.response.row_count", rows), Int64Attr("db.response.returned_rows", rows))
	}
	if end.Error == (ckom.SafeErrorClassification{}) && end.ErrorKind == "" && end.ExecutionState == "" && end.UnsafeErr == nil {
		r.Attributes = appendStats(r.Attributes, end.Statistics)
		return r, failure{}
	}

	safe := classify(end)
	r.Status = StatusError
	r.ErrorType, r.ErrorKind, r.ExecutionState, r.StatusCode = safe.ErrorType, safe.Kind, safe.ExecutionState, safe.StatusCode
	r.Attributes = append(r.Attributes, safe.attributes()...)
	if p.opts.IncludeErrorDiagnostics && end.UnsafeErr != nil {
		isolate(func() {
			r.StatusMessage = redactDiagnostic(end.UnsafeErr.Error(), p.opts.MaxDiagnosticBytes)
			r.Error = &DiagnosticError{Message: r.StatusMessage, Type: r.ErrorType}
		})
	}
	return r, safe
}

func appendStats(attrs []Attribute, stats ckom.QueryStatistics) []Attribute {
	if stats.Elapsed > 0 {
		attrs = append(attrs, Float64Attr("ckom.server.elapsed_ms", milliseconds(stats.Elapsed)))
	}
	if stats.RowsRead > 0 {
		attrs = append(attrs, Int64Attr("ckom.read.rows", attrCount(stats.RowsRead)))
	}
	if stats.BytesRead > 0 {
		attrs = append(attrs, Int64Attr("ckom.read.bytes", attrCount(stats.BytesRead)))
	}
	if stats.Rows > 0 {
		attrs = append(attrs, Int64Attr("ckom.result.rows", attrCount(stats.Rows)))
	}
	if stats.HasRowsBeforeLimit {
		attrs = append(attrs, Int64Attr("ckom.rows_before_limit_at_least", attrCount(stats.RowsBeforeLimitAtLeast)))
	}
	return attrs
}
