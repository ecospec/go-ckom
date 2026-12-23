# HTTP pooling and failover

Configure a pooled `ckexec/ckhttp` client and try a closed loopback port before the ClickHouse URL. Since the first dial fails before any request is sent, `ckhttp.FailoverInOrder` transparently uses the next endpoint. A local server then returns HTTP 503 to demonstrate application-level routing with `client.Ping`. The HTTP driver treats 503 as `ckexec.ExecutionStateRejected` and returns it to the caller, while the probe helper routes around the rejected endpoint before running the query.

Run from the repository root.

```sh
go run ./examples/pool-failover -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/pool-failover
go test -race ./examples/pool-failover
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. Normal output includes the node and database reached by in-order failover. The offline tests also verify `ckhttp.FailoverRoundRobin` distribution and prove that a direct query returning 503 reaches only the first endpoint. The live test uses an isolated database and exercises both in-order failover and round-robin endpoint aliases.
