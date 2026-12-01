# Plugins and OpenTelemetry

Register query plugins to measure ClickHouse latency, log query outcomes, and pass trace context to the server. The root module provides structured logging, a dependency-free telemetry adapter, and a recording transport for offline tests. Applications that use the OpenTelemetry Go SDK can add the separate bridge module.

## Query plugin lifecycle

Set `Config.Plugins` when using `ckom.Open`, or pass `ckom.WithPlugins` to `ckom.OpenDSN`. A `QueryPlugin` implements `Start(context.Context, QueryStart) QueryScope`. `QueryStart` carries the operation, mode, protocol, structural SQL fingerprint and hash, identifiers, and request metadata. A `QueryScope` can supply context values for subsequent hooks, a trace for the outgoing request, and a `Finish func(QueryEnd)` callback.

Start hooks run in registration order. Finish hooks unwind in reverse order. Once an operation enters the hook lifecycle, each returned finish callback runs exactly once. Commands finish when the transport returns. Row queries finish when consumption ends or the rows close. A break from `Stream` closes the iterator's rows, and a failure after partial results still finishes the same observation with the terminal error. When using raw rows, close them on early exit and check `Err()` after iteration. [Scanning and streaming](10-scanning-and-streaming.md)

`QueryEnd` carries duration, the row count when available (`HasRows`), query statistics, and bounded error classification. Raw SQL and raw errors have separate opt-ins. Hook and logger panics are contained so the query result and the other hooks can complete (`REL-003`). With no plugins or logger configured, the query uses the direct path without observation allocation, fingerprinting, or hook dispatch. [Errors and security](18-errors-and-security.md)

## Structured logging with slog

`Logger` exposes `Enabled(context.Context, slog.Level) bool` and `LogAttrs(context.Context, slog.Level, string, ...slog.Attr)`. A standard `*slog.Logger` implements it. `NewSlogPlugin(logger, opts...)` logs starts and successful completions at debug level and failures at error level.

| Configuration | Effect |
| --- | --- |
| `WithSlogLevel(level)` | Sets the plugin's minimum level. The logger's own `Enabled` check still applies. |
| `WithSlogUnsafeStatement(true)` | Gives this explicit slog plugin raw SQL text. |
| `WithSlogUnsafeErrorDiagnostics(true)` | Gives this explicit slog plugin the original error for logging. |
| `Config.Logger` and `Config.LogLevel` | Install a built-in slog plugin ahead of `Config.Plugins`. Use `LogLevelValue(slog.LevelDebug)` to populate the level pointer or `WithLogLevel` with a DSN. This plugin takes its unsafe flags from `Config`. |

The query-plugins example logs a report's create, insert, query, and cleanup operations. [Query plugins example](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

## W3C trace context

Use `ParseTraceContext(traceparent, tracestate)` to validate incoming W3C fields and `WithTraceContext(ctx, trace)` to attach the result to a context. `TraceContextFromContext` retrieves a valid value. `Traceparent()` and `Tracestate()` serialize it, and `IsSampled()` reports the sampling flag.

The HTTP transport sends `traceparent` and `tracestate` headers. Native TCP puts the trace ID, span ID, state, and flags in `ClientInfo`. Use `WithExecTrace` for an explicit per-request value. A valid trace returned by the first plugin that supplies one fills an empty request trace. A trace already attached to the request takes precedence.

## Dependency-free telemetry

Use `github.com/MunMunMiao/go-ckom/otel` when you want to supply your own tracer or metrics recorder. `otel.Plugin(tracer, opts...)` returns a `ckom.QueryPlugin`.

| API | Role |
| --- | --- |
| `Tracer.Start(ctx, SpanStart)` | Opens a span and returns its context. `SpanStart` contains the span name, query metadata, and attributes. |
| `Span.TraceContext()` and `Span.Finish(SpanResult)` | Provide trace propagation and the final status, duration, rows, statistics, and classification. `SpanStatus` is `StatusUnset`, `StatusOK`, or `StatusError`. |
| `Metrics.ObserveQuery(ctx, LatencySample)` | Consumes latency and outcome data. Pass a nil tracer for metrics-only use. |
| `Attribute` | Create scalar attributes with `StringAttr`, `IntAttr`, `Int64Attr`, `Float64Attr`, or `BoolAttr`. |
| `DiagnosticError` | Holds the redacted diagnostic message and its closed error type when diagnostics are enabled. |

| Option | Effect |
| --- | --- |
| `WithAttributes(attrs...)` | Adds scalar attributes. Built-in database and terminal error fields are reserved. |
| `WithMetrics(metrics)` | Sets the latency observer. |
| `WithIncludeStatement(bool)` | Controls inclusion of SQL text supplied by the client. An unset option permits inclusion when the client supplies it. |
| `WithIncludeRowCount(bool)` | Controls row-count span attributes. Defaults to including them for query mode when a count is available. `SpanResult` and `LatencySample` still carry `Rows` and `HasRows`. |
| `WithIncludeErrorDiagnostics(bool)` | Enables redacted exception messages and is off by default. |
| `WithPropagateTraceContext(bool)` | Lets a valid sampled span supply the outgoing trace when the request has none. |
| `WithMaxDiagnosticBytes(n)` | Sets the diagnostic message limit. The default is 1,024 bytes, capped at 4,096 bytes. |
| `WithOptions(opts)` | Sets a complete `otel.Options` value at that point in the option list. |

Treat statements and error diagnostics as two-gate exports. To opt in explicitly, pair `Config.UnsafeIncludeStatement` with `WithIncludeStatement(true)`, or `Config.UnsafeIncludeErrorDiagnostics` with `WithIncludeErrorDiagnostics(true)`. The client flags control what reaches the plugin. Set `WithIncludeStatement(false)` to suppress statements even if the client supplies them. Tracing reports a bounded `DiagnosticError` after redaction. Raw statements can contain literals.

The following program logs a command and measures its completion offline.

```go id="ch15-slog-and-metrics" kind="program"
package main

import (
	"context"
	"log"
	"log/slog"
	"os"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/otel"
)

type metrics struct{ logger *slog.Logger }

func (m metrics) ObserveQuery(ctx context.Context, sample otel.LatencySample) {
	m.logger.InfoContext(ctx, "ClickHouse latency",
		"operation", sample.Operation, "duration", sample.Duration)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := ckom.Open(ckom.Config{
		Protocol:  ckom.ProtocolHTTP,
		Transport: ckom.NewRecordingTransport(nil),
		Plugins: []ckom.QueryPlugin{
			ckom.NewSlogPlugin(logger),
			otel.Plugin(nil, otel.WithMetrics(metrics{logger: logger})),
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	if err := client.Exec(context.Background(), "SELECT 1"); err != nil {
		log.Fatal(err)
	}
}
```

The tracing example starts child spans for a session report, forwards the sampled trace over HTTP, and prints finished spans and latency samples. [OTel tracing example](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

## OpenTelemetry Go SDK bridge

Install `github.com/MunMunMiao/go-ckom/contrib/otel` in the application module when using SDK providers. The bridge has its own `go.mod`.

```sh
go get github.com/MunMunMiao/go-ckom/contrib/otel
```

| Constructor | Role |
| --- | --- |
| `NewPlugin(tracer, meter, opts...)` | Returns a query plugin backed by an OTel tracer and, when supplied, a meter. A nil tracer uses the global tracer provider. |
| `NewTracingPlugin(tracer, opts...)` | Creates the tracing-only plugin. |
| `NewTracer(tracer)` | Adapts an SDK tracer to the root `otel.Tracer` interface. |
| `NewMetrics(meter)` | Adapts a meter to `otel.Metrics`. Records `db.client.operation.duration` in seconds and increments the `ckom.client.operation.count` and `ckom.client.operation.rows` counters when applicable. |

The bridge provides `WithIncludeStatement`, `WithIncludeRowCount`, `WithIncludeErrorDiagnostics`, `WithPropagateTraceContext`, and `WithMaxDiagnosticBytes`. Its `WithAttributes` accepts scalar OpenTelemetry `attribute.KeyValue` values. Pass the resulting plugin to the client and call it with the application's span context. The same client gates apply to SQL text and error diagnostics. [OTel tracing example](../../../examples/otel-tracing/README.md)

## Record requests offline

`ckom.NewRecordingTransport(inner)` captures normalized transport requests and optionally forwards them to `inner`. Pass nil for a no-server command test or wrap a scripted transport to supply deterministic query rows and errors. `Requests()` returns snapshots as `[]ckom.RecordedRequest`, each embedding `TransportRequest`. Assert on SQL, parameters, settings, and format. Captures contain request data, so use fixture values. [Examples guide](19-examples-guide.md#capture-sql-offline)
