# go-ckom

[English](README.md)

go-ckom v2 是面向 Go 1.27+ 的**泛型优先 ClickHouse SQL 构建器**与模块化执行工具库。用普通 Go 结构体定义 ClickHouse 表，结合编译期引擎能力与列读写角色校验构建不可变参数化 SQL，再通过内置 Native TCP、HTTP(S)、`database/sql` 或第三方 ClickHouse 驱动执行编译产物。

- **ClickHouse SQL 构建器优先**：Layers 1–3（`cktype`、`expr`、`schema`、`query`、`cksql`、`ckadmin`）纯编译生成不可变的 `query.CompiledPlan` 与 `query.InsertSpec`，不依赖任何网络传输、`net/http`、`database/sql`、`log/slog` 或 `unsafe`。
- **根模块 `go.mod` 零外部依赖**：声明 `go 1.27`，零条 `require` 指令，支持 `CGO_ENABLED=0` 全量构建。第三方适配桥接（`contrib/otel`、`contrib/clickhousev2`、`contrib/chgo`）隔离在独立子模块中。
- **Go 1.27 具体类型泛型方法**：`Query[C].Pipe[A any]`、`Expr[T].Cast[U any]`、`Expr[T].TryCast[U any]`、`(*Def[C]).Col[T any]`、`(*InsertBlock).Col[T any]` 与 `(*Binder[R]).Bind[T any]` 均在编译期强类型检查，零 `any` 装箱。
- **严格 4 层单向 DAG**：由 `make check-dag`、`architecture_test.go` 与 `golangci-lint` 的 `depguard` 规则持续强制校验。
- **解耦的 Layer 4 执行层（`ckexec`）**：开放未密封的 `Executor`/`BatchExecutor` 接口、5 级类型化读栈（`Scalar`、`ScanStructs`、`QueryMapped`/`ReadInto`/`StreamMapped`、零拷贝 `ReadBlocks`、`QueryDynamic`）、可复用列式 `InsertBlock`、一等 `ctx` 取消终止（`ClientCancel` / `KILL QUERY`）、支持 LIFO 临时表清理与显式 `RunInTx` 事务的固定会话，以及 `log/slog` 与分层 OpenTelemetry（`ckexec/ckotel` + `contrib/otel`）。

<!-- src:README.md:26d4e54e -->

## 架构与包总览

| 层级 | 包路径 | 职责 |
| --- | --- | --- |
| 根锚点 | `github.com/ecospec/go-ckom` | 零导入根模块锚点（`Version`） |
| Layer 1 | `cktype` | ClickHouse 精确 Go 值类型（`Decimal`、`Int128/256`、`UInt128/256`、`Date`/`Date32`、`Ticks64`、`UUID`、2 态 `Nullable[T]`、3 态 `Optional[T]`、`JSONDoc`、`Variant`、`Dynamic`、`QBit[T]`、`AggState[T]`） |
| Layer 2a | `expr` | 不可变 `Expr[T]`、`Bool`、`Agg[T]`、`Window[T]`、种类约束函数、组合式聚合、`JSONPath`、Keyset 游标与懒求值动态过滤（`Opt`、`OptSlice`、`RequiredSlice`、`When`） |
| Layer 2b | `schema` | 指针提升自动绑定的 `Define` / `DefineTemporary`、3 档开放 `Engine[C]`（`CapPlain`、`CapMergeTree`、`CapFinalizable`、能力透传 `Distributed[C]`）、列角色（`Col`、`ComputedCol`、`EphemeralCol`）、类型描述符与 DDL |
| Layer 3a | `query` | 不可变 `Query[C]`、`Pipe[A any]` / `PipeWhen` / `Apply`、CTE（普通、标量、递归）、`InsertInto` / `BatchSpec` 与驱动无关的 `CompiledPlan` |
| Layer 3b | `cksql` | 编译期常量 `SQL` 与编译器密封 `Embed(embed.FS, ...)` 模板，直接输出 `query.CompiledPlan` |
| Layer 3c | `ckadmin` | 纯编译 `LightweightDelete`、`AlterDelete`、`AlterUpdate`、`Optimize`、`DropPartition`、`ReplacePartition`、`KillQuery` 与显式事务语句 |
| Layer 4 | `ckexec` | 开放 `Executor`/`BatchExecutor`/`SessionExecutor`、5 级读栈、`InsertBlock`、`InsertStructs`、`RunInSession` + `RunInTx`、`QueryPlugin` 与 `NewSlogPlugin` |
| Layer 4 | `ckexec/native`、`ckexec/ckhttp`、`ckexec/stdsql`、`ckexec/ckotel` | 内置零依赖 Native TCP 与 HTTP(S) 驱动、全仓唯一 `database/sql` 桥接（`Compile`、`Wrap`、`OpenDB`）、零依赖 W3C/OTel 契约 |
| 独立子模块 | `contrib/otel`、`contrib/clickhousev2`、`contrib/chgo` | 拥有独立 `go.mod` 的 OpenTelemetry Go SDK、`clickhouse-go/v2` 与 `ch-go` 桥接模块 |
| 工具 | `cmd/ckgen` | 可选模式行类型与类型化 `InsertBlock` 代码生成器 |

## 安装

```sh
go get github.com/ecospec/go-ckom
```

需要 Go 1.27 或更高版本。ClickHouse 兼容性契约覆盖 24.x–26.x，Native TCP 客户端修订号为 `54460`。在源码工作区中运行 `make check-zerodep` 和 `make check-dag` 可验证零外部依赖与分层隔离。[架构文档](docs/architecture.md) · [公共 API 参考](docs/api.md)

## 快速上手

保存为 `main.go` 并运行 `go run .`。程序使用 `schema.DefineTemporary` 定义一张 `ReplacingMergeTree` 临时表，通过 `query.From(...).Pipe(query.Final)` 构建带 `FINAL` 的类型化聚合查询，先打印参数化 SQL，再在固定会话中建表、写入并扫描结果，退出时按 LIFO 逆序自动删除临时表。设置 `CKOM_DSN` 可指定其他端点（默认 `http://127.0.0.1:8123`）。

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

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Version    schema.Col[uint64]
	DayBucket  schema.ComputedCol[cktype.Date]
}

var Probes = schema.DefineTemporary("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	t.Version = d.Col("version", schema.UInt64())
	t.DayBucket = d.Materialized("day_bucket", schema.Date(), expr.ToDate(t.RecordedAt))
	d.Engine(schema.ReplacingMergeTree(t.Version))
	d.OrderBy(t.ProbeID, t.RecordedAt)
})

type ProbeSummary struct {
	ProbeID string         `db:"probe_id"`
	Total   cktype.Decimal `db:"total"`
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := ckhttp.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	since := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	total := expr.Sum(Probes.Signal).As("total")
	q := query.From(Probes).
		Pipe(query.Final).
		Select(Probes.ProbeID, total).
		Where(Probes.RecordedAt.Gte(since)).
		GroupBy(Probes.ProbeID).
		OrderBy(total.Desc(), Probes.ProbeID.Asc()).
		Limit(10)

	plan, err := q.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(plan.Statement)

	rows, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, s *ckexec.Session) ([]ProbeSummary, error) {
		if err := s.CreateTemporaryTable(ctx, Probes); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(Probes).
			Row(Probes.ProbeID.Set("alpha"), Probes.Signal.Set(cktype.MustParseDecimal("1.10001")), Probes.RecordedAt.Set(since), Probes.Version.Set(1)).
			Row(Probes.ProbeID.Set("alpha"), Probes.Signal.Set(cktype.MustParseDecimal("2.20002")), Probes.RecordedAt.Set(since.Add(time.Second)), Probes.Version.Set(1)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, s, insPlan); err != nil {
			return nil, err
		}
		res, err := ckexec.ScanStructs[ProbeSummary](ctx, s, q)
		return res.Rows, err
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.ProbeID, row.Total.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

## 核心工作流：`cksql`、`ckadmin`、列式读写、会话事务与可观测性

下面的包可直接通过根模块编译，涵盖常见生产路径：

- 编译期常量 `cksql.SQL` 与编译器密封 `cksql.Embed(embed.FS, ...)`，保留 `schema.Final(tbl)`。
- 纯编译 `ckadmin.LightweightDelete`（强制校验非省略、非污染 `WHERE`）与搭配 `ckexec.WithQueryID` 使用的 `ckadmin.KillQuery`。
- 预编译 `ckexec.Bind` + `ReadInto` / `StreamMapped`、零拷贝 `ReadBlocks`（`ColSlice`），以及使用 Go 1.27 泛型方法 `ib.Col(col)` 的可复用列式 `InsertBlock`。
- 基于 `RunInSession` 的固定会话、LIFO 临时表清理与显式 `s.RunInTx` 事务会话。
- 结构化 `log/slog`（`ckexec.NewSlogPlugin`）与零依赖 OpenTelemetry 契约（`ckotel.NewTracingPlugin` / `ckotel.NewMetricsPlugin`；接入 OpenTelemetry Go SDK 时使用 `github.com/ecospec/go-ckom/contrib/otel`）。

```go id="readme-workflows" kind="package"
package workflows

import (
	"context"
	"embed"
	"errors"
	"log/slog"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type EventsTable struct {
	schema.Table[EventsTable, schema.CapFinalizable]
	EventID    schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
}

var Events = schema.Define("events", func(t *EventsTable, d *schema.Def[schema.CapFinalizable]) {
	t.EventID = d.Col("event_id", schema.String())
	t.Amount = d.Col("amount", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.EventID, t.RecordedAt)
})

type EventRow struct {
	EventID string
	Amount  cktype.Decimal
}

var eventRowPlan = ckexec.Bind(func(b *ckexec.Binder[EventRow], r *EventRow) {
	b.Bind(Events.EventID, &r.EventID)
	b.Bind(Events.Amount, &r.Amount)
})

// Compile constant SQL, compiler-sealed //go:embed SQL, and ckadmin mutations/KILL QUERY.
func CompilePlans(sqlFS embed.FS, since time.Time, queryID string) (query.CompiledPlan, query.CompiledPlan, query.CompiledPlan, query.CompiledPlan, error) {
	inlinePlan, err := cksql.SQL(
		"SELECT event_id FROM ? WHERE recorded_at >= ?",
		schema.Final(Events), cksql.Param(schema.DateTime64(3, "UTC"), since),
	).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	// Caller declares //go:embed queries/events.sql on sqlFS; non-embed fs.FS fails at compile time.
	embedPlan, err := cksql.Embed(sqlFS, "queries/events.sql", schema.Final(Events)).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	delPlan, err := ckadmin.LightweightDelete(Events, Events.RecordedAt.Lt(since)).
		InPartitionID("202601").
		LightweightDeletesSync(1).
		ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	killPlan, err := ckadmin.KillQuery(queryID).Sync().ToSQL()
	return inlinePlan, embedPlan, delPlan, killPlan, err
}

// High-throughput reads (ReadInto, StreamMapped, ReadBlocks) and reusable InsertBlock writes.
func ColumnarIO(ctx context.Context, drv ckexec.Executor, bx ckexec.BatchExecutor, ids []string, amounts []cktype.Decimal, times []time.Time) error {
	spec, err := query.InsertInto(Events).Columns(Events.EventID, Events.Amount, Events.RecordedAt).BatchSpec()
	if err != nil {
		return err
	}
	ib, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { _ = ib.Close() }()

	idW, err := ib.Col(Events.EventID)
	if err != nil {
		return err
	}
	amtW, err := ib.Col(Events.Amount)
	if err != nil {
		return err
	}
	tsW, err := ib.Col(Events.RecordedAt)
	if err != nil {
		return err
	}
	idW.AppendSlice(ids)
	amtW.AppendSlice(amounts)
	tsW.AppendSlice(times)
	if err := ib.Flush(ctx); err != nil {
		return err
	}
	if err := ib.Commit(ctx); err != nil {
		return err
	}

	q := query.From(Events).
		Pipe(query.Final).
		Select(Events.EventID, Events.Amount).
		Where(expr.When(len(ids) > 0, func() expr.Bool { return Events.EventID.In(ids...) }))

	var reuse []EventRow
	if _, err := ckexec.ReadInto(ctx, drv, q, eventRowPlan, &reuse, ckexec.WithQueryID("events-read")); err != nil {
		return err
	}
	for _, err := range ckexec.StreamMapped(ctx, drv, q, eventRowPlan) {
		if err != nil {
			return err
		}
		break // early break cancels the stream cleanly
	}
	_, err = ckexec.ReadBlocks(ctx, drv, q, func(blk ckexec.ColumnBlock) error {
		_, _ = ckexec.ColSlice(blk, Events.EventID)
		return nil
	})
	return err
}

// Open a Native TCP client with slog + ckotel plugins and run an explicit transaction session.
func OpenAndRunTx(ctx context.Context, dsn string, logger *slog.Logger, tracer ckotel.Tracer, metrics ckotel.MetricsRecorder, stmt query.CompiledPlan) (err error) {
	client, err := native.OpenDSN(ctx, dsn,
		native.WithPlugins(
			ckexec.NewSlogPlugin(logger),
			ckotel.NewTracingPlugin(tracer),
			ckotel.NewMetricsPlugin(metrics),
		),
	)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	_, err = ckexec.RunInSession(ctx, client, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.Run(ctx, tx, stmt)
			return err
		})
	})
	return err
}
```

## 选择驱动路径

| 方式 | 包 | 适用场景 |
| --- | --- | --- |
| 内置 Native TCP | `ckexec/native`（`native.OpenDSN` / `native.Open`） | 零依赖 Native TCP 连接池、列式 `InsertBlock`、物理套接字租约会话与 `ClientCancel` |
| 内置 HTTP(S) | `ckexec/ckhttp`（`ckhttp.OpenDSN` / `ckhttp.Open`） | 零依赖 HTTP(S)、代理、`Native` / `JSON` / `JSONEachRow` / `RowBinaryWithNamesAndTypes`、带标签 `__exception__` 检测、FIFO 命名会话 |
| `database/sql` | `ckexec/stdsql`（`stdsql.Compile`、`stdsql.Wrap`、`stdsql.OpenDB`） | 全仓唯一 `database/sql` 入口：零包装 SQL 下沉、封装 `*sql.DB`（保留 `WITH TOTALS`），或向 Goose 迁移工具提供 `*sql.DB` |
| `clickhouse-go/v2` | `contrib/clickhousev2`（`clickhousev2.Wrap`、`BuildWireCall`） | 独立子模块，桥接既有 `driver.Conn` 并注入预格式化 `NativeText` 参数 |
| `ch-go` | `contrib/chgo`（`chgo.Wrap`、`BuildProtoQuery`） | 独立子模块，桥接既有 `*ch.Client` / `*chpool.Pool` 并输出 FieldDump 安全 `proto.Parameter` |

## 开发与验证命令

在仓库根目录执行：

```sh
make test:unit       # 离线单元与集成测试（含 -race 与 -tags=purego，0 容器）
make test:e2e        # 基于 Native TCP 与 HTTP(S) 的 ClickHouse 端到端实机套件
make lint            # golangci-lint v2 静态检查与 depguard 分层守护
make check-dag       # 验证 Layers 1-3 零传输、database/sql 或 log/slog 依赖
make check-zerodep   # 验证根 go.mod 零 require 指令且支持 CGO_ENABLED=0 构建
make docs-check      # 校验 docgen 产物、中英文同步、相对链接与 Go 代码块编译
```

## 文档

- [英文参考手册（完整版）](docs/reference.md) · [简体中文参考手册](docs/zh-hans/reference.md)
- [公共 API 参考（全层级与 Go 1.27 泛型方法）](docs/api.md)
- [安装](docs/reference/01-installation.md) · [兼容性与基准测试](docs/reference/20-compatibility-and-benchmarks.md)
- [架构与工程决策记录](docs/architecture.md) · [文档风格指南](docs/src/STYLE.md)
- [示例目录（18 个可运行示例）](docs/examples/index.md) · [`examples/`](examples/decimal-sum/README.md)
- [LLM 索引（`llms.txt`）](docs/llms.txt) · [完整文档合集（`llms-full.txt`）](docs/llms-full.txt)
- [端到端测试指南](e2e/README.md) · [基准测试指南](e2e/bench/README.md)

## 许可证

[许可证（Apache-2.0）](LICENSE)。上游许可证原文和署名信息见 [`LICENSES/`](LICENSES/) 和 [第三方声明](THIRD_PARTY_NOTICES.md)。
