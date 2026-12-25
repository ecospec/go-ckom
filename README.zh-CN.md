# go-ckom

[English](README.md)

面向 Go 1.27+ 的分层、泛型优先 ClickHouse SQL 构建器与模块化执行工具箱，底层直接复用官方 ClickHouse 驱动（`clickhouse-go/v2` 与 `ch-go`）。

## 核心特性

- **零外部依赖 SQL 编译器（`cktype`、`expr`、`schema`、`query`、`cksql`、`ckadmin`）**：严格单向依赖 DAG、不可变 AST、编译期列与表引擎能力校验，完整覆盖 ClickHouse 26.3 类型与方言（`Decimal`、`DateTime64`/`Ticks64`、`Int128/256`、`BFloat16`、`JSON`、`Variant`、`Dynamic`、`QBit`、`UUID`、`Geo`）。
- **官方驱动执行层（`ckexec`）**：统一 `Executor` / `BatchExecutor` / `SessionExecutor` 契约：
  - [`ckexec/clickhousev2`](docs/guide/02-drivers-and-sessions.md) — `clickhouse-go/v2` 原生 TCP 与 HTTP、会话、外部表、`WITH TOTALS`（原生 TCP）、`JSON`/`Variant`/`Dynamic`/`QBit`。
  - [`ckexec/chgo`](docs/guide/02-drivers-and-sessions.md) — `ch-go` 列式原生 TCP 适配器与 FieldDump 参数编码（`ch-go#1198`），支持 `JSON` 与 `QBit`。
  - [`ckexec/stdsql`](docs/guide/02-drivers-and-sessions.md) — 适配存量 `database/sql` 的 `*sql.DB` / `*sql.Tx`。
- **五层读栈与零拷贝列式写入**：`Scalar`、`ScanStructs`、`QueryMapped`、`ReadInto`、`StreamMapped`、`ReadBlocks`、`QueryDynamic`，以及可复用列式 `InsertBlock` 与 `InsertStructs`。
- **可选 OpenTelemetry 子模块**：`contrib/otel`。

## 快速上手

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/chgo"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ledgerTable struct {
	schema.Table[ledgerTable, schema.CapMergeTree]
	Account schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
}

func main() {
	ledger := schema.Define("ledger", func(t *ledgerTable, d *schema.Def[schema.CapMergeTree]) {
		t.Account = d.Col("account", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 4))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.Account)
	})

	q := query.From(ledger).Select(ledger.Account, expr.Sum(ledger.Amount).As("total")).GroupBy(ledger.Account)
	plan, err := q.ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)

	drv, err := chgo.Open(context.Background(), chpool.Options{ClientOptions: ch.Options{Address: "127.0.0.1:9000"}})
	if err != nil {
		return
	}
	defer func() { _ = drv.Close() }()
	_, _ = ckexec.ReadBlocks(context.Background(), drv, q, func(ckexec.ColumnBlock) error { return nil })
}
```

## 文档索引

- [架构与依赖 DAG](docs/architecture.md)
- [快速入门：Schema、查询、写入与读取](docs/guide/01-quickstart.md)
- [驱动、会话、临时表与事务](docs/guide/02-drivers-and-sessions.md)
- [类型、ClickHouse 方言、cksql、ckadmin 与 OTel](docs/guide/03-types-dialect-and-sql.md)
- [安全约束与基准测试](docs/guide/04-benchmarks-and-security.md)
- 可运行示例：[examples/quickstart](examples/quickstart/main.go)、[examples/session-analytics](examples/session-analytics/main.go)
