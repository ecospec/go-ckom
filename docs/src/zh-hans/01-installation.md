# 安装

在 Go 模块里加入 go-ckom，就可以定义 ClickHouse 模式、编译类型化查询，并用 HTTP 或 Native TCP 执行。连接服务器前，可以先编译一条查询来验证安装。

<!-- src:docs/src/en/01-installation.md:85bef375 -->

## 环境要求

使用 Go 1.27 或更高版本。ClickHouse 兼容性契约覆盖 24.x–26.x，Native 客户端修订号为 `54460`。实测记录对应 ClickHouse `26.3.76.2`，服务器修订号为 `54583`。要确认所用的引擎、类型和格式是否受支持，请查看服务器版本和设置。[兼容性与基准测试](20-compatibility-and-benchmarks.md)

根模块的 `go.mod` 没有外部依赖，库可以在 `CGO_ENABLED=0` 下构建。在源码目录运行 `make check-zerodep`，会用 `GOWORK=off` 检查模块依赖图，并禁用 CGO 构建根模块。[架构](../../architecture.md) · [第三方声明](../../../THIRD_PARTY_NOTICES.md)

## 添加模块依赖

在要导入 go-ckom 的 Go 模块中运行下面的命令。如果从空目录开始，先用 `go mod init example.com/telemetry` 创建模块。

```sh
go get github.com/ecospec/go-ckom
```

## 包与命令

以下路径都相对于 `github.com/ecospec/go-ckom`。

| 包或命令 | 用途 |
| --- | --- |
| 根包 `ckom` | 客户端、模式、类型化表达式、查询和插入构建器，以及语句执行 |
| `cktype` | Decimal、宽位整数、UUID、可为 NULL 的值等 ClickHouse 数据的 Go 表示 |
| `fn` | 类型化 SQL 函数、聚合函数、窗口函数和表函数 |
| `cksql` | SQL 片段、标识符和参数绑定 |
| `otel` | 零依赖的查询追踪插件及其追踪接口 |
| `sqlcompat` | `database/sql` 兼容适配器 |
| `ckadmin` | 管理类语句编译器，覆盖 `ALTER TABLE`、`DELETE`、授权和备份等语句 |
| `cmd/ckgen` | 模式与批处理代码生成命令 |

使用 SDK 的适配器位于独立的 Go 模块 `github.com/ecospec/go-ckom/contrib/otel` 中。这个模块负责引入 OpenTelemetry 依赖，因此应用导入根模块或其中的 `otel` 包时，依赖图中仍然只有标准库。[插件与 OpenTelemetry](15-plugins-and-otel.md)

## 无需服务器即可验证安装

把下面的程序保存为 `main.go`，再运行 `go run .`。`ToSQL` 会把构建好的查询编译成 SQL 语句，用带类型的占位符表示查询条件中的值。

```go id="ch01-verify" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom"
)

func main() {
	builder := ckom.NewTableBuilder("probes", ckom.NewMemory())
	id := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	probes := builder.Build()

	query, err := ckom.From(probes).Where(ckom.Eq(id, "alpha")).Select1(id).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(query.Statement)
}
```

按[快速上手](02-quickstart.md)连接 ClickHouse，执行第一条插入语句和查询。
