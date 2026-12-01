# Left join with NULLs

Two session-scoped Memory tables store String probe IDs and mission names. A left join keeps every probe and attaches its mission when present.

`LeftJoinScoped` sends `join_use_nulls = 1` so ClickHouse 26.3 returns NULL for the unmatched probe's right-side columns. `JoinedNullable` decodes the mission into `cktype.Option[string]`, and `WithMatchMarker` adds a right-side marker. Voyager and the matched empty mission both have marker `1`. The unmatched probe has NULL for both fields.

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
