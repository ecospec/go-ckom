# Safe literal search

A session-scoped Memory table stores a String probe ID and a `DateTime64(3, 'UTC')` observation time. The query returns probe IDs containing `Needle%_\tail` at or after midnight UTC on 2026-01-01. The fixture includes wildcard lookalikes and a literal match one millisecond before the cutoff.

ClickHouse 26.3 interprets `%` and `_` as LIKE wildcards and backslash as the escape character. `ckom.Contains` escapes all three in the search text, adds the two outer wildcards, and binds the pattern as a String parameter. The HTTP parameter encoding escapes the backslashes again before transmission. The UTC cutoff is a separate typed parameter.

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
