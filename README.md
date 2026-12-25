# go-ckom

[简体中文](README.zh-CN.md)

A layered, generics-first ClickHouse SQL builder and modular execution toolkit for Go 1.27+, built on official ClickHouse drivers (`clickhouse-go/v2` and `ch-go`).

## Design

- **Zero-external-dep SQL compiler (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`)**: strict unidirectional DAG, immutable AST, compile-time column/engine capability checks, and full ClickHouse 26.3 type & dialect coverage (`Decimal`, `DateTime64`/`Ticks64`, `Int128/256`, `BFloat16`, `JSON`, `Variant`, `Dynamic`, `QBit`, `UUID`, `Geo`).
- **Official-driver execution (`ckexec`)**: open `Executor` / `BatchExecutor` / `SessionExecutor` contracts backed by:
  - [`ckexec/clickhousev2`](docs/guide/02-drivers-and-sessions.md) — `clickhouse-go/v2` Native TCP and HTTP, sessions, external tables, `WITH TOTALS` (Native TCP), `JSON`/`Variant`/`Dynamic`/`QBit`.
  - [`ckexec/chgo`](docs/guide/02-drivers-and-sessions.md) — `ch-go` low-level columnar Native TCP with FieldDump query parameters (`ch-go#1198`), `JSON`, and `QBit`.
  - [`ckexec/stdsql`](docs/guide/02-drivers-and-sessions.md) — `database/sql` wrapper for existing `*sql.DB` / `*sql.Tx` integrations.
- **5-tier read path & zero-copy columnar writes**: `Scalar`, `ScanStructs`, `QueryMapped`, `ReadInto`, `StreamMapped`, `ReadBlocks`, `QueryDynamic`, plus reusable `InsertBlock` and `InsertStructs`.
- **Optional OpenTelemetry SDK submodule**: `contrib/otel`.

## Quickstart

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ordersTable struct {
	schema.Table[ordersTable, schema.CapMergeTree]
	Account schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
}

type totalRow struct {
	Account string         `ch:"account"`
	Total   cktype.Decimal `ch:"total"`
}

func main() {
	orders := schema.Define("orders", func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
		t.Account = d.Col("account", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 4))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.Account)
	})

	total := expr.Sum(orders.Amount).As("total")
	q := query.From(orders).Select(orders.Account, total).GroupBy(orders.Account).OrderBy(total.Desc())
	plan, err := q.ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)

	drv, err := clickhousev2.Open(&clickhouse.Options{Addr: []string{"127.0.0.1:9000"}})
	if err != nil {
		return
	}
	defer func() { _ = drv.Close() }()
	_, _ = ckexec.ScanStructs[totalRow](context.Background(), drv, q)
}
```

## Documentation

- [Architecture & Dependency DAG](docs/architecture.md)
- [Quickstart: Schemas, Queries, Inserts & Reads](docs/guide/01-quickstart.md)
- [Drivers, Sessions, Temp Tables & Transactions](docs/guide/02-drivers-and-sessions.md)
- [Types, ClickHouse Dialect, cksql, ckadmin & OTel](docs/guide/03-types-dialect-and-sql.md)
- [Security Invariants & Benchmarks](docs/guide/04-benchmarks-and-security.md)
- Runnable examples: [examples/quickstart](examples/quickstart/main.go), [examples/session-analytics](examples/session-analytics/main.go)
