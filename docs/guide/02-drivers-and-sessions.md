# Drivers, Sessions, Temp Tables & Transactions

## Choosing an Official Driver Adapter

- **`ckexec/clickhousev2`**: wraps `clickhouse-go/v2` (`clickhouse.Native` or `clickhouse.HTTP`), supports pooling, failover/multiple addresses, `WITH TOTALS`, external tables, and sessions (`Open`, `OpenDSN`, or `Wrap`).
- **`ckexec/chgo`**: wraps `ch-go` / `chpool.Pool` for minimal-allocation columnar Native TCP reads and inserts (`Open`, `OpenClient`, or `Wrap`).
- **`ckexec/stdsql`**: wraps any `database/sql` `*sql.DB` / `*sql.Tx` (e.g., `clickhouse.OpenDB`) with `stdsql.Wrap(db, stdsql.WithPositional())`.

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
