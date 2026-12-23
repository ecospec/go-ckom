# OpenTelemetry tracing and structured logging

`ckexec.RunInSession` creates a temporary Memory table `readings(probe_id String, signal Float64)` defined with `schema.DefineTemporary`, inserts three readings, and queries `avg(signal)` by probe. The report gives alpha 2 and beta 4.

The zero-dependency `github.com/ecospec/go-ckom/ckexec/ckotel` package adapts query events to the example's in-memory `ckotel.Tracer`, `ckotel.Span`, and `ckotel.MetricsRecorder`, composed alongside `ckexec.NewSlogPlugin` (stdlib `log/slog`). The tracer parses a sample parent with `ckotel.ParseTraceparent` and creates four child spans (`clickhouse CREATE`, `clickhouse INSERT`, `clickhouse SELECT`, and `clickhouse DROP`). With `ckotel.WithPropagateTraceContext(true)`, the HTTP driver sends each sampled child's W3C `traceparent` header and enriches `slog` records with matching `trace_id` and `span_id`. `ckotel.WithIncludeStatement(false)` omits raw SQL text from both span attributes and structured logs.

An application can use the separate `github.com/ecospec/go-ckom/contrib/otel` module to bridge to the OpenTelemetry Go SDK.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server. The JSON capture includes SQL, HTTP parameter values, settings, and format.

```sh
go test -count=1 -race ./examples/otel-tracing
go run ./examples/otel-tracing -capture-json
```

To run the report, use `go run ./examples/otel-tracing`. Set `CKOM_URL`, `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The tests create and drop their own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/otel-tracing
```
