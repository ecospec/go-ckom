# 用 ckgen 生成代码

需要根据模式声明生成 Go 结果结构体和带类型的批量写入代码时，用 `cmd/ckgen`。代码生成是可选的。生成的批量写入代码使用 `NewTypedBatch` 和 `BindBatchColumn` 等公共 API，生成的结果结构体可以配合 `RowBinder` 和 `ScanStructs` 使用。生成的绑定代码不会导入 go-ckom 的 `internal/` 包，也不会连接 ClickHouse。

<!-- src:docs/src/en/14-codegen-ckgen.md:bf42c896 -->

## 设置代码生成

确保生成器能看到模式声明。下面的 `schema.go` 沿用 `examples/codegen-typed-batch/schema.go` 的写法，在生成指令中使用模块路径，方便在使用 go-ckom 的包中运行。仓库内的示例则用 `../../cmd/ckgen` 调用本地生成器。[示例的模式源码](../../../examples/codegen-typed-batch/schema.go)

```go id="ch14-orders-schema" kind="package"
package orderschema

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

//go:generate go run github.com/MunMunMiao/go-ckom/cmd/ckgen -out generated_schema_gen.go -tags ckgen

var (
	ordersBuilder = ckom.NewTableBuilder("ckom_example_codegen_orders", ckom.NewMergeTree())
	orderID       = ckom.AddColumn(ordersBuilder, ckom.Column("id", ckom.UInt64()).Key("ID").RequiredOnInsert())
	quantity      = ckom.AddColumn(ordersBuilder, ckom.Column("quantity", ckom.UInt32()).Default(2))
	amount        = ckom.AddColumn(ordersBuilder, ckom.Column("amount", ckom.Decimal(18, 2)))
	createdAt     = ckom.AddColumn(ordersBuilder, ckom.Column("created_at", ckom.DateTime64(3, "UTC")))
	channel       = ckom.AddColumn(ordersBuilder, ckom.Column("channel", ckom.LowCardinality(ckom.String())))
	channelUpper  = ckom.AddColumn(ordersBuilder, ckom.Column("channel_upper", ckom.String()).Materialized(fn.Upper(channel)))
	orders        = ordersBuilder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{orderID}})
)
```

在引用生成符号的文件顶部加上 `//go:build !ckgen`，下一行留空。示例中的 `main.go` 就用了这种写法。在包目录中运行 `go generate`。有了 `ckgen` 构建标签，`go list` 在查找声明时会跳过引用生成符号的文件。生成器也会跳过输出文件和其他能识别为自己生成的文件。常规构建会同时看到生成的绑定代码和引用它的文件。模式声明本身不要加 `!ckgen` 约束，这样生成器第一次运行时就能找到并解析声明。[示例的应用源码](../../../examples/codegen-typed-batch/main.go)

`ckgen` 会读取源码并检查类型。用生成器能静态解析的声明，例如示例中的表构建器和列。生成符号的前缀取自 Go 声明，所以 `orders` 会生成 `OrdersSelectRow`，即使实际表名以 `ckom_example_` 开头。

| 参数 | 含义 |
| --- | --- |
| `-dir` | 要加载的包目录。默认为 `.`。 |
| `-out` | 输出文件。默认为包目录下的 `ckgen_gen.go`。只给文件名时，在包目录中解析。带目录的相对路径从命令的工作目录解析。 |
| `-tags` | 传给 `go list` 的构建标签。传入 `ckgen`，配合 `!ckgen` 约束使用。 |
| `-check` | 与预期输出比较。文件缺失或过期时，以非零状态码退出。这个模式不会写文件。 |

## 使用生成的绑定代码

| 生成的符号 | 用途 |
| --- | --- |
| `<Table>SelectRow` | 包含可读字段，字段的 Go 类型来自模式。可以交给 `ScanStructs`，也可以在 `SelectRow` 回调中显式绑定字段。 |
| `<Table>InsertRow` | 包含可写列和临时输入列对应的输入字段。 |
| `<Table>BatchInserter` | 用公共的 `TypedBatch` 和 `BatchColumn[T]` 句柄追加带类型的数据行。 |
| `New<Table>BatchInserter(ctx, runner, table, cols...)` | 新建批次，并绑定指定的写入列。 |
| `New<Table>BatchInserterFromBatch(batch)` | 绑定已有的 `*ckom.TypedBatch`，要求表和写入列兼容。 |

`Append(row)` 会记下一个检查点，追加选中的字段，再调用 `CommitRow`。如果追加或提交失败，就回滚到检查点。`AppendRows(rows)` 中只要有一行失败，就会把缓冲区恢复到追加这组行之前的状态。插入器会把 `Flush`、`Send`、`Abort` 和 `Rows` 调用转发给底层批次。要直接操作检查点，可以用 `Batch()` 获取底层的 `*TypedBatch`，它提供 `Checkpoint`、`CommitRow` 和 `Rollback`。如果在多个 goroutine 间共享插入器，要协调直接操作批次和调用插入器的时序。[插入与批处理](09-inserts-and-batches.md) · [扫描与流式读取](10-scanning-and-streaming.md)

### 默认值与生成列

- 可写列用 `Default` 或 `DefaultExpr` 声明默认值时，对应的插入字段类型为 `cktype.Option[T]`。如果列已允许 NULL，就保留原有的选项类型。JSON 标签包含 `,omitzero`，所以未设置的值可以从 JSON 中省略。
- Native 块中，每个已选列都必须有值，允许 NULL 的列也可以填 NULL。要使用服务器默认值，把这列从整个批次的写入投影中排除，并让对应的选项保持未设置。如果选中了这列，传入 `cktype.Some(value)`，或者为允许 NULL 的列显式传入 NULL。给已选列追加未设置的值会失败。
- 即使列声明了默认值，`RequiredOnInsert()` 也要求批次的写入投影包含这列。
- `MATERIALIZED` 和 `ALIAS` 列只出现在查询结果结构体中。`EPHEMERAL` 列只出现在插入结构体中，用 `BindBatchEphemeralColumn` 绑定。

示例通过 HTTP 分别发送两次 Native 格式的插入请求。第 1 次省略 `quantity`，由 ClickHouse 使用默认值 `2`。第 2 次包含 `quantity`，传入 `cktype.Some(uint32(4))`。两条读取路径都检查 Decimal 字段、毫秒级时间戳字段，以及服务器生成的大写渠道名。[带类型的批量插入代码生成示例](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

## 在 CI 中检查生成的代码

把生成的绑定代码和模式声明一起提交。运行生成器时传入 `-check`，并使用与生成指令相同的输出路径和构建标签。要检查仓库中的示例，在仓库根目录运行下面的命令。

```sh
go generate ./examples/codegen-typed-batch
go run ./cmd/ckgen -dir ./examples/codegen-typed-batch -out generated_schema_gen.go -tags ckgen -check
```

在 CI 中运行第 2 条命令，检查生成代码是否与声明同步。修改模式后，在本地运行第 1 条命令，并在提交前检查生成代码的差异。
