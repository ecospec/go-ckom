# Native TCP batches

Open a Native TCP connection via `ckexec/native` and stream two columnar blocks using `ckexec.NewInsertBlock`, Go 1.27 generic `ib.Col(col)`, `AppendSlice`, and `Flush`. `Commit` waits for the server to acknowledge the insert. A second `InsertBlock` demonstrates row-alignment validation rejecting a partial row before `Reset`, then commits a complete row. The example streams five structs back with `ckexec.StreamMapped` and verifies a count of 5 and a sum of 150 with `ckexec.QueryMapped`.

Run from the repository root.

```sh
go run ./examples/native-tcp-batch -capture-json
CKOM_NATIVE_ADDR=localhost:9000 go run ./examples/native-tcp-batch
go test -race ./examples/native-tcp-batch
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_native_readings` in that database. Use a database where you have DDL privileges.

The `e2e` test uses `CKOM_E2E_NATIVE_ADDR` and the E2E credentials when enabled. It creates an isolated database and counts successful workflow dials to confirm the Native socket is reused after the stream completes.
