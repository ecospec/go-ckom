# Generated typed batches

Generate a typed batch inserter and row structs from `schema.go`. The first Native-format batch over HTTP omits the quantity column so ClickHouse applies its default. The second includes an explicit quantity. Both readers verify exact decimal scale, millisecond timestamps, and the materialized uppercase channel.

Run from the repository root.

```sh
go run ./examples/codegen-typed-batch -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/codegen-typed-batch
go test -race ./examples/codegen-typed-batch
go generate ./examples/codegen-typed-batch
go run ./cmd/ckgen -dir ./examples/codegen-typed-batch -out generated_schema_gen.go -check -tags ckgen
```

The `ckgen` tag exposes the schema during discovery while the generated bindings are excluded. The offline test regenerates into a temporary directory and compares bytes with the checked-in output.

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_codegen_orders` in that database. The live test inspects the server schema and runs both generated read paths in an isolated database.
