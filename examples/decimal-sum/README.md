# Exact Decimal totals

A session-scoped Memory table declared with `schema.DefineTemporary` stores probes with a String ID, a `Decimal(20, 5)` signal, and an Int16 status. The query binds the active status, groups by probe, and sums the active signals. Only `alpha` remains.

On ClickHouse 26.3, `expr.Sum(probes.Signal).Cast(schema.Decimal(38, 5))` renders the exact `Decimal(38, 5)` total. `ckexec.Bind` and `ckexec.QueryMapped` report the server's `toTypeName` result and decode the exact total `3.30003` into `cktype.Decimal`.

## Run and test offline

```sh
go test -v ./examples/decimal-sum
go run ./examples/decimal-sum -capture-json
```

## Test against ClickHouse 26.3

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/decimal-sum
```

Run `go run ./examples/decimal-sum` to print the results as JSON. The client reads `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).
