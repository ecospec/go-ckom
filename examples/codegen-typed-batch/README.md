# Typed columnar batches

Bind a typed batch inserter (`ckexec.NewInsertBlock` with Go 1.27 generic `ib.Col(col)`) and zero-allocation row plan (`ckexec.Bind` + `ckexec.QueryMapped`) directly from `schema.go`. The first Native-format batch over HTTP omits the `quantity` column so ClickHouse applies `DEFAULT 2`. The second batch includes an explicit quantity. Both `ckexec.QueryMapped` and `ckexec.ScanStructs` verify exact decimal scale, millisecond UTC timestamps, and the materialized `channel_upper` column.

Run from the repository root.

```sh
go run ./examples/codegen-typed-batch -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/codegen-typed-batch
go test -race ./examples/codegen-typed-batch
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_codegen_orders` in that database. The live test inspects `system.columns` and runs both read paths in an isolated database.
