# Querying Bluesky JSON events

Count created Bluesky commits and distinct DIDs by collection, then read the text and commit object for posts. The session loads six synthetic events into a native ClickHouse 26.3 `JSON` column on a temporary Memory table declared via `schema.DefineTemporary`.

The schema hints `kind`, `commit.operation`, and `commit.collection` as `LowCardinality(String)`, `did` as `String`, and `time_us` as `UInt64`. Typed hinted paths are projected via `cksql.Expr`. `expr.JSONPath` reads the dynamic String subtype of `commit.record.text` using ClickHouse's `.:String` syntax into `cktype.Nullable[string]`. `expr.JSONSubobject` reads the full commit object with `.^`commit``. The output prints microsecond timestamps as strings to preserve all digits.

From the repository root, run the offline tests or print the recorded HTTP SQL, parameters, and settings. Both use a local HTTP fixture.

```sh
go test -v ./examples/bluesky-events
go run ./examples/bluesky-events -capture-json
```

Run against ClickHouse with `go run ./examples/bluesky-events`. The connection uses `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the live assertions against a running ClickHouse 26.3 instance. The test creates and drops its own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/bluesky-events
```
