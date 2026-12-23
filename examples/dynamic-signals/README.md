# Filtering Map signals

Filter interactions by a named model signal and threshold. The session creates a temporary Memory table via `schema.DefineTemporary` with an interaction ID and a `Map(String, Float64)` of scores. Signal names and thresholds are bound query parameters.

In ClickHouse 26.3, `expr.MapAt` indexes a Map by key (`signals[{ckp:String}]`) and returns `0.0` when the key is absent. `expr.MapContains` checks that the key exists, so a threshold of zero includes real zero scores and excludes absent keys. The default query for `new_model >= 0.8` returns `above` and `boundary`.

From the repository root, run the offline tests or print the recorded HTTP SQL, parameters, and settings. Both use a local HTTP fixture.

```sh
go test -v ./examples/dynamic-signals
go run ./examples/dynamic-signals -capture-json
```

Run against ClickHouse with `go run ./examples/dynamic-signals`. The connection uses `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the live assertions against a running ClickHouse 26.3 instance. The test creates and drops its own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/dynamic-signals
```
