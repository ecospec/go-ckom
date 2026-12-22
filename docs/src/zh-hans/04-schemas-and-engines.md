# 模式与引擎

每张 ClickHouse 表只定义一次，就能在 DDL、查询和插入中复用带类型的列句柄。表引擎的类型决定 Go 允许调用哪些查询方法，列的角色决定这列能用在哪里。

<!-- src:docs/src/en/04-schemas-and-engines.md:e52eddbb -->

## 定义表

用 `NewTableBuilder(name, engine)` 或 `NewTableBuilderIn(database, name, engine)` 创建表构建器。对每一列调用 `AddColumn(builder, column)`，并保留返回的已绑定列句柄。向 `builder.Build` 最多传入 1 个 `TableOptions` 值。返回的 `Table[E]` 带有引擎类型 `E`，可以传给 `From`、`Insert` 或 DDL 辅助函数。

```go id="ch04-schema-ddl" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	builder := ckom.NewTableBuilderIn("telemetry", "probes",
		ckom.NewReplacingMergeTree("version", ""))
	id := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	ckom.AddColumn(builder, ckom.Column("version", ckom.UInt64()))
	source := ckom.AddColumn(builder, ckom.Column("source", ckom.String()).Ephemeral())
	ckom.AddColumn(builder, ckom.Column("normalized_source", ckom.String()).
		Materialized(fn.Lower(source.Ref())))

	probes := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	schema := ckom.NewSchema()
	if err := schema.RegisterTable(probes); err != nil {
		log.Fatal(err)
	}
	ddl, err := ckom.ExportDDL(schema, ckom.ExportOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(ddl))
}
```

`NewTable(name, engine, opts ...TableOptions)` 和 `NewTableIn(database, name, engine, opts ...TableOptions)` 可以直接构造表。用 `TableOptions.Columns` 提供列声明。如果列句柄不是从 `AddColumn` 取得的，用 `ColFrom(table, col)` 绑定它。`BindWritable`、`BindComputed` 和 `BindEphemeral` 分别对应 `ColFrom` 在不同列角色下的用法。

`table.WithOptions(opts)` 返回一个表标识相同、选项已替换的表。`opts.Columns` 为 nil 时保留现有列。编译 DDL、注册模式等使用表定义的操作会报告验证错误。创建或导出定义都不会改动现有表。[DDL 与迁移](12-ddl-and-migrations.md)

同一张表在查询中出现多次时，用 `Alias(table, name)` 或 `table.As(name)` 设置别名。要引用带别名的表，先用 `ColFrom(alias, col)` 将原来的列绑定到它。绑定到一张表的列不能重新绑定到无关的表。[连接与 NULL 处理](08-joins-and-nullability.md)

## 列的角色与修饰符

| Go 类型 | 声明方式 | 用途 |
| --- | --- | --- |
| `WritableCol[T]` | 先用 `Column(name, DataType[T])` 声明列。用 `.Default(v T)` 指定字面量默认值，或用 `.DefaultExpr(e Expr[T])` 指定默认值表达式。 | 可以查询，也可以传给插入辅助函数。 |
| `ComputedCol[T]` | 在可写列声明上调用 `.Materialized(e Expr[T])` 或 `.Alias(e Expr[T])`。 | 可以查询。插入列接口在编译时就会拒绝这类列。 |
| `EphemeralCol[T]` | 调用 `.Ephemeral()`，或用 `.Ephemeral(e Expr[T])` 传入 1 个默认值表达式。 | 插入时可以提供这类列的值。其他列的 DDL 表达式可用 `.Ref()` 引用它，但不能把它用作查询投影来读取。 |

`Insert(...).Values` 和 `InsertFromSelect` 要求提供所有未声明默认值的普通列。`DEFAULT` 值或表达式让列变为可选，并定义省略这列时 ClickHouse 会填入什么值。`.RequiredOnInsert()` 把有默认值的列、`Nested` 列或临时输入列也设为必填，拒绝显式的 `DEFAULT`，并要求批次投影必须包含这列。[插入与批处理](09-inserts-and-batches.md)

`.Key(key string)` 设置投影的逻辑键，保留 ClickHouse 的物理列名。`.TTL(expr AnyExpr)` 和 `.Comment(text string)` 为列附加 DDL 元数据。`.Codec(codecs ...CodecSpec)` 按使用顺序声明存储用的编解码器链。用 `CodecDelta`、`CodecDoubleDelta` 或 `CodecGorilla` 时，可以指定整数宽度。用 `CodecLZ4HC` 或 `CodecZSTD` 时，可以指定压缩级别。`CodecLZ4()`、`CodecNone()` 和 `CodecT64()` 不接收参数。要显式指定编解码器名称和 DDL 参数，用 `NewCodec(name string, args ...AnyExpr)`。ClickHouse 决定哪些编解码器与列的组合受支持。

## 引擎支持的操作

在 `Table[E]` 和 `Query[E]` 中保留具体的引擎类型，让 Go 检查哪些方法可用。

| 接口 | 支持的操作或含义 |
| --- | --- |
| `Engine` | 表示受支持的表引擎。 |
| `MergeTreeFamily` | 支持 `Prewhere`，也支持 `Sample` 或 `SampleExpr`。采样仍需要在服务器端定义采样键。 |
| `FinalizableEngine` | 为受支持的 Replacing、Summing、Aggregating、Collapsing 和 VersionedCollapsing 引擎及其复制版本提供 `Final` 方法。 |
| `AlterableEngine` | 标记支持修改列的 MergeTree 系列引擎。 |
| `ReplicatedEngine` | 标记 MergeTree 系列的复制引擎。 |

### MergeTree 系列

| 引擎 | 构造函数与用途 |
| --- | --- |
| `MergeTree` | `NewMergeTree()` 存储已排序的数据片段。 |
| `ReplacingMergeTree` | `NewReplacingMergeTree(versionColumn, isDeletedColumn)` 支持按排序键替换行。两个参数都传空字符串即可省略。使用删除标记时，必须指定版本列。参数使用物理列名。如果删除标记列名为 `is_deleted`，就传入这个名字。 |
| `SummingMergeTree` | `NewSummingMergeTree(columns ...string)` 可指定合并时要对哪些列求和。 |
| `AggregatingMergeTree` | `NewAggregatingMergeTree()` 合并聚合状态列。 |
| `CollapsingMergeTree` | `NewCollapsingMergeTree(signColumn)` 用符号列折叠行。 |
| `VersionedCollapsingMergeTree` | `NewVersionedCollapsingMergeTree(signColumn, versionColumn)` 在折叠规则中加入版本列。 |
| `CoalescingMergeTree` | `NewCoalescingMergeTree(columns ...string)` 可指定合并数据片段时要归并哪些列的值。先确认服务器是否支持。 |
| `GraphiteMergeTree` | `NewGraphiteMergeTree(configName)` 指定服务器端的 Graphite 汇总配置名称。 |

每个复制引擎的构造函数都先接收 `zooKeeperPath, replicaName string`，之后再接收对应引擎的参数。复制引擎的类型包括 `ReplicatedMergeTree`、`ReplicatedReplacingMergeTree`、`ReplicatedSummingMergeTree`、`ReplicatedAggregatingMergeTree`、`ReplicatedCollapsingMergeTree`、`ReplicatedVersionedCollapsingMergeTree`、`ReplicatedCoalescingMergeTree` 和 `ReplicatedGraphiteMergeTree`。DDL 编译器要求协调服务路径和副本名均非空。

### 其他引擎

| 引擎 | 构造函数与用途 |
| --- | --- |
| `Memory` | `NewMemory()` 将数据行保存在内存中。[快速上手](02-quickstart.md)中的临时表用的就是这个引擎。 |
| `Log`、`TinyLog`、`StripeLog` | `NewLog()`、`NewTinyLog()` 和 `NewStripeLog()` 分别选择对应的日志系列存储引擎。 |
| `Buffer` | `NewBuffer(database, table, numLayers, minTime, maxTime, minRows, maxRows, minBytes, maxBytes)` 为写往目标表的数据提供缓冲。缓冲层数和所有阈值的类型都是 `uint64`。 |
| `Distributed` | `NewDistributed(cluster, database, table, shardingKey, policy)` 指向集群中的表。分片键的类型是 `AnyExpr`。传入 `nil` 和空策略即可同时省略两项。指定策略时必须提供分片键。 |
| `NullEngine` | `NewNullEngine()` 生成 ClickHouse 的 `Null` 引擎定义。这个引擎会丢弃写入的行。 |

## 表选项

| 字段 | 类型与用途 |
| --- | --- |
| `Columns` | `[]AnyColumn` 提供列声明。`Build` 会把用 `AddColumn` 注册的列排在前面。 |
| `OrderBy`、`PartitionBy`、`PrimaryKey` | 用 `[]AnyExpr` 指定 MergeTree 的排序键、分区键和主键表达式。`OrderBy` 是非 nil 的空切片时，生成 `ORDER BY tuple()`。排序键和主键都未指定时，编译器也会生成这个子句。 |
| `SampleBy` | 用 `AnyExpr` 定义 MergeTree 的采样键。 |
| `TTL` | 用 `[]AnyExpr` 指定 MergeTree 的表级 TTL 规则。 |
| `Settings` | 用 `[]Setting` 提供引擎设置。用 `SettingKV` 或 `SettingExpr` 构造设置项。 |
| `OnCluster` | 用 `string` 指定执行表 DDL 的集群。 |
| `Indices` | 用 `[]IndexDef` 声明数据跳过索引。调用 `Index(name, expr, kind, granularity, args...)`。粒度的类型是 `uint64`，额外参数的类型是 `AnyExpr`。 |
| `Projections` | 用 `[]ProjectionDef` 声明持久化投影。每个投影都有一个 `Name string` 和一个查询本表列的 `Select AnyQuery`。 |
| `Comment` | 用 `string` 给表添加注释。 |
| `Temporary` | 用 `bool` 标记表只在当前会话中可用。表名不带数据库前缀，并选用支持临时表的引擎。 |
| `DependsOn` | 用 `[]TableRef` 记录显式依赖，供导出模式时排序。 |

## 模式注册与视图

用 `NewSchema()` 创建注册表。`RegisterTable(AnyTable) error` 和 `RegisterMaterializedView(MaterializedView) error` 注册定义。同一个数据库名与对象名的组合不能重复注册。注册失败时，`MustRegisterTable` 和 `MustRegisterMaterializedView` 会触发 panic。用 `ExportDDL` 或 `ExportSchemaSQL` 导出注册的定义。[DDL 与迁移](12-ddl-and-migrations.md)

用 `NewMaterializedView(name, opts)` 或 `NewMaterializedViewIn(database, name, opts)` 定义物化视图。提供 `Select AnyQuery`，再选一种存储方式。设置 `To MaterializedViewTarget`（表或 `TableRef`）可写入目标表，设置 `Engine Engine` 则由视图自行存储。只有视图自行存储时才能设置 `Populate`。`MaterializedViewOptions` 还接受 `IfNotExists bool`、`OnCluster string`、`Settings []Setting` 和 `Comment string`。使用 `To` 时，为 SELECT 中每个计算表达式设置别名，别名须与目标表的物理列名一致。

创建普通 ClickHouse 视图时，用命令执行 `CREATE VIEW`。要在 SELECT 查询中读取视图，用 `NewTable` 或 `NewTableIn` 描述它的可读列。视图的 DDL 仍用命令执行。类型化视图构造函数和注册入口适用于 `MaterializedView`。[用 cksql 编写原始 SQL](13-raw-sql-cksql.md)
