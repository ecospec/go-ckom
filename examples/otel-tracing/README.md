# OpenTelemetry tracing

`RunInSession` creates a temporary Memory table `readings(probe_id String,
signal Float64)`, inserts three readings, and queries `avg(signal)` by probe.
The report gives alpha 2 and beta 4.

The zero-dependency `github.com/MunMunMiao/go-ckom/otel` package adapts query
events to the example's in-memory `otel.Tracer`, `otel.Span`, and `otel.Metrics`
exporter. The tracer parses a sample parent with `ckom.ParseTraceContext` and
creates four child spans, one each for `clickhouse CREATE`, `clickhouse INSERT`,
`clickhouse QUERY`, and `clickhouse DROP`. The exporter belongs to a single
report and uses that report's parent during session cleanup. With
`otel.WithPropagateTraceContext(true)`, the HTTP transport sends each sampled
child's W3C `traceparent` header. `otel.WithIncludeStatement(false)` omits SQL
text from span attributes. The program prints the result rows followed by the
finished spans and latency samples.

An application can use the separate `github.com/MunMunMiao/go-ckom/contrib/otel`
module to bridge to the OpenTelemetry Go SDK. Import it as `contribotel` and
initialize SDK tracer and meter providers with your exporters.

```go
plugin, err := contribotel.NewPlugin(
    tracerProvider.Tracer("report-job"),
    meterProvider.Meter("report-job"),
    contribotel.WithPropagateTraceContext(true),
    contribotel.WithIncludeStatement(false),
)
if err != nil {
    return err
}
```

Pass the plugin to `ckom.WithPlugins` when opening the client with
`ckom.OpenDSN` and run queries with your application span's context.
Use `contribotel.NewTracingPlugin` for a tracing-only integration.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server.
The JSON capture includes SQL, HTTP parameter values, settings, and format.
Seed inserts list the SQL header and format. Their row data travel in a
separate request body.

```sh
go test -count=1 -race ./examples/otel-tracing
go run ./examples/otel-tracing -capture-json
```

To run the report, use `go run ./examples/otel-tracing`. Set `CKOM_URL`,
`CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults
are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The
tests create and drop their own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/otel-tracing
```
