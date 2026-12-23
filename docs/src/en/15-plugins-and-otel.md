# Plugins, `log/slog`, and OpenTelemetry

Layer 4 observability is strictly isolated from Layers 1–3 (core SQL builders never import `log/slog` or telemetry packages). `ckexec` provides a zero-overhead `QueryPlugin` lifecycle and standard-library `NewSlogPlugin`; `ckexec/ckotel` provides zero-dependency W3C Trace Context and OpenTelemetry Database Semantic Conventions contracts; and the independent `contrib/otel` submodule bridges them to the OpenTelemetry Go SDK.

## Zero-overhead `QueryPlugin` lifecycle

Register plugins via `native.Config.Plugins` / `native.WithPlugins` or `ckhttp.Config.Plugins` / `ckhttp.WithPlugins` (and `contrib/{clickhousev2,chgo}` `WithPlugins`).

A `ckexec.QueryPlugin` implements `Start(ctx context.Context, event ckexec.QueryStartEvent) ckexec.QueryScope`:

- `Start` hooks run in registration order; `Finish(ckexec.QueryFinishEvent)` callbacks run in **reverse registration order** exactly once per operation — including early `StreamMapped` breaks, `DynamicCursor.Close()`, and mid-stream failures after prefix rows.
- Hook and logger panics are isolated so query results and remaining finish callbacks still complete (`REL-003`).
- **Zero-allocation fast path**: When no logger or plugins are configured, `ckexec.Observe` returns immediately without constructing `QueryStartEvent`, computing SQL fingerprints, or dispatching hooks.

## Structured logging with `log/slog`

`ckexec.NewSlogPlugin(logger *slog.Logger, opts ...ckexec.SlogOption)` records ClickHouse operations using only Go's standard library `log/slog`:

- **Safe by default**: Emits low-cardinality fields only (`op`, `transport`, `query_id`, `duration_ms`, `rows`, `bytes`, `execution_state`, `error_kind`, `ch_code`, plus `trace_id` and `span_id` whenever a valid W3C `TraceContext` is present in `ctx`). Raw SQL, parameter values, credentials, and response bodies are **never** logged by default.
- **Options**:
  - `ckexec.WithSlogLevel(level)` — sets the minimum slog level.
  - `ckexec.WithSlogUnsafeStatement(true)` — explicit opt-in to log bounded, redacted SQL statements (`RedactDiagnostic`).
  - `ckexec.WithSlogUnsafeErrorDiagnostics(true)` — explicit opt-in to log bounded, redacted raw errors.
  - `ckexec.WithSlogMaxDiagnosticBytes(n)` — caps redacted diagnostic text (default `1024`, max `4096`).

Passing `native.WithLogger(l)` or `ckhttp.WithLogger(l)` installs `ckexec.NewSlogPlugin(l)` automatically.

The `query-plugins` example composes a custom lifecycle hook, `ckexec.NewSlogPlugin`, and `ckotel.NewMetricsPlugin`. [Query plugins example](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

## W3C Trace Context propagation

`ckexec.TraceContext` (aliased as `ckotel.TraceContext`) carries `TraceID`, `SpanID`, `TraceFlags`, and `TraceState` across `ckexec`, `ckotel`, `NewSlogPlugin`, `ckexec/native`, and `ckexec/ckhttp`:

- Parse and format with `ckotel.ParseTraceparent(tp, ts...)` and `ckotel.FormatTraceparent(tc)`.
- Attach and read via `ckotel.ContextWithTrace(ctx, tc)` and `ckotel.TraceFromContext(ctx)`.
- Over HTTP(S), valid trace contexts propagate as `traceparent` and `tracestate` headers.
- Over Native TCP, valid trace contexts propagate inside `ClientInfo` using ClickHouse's reversed-byte-per-64-bit-word encoding.

## Dependency-free OpenTelemetry contracts (`ckexec/ckotel`)

`github.com/ecospec/go-ckom/ckexec/ckotel` implements OpenTelemetry Database Semantic Conventions (`db.system.name=clickhouse`, `db.operation.name`, `db.namespace`, `db.query.summary`, `db.response.status_code`, `db.response.returned_rows`, `network.peer.address`, `network.peer.port`, `error.type`) with zero external dependencies:

| API in `ckexec/ckotel` | Role |
| --- | --- |
| `NewTracingPlugin(tracer, opts...)` | Creates client spans via `ckotel.Tracer` (`Start(ctx, SpanStart) -> (ctx, Span)`) and injects `span.TraceContext()` into `ctx` for wire and `slog` correlation (`WithPropagateTraceContext(true)` by default). |
| `NewMetricsPlugin(rec, opts...)` | Records low-cardinality `ckotel.MetricObservation` samples via `ckotel.MetricsRecorder` (never raw SQL or IDs). |
| `Attribute` constructors | `StringAttr`, `IntAttr`, `Int64Attr`, `Float64Attr`, `BoolAttr`. |
| Tracing & metrics options | `WithTracingAttributes`, `WithMetricsAttributes`, `WithIncludeStatement`, `WithIncludeErrorDiagnostics`, `WithPropagateTraceContext`, `WithMaxDiagnosticBytes`. |

```go id="ch15-slog-and-ckotel" kind="program"
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
)

type logMetrics struct{ logger *slog.Logger }

func (m logMetrics) RecordQuery(ctx context.Context, obs ckotel.MetricObservation) {
	m.logger.InfoContext(ctx, "clickhouse_metric",
		"op", obs.Operation,
		"duration_ms", obs.Duration.Milliseconds(),
		"status", obs.Status.String(),
	)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	plugins := []ckexec.QueryPlugin{
		ckexec.NewSlogPlugin(logger),
		ckotel.NewMetricsPlugin(logMetrics{logger: logger}),
	}
	ctx, obs := ckexec.Observe(context.Background(), plugins, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "native", Database: "default"}
	})
	_ = ctx
	obs.Finish(1, 8, true, ckexec.QueryStats{Rows: 1}, nil)
}
```

The `otel-tracing` example runs a temporary-table session with `ckotel.NewTracingPlugin`, `ckotel.NewMetricsPlugin`, and `ckexec.NewSlogPlugin`, verifying W3C `traceparent` headers and matching `trace_id`/`span_id` log attributes. [OTel tracing example](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

## OpenTelemetry Go SDK submodule (`contrib/otel`)

To bridge `ckexec/ckotel` directly to the official OpenTelemetry Go SDK (`go.opentelemetry.io/otel v1.47.0`), install the independent submodule:

```sh
go get github.com/ecospec/go-ckom/contrib/otel
```

| Constructor in `contrib/otel` | Behavior |
| --- | --- |
| `otel.NewPlugins(tracer, meter, opts...)` | Constructs both tracing and metrics `ckexec.QueryPlugin`s (omits metrics if `meter == nil`). |
| `otel.NewTracingPlugin(tracer, opts...)` | Emits OpenTelemetry spans (uses global `otel.GetTracerProvider()` if `tracer == nil`) and propagates W3C trace context into `ctx` for Native/HTTP wire propagation and `slog` correlation. |
| `otel.NewMetricsPlugin(meter, opts...)` | Records `db.client.operation.duration`, `ckom.client.operation.count`, `ckom.client.operation.rows`, `ckom.client.operation.bytes`, and `ckom.client.error.count`. |
| `otel.NewTracer(tracer)` / `otel.NewMetrics(meter)` | Low-level adapters implementing `ckotel.Tracer` and `ckotel.MetricsRecorder`. |

Options mirror `ckotel`: `WithAttributes`, `WithTracingAttributes`, `WithMetricsAttributes`, `WithIncludeStatement`, `WithIncludeErrorDiagnostics`, `WithPropagateTraceContext`, and `WithMaxDiagnosticBytes`.

## Offline testing without a server

Because `ckexec.Executor`, `ckexec.BatchExecutor`, `ckexec.ColumnBlock`, and `ckexec.BlockStream` are open interfaces (with ready-to-use `ckexec.MemBlock`, `ckexec.MemColumn`, and `ckexec.NewStringColumn`), tests can implement a lightweight in-memory executor or wrap a local `httptest.Server` to inspect `query.CompiledPlan` statements, parameters, settings, and plugin observations without ClickHouse. [Examples guide](19-examples-guide.md#capture-sql-offline)
