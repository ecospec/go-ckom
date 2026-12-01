# CDC rollup

`orders_cdc` uses a temporary `ReplacingMergeTree(_peerdb_version)` keyed by
`order_id`. Two synchronous inserts simulate a refund, a delete tombstone,
and a pending order becoming paid. The first `INSERT SELECT` runs `FINAL` and
filters `_peerdb_is_deleted = 0` into the Memory table `current_orders`. The
second rolls up paid orders into the Memory table `daily_revenue`.

The report uses UTC dates and exact decimals. It returns one order and
`120.00` for 2026-02-01 and one order and `10.00` for 2026-02-02.
`RunInSession` drops all three temporary tables.

## Run

Use Go 1.27 or later. The offline commands require no ClickHouse server.
The JSON capture includes SQL, HTTP parameter values, settings, and format.
Seed inserts list the SQL header and format. Their row data travel in a
separate request body.

```sh
go test -count=1 -race ./examples/cdc-rollup
go run ./examples/cdc-rollup -capture-json
```

To run the report, use `go run ./examples/cdc-rollup`. Set `CKOM_URL`,
`CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` as needed. The defaults
are `http://127.0.0.1:8123`, `default`, an empty password, and `default`.

## Live tests

Point these variables at a disposable ClickHouse 26.3 HTTP server. The
tests create and drop their own database.
The user needs permission to create temporary tables with arbitrary engines.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 \
  CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password \
  go test -tags=e2e -v -count=1 -race ./examples/cdc-rollup
```
