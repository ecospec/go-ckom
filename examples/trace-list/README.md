# Trace list

Page through one project's traces in a session-scoped Memory table defined with `schema.DefineTemporary`. The schema stores trace and user IDs, latency, `Array(String)` tags, cost as `Decimal(18, 6)`, and timestamps as `DateTime64(3, 'UTC')`.

On ClickHouse 26.3, `expr.Has(traces.Tags, ...)` filters array membership and the UTC time window includes its start and excludes its end. Optional filters built with `expr.Opt` preserve explicit empty strings and zero. `ORDER BY timestamp DESC, trace_id ASC` breaks timestamp ties. A separate `ckexec.Scalar[uint64]` count query derives from the same immutable base query without `ORDER BY`, `LIMIT`, or `OFFSET`.

From the repository root, run the offline tests and capture the SQL without ClickHouse.

```sh
go test -v ./examples/trace-list
go run ./examples/trace-list -capture-json
```

Run against a live ClickHouse endpoint with `go run ./examples/trace-list`. Configure it with `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the E2E test with a ClickHouse 26.3 server and a user that can create and drop a disposable database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/trace-list
```
