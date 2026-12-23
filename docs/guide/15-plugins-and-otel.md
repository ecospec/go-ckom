# Plugins, `log/slog`, and OpenTelemetry

Layer 4 observability is strictly isolated from Layers 1–3 (core SQL builders never import `log/slog` or telemetry packages). `ckexec` provides a zero-overhead `QueryPlugin` lifecycle, W3C `TraceContext`, and standard-library `NewSlogPlugin`; the independent `contrib/otel` submodule implements `ckexec.QueryPlugin` directly on the OpenTelemetry Go SDK.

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

## W3C Trace Context propagation

`ckexec.TraceContext` carries `TraceID`, `SpanID`, `TraceFlags`, and `TraceState` across `ckexec`, `NewSlogPlugin`, `ckexec/native`, `ckexec/ckhttp`, and `contrib/otel`:

- Parse and format with `ckexec.ParseTraceparent(tp, ts...)` and `ckexec.FormatTraceparent(tc)`.
- Attach and read via `ckexec.ContextWithTrace(ctx, tc)` and `ckexec.TraceFromContext(ctx)`.
- Over HTTP(S), valid trace contexts propagate as `traceparent` and `tracestate` headers.
- Over Native TCP, valid trace contexts propagate inside `ClientInfo` using ClickHouse's reversed-byte-per-64-bit-word encoding.

```go id="ch15-slog-and-plugin" kind="program"
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/ecospec/go-ckom/ckexec"
)

type metricPlugin struct{ logger *slog.Logger }

func (m metricPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(fe ckexec.QueryFinishEvent) {
			m.logger.InfoContext(ctx, "clickhouse_metric",
				"op", ev.Operation,
				"duration_ms", fe.Duration.Milliseconds(),
				"error_type", fe.Error.ErrorType,
			)
		},
	}
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	plugins := []ckexec.QueryPlugin{
		ckexec.NewSlogPlugin(logger),
		metricPlugin{logger: logger},
	}
	ctx, obs := ckexec.Observe(context.Background(), plugins, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "native", Database: "default"}
	})
	_ = ctx
	obs.Finish(1, 8, true, ckexec.QueryStats{Rows: 1}, nil)
}
```

## OpenTelemetry Go SDK submodule (`contrib/otel`)

To emit OpenTelemetry spans and metrics directly via the official OpenTelemetry Go SDK (`go.opentelemetry.io/otel v1.47.0`), install the independent submodule:

```sh
go get github.com/ecospec/go-ckom/contrib/otel
```

| Constructor in `contrib/otel` | Behavior |
| --- | --- |
| `otel.NewPlugins(tracer, meter, opts...)` | Constructs both tracing and metrics `ckexec.QueryPlugin`s (omits metrics if `meter == nil`). |
| `otel.NewTracingPlugin(tracer, opts...)` | Emits OpenTelemetry client spans (`db.system.name=clickhouse`, `db.operation.name`, `db.namespace`, `db.query.summary`, `error.type`, etc.) and propagates sampled W3C trace context into `ctx` for wire propagation and `slog` correlation. |
| `otel.NewMetricsPlugin(meter, opts...)` | Records `db.client.operation.duration`, `ckom.client.operation.count`, `ckom.client.operation.rows`, `ckom.client.operation.bytes`, and `ckom.client.error.count`. |

Options: `WithAttributes`, `WithTracingAttributes`, `WithMetricsAttributes`, `WithIncludeStatement`, `WithIncludeErrorDiagnostics`, `WithPropagateTraceContext`, and `WithMaxDiagnosticBytes`.

## Offline testing without a server

Every `ckexec.QueryPlugin` can be tested directly against `ckexec.Observe` or a mock `ckexec.Executor` without starting ClickHouse.
