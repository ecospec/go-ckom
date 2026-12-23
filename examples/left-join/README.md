# Left join with NULLs

Two session-scoped Memory tables declared with `schema.DefineTemporary` store String probe IDs and mission names. A left join keeps every probe and attaches its mission when present.

`query.From(probes).LeftJoin(...)` enforces `join_use_nulls = 1` automatically so ClickHouse 26.3 returns NULL for the unmatched probe's right-side columns. `expr.Nullable(missions.Name)` lifts the right-side column into 2-state `cktype.Nullable[string]`, and `missions.ProbeID.IsNotNull()` projects whether a mission matched. Voyager and the matched empty mission both report `matched: true`; the unmatched probe reports `mission: null` and `matched: false`.

## Run and test offline

```sh
go test -v ./examples/left-join
go run ./examples/left-join -capture-json
```

## Test against ClickHouse 26.3

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/left-join
```

Run `go run ./examples/left-join` to print the results as JSON. The client reads `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).
