# Support tickets

Build a queue of new and open tickets in a session-scoped Memory table defined with `schema.DefineTemporary`. The schema uses a `UInt32` ticket ID, `Enum8` status and priority, a normalized email, and a native `JSON` account object with a typed `plan` path and a `seats` field.

ClickHouse 26.3 sorts `Enum8` by its numeric values. The queue sorts urgent, high, normal, then low, breaking ties by ticket ID. The insert validates email, enum labels, and JSON before sending the batch, and trims and lowercases email. The query reads `account.plan` directly from the JSON column via a typed `cksql.Expr`.

From the repository root, run the offline tests and capture the SQL without ClickHouse.

```sh
go test -v ./examples/support-tickets
go run ./examples/support-tickets -capture-json
```

Run against a live ClickHouse endpoint with `go run ./examples/support-tickets`. Configure it with `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the E2E test with a ClickHouse 26.3 server and a user that can create and drop a disposable database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/support-tickets
```
