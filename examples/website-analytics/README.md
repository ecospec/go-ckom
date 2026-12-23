# Website analytics

Count pageviews and exact distinct visitors by path in one site's event stream. The session-scoped Memory table declared with `schema.DefineTemporary` stores site, user, event kind, pathname, and `DateTime64(3, 'UTC')` timestamps mapped to Go `time.Time`.

The ClickHouse 26.3 query scopes events to one site and the `pageview` kind in a UTC half-open `[from, to)` window, then applies `expr.Count()` and `expr.UniqExact(events.UserID)` per path via `query.From(events)` and `ckexec.ScanStructs`. `/` has three views and two visitors. `/pricing` has one view and one visitor. Distinct visitors can appear on multiple paths.

From the repository root, run the offline tests and capture the SQL without ClickHouse.

```sh
go test -v ./examples/website-analytics
go run ./examples/website-analytics -capture-json
```

Run against a live ClickHouse endpoint with `go run ./examples/website-analytics`. Configure it with `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the E2E test with a ClickHouse 26.3 server and a user that can create and drop a disposable database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/website-analytics
```
