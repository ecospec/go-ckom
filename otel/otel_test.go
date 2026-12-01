package otel

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"maps"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	ckom "github.com/MunMunMiao/go-ckom"
)

type traceFunc func(context.Context, SpanStart) (context.Context, Span)

func (f traceFunc) Start(ctx context.Context, start SpanStart) (context.Context, Span) {
	return f(ctx, start)
}

type testSpan struct {
	trace func() ckom.TraceContext
	end   func(SpanResult)
}

func (s *testSpan) TraceContext() ckom.TraceContext { return s.trace() }
func (s *testSpan) Finish(end SpanResult)           { s.end(end) }

type metricsFunc func(context.Context, LatencySample)

func (f metricsFunc) ObserveQuery(ctx context.Context, sample LatencySample) { f(ctx, sample) }

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func attrMap(t *testing.T, attrs []Attribute) map[string]any {
	t.Helper()
	out := make(map[string]any)
	for _, attr := range attrs {
		if _, exists := out[attr.Key]; exists {
			t.Fatalf("duplicate attribute %q", attr.Key)
		}
		out[attr.Key] = attr.Value()
	}
	return out
}

func wantAttrs(t *testing.T, attrs []Attribute, want map[string]any) {
	t.Helper()
	if got := attrMap(t, attrs); !maps.Equal(got, want) {
		t.Fatalf("attributes\n got: %v\nwant: %v", got, want)
	}
}

func capture(start *SpanStart, result *SpanResult) Tracer {
	return traceFunc(func(_ context.Context, s SpanStart) (context.Context, Span) {
		*start = s
		return nil, &testSpan{end: func(r SpanResult) { *result = r }}
	})
}

func TestExportDurationsJSON(t *testing.T) {
	t.Parallel()
	type exports struct {
		Starts  []SpanStart
		Results []SpanResult
		Metrics []LatencySample
	}
	stats := ckom.QueryStatistics{Elapsed: 1700 * time.Microsecond}
	want := exports{
		Starts:  []SpanStart{{RequestTimeout: 2500 * time.Microsecond}},
		Results: []SpanResult{{Duration: 2200 * time.Microsecond, Statistics: stats}},
		Metrics: []LatencySample{{Duration: 2200 * time.Microsecond, Statistics: stats}},
	}
	legacy, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	current, err := jsonv2.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{legacy, current} {
		for _, field := range []string{`"RequestTimeout":2500000`, `"Duration":2200000`, `"Elapsed":1700000`} {
			if !strings.Contains(string(data), field) {
				t.Errorf("JSON %s is missing %s", data, field)
			}
		}
	}
	var decodedLegacy, decodedCurrent exports
	if err := json.Unmarshal(legacy, &decodedLegacy); err != nil {
		t.Fatal(err)
	}
	if err := jsonv2.Unmarshal(current, &decodedCurrent); err != nil {
		t.Fatal(err)
	}
	for _, got := range []exports{decodedLegacy, decodedCurrent} {
		equal(t, got.Starts[0].RequestTimeout, want.Starts[0].RequestTimeout)
		equal(t, got.Results[0].Duration, want.Results[0].Duration)
		equal(t, got.Results[0].Statistics, stats)
		equal(t, got.Metrics[0].Duration, want.Metrics[0].Duration)
		equal(t, got.Metrics[0].Statistics, stats)
	}
}

func TestStartAndFinishAttributes(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	event := ckom.QueryStart{
		Operation: " select ", Mode: "query", Kind: "http", Fingerprint: "SELECT ?",
		UnsafeStatement: "SELECT\n  42", ExecutionID: "exec", QueryID: "query", SessionID: "session",
		Database: "warehouse", Table: "events", ServerAddress: "db.example", ServerPort: 8123,
		Format: "JSON", RequestTimeout: 1500 * time.Microsecond, StartTime: now,
	}
	hash := ckom.StatementFingerprintHash(event.UnsafeStatement)
	var start SpanStart
	var end SpanResult
	var sample LatencySample
	custom := []Attribute{
		StringAttr("label", "original"), IntAttr("count", 3), Float64Attr("rate", 2.5), BoolAttr("flag", true),
		StringAttr("db.ignored", "bad"), StringAttr("", "bad"), Float64Attr("nan", math.NaN()),
		Float64Attr("inf", math.Inf(-1)), {Key: "invalid", Kind: 255}, Int64Attr("server.port", 999),
		StringAttr("ckom.execution_id", "fake"), StringAttr("ckom.statement.hash", "fake"),
		StringAttr("ckom.query_id", "fake"), StringAttr("ckom.session_id", "fake"),
		StringAttr("ckom.query.kind", "fake"), StringAttr("ckom.query.mode", "fake"),
		StringAttr("ckom.format", "fake"), Float64Attr("ckom.request_timeout_ms", 9),
		StringAttr("error.type", "fake"), StringAttr("ckom.error.kind", "fake"),
		StringAttr("ckom.execution_state", "fake"), Float64Attr("ckom.duration_ms", 9),
	}
	statement := true
	p := Plugin(capture(&start, &end), nil, WithOptions(Options{Attributes: custom, IncludeStatement: &statement}),
		WithMetrics(metricsFunc(func(got context.Context, s LatencySample) {
			equal(t, got, ctx)
			sample = s
		})))
	custom[0], statement = StringAttr("label", "mutated"), false
	scope := p.Start(ctx, event)
	stats := ckom.QueryStatistics{Elapsed: 3200 * time.Microsecond, Rows: 40, RowsRead: 50, BytesRead: 60, HasRowsBeforeLimit: true, RowsBeforeLimitAtLeast: 70}
	scope.Finish(ckom.QueryEnd{Duration: 2500 * time.Microsecond, HasRows: true, Rows: math.MaxUint64, Statistics: stats})
	equal(t, start.Name, "clickhouse QUERY")
	equal(t, start.Operation, "SELECT")
	equal(t, start.Fingerprint, event.Fingerprint)
	equal(t, start.FingerprintHash, hash)
	equal(t, start.StartTime, now)
	equal(t, start.Database, event.Database)
	equal(t, start.Table, event.Table)
	equal(t, start.Mode, event.Mode)
	equal(t, start.Kind, event.Kind)
	equal(t, start.ExecutionID, event.ExecutionID)
	equal(t, start.QueryID, event.QueryID)
	equal(t, start.SessionID, event.SessionID)
	equal(t, start.ServerAddress, event.ServerAddress)
	equal(t, start.ServerPort, event.ServerPort)
	equal(t, start.Format, event.Format)
	equal(t, start.RequestTimeout, event.RequestTimeout)
	common := map[string]any{
		"db.system": "clickhouse", "db.system.name": "clickhouse", "db.operation": "SELECT", "db.operation.name": "SELECT",
		"db.query.kind": "http", "db.query.mode": "query", "db.name": "warehouse", "db.namespace": "warehouse",
		"db.response.format": "JSON", "server.address": "db.example", "server.port": int64(8123),
		"label": "original", "count": int64(3), "rate": 2.5, "flag": true,
	}
	wantStart := maps.Clone(common)
	maps.Copy(wantStart, map[string]any{
		"db.query.summary": "SELECT events", "db.statement.hash": hash, "ckom.statement.hash": hash,
		"db.query.id": "query", "ckom.query_id": "query", "db.session.id": "session", "ckom.session_id": "session",
		"db.statement": "SELECT 42", "db.query.text": "SELECT 42", "db.table": "events", "db.collection.name": "events",
		"ckom.execution_id": "exec", "ckom.query.kind": "http", "ckom.query.mode": "query", "ckom.format": "JSON", "ckom.request_timeout_ms": 1.5,
	})
	wantAttrs(t, start.Attributes, wantStart)
	wantAttrs(t, end.Attributes, map[string]any{
		"db.query.duration_ms": 2.5, "ckom.duration_ms": 2.5, "db.response.row_count": int64(math.MaxInt64),
		"db.response.returned_rows": int64(math.MaxInt64), "ckom.server.elapsed_ms": 3.2, "ckom.read.rows": int64(50),
		"ckom.read.bytes": int64(60), "ckom.result.rows": int64(40), "ckom.rows_before_limit_at_least": int64(70),
	})
	equal(t, end.Duration, 2500*time.Microsecond)
	equal(t, end.Rows, uint64(math.MaxUint64))
	equal(t, end.HasRows, true)
	equal(t, end.Statistics, stats)
	equal(t, end.Status, StatusOK)
	wantAttrs(t, sample.Attributes, common)
	equal(t, sample.Status, end.Status)
	equal(t, sample.Duration, end.Duration)
	equal(t, sample.Rows, end.Rows)
	equal(t, sample.HasRows, true)
	equal(t, sample.Statistics, stats)
	equal(t, sample.Operation, "SELECT")
	equal(t, sample.Mode, "query")
	equal(t, sample.Kind, "http")
	equal(t, sample.Database, "warehouse")
	equal(t, sample.ServerAddress, "db.example")
	equal(t, sample.ServerPort, 8123)
	equal(t, sample.Format, "JSON")
}

func TestSpanNamesAndHash(t *testing.T) {
	for _, tc := range []struct{ operation, name, summary string }{
		{"", "clickhouse QUERY", ""}, {"query", "clickhouse QUERY", "QUERY"},
		{" alter ", "clickhouse ALTER", "ALTER"}, {"INSERT", "clickhouse INSERT", "INSERT"},
	} {
		t.Run(tc.name+" "+tc.operation, func(t *testing.T) {
			var start SpanStart
			var end SpanResult
			p := Plugin(capture(&start, &end))
			p.Start(t.Context(), ckom.QueryStart{Operation: tc.operation, Fingerprint: "ALTER TABLE x"}).Finish(ckom.QueryEnd{Duration: -time.Second})
			equal(t, start.Name, tc.name)
			equal(t, attrMap(t, start.Attributes)["db.query.summary"], any(tc.summary))
			equal(t, start.FingerprintHash, ckom.StatementFingerprintHash("ALTER TABLE x"))
			equal(t, end.Duration, time.Duration(0))
			wantAttrs(t, end.Attributes, map[string]any{"db.query.duration_ms": float64(0), "ckom.duration_ms": float64(0)})
			p.Start(t.Context(), ckom.QueryStart{FingerprintHash: "supplied", UnsafeStatement: "SELECT 2"})
			equal(t, start.FingerprintHash, "supplied")
			equal(t, attrMap(t, start.Attributes)["db.query.text"], any("SELECT 2"))
		})
	}
}

func TestAttributeValuesAndStatus(t *testing.T) {
	for _, tc := range []struct {
		attr Attribute
		want any
		ok   bool
	}{
		{StringAttr("x", ""), "", true}, {Int64Attr("x", -2), int64(-2), true},
		{Float64Attr("x", 1.5), 1.5, true}, {BoolAttr("x", false), false, true},
		{StringAttr("", ""), "", false}, {Float64Attr("x", math.NaN()), nil, false},
		{Attribute{Key: "x", Kind: 255}, nil, false},
	} {
		equal(t, tc.attr.Valid(), tc.ok)
		if tc.ok || tc.attr.Kind == 255 {
			equal(t, tc.attr.Value(), tc.want)
		}
	}
	for s, want := range map[SpanStatus]string{StatusUnset: "unset", StatusOK: "ok", StatusError: "error", 255: "unset"} {
		equal(t, s.String(), want)
	}
}

func TestRowCountPolicy(t *testing.T) {
	for _, mode := range []string{"query", "stream", "command", "insert"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				opt  Option
				want bool
			}{{nil, mode == "query"}, {WithIncludeRowCount(true), true}, {WithIncludeRowCount(false), false}} {
				var start SpanStart
				var end SpanResult
				p := Plugin(capture(&start, &end), tc.opt)
				p.Start(t.Context(), ckom.QueryStart{Mode: mode}).Finish(ckom.QueryEnd{HasRows: true})
				attrs := attrMap(t, end.Attributes)
				_, present := attrs["db.response.row_count"]
				equal(t, present, tc.want)
				if present {
					equal(t, attrs["db.response.returned_rows"], any(int64(0)))
				}
				p.Start(t.Context(), ckom.QueryStart{Mode: mode}).Finish(ckom.QueryEnd{Rows: 30})
				_, present = attrMap(t, end.Attributes)["db.response.row_count"]
				equal(t, present, false)
			}
		})
	}
}

type unreadableError struct{}

func (unreadableError) Error() string { panic("Error called") }

type countingError int

func (e *countingError) Error() string {
	*e++
	return "unredacted diagnostic"
}

type panickingClassifier struct{ unreadableError }

func (panickingClassifier) As(any) bool { panic("As called") }

func TestClosedErrorProjection(t *testing.T) {
	var start SpanStart
	var end SpanResult
	var sample LatencySample
	p := Plugin(capture(&start, &end), WithMetrics(metricsFunc(func(_ context.Context, s LatencySample) { sample = s })))
	check := func(event ckom.QueryEnd, typ, kind, state, status string) {
		t.Helper()
		event.Statistics.RowsRead = 91
		p.Start(t.Context(), ckom.QueryStart{}).Finish(event)
		equal(t, end.Status, StatusError)
		equal(t, end.ErrorType, typ)
		equal(t, end.ErrorKind, kind)
		equal(t, end.ExecutionState, state)
		equal(t, end.StatusCode, status)
		equal(t, end.StatusMessage, "")
		equal(t, end.Error, nil)
		want := map[string]any{"error.type": typ, "ckom.duration_ms": float64(0), "db.query.duration_ms": float64(0)}
		for k, v := range map[string]string{"ckom.error.kind": kind, "ckom.execution_state": state, "db.response.status_code": status} {
			if v != "" {
				want[k] = v
			}
		}
		wantAttrs(t, end.Attributes, want)
		metric := attrMap(t, sample.Attributes)
		delete(want, "ckom.duration_ms")
		delete(want, "db.query.duration_ms")
		for _, key := range []string{"db.system", "db.system.name", "db.operation", "db.operation.name", "db.query.kind", "db.query.mode"} {
			delete(metric, key)
		}
		if !maps.Equal(metric, want) {
			t.Fatalf("error metrics labels %v, want %v", metric, want)
		}
		equal(t, sample.ErrorType, typ)
		equal(t, sample.ErrorKind, kind)
		equal(t, sample.ExecutionState, state)
		equal(t, sample.StatusCode, status)
	}
	class := ckom.SafeErrorClassification{ErrorType: "raw", StatusCode: "raw", Kind: "request_failed", ExecutionState: "rejected"}
	foundCH := 0
	for code := -10; code <= 2000; code++ {
		got := ckom.ClassifyError(&ckom.Error{Kind: ckom.ErrorKindRequestFailed, ExecutionState: ckom.ExecutionStateRejected, ClickHouseCode: code, HTTPStatus: 404})
		if code == 0 || got.ClickHouseCode != code {
			continue
		}
		foundCH++
		class.ClickHouseCode, class.HTTPStatus = code, 404
		check(ckom.QueryEnd{Error: class, UnsafeErr: unreadableError{}}, got.ErrorType, "request_failed", "rejected", strconv.Itoa(code))
	}
	equal(t, foundCH, 646)
	foundHTTP := 0
	for status := 100; status <= 599; status++ {
		got := ckom.ClassifyError(&ckom.Error{Kind: ckom.ErrorKindRequestFailed, ExecutionState: ckom.ExecutionStateRejected, HTTPStatus: status})
		if got.HTTPStatus != status {
			continue
		}
		foundHTTP++
		class.ClickHouseCode, class.HTTPStatus = 0, status
		check(ckom.QueryEnd{Error: class}, "request_failed", "request_failed", "rejected", strconv.Itoa(status))
	}
	equal(t, foundHTTP, 64)
	for _, kind := range []ckom.ErrorKind{
		ckom.ErrorKindClientValidation, ckom.ErrorKindSession, ckom.ErrorKindInternal, ckom.ErrorKindDecode,
		ckom.ErrorKindRequestFailed, ckom.ErrorKindTimeout, ckom.ErrorKindAborted,
	} {
		for _, state := range []ckom.ExecutionState{ckom.ExecutionStateNotSent, ckom.ExecutionStateRejected, ckom.ExecutionStateUnknown} {
			check(ckom.QueryEnd{ErrorKind: kind, ExecutionState: state}, string(kind), string(kind), string(state), "")
		}
	}
	class.ClickHouseCode, class.HTTPStatus = 100000, 404
	check(ckom.QueryEnd{Error: class}, "request_failed", "request_failed", "rejected", "")
	class.ClickHouseCode, class.HTTPStatus = 0, 499
	class.Kind, class.ExecutionState = "secret-kind", "secret-state"
	check(ckom.QueryEnd{Error: class}, "_OTHER", "_OTHER", "_OTHER", "")
	check(ckom.QueryEnd{Error: ckom.SafeErrorClassification{ErrorType: "UNKNOWN_TABLE", StatusCode: "404"}}, "Error", "", "", "")
	check(ckom.QueryEnd{UnsafeErr: unreadableError{}}, "Error", "", "", "")
	check(ckom.QueryEnd{UnsafeErr: panickingClassifier{}}, "Error", "", "", "")
	check(ckom.QueryEnd{UnsafeErr: &ckom.Error{Kind: ckom.ErrorKindTimeout, ExecutionState: ckom.ExecutionStateUnknown, HTTPStatus: 504}},
		"timeout", "timeout", "unknown", "504")
}

func TestDiagnosticsRedactionAndBounds(t *testing.T) {
	var start SpanStart
	var end SpanResult
	const message = `clickhouse://alice:hide-url@server/ Authorization: Basic hide-basic
Authorization: Bearer hide-auth; Bearer hide-bearer; password="hide space"; 'passwd': 'hide-passwd'; pwd=hide-pwd; secret='hide\'quoted'; token=hide-token&api_key=hide-api; access_key=hide-access; X-ClickHouse-Key: hide-key` + "\x00"
	event := ckom.QueryEnd{UnsafeErr: errors.New(message)}
	var held *Options
	p := Plugin(capture(&start, &end), Option(func(o *Options) { held = o }), WithIncludeErrorDiagnostics(true))
	held.IncludeErrorDiagnostics = false
	p.Start(t.Context(), ckom.QueryStart{}).Finish(event)
	equal(t, strings.Contains(end.StatusMessage, "clickhouse://***@server/"), true)
	equal(t, strings.Contains(end.StatusMessage, "hide"), false)
	equal(t, strings.ContainsAny(end.StatusMessage, "\n\x00"), false)
	diag, ok := end.Error.(*DiagnosticError)
	equal(t, ok, true)
	equal(t, diag.Error(), end.StatusMessage)
	equal(t, diag.Type, "Error")

	for _, tc := range []struct {
		limit     int
		msg, want string
	}{
		{8, "雪雪雪雪", "雪..."}, {1, "abc", "."}, {2, "abc", ".."}, {3, "abc", "abc"},
		{0, strings.Repeat("a", 1025), strings.Repeat("a", 1021) + "..."},
		{10000, strings.Repeat("b", 4100), strings.Repeat("b", 4093) + "..."},
		{80, "ok\xff\x00\tend", "ok\uFFFD end"},
		{80, `password="hide unclosed`, "password=***"},
		{80, `password="hide unclosed\`, "password=***"},
		{80, `Authorization: Bearer "hide quoted"`, "Authorization: Bearer ***"},
		{80, "Bearer\u00a0hide", "Bearer ***"},
	} {
		p := Plugin(capture(&start, &end), WithIncludeErrorDiagnostics(true), WithMaxDiagnosticBytes(tc.limit))
		p.Start(t.Context(), ckom.QueryStart{}).Finish(ckom.QueryEnd{UnsafeErr: errors.New(tc.msg)})
		equal(t, end.StatusMessage, tc.want)
		equal(t, utf8.ValidString(end.StatusMessage), true)
	}
	p.Start(t.Context(), ckom.QueryStart{}).Finish(ckom.QueryEnd{UnsafeErr: unreadableError{}})
	equal(t, end.Error, nil)
	p.Start(t.Context(), ckom.QueryStart{}).Finish(ckom.QueryEnd{ErrorKind: ckom.ErrorKindTimeout})
	equal(t, end.Error, nil)

	var err countingError
	defaults := Plugin(capture(&start, &end), func(o *Options) { held = o })
	held.IncludeErrorDiagnostics = true
	defaults.Start(t.Context(), ckom.QueryStart{}).Finish(ckom.QueryEnd{UnsafeErr: &err})
	equal(t, err, countingError(0))
	equal(t, end.Error, nil)
	equal(t, end.StatusMessage, "")
}

func TestCallbackIsolationAndConcurrentFinish(t *testing.T) {
	crash := func() ckom.TraceContext { panic("trace") }
	var nilSpan *testSpan
	for _, tc := range []struct {
		name  string
		trace Tracer
	}{
		{"nil tracer", nil}, {"typed nil tracer", traceFunc(nil)},
		{"panic start", traceFunc(func(context.Context, SpanStart) (context.Context, Span) { panic("start") })},
		{"nil span", traceFunc(func(ctx context.Context, _ SpanStart) (context.Context, Span) { return ctx, nil })},
		{"typed nil span", traceFunc(func(ctx context.Context, _ SpanStart) (context.Context, Span) { return ctx, nilSpan })},
		{"panic trace and finish", traceFunc(func(ctx context.Context, _ SpanStart) (context.Context, Span) {
			return ctx, &testSpan{trace: crash, end: func(SpanResult) { panic("finish") }}
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			p := Plugin(tc.trace, WithPropagateTraceContext(true), WithMetrics(metricsFunc(func(context.Context, LatencySample) {
				calls++
				panic("metrics")
			})))
			scope := p.Start(t.Context(), ckom.QueryStart{})
			equal(t, scope.Trace.Valid(), false)
			var workers sync.WaitGroup
			for range 20 {
				workers.Go(func() { scope.Finish(ckom.QueryEnd{}) })
			}
			workers.Wait()
			equal(t, calls, 1)
		})
	}
	var calls int
	p := Plugin(traceFunc(func(ctx context.Context, _ SpanStart) (context.Context, Span) {
		return ctx, &testSpan{end: func(SpanResult) { calls++; panic("finish") }}
	}), WithMetrics(metricsFunc(nil)))
	scope := p.Start(t.Context(), ckom.QueryStart{})
	scope.Finish(ckom.QueryEnd{})
	scope.Finish(ckom.QueryEnd{})
	equal(t, calls, 1)
}
