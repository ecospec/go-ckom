# 安装

在 Go 1.27+ 模块中添加 go-ckom v2，即可定义 ClickHouse 表模式、零传输依赖地编译参数化 SQL 计划，并通过 Native TCP、HTTP(S)、`database/sql` 或第三方 ClickHouse 驱动执行。连接服务器前，可以先离线编译一条查询来验证安装。

<!-- src:docs/src/en/01-installation.md:3948b68f -->

## 环境要求

使用 Go 1.27 或更高版本。go-ckom v2 依赖 Go 1.27 具体类型泛型方法（`Query[C].Pipe[A any]`、`Expr[T].Cast[U any]`、`(*Def[C]).Col[T any]`、`(*InsertBlock).Col[T any]`、`(*Binder[R]).Bind[T any]`）以及 `iter.Seq2`。ClickHouse 兼容性契约覆盖 ClickHouse 24.x–26.x，Native TCP 客户端协议修订号为 `54460`。具体引擎、类型、事务与序列化模式的支持情况取决于服务器版本与配置。[兼容性与基准测试](20-compatibility-and-benchmarks.md)

根模块 `go.mod` 零外部依赖（`go 1.27`，零条 `require` 指令），且支持 `CGO_ENABLED=0` 全量构建。在源码工作区中运行 `make check-zerodep` 和 `make check-dag` 可校验这两项约束。[架构文档](../../architecture.md) · [第三方声明](../../../THIRD_PARTY_NOTICES.md)

## 添加模块

在需要导入 go-ckom 的模块目录中运行（若在空目录起步，先执行 `go mod init example.com/telemetry`）：

```sh
go get github.com/ecospec/go-ckom
```

## 包总览

以下所有包均位于 `github.com/ecospec/go-ckom` 下，遵循严格 4 层单向 DAG：

| 层级 | 包或命令 | 职责 |
| --- | --- | --- |
| 根锚点 | `.`（`ckom`） | 零导入根锚点，仅导出 `Version` |
| Layer 1 | `cktype` | ClickHouse 精确 Go 值类型（`Decimal`、`Int128/256`、`UInt128/256`、`Date`/`Date32`、`Ticks64`、`UUID`、2 态 `Nullable[T]`、3 态 `Optional[T]`、`JSONDoc`、`Variant`、`Dynamic`、`QBit[T]`、`AggState[T]`） |
| Layer 2a | `expr` | 不可变 `Expr[T]`、`Bool`、`Agg[T]`、`Window[T]`、种类约束函数、组合式聚合、`JSONPath`、Keyset 分页与懒求值动态过滤 |
| Layer 2b | `schema` | 指针提升自动绑定的 `Define`/`DefineIn`/`DefineTemporary`、3 档开放 `Engine[C]`、列读写角色（`Col`、`ComputedCol`、`EphemeralCol`）、ClickHouse 类型描述符与 DDL 编译器 |
| Layer 3a | `query` | 不可变 `Query[C]`、`Pipe[A any]`/`PipeWhen`/`Apply`、CTE、`InsertInto`/`BatchSpec` 与驱动无关的 `CompiledPlan` |
| Layer 3b | `cksql` | 编译期常量 `SQL` 与编译器密封 `Embed(embed.FS, ...)` 模板，直接生成 `query.CompiledPlan` |
| Layer 3c | `ckadmin` | 纯编译 `LightweightDelete`、`AlterDelete`、`AlterUpdate`、`Optimize`、`DropPartition`、`ReplacePartition`、`KillQuery` 与显式事务语句 |
| Layer 4 | `ckexec` | 开放 `Executor`/`BatchExecutor`/`SessionExecutor`、5 级读栈、`InsertBlock`、`InsertStructs`、固定 `Session` + `RunInTx`、`QueryPlugin` 与 `NewSlogPlugin` |
| Layer 4 | `ckexec/native`、`ckexec/ckhttp`、`ckexec/stdsql`、`ckexec/ckotel` | 内置零依赖 Native TCP 与 HTTP(S) 驱动、全仓唯一 `database/sql` 适配器、零依赖 W3C/OTel 遥测契约 |
| 工具 | `cmd/ckgen` | 可选模式行类型与类型化 `InsertBlock` 代码生成器 |

第三方适配器隔离在 `contrib/` 独立 Go 模块中，保证根模块用户不会引入任何外部依赖：

- `github.com/ecospec/go-ckom/contrib/otel`：OpenTelemetry Go SDK 追踪与指标插件。[插件、`log/slog` 与 OpenTelemetry](15-plugins-and-otel.md)
- `github.com/ecospec/go-ckom/contrib/clickhousev2`：`clickhouse-go/v2` `driver.Conn` 与 `BuildWireCall` 适配模块。[`ckexec/stdsql` 与外部驱动](17-stdsql-and-external-drivers.md)
- `github.com/ecospec/go-ckom/contrib/chgo`：`ch-go` `*ch.Client` / `*chpool.Pool` 与 `BuildProtoQuery` 适配模块。[`ckexec/stdsql` 与外部驱动](17-stdsql-and-external-drivers.md)

## 离线验证

将下面代码保存为 `main.go` 并执行 `go run .`。Layers 1–3 不导入任何网络传输包即可完成离线编译，输出携带 `{ckp_1:String}` 占位符的参数化 ClickHouse SQL。

```go id="ch01-verify" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ProbeID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	d.Engine(schema.Memory())
})

func main() {
	plan, err := query.From(probes).
		Select(probes.ProbeID).
		Where(probes.ProbeID.Eq("alpha")).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

继续前往[快速上手](02-quickstart.md)，连接 ClickHouse 并执行首次写入与查询。
