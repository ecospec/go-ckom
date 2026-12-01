# HTTP session temporary tables

Seed a permanent MergeTree lookup and create a temporary Memory table inside `RunInSession`. Join staging rows to the lookup through the pinned session. The unmatched row is excluded, leaving three pencils and one eraser. An unscoped query checks that the temp table is private while the session is active. After cleanup, the example checks the original session ID and verifies that the closed Go session rejects queries.

Run from the repository root.

```sh
go run ./examples/session-temp-table -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/session-temp-table
go test -race ./examples/session-temp-table
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_session_products` in that database. The live test uses a second HTTP client for the visibility and cleanup checks.
