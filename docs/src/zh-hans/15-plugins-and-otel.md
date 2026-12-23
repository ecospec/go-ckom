# 插件、`log/slog` 与 OpenTelemetry

Layer 4 可观测性与 Layers 1–3 严格隔离（核心 SQL 构建层绝不导入 `log/slog` 或遥测包）。`ckexec` 提供零开销 `QueryPlugin` 生命周期与标准库 `NewSlogPlugin`；`ckexec/ckotel` 提供零依赖的 W3C Trace Context 与 OpenTelemetry Database Semantic Conventions 契约；独立子模块 `contrib/otel` 将其桥接到 OpenTelemetry Go SDK。

<!-- src:docs/src/en/15-plugins-and-otel.md:3b15c3d5 -->

## 零开销 `QueryPlugin` 生命周期

通过 `native.Config.Plugins` / `native.WithPlugins` 或 `ckhttp.Config.Plugins` / `ckhttp.WithPlugins`（以及 `contrib/{clickhousev2,chgo}` 的 `WithPlugins`）注册插件。

`ckexec.QueryPlugin` 实现 `Start(ctx context.Context, event ckexec.QueryStartEvent) ckexec.QueryScope`：

- `Start` 钩子按注册顺序执行；`Finish(ckexec.QueryFinishEvent)` 回调按**逆注册顺序**对每次操作精确执行一次——涵盖 `StreamMapped` 提前 `break`、`DynamicCursor.Close()` 以及前缀行之后发生流中异常的场景。
- 钩子与日志器 panic 均被隔离，不影响查询结果与其余 finish 回调完成（`REL-003`）。
- **零分配快路径**：未配置 logger 或 plugin 时，`ckexec.Observe` 立即返回，跳过 `QueryStartEvent` 构造、SQL 指纹计算与钩子分发。

## 使用标准库 `log/slog` 记录结构化日志

`ckexec.NewSlogPlugin(logger *slog.Logger, opts ...ckexec.SlogOption)` 仅依赖 Go 标准库 `log/slog`：

- **默认安全低基数**：仅记录 `op`、`transport`、`query_id`、`duration_ms`、`rows`、`bytes`、`execution_state`、`error_kind`、`ch_code`，并在 `ctx` 存在有效 W3C `TraceContext` 时自动附带 `trace_id` 与 `span_id`。默认**绝不记录**原始 SQL、参数值、凭据或响应体。
- **选项**：
  - `ckexec.WithSlogLevel(level)`——设置插件最低日志级别。
  - `ckexec.WithSlogUnsafeStatement(true)`——显式开启有界脱敏 SQL 记录（`RedactDiagnostic`）。
  - `ckexec.WithSlogUnsafeErrorDiagnostics(true)`——显式开启有界脱敏原始错误记录。
  - `ckexec.WithSlogMaxDiagnosticBytes(n)`——限制脱敏诊断文本字节上限（默认 `1024`，最大 `4096`）。

使用 `native.WithLogger(l)` 或 `ckhttp.WithLogger(l)` 会自动安装 `ckexec.NewSlogPlugin(l)`。

`query-plugins` 示例组合了自定义生命周期钩子、`ckexec.NewSlogPlugin` 与 `ckotel.NewMetricsPlugin`。[查询插件示例](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

## W3C Trace Context 传播

`ckexec.TraceContext`（在 `ckotel` 中别名为 `ckotel.TraceContext`）在 `ckexec`、`ckotel`、`NewSlogPlugin`、`ckexec/native` 与 `ckexec/ckhttp` 间统一传递 `TraceID`、`SpanID`、`TraceFlags` 与 `TraceState`：

- 使用 `ckotel.ParseTraceparent(tp, ts...)` 与 `ckotel.FormatTraceparent(tc)` 解析和格式化。
- 使用 `ckotel.ContextWithTrace(ctx, tc)` 与 `ckotel.TraceFromContext(ctx)` 读写上下文。
- HTTP(S) 通过 `traceparent` 与 `tracestate` 请求头透传有效追踪上下文。
- Native TCP 在 `ClientInfo` 中按 ClickHouse 每 64 位字字节序翻转规则编码并传递。

## 零依赖 OpenTelemetry 契约（`ckexec/ckotel`）

`github.com/ecospec/go-ckom/ckexec/ckotel` 在零外部依赖下遵循 OpenTelemetry Database Semantic Conventions（`db.system.name=clickhouse`、`db.operation.name`、`db.namespace`、`db.query.summary`、`db.response.status_code`、`db.response.returned_rows`、`network.peer.address`、`network.peer.port`、`error.type`）：

| `ckexec/ckotel` API | 职责 |
| --- | --- |
| `NewTracingPlugin(tracer, opts...)` | 通过 `ckotel.Tracer`（`Start(ctx, SpanStart) -> (ctx, Span)`）创建客户端 Span，并将 `span.TraceContext()` 注入 `ctx` 供线协议与 `slog` 关联（默认 `WithPropagateTraceContext(true)`）。 |
| `NewMetricsPlugin(rec, opts...)` | 通过 `ckotel.MetricsRecorder` 上报低基数 `ckotel.MetricObservation` 样本（绝不含原始 SQL 或 ID）。 |
| `Attribute` 构造器 | `StringAttr`、`IntAttr`、`Int64Attr`、`Float64Attr`、`BoolAttr`。 |
| 追踪与指标选项 | `WithTracingAttributes`、`WithMetricsAttributes`、`WithIncludeStatement`、`WithIncludeErrorDiagnostics`、`WithPropagateTraceContext`、`WithMaxDiagnosticBytes`。 |

```go id="ch15-slog-and-ckotel" kind="program"
package main

import (
	"context"
	"log/slog"
	"os"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
)

type logMetrics struct{ logger *slog.Logger }

func (m logMetrics) RecordQuery(ctx context.Context, obs ckotel.MetricObservation) {
	m.logger.InfoContext(ctx, "clickhouse_metric",
		"op", obs.Operation,
		"duration_ms", obs.Duration.Milliseconds(),
		"status", obs.Status.String(),
	)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	plugins := []ckexec.QueryPlugin{
		ckexec.NewSlogPlugin(logger),
		ckotel.NewMetricsPlugin(logMetrics{logger: logger}),
	}
	ctx, obs := ckexec.Observe(context.Background(), plugins, "SELECT 1", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "native", Database: "default"}
	})
	_ = ctx
	obs.Finish(1, 8, true, ckexec.QueryStats{Rows: 1}, nil)
}
```

`otel-tracing` 示例在临时表会话中同时运行 `ckotel.NewTracingPlugin`、`ckotel.NewMetricsPlugin` 与 `ckexec.NewSlogPlugin`，验证 HTTP `traceparent` 透传以及 `slog` 日志中的 `trace_id`/`span_id` 关联。[OTel 追踪示例](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

## OpenTelemetry Go SDK 独立子模块（`contrib/otel`）

如需直接对接官方 OpenTelemetry Go SDK（`go.opentelemetry.io/otel v1.47.0`），引入独立子模块：

```sh
go get github.com/ecospec/go-ckom/contrib/otel
```

| `contrib/otel` 构造器 | 行为 |
| --- | --- |
| `otel.NewPlugins(tracer, meter, opts...)` | 同时构造追踪与指标 `ckexec.QueryPlugin`（`meter == nil` 时仅返回追踪插件）。 |
| `otel.NewTracingPlugin(tracer, opts...)` | 创建 OpenTelemetry Span（`tracer == nil` 时使用全局 `otel.GetTracerProvider()`），并将 W3C 追踪上下文注入 `ctx` 供 Native/HTTP 透传与 `slog` 关联。 |
| `otel.NewMetricsPlugin(meter, opts...)` | 记录 `db.client.operation.duration`、`ckom.client.operation.count`、`ckom.client.operation.rows`、`ckom.client.operation.bytes` 与 `ckom.client.error.count`。 |
| `otel.NewTracer(tracer)` / `otel.NewMetrics(meter)` | 底层适配器，分别实现 `ckotel.Tracer` 与 `ckotel.MetricsRecorder`。 |

选项与 `ckotel` 保持一致：`WithAttributes`、`WithTracingAttributes`、`WithMetricsAttributes`、`WithIncludeStatement`、`WithIncludeErrorDiagnostics`、`WithPropagateTraceContext` 与 `WithMaxDiagnosticBytes`。

## 离线测试

由于 `ckexec.Executor`、`ckexec.BatchExecutor`、`ckexec.ColumnBlock` 与 `ckexec.BlockStream` 都是开放接口（并内置 `ckexec.MemBlock`、`ckexec.MemColumn` 与 `ckexec.NewStringColumn`），单元测试可直接实现轻量内存执行器或本地 `httptest.Server`，无需连接 ClickHouse 即可断言 `query.CompiledPlan`、参数、设置与插件事件。[示例指南](19-examples-guide.md#capture-sql-offline)
