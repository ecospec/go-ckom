# Usage metering

`ckom_example_usage_events` is a `MergeTree` keyed by tenant, user, meter, and
event time. An insert-triggered materialized view `ckom_example_usage_mv`
buckets timestamps into UTC minutes and writes `sumState(units)` and
`countState()` to `ckom_example_usage_minutes`, an `AggregatingMergeTree`.

Two synchronous inserts contribute to the same minute key. The report merges
states with `sumMerge` and `countMerge` for `api_tokens` in the half-open UTC
window [00:00, 00:02) on 2026-01-01. Alpha/Alex's first minute totals 10 units
over 3 events. The sample creates fixed-name persistent objects in
`CKOM_DATABASE` and drops its acknowledged creations in reverse order, so
use a disposable database for the live run.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server.
The JSON capture includes SQL, HTTP parameter values, settings, and format.
Seed inserts list the SQL header and format. Their row data travel in a
separate request body.

```sh
go test -count=1 -race ./examples/usage-metering
go run ./examples/usage-metering -capture-json
```

To run the report, use `go run ./examples/usage-metering`. Set `CKOM_URL`,
`CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults
are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The
tests create and drop their own database.
The user needs permission to create tables and views and pause merges on the minutes table.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/usage-metering
```
