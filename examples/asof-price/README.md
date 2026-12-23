# Latest quote with ASOF JOIN

Match eight trades to the latest quote for the same symbol at or before the trade time. The session creates two temporary Memory tables via `schema.DefineTemporary`. `trades` holds the trade ID, symbol, and time. `quotes` holds the symbol, quote time, and `Decimal(20, 5)` price. Both times use `DateTime64(3, 'UTC')` bound to Go `time.Time`.

ClickHouse 26.3 evaluates the symbol equality and timestamp inequality (`trade_time >= quote_time`) in an `ASOF LEFT JOIN`. `query.From(trades).AsofLeftJoin(...)` enforces `join_use_nulls = 1` automatically. `expr.Nullable(quotes.Price)` lifts the right-side decimal column to 2-state `cktype.Nullable[cktype.Decimal]`, preserving a SQL NULL for DOGEUSD and the BTCUSD trade before its first quote, while `quotes.Symbol.IsNotNull()` projects whether a quote matched.

From the repository root, run the offline tests or print the recorded HTTP SQL, parameters, and settings. Both use a local HTTP fixture.

```sh
go test -v ./examples/asof-price
go run ./examples/asof-price -capture-json
```

Run against ClickHouse with `go run ./examples/asof-price`. The connection uses `CKOM_URL` (default `http://127.0.0.1:8123`), `CKOM_USER` (default `default`), `CKOM_PASSWORD`, and `CKOM_DATABASE` (default `default`).

Run the live assertions against a running ClickHouse 26.3 instance. The test creates and drops its own database.

```sh
CKOM_E2E=1 CKOM_E2E_HTTP_URL=http://127.0.0.1:18123 CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password go test -tags=e2e -v ./examples/asof-price
```
