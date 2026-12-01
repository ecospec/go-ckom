# Query plugins

`RunInSession` creates a temporary Memory table `readings(probe_id String,
signal Float64)`, inserts three rows, and queries `avg(signal)` per probe.
The report gives alpha 2 and beta 4.

The client sets `X-Request-Source: billing-worker` with `ckom.WithHeaders`.
A `ckom.QueryPlugin` reads the operation and table from `QueryStart` and
logs the outcome when `QueryScope.Finish` receives `QueryEnd`. The program
prints the results followed by the lifecycle `CREATE`, `INSERT readings`,
`SELECT readings`, and `DROP`. A failed SELECT produces
`SELECT readings failed` before the session drops the table.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server.
The JSON capture includes SQL, HTTP parameter values, settings, and format.
Seed inserts list the SQL header and format. Their row data travel in a
separate request body.

```sh
go test -count=1 -race ./examples/query-plugins
go run ./examples/query-plugins -capture-json
```

To run the report, use `go run ./examples/query-plugins`. Set `CKOM_URL`,
`CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults
are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The
tests create and drop their own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/query-plugins
```
