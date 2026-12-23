# Request latency

`ckom_example_latency_requests` stores raw requests in a `MergeTree` defined with `schema.Define`. The materialized view `ckom_example_latency_mv` keeps HTTP 200-299 rows and writes UTC minute states to `ckom_example_latency_minutes` (`AggregatingMergeTree`). Each tenant and operation has separate `countState`, `avgState`, and `quantilesExactState(0.95, 0.99)` states.

The report merges two synchronous insert blocks over [00:00, 00:02) UTC on 2026-01-01 using `expr.Merge` to derive `countMerge`, `avgMerge`, and `quantilesExactMerge(0.95, 0.99)` directly from each column's `schema.AggregateFunction` descriptor. The first alpha/Search minute has 21 requests, a mean of 11 ms, p95 of 20 ms, and p99 of 21 ms. Use a disposable database for the live run; the example uses fixed object names and drops its acknowledged creations in reverse order.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server. The JSON capture includes SQL, HTTP parameter values, settings, and format.

```sh
go test -count=1 -race ./examples/request-latency
go run ./examples/request-latency -capture-json
```

To run the report, use `go run ./examples/request-latency`. Set `CKOM_URL`, `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The tests create and drop their own database. The user needs permission to create tables and views and pause merges on the minutes table.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/request-latency
```
