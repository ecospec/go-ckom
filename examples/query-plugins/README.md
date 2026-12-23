# Query plugins

`ckexec.RunInSession` creates a temporary Memory table `readings(probe_id String, signal Float64)` defined with `schema.DefineTemporary`, inserts three rows, and queries `avg(signal)` per probe. The report gives alpha 2 and beta 4.

The `ckexec/ckhttp` client sets `X-Request-Source: billing-worker` via `ckhttp.Config.Headers` and composes three `ckexec.QueryPlugin` hooks: a custom lifecycle plugin reading `ckexec.QueryStartEvent` and `ckexec.QueryFinishEvent`, `ckexec.NewSlogPlugin` backed by stdlib `log/slog` (emitting safe low-cardinality JSON fields without leaking raw SQL), and `ckotel.NewMetricsPlugin` recording zero-dependency operation metrics. A failed SELECT produces `SELECT failed` and `StatusError` before the session drops the temporary table.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server. The JSON capture includes SQL, HTTP parameter values, settings, and format.

```sh
go test -count=1 -race ./examples/query-plugins
go run ./examples/query-plugins -capture-json
```

To run the report, use `go run ./examples/query-plugins`. Set `CKOM_URL`, `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The tests create and drop their own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/query-plugins
```
