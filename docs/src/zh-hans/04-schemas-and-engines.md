# 模式与引擎

Layer 2b（`schema`）用普通 Go 结构体以零反射方式定义 ClickHouse 表，提供编译期列读写角色门控、统一的 ClickHouse 类型描述符、3 档开放引擎能力以及确定性 `CREATE` / `DROP` DDL 编译器。`schema` 不导入 `query`、`ckexec`、网络包或 `database/sql`。

<!-- src:docs/src/en/04-schemas-and-engines.md:bac2becb -->

## 定义表

在 Go 结构体中内嵌 `schema.Table[Self, C]` 并声明类型化列字段，再调用 `schema.Define`、`schema.DefineIn` 或 `schema.DefineTemporary` 完成初始化。指针方法提升会自动绑定内嵌的 `Table`——无需手写 `d.Build()`，若遗漏内嵌 `schema.Table` 将在编译期直接报错。

初始化回调中的 `*schema.Def[C]` 提供 Go 1.27 具体类型泛型方法（`Col[T any]`、`Materialized[T any]`、`Alias[T any]`、`Ephemeral[T any]`），直接从 `schema` 类型描述符推导 `T`。

```go id="ch04-schema-ddl" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapFinalizable]
	ProbeID          schema.Col[string]
	Version          schema.Col[uint64]
	Source           schema.EphemeralCol[string]
	NormalizedSource schema.ComputedCol[string]
}

var probes = schema.DefineIn("telemetry", "probes", func(t *probesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
	t.Version = d.Col("version", schema.UInt64())
	t.Source = d.Ephemeral("source", schema.String())
	t.NormalizedSource = d.Materialized("normalized_source", schema.String(), expr.Lower(t.ProbeID))
	d.Engine(schema.ReplacingMergeTree(t.Version))
	d.OrderBy(t.ProbeID)
})

func main() {
	ddl, err := probes.CreateDDL(true)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ddl)
}
```

同一张表在查询中出现多次（例如自连接）时，调用 `t.As("alias")`。它会以零反射方式返回全新 `Self`，自动将所有列字段重绑到 `"alias"` 并分配独立 `SourceID`。[连接与可空性](08-joins-and-nullability.md)

## 列角色与修饰符

| Go 类型 | 声明方式（`*schema.Def[C]`） | 编译期权限 |
| --- | --- | --- |
| `schema.Col[T]` | `d.Col[T any](name, typ, opts...)` | 可读（内嵌 `expr.Expr[T]`：`.Eq`、`.Gt`、`.As`、`.Asc`、`.Cast[U]`）且可写（实现 `schema.InsertCol[T]`，提供 `.Set`、`.SetDefault`、`.SetOptional`）。 |
| `schema.ComputedCol[T]` | `d.Materialized[T any](name, typ, ex, opts...)` · `d.Alias[T any](name, typ, ex, opts...)` | 只读（内嵌 `expr.Expr[T]`）。不实现 `schema.InsertColumn` 且无 `.Set`——编译期拦截 `InsertInto` 与 `InsertBlock.Col` 写入。 |
| `schema.EphemeralCol[T]` | `d.Ephemeral[T any](name, typ)` | 只写（实现 `schema.InsertCol[T]`，提供 `.Set`、`.SetDefault`、`.SetOptional`）。不内嵌 `expr.Expr[T]` 也不实现 `expr.AnyExpr`——编译期拦截 `Select`、`Where` 与 `OrderBy` 读取。 |

列级 DDL 修饰符通过 `schema.ColOption` 附加：

- `schema.Default(expr.AnyExpr)`：声明列 `DEFAULT` 表达式（DDL 常量使用 `expr.Lit`）。
- `schema.Codec(codecs...)`：声明压缩编解码链，支持 `schema.DoubleDelta`、`Delta`、`Gorilla`、`FPC`、`T64`、`LZ4`、`LZ4HC`、`ZSTD(level...)` 与 `CustomCodec(name, args...)`。

## 引擎与 3 档开放能力模型

`schema` 不再把几十种具体引擎硬编码进 `Query` 泛型参数，而是收敛为 3 个实现 `schema.Cap` 的开放能力标记：

| 能力标记 | 约束接口 | 允许的查询修饰符 | 代表引擎 |
| --- | --- | --- | --- |
| `schema.CapPlain` | `Cap` | 仅标准 SQL（编译期拒绝 `PREWHERE`、`SAMPLE`、`FINAL`） | `Memory()`、`View()`、`LogEngine()`、`TinyLog()`、`StripeLog()`、`NullEngine()` |
| `schema.CapMergeTree` | `MergeTreeCap` | `Pipe(query.Prewhere, ...)` 与 `Pipe(query.Sample, ...)`（编译期拒绝 `FINAL`） | `MergeTree()`、`ReplicatedMergeTree(zkPath, replica)`、`SharedMergeTree()`、`Distributed(MergeTree(), cfg)` |
| `schema.CapFinalizable` | `MergeTreeCap` 与 `FinalizableCap` | `Pipe(query.Prewhere, ...)`、`Pipe(query.Sample, ...)` 以及 `Pipe(query.Final)` | `ReplacingMergeTree`、`SummingMergeTree`、`AggregatingMergeTree`、`CollapsingMergeTree`、`VersionedCollapsingMergeTree`、`CoalescingMergeTree`（含 `Replicated*`、`Shared*` 与 `Distributed[CapFinalizable]`） |

### 能力透传的 `Distributed` 与开放 `CustomEngine`

- **`schema.Distributed[C Cap](local Engine[C], cfg DistConfig) Engine[C]`**：精确透传底层本地引擎的能力标记 `C`。本地开发使用的 `ReplacingMergeTree()` 与生产集群使用的 `Distributed(SharedReplacingMergeTree(), cfg)` 拥有完全一致的 Go 类型 `schema.Table[MyTable, schema.CapFinalizable]`。
- **`schema.CustomEngine[C Cap](engineSQL string, colRefs ...EngineColRef) Engine[C]`**：向任意定制或未来新增的 ClickHouse 引擎开放能力模型，同时保留 `C` 能力门控与引擎列引用校验。

按源修饰符 `schema.Final(tbl)`（要求 `FinalizableCap`）与 `schema.Sample(tbl, ratio, offset...)`（要求 `MergeTreeCap`）返回 `schema.ModifiedTable[C]`，在 `JOIN` 和 `cksql` 模板中零反射保留 `FINAL`/`SAMPLE`。

## 表子句、索引、投影与 TTL

在 `schema.Define` 回调中通过 `*schema.Def[C]` 配置表级子句：

| `*schema.Def[C]` 方法 | ClickHouse DDL 子句 |
| --- | --- |
| `d.Engine(e Engine[C])` | `ENGINE = ...`（校验引擎引用的列归属与类型） |
| `d.OrderBy(cols...)` | `ORDER BY ...` |
| `d.PartitionBy(ex)` | `PARTITION BY ...` |
| `d.PrimaryKey(cols...)` | `PRIMARY KEY ...` |
| `d.SampleBy(ex)` | `SAMPLE BY ...` |
| `d.Index(idx IndexDef)` | `INDEX ...`，支持 `schema.SkipIndex(...)`、`schema.TextIndex(name, col, TextIndexConfig{...})`（ClickHouse 26.x 原生 `TYPE text`）与 `schema.VectorIndex(name, col, VectorIndexConfig{...})`（`TYPE vector_similarity`） |
| `d.Projection(p ProjectionDef)` | `PROJECTION name (SELECT ... [GROUP BY ...] [ORDER BY ...])`，由 `schema.Projection(name, exprs...)` 构造（支持虚拟列 `schema.PartOffset()` `_part_offset`） |
| `d.TTL(rules...)` | `TTL ...`，支持 `schema.TTLDelete`、`TTLToDisk`、`TTLToVolume`、`TTLRecompress` |
| `d.Settings(kvs...)` | `SETTINGS ...`，由 `schema.Setting(key, val)` 构造 |

## `Table` 上的 DDL 方法

每张内嵌 `schema.Table[Self, C]` 的表结构体均继承以下方法：

- `CreateDDL(ifNotExists ...bool) (string, error)`
- `CreateTemporaryDDL(ifNotExists ...bool) (string, error)`（拒绝带数据库前缀的表，因 ClickHouse 临时表属于会话作用域）
- `DropDDL(ifExists ...bool) (string, error)`
- `Validate() error`、`Columns() []ColumnMeta`、`TableName()`、`Database()`、`AliasName()`、`Temporary()`、`SourceID()`

通过 `ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl})` 执行编译后的 DDL，或直接将临时表交给 `session.CreateTemporaryTable(ctx, tbl)` 实现自动 LIFO 清理。[DDL、迁移与 `ckadmin`](12-ddl-and-migrations.md)
