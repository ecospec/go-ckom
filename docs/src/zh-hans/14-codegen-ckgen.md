# 用 `ckgen` 生成代码

go-ckom v2 中的代码生成严格保持可选——手写 `schema.Define` 表、`ckexec.Bind` 行计划与 `ckexec.InsertBlock` 列写入器无需任何代码生成即可获得完整编译期类型安全。当希望自动维护查询/写入行结构体及原子化批量写入封装时，可使用 `cmd/ckgen`。生成代码仅导入公共包，绝不连接 ClickHouse。

<!-- src:docs/src/en/14-codegen-ckgen.md:3c9074b2 -->

## 配置生成

将表模式声明保存在不受构建标签排除的文件中（参考 `examples/codegen-typed-batch/schema.go`）。[示例模式源码](../../../examples/codegen-typed-batch/schema.go)

```go id="ch14-orders-schema" kind="package"
package orderschema

import (
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/schema"
)

type OrdersTable struct {
	schema.Table[OrdersTable, schema.CapMergeTree]
	ID           schema.Col[uint64]
	Quantity     schema.Col[uint32]
	Amount       schema.Col[cktype.Decimal]
	CreatedAt    schema.Col[time.Time]
	Channel      schema.Col[string]
	ChannelUpper schema.ComputedCol[string]
}

var Orders = schema.Define("ckom_example_codegen_orders", func(t *OrdersTable, d *schema.Def[schema.CapMergeTree]) {
	d.Engine(schema.MergeTree())
	t.ID = d.Col("id", schema.UInt64())
	t.Quantity = d.Col("quantity", schema.UInt32(), schema.Default(expr.Lit(schema.UInt32(), uint32(2))))
	t.Amount = d.Col("amount", schema.Decimal(18, 2))
	t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
	t.Channel = d.Col("channel", schema.LowCardinality(schema.String()))
	t.ChannelUpper = d.Materialized("channel_upper", schema.String(), expr.Upper(t.Channel))
	d.OrderBy(t.ID)
})
```

### 命令行参数

| 参数 | 含义 |
| --- | --- |
| `-dir` | 待加载的包目录（默认 `.`）。 |
| `-out` | 输出文件路径（默认包目录下的 `ckgen_gen.go`）。 |
| `-tags` | 传给 `go list` 的构建标签（例如消费文件带 `//go:build !ckgen` 时传 `-tags ckgen`）。 |
| `-check` | 与期望输出比对而不写文件；若缺失或过期则返回非零退出码。 |

## 使用 v2 类型化行与批量写入绑定

在 `examples/codegen-typed-batch` 中，生成的绑定直接组合在 v2 Layer 3/4 公共原语（`query.InsertInto`、`ckexec.Bind`、`ckexec.NewInsertBlock` 以及 Go 1.27 泛型 `block.Col[T any]`）之上：

| 绑定符号 | 作用 |
| --- | --- |
| `<Table>SelectRow` | 包含全部可读列（`Col` + `ComputedCol`）并带 `db`/`json` 标签的结构体，兼容 `ckexec.ScanStructs` 与 `<Table>RowPlan`。 |
| `<Table>InsertRow` | 包含可写/临时输入列字段；带默认值的列使用 3 态 `cktype.Option[T]`（`json:"...,omitzero"`），由调用方显式区分省略走服务端默认值与显式传值/NULL。 |
| `<Table>RowPlan()` | 基于 `ckexec.Bind` 预编译的 `*ckexec.RowPlan[<Table>SelectRow]`，用于零分配 `QueryMapped`、`ReadInto` 与 `StreamMapped`。 |
| `<Table>BatchInserter` | 封装 `*ckexec.InsertBlock` 与通过 `block.Col(...)` 绑定的 `*ckexec.ColWriter[T]`，在写入任意列缓冲前先校验整行合法性。 |
| `New<Table>BatchInserter(ctx, bx, cols...)` | 编译 `query.InsertInto(...).BatchSpec()`，打开流式 `*ckexec.InsertBlock` 并绑定所选列子集。 |
| `New<Table>BatchInserterFromBlock(block, spec)` | 将类型化列写入器绑定到既有 `*ckexec.InsertBlock`。 |

### 默认值与生成列

- Native 数据块要求每个选中列都提供完整列向量。若需由 ClickHouse 填充服务端 `DEFAULT`（例如 `quantity` 的 `DEFAULT 2`），请在打开批次时将它从 `cols...` 中省略并保持 `cktype.Option[T]` 未设置。
- `MATERIALIZED` 与 `ALIAS`（`schema.ComputedCol[T]`）仅出现在 `<Table>SelectRow` 与 `<Table>RowPlan` 中，不出现在 `<Table>InsertRow` 或 `<Table>BatchInserter` 中。
- `EPHEMERAL`（`schema.EphemeralCol[T]`）仅出现在 `<Table>InsertRow` 与 `<Table>BatchInserter` 中，不出现在 `<Table>SelectRow` 中。

`codegen-typed-batch` 示例通过 HTTP 发送两批 Native 写入——第一批省略 `quantity` 触发 `DEFAULT 2`，第二批传入 `cktype.Some(uint32(4))`——并用 `ckexec.QueryMapped` 与 `ckexec.ScanStructs` 双路径校验结果。[codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

## 在 CI 中检查生成代码漂移

将生成文件与模式声明一并提交，在 CI 中用相同的 `-dir`、`-out` 和 `-tags` 附加 `-check` 参数检测漂移：

```sh
go run ./cmd/ckgen -dir ./path/to/schema -out generated_schema_gen.go -tags ckgen -check
```
