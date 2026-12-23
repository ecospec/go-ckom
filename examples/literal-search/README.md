# Safe literal search

A session-scoped Memory table declared with `schema.DefineTemporary` stores a String probe ID and a `DateTime64(3, 'UTC')` observation time. The query returns probe IDs containing `Needle%_\tail` at or after midnight UTC on 2026-01-01. The fixture includes wildcard lookalikes and a literal match one millisecond before the cutoff.

Instead of wildcard-prone `LIKE` patterns, `expr.Contains` compiles to `position(col, {ckp:String}) > 0` with the needle bound as a typed query parameter, so `%`, `_`, and `\` are always matched literally. The UTC cutoff is bound as a separate `DateTime64(3, 'UTC')` parameter.

## Run and test offline

```sh
go test -v ./examples/literal-search
go run ./examples/literal-search -capture-json
```

## Test against ClickHouse 26.3

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/literal-search
```

Run `go run ./examples/literal-search` to print the results as JSON. The client reads `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).
