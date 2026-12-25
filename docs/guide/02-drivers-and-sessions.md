# Drivers, Sessions, Temp Tables & Transactions

## Choosing an Official Driver Adapter

- **`ckexec/clickhousev2`**: wraps `clickhouse-go/v2` (`clickhouse.Native` or `clickhouse.HTTP`) with pooling, failover, external tables, sessions, and `JSON` / `Variant` / `Dynamic` / `QBit(Float32|BFloat16, N)` support (`Open`, `OpenDSN`, or `Wrap`).
  - `clickhouse.Options.Addr` expects bare `host:port` endpoints (`"127.0.0.1:9000"` for Native TCP, or `Protocol: clickhouse.HTTP` with `"127.0.0.1:8123"`). For `"http://..."` or `"clickhouse://..."` URLs, call `clickhousev2.OpenDSN(dsn)`.
  - `WITH TOTALS` (`CapTotals`) requires Native TCP (`clickhouse.Native`); `clickhouse-go/v2`'s HTTP transport does not decode `TOTALS` blocks.
  - Because upstream `clickhouse-go/v2` truncates `QBit(Float64, N)` through `float32` (`ch-go#1313`), `clickhousev2` explicitly fails with `ckexec.ErrMissingCapability` on `QBit(Float64, N)`; use `ckexec/chgo` for bit-exact `QBit(Float64, N)`.
- **`ckexec/chgo`**: wraps `ch-go` / `chpool.Pool` for minimal-allocation columnar Native TCP reads and inserts (`Open`, `OpenClient`, or `Wrap`). Supports `JSON` (negotiates string JSON settings automatically), composite `Map`/`Array`/`Nullable`/`Tuple`/`Enum`/`SimpleAggregateFunction`, and bit-exact 16/32/64-bit `QBit`; binary `Variant` and `Dynamic` require `clickhousev2` or `stdsql`.
- **`ckexec/stdsql`**: wraps any `database/sql` `*sql.DB` / `*sql.Tx` (such as `clickhouse.OpenDB`) via `stdsql.Wrap(db)` using ClickHouse `{ckp_N:Type}` named parameters by default, preserving sub-second `DateTime64` precision, exact `Decimal` scale, and inline `SETTINGS`. Pass `stdsql.WithHTTP()` when wrapping an HTTP `*sql.DB`, and `stdsql.WithPositional()` only when targeting drivers that require `?` placeholders.

## Sessions, LIFO Temp Tables, and Explicit Transactions

`ckexec.RunInSession` pins a single connection/session, tracks created temporary tables in LIFO order, and guarantees cleanup even if the callback fails. `Session.RunInTx` executes explicit `BEGIN TRANSACTION` / `COMMIT` / `ROLLBACK` on ClickHouse deployments with transactions enabled.

```go
package guide

import (
	"context"
	"database/sql"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/chgo"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type tmpStage struct {
	schema.Table[tmpStage, schema.CapPlain]
	ID schema.Col[int64]
}

func DemoDriversAndSession(ctx context.Context, addr string) error {
	v2, err := clickhousev2.Open(&clickhouse.Options{Addr: []string{addr}})
	if err != nil {
		return err
	}
	defer func() { _ = v2.Close() }()

	cg, err := chgo.Open(ctx, chpool.Options{ClientOptions: ch.Options{Address: addr}})
	if err != nil {
		return err
	}
	defer func() { _ = cg.Close() }()

	var db *sql.DB = clickhouse.OpenDB(&clickhouse.Options{Addr: []string{addr}})
	defer func() { _ = db.Close() }()
	_ = stdsql.Wrap(db, stdsql.WithPositional())

	stage := schema.DefineTemporary("tmp_ids", func(t *tmpStage, d *schema.Def[schema.CapPlain]) {
		t.ID = d.Col("id", schema.Int64())
		d.Engine(schema.Memory())
	})
	_, err = ckexec.RunInSession(ctx, cg, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		if err := s.CreateTemporaryTable(ctx, stage); err != nil {
			return struct{}{}, err
		}
		_, err := ckexec.Run(ctx, s, query.InsertInto(stage).Row(stage.ID.Set(7)))
		return struct{}{}, err
	})
	return err
}
```
