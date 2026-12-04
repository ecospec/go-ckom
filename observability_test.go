package ckom

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

const runtimeTraceparent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"

type runtimePlugin func(context.Context, QueryStart) QueryScope

func (p runtimePlugin) Start(ctx context.Context, start QueryStart) QueryScope { return p(ctx, start) }

type panickingObserverValues struct{ context.Context }

func (panickingObserverValues) Value(any) any { panic("observer context value") }

func TestObserverContextFallsBackAfterValuePanic(t *testing.T) {
	key := struct{}{}
	ctx := context.WithValue(t.Context(), key, "caller value")
	var calls int
	c := runtimeClient(t, Config{
		Transport: runtimeTransportFunc(func(ctx context.Context, _ TransportRequest) (TransportResponse, error) {
			calls++
			runtimeWant(t, ctx.Value(key), any("caller value"))
			child, cancel := context.WithCancel(ctx)
			defer cancel()
			runtimeWant(t, child.Value(key), any("caller value"))
			return TransportResponse{}, nil
		}),
		Plugins: []QueryPlugin{runtimePlugin(func(ctx context.Context, _ QueryStart) QueryScope {
			return QueryScope{Context: panickingObserverValues{ctx}}
		})},
	})
	runtimeMust(t, c.Exec(ctx, "SELECT 1"))
	runtimeWant(t, calls, 1)
	trace, ok := TraceContextFromContext(nil)
	runtimeWant(t, trace, TraceContext{})
	runtimeWant(t, ok, false)
}

func TestStatementHelpers(t *testing.T) {
	const sql = " \t/* lead */\nSELECT  'one',\t42 FROM t -- tail\n "
	runtimeWant(t, CompactStatement(sql), "/* lead */ SELECT 'one', 42 FROM t -- tail")
	runtimeWant(t, CompactStatement(" \t\n"), "")
	runtimeWant(t, CompactStatement(""), "")
	runtimeWant(t, StatementFingerprintHash(sql), "7cc527db")
	runtimeWant(t, StatementFingerprintHash("SELECT 'two', 99 FROM t"), "7cc527db")
	runtimeWant(t, StatementFingerprintHash(" -- comment only\n"), "811c9dc5")
	runtimeWant(t, StatementFingerprintHash(""), "811c9dc5")
}

func TestRuntimeTrace(t *testing.T) {
	for _, parent := range []string{runtimeTraceparent, "01" + runtimeTraceparent[2:] + "-future"} {
		trace, err := ParseTraceContext(parent, "vendor=value, 7tenant@system=a b")
		runtimeMust(t, err)
		runtimeWant(t, trace.Valid(), true)
		runtimeWant(t, trace.IsSampled(), true)
		runtimeWant(t, trace.Traceparent(), parent)
		runtimeWant(t, trace.Tracestate(), "vendor=value, 7tenant@system=a b")
		from, ok := TraceContextFromContext(WithTraceContext(t.Context(), trace))
		runtimeWant(t, from, trace)
		runtimeWant(t, ok, true)
	}
	for _, parent := range []string{"", "zz" + runtimeTraceparent[2:], "ff" + runtimeTraceparent[2:], runtimeTraceparent + "-x", "01" + runtimeTraceparent[2:] + "-", runtimeTraceparent[:54], strings.ToUpper(runtimeTraceparent), "00-" + strings.Repeat("0", 32) + runtimeTraceparent[35:], runtimeTraceparent[:36] + strings.Repeat("0", 16) + "-01"} {
		_, err := ParseTraceContext(parent, "")
		requireKind(t, err, ErrorKindClientValidation)
	}
	for _, state := range []string{"A=b", "a=", "a=b=c", "a=x\tq", "a=b,a=c", "a=b,", "7key=val", "a@7s=x", "a@a@a=x", "a=" + strings.Repeat("x", 257), "a=" + strings.Repeat("x", 513)} {
		_, err := ParseTraceContext(runtimeTraceparent, state)
		requireKind(t, err, ErrorKindClientValidation)
	}
	zero := TraceContext{}
	runtimeWant(t, zero.Traceparent(), "")
	runtimeWant(t, zero.Tracestate(), "")
	runtimeWant(t, zero.IsSampled(), false)
	_, ok := TraceContextFromContext(t.Context())
	runtimeWant(t, ok, false)
}

func TestRuntimeObserverOrderAndPrivacy(t *testing.T) {
	var events []string
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	trace, err := ParseTraceContext(runtimeTraceparent, "a=b")
	runtimeMust(t, err)
	secret := errors.New("private server diagnostic")
	first := runtimePlugin(func(ctx context.Context, start QueryStart) QueryScope {
		events = append(events, "start1")
		runtimeWant(t, start.QueryID, "public_id")
		runtimeWant(t, start.UnsafeStatement, "")
		runtimeWant(t, start.ServerAddress, "localhost")
		runtimeWant(t, start.FingerprintHash, StatementFingerprintHash("/* ignored */ SELECT 42"))
		if start.ExecutionID == "" || start.FingerprintHash == "" || strings.Contains(start.Fingerprint, "hidden") {
			t.Fatal(start)
		}
		return QueryScope{Context: WithTraceContext(ctx, trace), Trace: trace, Finish: func(end QueryEnd) {
			events = append(events, "end1")
			runtimeWant(t, end.UnsafeErr, nil)
			runtimeWant(t, end.ErrorKind, ErrorKindRequestFailed)
			runtimeWant(t, end.ExecutionState, ExecutionStateUnknown)
			runtimeWant(t, end.Error.ErrorType, "request_failed")
		}}
	})
	second := runtimePlugin(func(ctx context.Context, _ QueryStart) QueryScope {
		events = append(events, "start2")
		got, ok := TraceContextFromContext(ctx)
		runtimeWant(t, ok, true)
		runtimeWant(t, got, trace)
		return QueryScope{Finish: func(QueryEnd) { events = append(events, "end2"); panic("isolated terminal hook") }}
	})
	crashing := runtimePlugin(func(context.Context, QueryStart) QueryScope {
		events = append(events, "panic")
		panic("isolated start hook")
	})
	tr := runtimeTransportFunc(func(_ context.Context, req TransportRequest) (TransportResponse, error) {
		events = append(events, "wire")
		runtimeWant(t, req.Trace, trace)
		return TransportResponse{}, secret
	})
	c := runtimeClient(t, Config{Logger: logger, Plugins: []QueryPlugin{first, crashing, second}, Transport: tr})
	err = c.Exec(t.Context(), "SELECT 'hidden'", WithQueryID("public_id"))
	runtimeWant(t, errors.Is(err, secret), true)
	if !reflect.DeepEqual(events, []string{"start1", "panic", "start2", "wire", "end2", "end1"}) {
		t.Fatal(events)
	}
	if logs := output.String(); strings.Contains(logs, "hidden") || strings.Contains(logs, secret.Error()) || !strings.Contains(logs, "ERROR") || !strings.Contains(logs, "DEBUG") {
		t.Fatal(logs)
	}
}

func TestRuntimeObserverOptInAndDisabled(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	errSecret := newError(ErrorKindRequestFailed, ExecutionStateRejected, "secret failure", nil)
	tr := runtimeTransportFunc(func(context.Context, TransportRequest) (TransportResponse, error) {
		return TransportResponse{}, errSecret
	})
	p := NewSlogPlugin(logger, nil, WithSlogLevel(slog.LevelError), WithSlogUnsafeStatement(true), WithSlogUnsafeErrorDiagnostics(true))
	c := runtimeClient(t, Config{Transport: tr, Plugins: []QueryPlugin{p}})
	_ = c.Exec(t.Context(), "SELECT 'secret text'")
	if text := logs.String(); !strings.Contains(text, "secret failure") || strings.Contains(text, "started") {
		t.Fatal(text)
	}
	logs.Reset()
	c = runtimeClient(t, Config{Transport: tr, Logger: logger, LogLevel: LogLevelValue(slog.LevelDebug), UnsafeIncludeStatement: true, UnsafeIncludeErrorDiagnostics: true})
	_ = c.Exec(t.Context(), "SELECT 'secret text'")
	if text := logs.String(); !strings.Contains(text, "secret failure") || !strings.Contains(text, "secret text") {
		t.Fatal(text)
	}
	noLogger := NewSlogPlugin(nil)
	scope := noLogger.Start(t.Context(), QueryStart{})
	scope.Finish(QueryEnd{})

	rec1, rec2 := NewRecordingTransport(nil), NewRecordingTransport(nil)
	quiet := runtimeClient(t, Config{Transport: rec1})
	with := runtimeClient(t, Config{Transport: rec2, Plugins: []QueryPlugin{runtimePlugin(func(context.Context, QueryStart) QueryScope { return QueryScope{} })}})
	runtimeMust(t, quiet.Exec(t.Context(), "SELECT 1", WithQueryID("same")))
	runtimeMust(t, with.Exec(t.Context(), "SELECT 1", WithQueryID("same")))
	if !reflect.DeepEqual(rec1.Requests(), rec2.Requests()) {
		t.Fatal("observers changed the request")
	}
}
