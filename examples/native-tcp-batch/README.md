# Native TCP batches

Open a Native connection and stream two columnar blocks with `Batch`, `AppendColumn`, and `Flush`. `Send` waits for the server to acknowledge the insert. A second batch uses a checkpoint to reject and roll back an incomplete row, then commits a complete row. The example streams five structs back and verifies a count of 5 and a sum of 150.

Run from the repository root.

```sh
go run ./examples/native-tcp-batch -capture-json
CKOM_NATIVE_ADDR=localhost:9000 go run ./examples/native-tcp-batch
go test -race ./examples/native-tcp-batch
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. The example creates and drops `ckom_example_native_readings` in that database. Use a database where you have DDL privileges.

The `e2e` test uses `CKOM_E2E_NATIVE_ADDR` and the E2E credentials when enabled. It creates an isolated database and counts successful workflow dials to confirm the Native socket is reused after the stream completes.
