# HTTP pooling and failover

Configure a pooled HTTP client and try a closed loopback port before the ClickHouse URL. Since the first dial fails before any request is sent, the transport can use the next endpoint. A local server then returns HTTP 503 to demonstrate application-level routing with `HealthCheck`. The HTTP transport treats 503 as a rejected request and returns it to the caller. The probe helper can still select a healthy endpoint before running the example query.

Run from the repository root.

```sh
go run ./examples/pool-failover -capture-json
CKOM_URL=http://localhost:8123 go run ./examples/pool-failover
go test -race ./examples/pool-failover
```

Set `CKOM_USER`, `CKOM_PASSWORD`, and `CKOM_DATABASE` for your ClickHouse server. Normal output includes the node and database reached by in-order failover. The offline tests also verify round-robin distribution and prove that a direct query returning 503 reaches only the first endpoint. The live test uses an isolated database and exercises both in-order failover and round-robin endpoint aliases.
