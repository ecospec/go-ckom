# go-ckom

[English](README.md)

go-ckom 是 Go 的 ClickHouse 查询与建模库，提供类型化接口。用 Go 定义表、构建参数化 SQL，再用 Native TCP 或 HTTP(S) 读写 ClickHouse 数据。

- 用模式 DSL 定义列、键、视图，以及 MergeTree、Memory 等表引擎。
- 构建带连接、CTE 和 `fn` 聚合函数的类型化查询。需要 ClickHouse 专用语法时，用 `cksql` 组合 SQL 片段、验证标识符并绑定值。
- 用 Native TCP 或采用 Native 格式的 HTTP 流式读取结果、批量写入列式数据。HTTP 也支持 `JSONEachRow` 等按行组织的格式。
- 用 `RunInSession` 在同一个会话中创建、查询和清理临时表。
- 用生命周期插件、`slog` 和零依赖的 `otel` 追踪接口为查询插桩。可选模块 `contrib/otel` 提供 OpenTelemetry 桥接。
- 用 `sqlcompat` 接入 `database/sql` 工具，或执行非事务迁移。用 `cmd/ckgen` 从 Go 模式声明生成可选的行类型和类型化批处理辅助函数。

<!-- src:README.md:a7987a8b -->

## 安装

```sh
go get github.com/MunMunMiao/go-ckom
```

使用 Go 1.27 或更高版本。ClickHouse 兼容性契约覆盖 24.x–26.x，Native 客户端修订号为 `54460`。实测使用 ClickHouse `26.3.76.2`（服务器修订号为 `54583`，Docker 镜像为 `clickhouse/clickhouse-server:26.3`）。引擎、类型和序列化特性的支持取决于服务器版本和设置。

根模块没有外部依赖。`go.mod` 声明了 `go 1.27`，没有任何 `require` 指令。`make check-zerodep` 在 `GOWORK=off` 和 `CGO_ENABLED=0` 下检查模块依赖图并构建根模块。OpenTelemetry SDK v1.47.0 由独立模块 `github.com/MunMunMiao/go-ckom/contrib/otel` 引入。[架构与模块边界](docs/architecture.md#1-zero-external-dependency-philosophy-and-package-dag)

## 快速上手

把下面的程序保存为 Go 模块中的 `main.go`，再运行 `go run .`。程序默认连接 `http://127.0.0.1:8123`。如果要换连接地址或凭据，设置 `CKOM_DSN`。ClickHouse 用户需要有创建临时表的权限。

```go id="readme-quickstart" kind="program"
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := ckom.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	builder := ckom.NewTableBuilder("probes", ckom.NewMemory())
	probeID := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(builder, ckom.Column("signal", ckom.Decimal(20, 5)))
	recordedAt := ckom.AddColumn(builder, ckom.Column("recorded_at", ckom.DateTime64(3, "UTC")))
	probes := builder.Build(ckom.TableOptions{Temporary: true})
	start := cktype.MustParseDateTime64("2026-01-01T00:00:00.000Z", 3)

	total := ckom.As(fn.SumDecimal(signal), "total")
	query := ckom.From(probes).Where(ckom.Gte(recordedAt, start)).
		GroupBy(probeID).OrderBy(ckom.Desc(total), ckom.Asc(probeID)).Limit(10).
		Select2(probeID, total)
	compiled, err := query.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(compiled.Statement)

	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]ckom.Row2[string, cktype.Decimal], error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}
		insert := ckom.Insert(probes).
			Values(ckom.Value(probeID, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("1.10001")), ckom.Value(recordedAt, start)).
			Values(ckom.Value(probeID, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("2.20002")), ckom.Value(recordedAt, start))
		if err := insert.Exec(ctx, session); err != nil {
			return nil, err
		}
		return query.All(ctx, session)
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.V1, row.V2.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

`ToSQL` 生成参数化语句，程序会打印这条语句。`All` 绑定时间戳，在临时表所属的会话中执行查询，返回精确的 Decimal 合计值。

```text
alpha 3.30003
```

## 选择连接方式

| 连接方式 | 怎么打开 | 适用场景 |
| --- | --- | --- |
| Native TCP | 用 `ckom.OpenDSN` 连接 `clickhouse://127.0.0.1:9000`，启用 TLS 时用 `clickhouses://` | 类型化批处理、Native 数据块，以及绑定到同一个套接字的会话 |
| HTTP(S) | 用 `ckom.OpenDSN` 连接 `http://127.0.0.1:8123`，启用 TLS 时用 `https://` | HTTP 代理、Native 或按行组织的格式，以及绑定到同一个端点的 HTTP 会话 |
| `database/sql` | 将现有的 `*ckom.Client` 交给 `sqlcompat.OpenDB` | 可走任一种传输，适用于需要 `*sql.DB` 的工具、标量查询和非事务迁移 |

## 测试与基准结果

实测套件使用 ClickHouse `26.3.76.2`（修订号 `54583`）。堆内存数据来自 100 万行流式读取测试，取采样记录中的最大增量。[端到端测试指南](e2e/README.md)

| 检查项 | 记录结果 |
| --- | --- |
| 根模块的单元测试和集成测试 | 19 个包共通过 1,819 项检查，语句覆盖率合计为 96.7% |
| `contrib/otel` | 通过 16 项检查，覆盖率为 100.0% |
| 端到端实测 · `CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 通过 1,014 项断言（104 项顶层测试、910 项子测试） |
| 代理、HTTPS、Native TLS 和 mTLS · `bash ./e2e/run-proxy.sh` | 通过 23 项断言（4 项顶层测试、19 项子测试） |
| `TestLoadStreamingMillion` | HTTP 耗时 3.94 s，堆内存增长 2.76 MB。Native 耗时 6.68 s，堆内存增长 2.54 MB。 |

实测基准使用 Apple M1 Max（`darwin/arm64`）、`ckom-bench-26-3`，运行参数为 `-benchtime=2x -benchmem`。每次操作处理 100,000 行。写入测试使用会话内的 `ENGINE = Null` 表。读取测试使用相同的投影，各 API 构造结果行和转换数据的工作量不同。[基准测试指南](e2e/bench/README.md)

| 方式 | 写入行数/秒 | 读取行数/秒 |
| --- | ---: | ---: |
| go-ckom Native `TypedBatch` / Native `ScanStructs` | 642,609（155.6 ms） | 578,469（172.9 ms） |
| go-ckom Native `BatchWriter` / Native `RowBinder` | 346,620 | 268,448 |
| go-ckom HTTP Native 格式 | 346,407 | |
| go-ckom HTTP `JSONEachRow` 写入 / HTTP JSON 读取 | 48,618 | 160,863 |
| go-ckom `sqlcompat`（Native 传输） | 14,810 | 680,284（147.0 ms） |
| go-ckom `sqlcompat`（HTTP 传输） | 15,060 | 256,732 |
| `clickhouse-go/v2` Native `PrepareBatch` + `Append` / Native `Query` | 1,009,339（99.1 ms） | 2,101,320（47.6 ms） |
| `clickhouse-go/v2` `database/sql` `OpenDB` | 935,269 | 1,149,260 |

## 文档

- [英文参考手册（完整版）](docs/reference.md) · [简体中文参考手册](docs/zh-hans/reference.md)
- [安装](docs/reference/01-installation.md) · [兼容性与基准测试](docs/reference/20-compatibility-and-benchmarks.md)
- [架构与工程决策记录](docs/architecture.md) · [文档风格指南](docs/src/STYLE.md)
- [示例目录（18 个可运行示例）](docs/examples/index.md) · [`examples/`](examples/decimal-sum/README.md)
- [LLM 索引（`llms.txt`）](docs/llms.txt) · [完整文档合集（`llms-full.txt`）](docs/llms-full.txt)
- [端到端测试指南](e2e/README.md) · [基准测试指南](e2e/bench/README.md)

## 许可证

[许可证（Apache-2.0）](LICENSE)。上游许可证原文和署名信息见 [`LICENSES/`](LICENSES/) 和 [第三方声明](THIRD_PARTY_NOTICES.md)。
