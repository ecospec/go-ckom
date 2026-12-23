# HTTP session temporary tables

Seed a permanent MergeTree lookup table and create two temporary Memory tables (`schema.DefineTemporary` + `session.CreateTemporaryTable`) inside `ckexec.RunInSession`. A named CTE (`query.CTE` + `query.FromCTE`) left-joins staging rows with adjustments inside the pinned session before joining the permanent lookup table, excluding unmatched product IDs and yielding four pencils and one eraser. An unscoped client verifies the temporary tables are private while the session is active. On session exit, `RunInSession` drops the temporary tables in LIFO order (`adjustments`, then `staging`), rejects queries on the closed session handle with `ErrorKindSession` / `ExecutionStateNotSent`, and confirms via `WithSessionCheck(true)` that the temporary table is gone on the server.

Run from the repository root.

```sh
go run ./examples/session-temp-table -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/session-temp-table
go test -race ./examples/session-temp-table
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_session_products` in that database. The live test uses a second HTTP client for the visibility and cleanup checks.
