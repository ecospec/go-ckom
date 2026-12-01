# 插件与 OpenTelemetry

注册查询插件可以测量 ClickHouse 请求的延迟、记录查询结果，并向服务器传递追踪上下文。根模块提供结构化日志记录、零依赖的遥测适配器，以及供离线测试使用的记录传输。使用 OpenTelemetry Go SDK 的应用可以接入独立的桥接模块。

<!-- src:docs/src/en/15-plugins-and-otel.md:4aca3b24 -->

## 查询插件的生命周期

设置 `Config.Plugins` 后调用 `ckom.Open`，或把 `ckom.WithPlugins` 传给 `ckom.OpenDSN`。`QueryPlugin` 实现 `Start(context.Context, QueryStart) QueryScope`。`QueryStart` 包含操作、模式、协议、SQL 结构指纹和哈希、标识符及请求元数据。`QueryScope` 可以向后续钩子提供上下文值，为出站请求提供追踪上下文，还可以提供 `Finish func(QueryEnd)` 回调。

开始钩子按注册顺序执行，结束钩子按相反顺序执行。操作进入钩子生命周期后，每个返回的结束回调都恰好执行一次。传输层一返回，命令就结束。返回行的查询会等到读完或关闭结果行才结束。提前退出 `Stream` 会关闭迭代器持有的结果行。如果返回部分结果后出错，仍会用最终错误结束同一次观测。直接使用原始结果行时，提前退出要关闭结果行，迭代结束后要检查 `Err()`。[扫描与流式读取](10-scanning-and-streaming.md)

`QueryEnd` 包含耗时、行数（可用性由 `HasRows` 标记）、查询统计和取值范围有限的错误分类。原始 SQL 和原始错误需要分别启用。库会捕获钩子和日志记录器的 panic，让查询正常返回结果，其余钩子也能继续执行（`REL-003`）。如果没有配置插件或日志记录器，查询会直接执行，省去为观测分配内存、计算指纹和调度钩子的开销。[错误与安全](18-errors-and-security.md)

## 用 slog 记录结构化日志

`Logger` 提供 `Enabled(context.Context, slog.Level) bool` 和 `LogAttrs(context.Context, slog.Level, string, ...slog.Attr)`。标准库的 `*slog.Logger` 实现了这个接口。`NewSlogPlugin(logger, opts...)` 用调试级别记录操作开始和成功完成，用错误级别记录失败。

| 配置 | 作用 |
| --- | --- |
| `WithSlogLevel(level)` | 设置插件的最低日志级别。日志记录器仍会用自己的 `Enabled` 方法判断是否记录。 |
| `WithSlogUnsafeStatement(true)` | 向这个显式配置的 slog 插件提供原始 SQL 文本。 |
| `WithSlogUnsafeErrorDiagnostics(true)` | 向这个显式配置的 slog 插件提供原始错误，供日志记录使用。 |
| `Config.Logger` 和 `Config.LogLevel` | 在 `Config.Plugins` 之前注册内置 slog 插件。用 `LogLevelValue(slog.LevelDebug)` 设置日志级别指针，使用 DSN 时可传入 `WithLogLevel`。内置插件从 `Config` 读取允许暴露原始 SQL 和错误的开关。 |

查询插件示例记录了报表的建表、插入、查询和清理操作。[查询插件示例](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

## W3C 追踪上下文

用 `ParseTraceContext(traceparent, tracestate)` 验证收到的 W3C 字段，再用 `WithTraceContext(ctx, trace)` 把结果挂到上下文上。`TraceContextFromContext` 从上下文取出有效的值。`Traceparent()` 和 `Tracestate()` 分别序列化对应字段，`IsSampled()` 返回采样标志。

HTTP 传输会发送 `traceparent` 和 `tracestate` 请求头。Native TCP 把追踪 ID、span ID、状态和标志写入 `ClientInfo`。用 `WithExecTrace` 为单次请求显式指定追踪上下文。请求没有追踪上下文时，采用第一个提供有效追踪上下文的插件返回的值。请求已有的追踪上下文优先。

## 零依赖遥测

如果要接入自己的追踪器或指标记录器，用 `github.com/MunMunMiao/go-ckom/otel`。`otel.Plugin(tracer, opts...)` 返回 `ckom.QueryPlugin`。

| API | 作用 |
| --- | --- |
| `Tracer.Start(ctx, SpanStart)` | 创建 span 并返回它的上下文。`SpanStart` 包含 span 名称、查询元数据和属性。 |
| `Span.TraceContext()` 和 `Span.Finish(SpanResult)` | 分别提供追踪传播所需的上下文，以及最终状态、耗时、行数、统计和分类。`SpanStatus` 的取值为 `StatusUnset`、`StatusOK` 或 `StatusError`。 |
| `Metrics.ObserveQuery(ctx, LatencySample)` | 接收延迟和操作结果数据。只收集指标时，追踪器传 nil。 |
| `Attribute` | 用 `StringAttr`、`IntAttr`、`Int64Attr`、`Float64Attr` 或 `BoolAttr` 创建标量属性。 |
| `DiagnosticError` | 启用诊断后，保存脱敏的诊断消息和取值范围有限的错误类型。 |

| 选项 | 作用 |
| --- | --- |
| `WithAttributes(attrs...)` | 添加标量属性。内置数据库字段和最终错误字段为保留字段。 |
| `WithMetrics(metrics)` | 设置延迟观测器。 |
| `WithIncludeStatement(bool)` | 控制是否包含客户端提供的 SQL 文本。未设置时，客户端提供文本即可包含。 |
| `WithIncludeRowCount(bool)` | 控制 span 是否包含行数属性。查询模式默认在有行数时包含这些属性。`SpanResult` 和 `LatencySample` 仍带有 `Rows` 和 `HasRows`。 |
| `WithIncludeErrorDiagnostics(bool)` | 允许导出脱敏后的异常消息，默认关闭。 |
| `WithPropagateTraceContext(bool)` | 请求缺少追踪上下文时，允许有效且已采样的 span 为出站请求提供追踪上下文。 |
| `WithMaxDiagnosticBytes(n)` | 限制诊断消息的长度。默认 1,024 字节，上限 4,096 字节。 |
| `WithOptions(opts)` | 在选项列表的当前位置设置完整的 `otel.Options` 值。 |

导出 SQL 语句或错误诊断时，分别检查客户端和插件这两处开关。要显式启用 SQL 导出，将 `Config.UnsafeIncludeStatement` 与 `WithIncludeStatement(true)` 搭配使用。要显式启用错误诊断导出，将 `Config.UnsafeIncludeErrorDiagnostics` 与 `WithIncludeErrorDiagnostics(true)` 搭配使用。客户端开关决定插件能收到哪些数据。设置 `WithIncludeStatement(false)` 后，即使客户端提供了 SQL，插件也不会导出它。追踪会在脱敏后报告长度受限的 `DiagnosticError`。原始语句可能包含字面量。

下面的程序在离线环境下执行一条命令，记录日志并测量命令耗时。

```go id="ch15-slog-and-metrics" kind="program"
package main

import (
	"context"
	"log"
	"log/slog"
	"os"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/otel"
)

type metrics struct{ logger *slog.Logger }

func (m metrics) ObserveQuery(ctx context.Context, sample otel.LatencySample) {
	m.logger.InfoContext(ctx, "ClickHouse latency",
		"operation", sample.Operation, "duration", sample.Duration)
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := ckom.Open(ckom.Config{
		Protocol:  ckom.ProtocolHTTP,
		Transport: ckom.NewRecordingTransport(nil),
		Plugins: []ckom.QueryPlugin{
			ckom.NewSlogPlugin(logger),
			otel.Plugin(nil, otel.WithMetrics(metrics{logger: logger})),
		},
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()
	if err := client.Exec(context.Background(), "SELECT 1"); err != nil {
		log.Fatal(err)
	}
}
```

追踪示例为会话报表创建子 span，经 HTTP 传播已采样的追踪上下文，并打印已结束的 span 和延迟样本。[OTel 追踪示例](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

## OpenTelemetry Go SDK 桥接

如果使用 SDK 提供的追踪器或计量器，在应用模块中安装 `github.com/MunMunMiao/go-ckom/contrib/otel`。桥接模块有自己的 `go.mod`。

```sh
go get github.com/MunMunMiao/go-ckom/contrib/otel
```

| 构造函数 | 作用 |
| --- | --- |
| `NewPlugin(tracer, meter, opts...)` | 返回使用 OTel 追踪器的查询插件。传入计量器时，插件也会使用它。追踪器为 nil 时，使用全局 tracer provider。 |
| `NewTracingPlugin(tracer, opts...)` | 创建只做追踪的插件。 |
| `NewTracer(tracer)` | 把 SDK 追踪器适配到根模块的 `otel.Tracer` 接口。 |
| `NewMetrics(meter)` | 把计量器适配到 `otel.Metrics`。以秒为单位记录 `db.client.operation.duration`，并在适用时递增 `ckom.client.operation.count` 和 `ckom.client.operation.rows` 计数器。 |

桥接模块提供 `WithIncludeStatement`、`WithIncludeRowCount`、`WithIncludeErrorDiagnostics`、`WithPropagateTraceContext` 和 `WithMaxDiagnosticBytes`。桥接模块的 `WithAttributes` 接受 OpenTelemetry 的标量 `attribute.KeyValue` 值。把生成的插件传给客户端，调用客户端时传入应用的 span 上下文。SQL 文本和错误诊断仍受相同的客户端开关控制。[OTel 追踪示例](../../../examples/otel-tracing/README.md)

## 离线记录请求

`ckom.NewRecordingTransport(inner)` 记录规范化后的传输请求，也可以把请求转发给 `inner`。测试命令时传 nil，无需服务器。也可以包装按脚本响应的传输，以固定的结果行和错误测试查询。`Requests()` 返回 `[]ckom.RecordedRequest` 快照，每项都嵌入 `TransportRequest`。可以对 SQL、参数、设置和格式做断言。记录里包含请求数据，测试时用预设值。[示例指南](19-examples-guide.md#capture-sql-offline)
