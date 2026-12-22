# 错误与安全

用错误种类定位故障，用执行状态判断重试是否安全。即使已经收到有效的结果行，也要检查流是否正常结束。在应用边界绑定参数值、验证标识符，并使用取值范围有限的错误标签。

<!-- src:docs/src/en/18-errors-and-security.md:d5647a73 -->

## 检查带类型的错误

| API | 提供的信息 |
| --- | --- |
| `*ckom.Error` | 错误种类、执行状态、操作、查询和会话 ID、HTTP 状态码或 ClickHouse 错误码，以及可用的底层错误原因。 |
| `*ckom.DecodeError` | 解码失败的值、行索引、列或路径、预期类型和错误原因。它也能匹配 `*ckom.Error`。 |
| `*ckom.ServerException` | ClickHouse 错误码，以及可用的异常名称、消息、堆栈和嵌套异常。查看 `ckom.Error.Exception`。 |
| `AsClickHouseError(err)`、`IsClickHouseError(err)` | 查找错误链中种类和执行状态都能识别的 `*ckom.Error`。客户端错误也可能匹配。 |
| `AsDecodeError(err)`、`IsDecodeError(err)` | 查找错误链中的解码错误。 |

`ErrorKind` 只允许 `client_validation`、`session`、`internal`、`decode`、`request_failed`、`timeout` 和 `aborted`。查看错误字段，区分本地验证失败、传输失败、服务器拒绝请求，以及收到响应后解码失败。

HTTP 和 Native TCP 上的服务器拒绝错误都会对 `Error.Message` 和 `err.Error()` 做脱敏处理。错误文本会使用可用的 ClickHouse 错误码和名称或 HTTP 状态码。需要主动查看诊断信息时，HTTP 的 `Error.ResponseText` 保留长度受限的服务器响应文本，认证失败时会清空该字段。Native TCP 的 `Error.Exception` 保留大小受限的异常详情。这些诊断字段可能包含服务器返回的 SQL 或绑定值。

<a name="decide-whether-to-retry"></a>

## 判断是否重试

| `ExecutionState` | 含义 | 调用方怎么处理 |
| --- | --- | --- |
| `not_sent`（`ExecutionStateNotSent`） | 请求尚未发出，操作就已失败。 | 先修正验证或会话问题。遇到暂时的建连错误，可以用新的上下文或备用端点重试。 |
| `rejected`（`ExecutionStateRejected`） | 服务器拒绝了请求，或客户端拒绝了响应，例如解码失败。 | 查看错误码和种类，修正导致失败的问题。解码失败可能发生在执行之后，服务器异常也无法证明操作已经回滚。 |
| `unknown`（`ExecutionStateUnknown`） | 传输层无法确定服务器端的执行结果。 | 重试写入前，按查询 ID 或应用键核对结果，或者依据经过验证的幂等策略重试。重新读取前，要考虑已经消费的结果行。 |

超时或取消可能发生在发送前，也可能发生在发送后。直接查看执行状态，避免根据错误文本猜测。遇到未分类的错误时，谨慎处理。内置故障转移只在确认失败发生在请求发送前的建连阶段时，才会尝试其他端点。[连接池与故障转移](16-pooling-and-failover.md#fail-over-before-sending)

## 用取值范围有限的错误标签

`ClassifyError(err)` 返回供遥测使用的 `SafeErrorClassification`。分类覆盖 647 个可识别的 ClickHouse 错误码和 64 个已分配的 HTTP 状态码。遇到已识别的 ClickHouse 错误码时，分类会提供它的规范名称和错误码标签。没有 ClickHouse 错误码时，分类会使用已分配的 HTTP 状态码作为状态标签。无法识别的代码会省略。未知的错误种类或执行状态映射到 `_OTHER`，无类型的错误归为通用的 `Error` 类型。错误为 nil 时，返回空分类。

记录分类字段可以降低错误报告的基数。原始错误可能包含服务器消息、堆栈跟踪、SQL 片段或输入值。如果两处诊断开关都允许导出，根模块的 OTel 插件会遮盖可识别的凭据，并限制诊断消息的长度。显式启用 slog 的不安全选项会暴露原始错误。[插件与 OpenTelemetry](15-plugins-and-otel.md)

```go id="ch18-safe-error-log" kind="package"
package example

import (
	"context"
	"log/slog"

	ckom "github.com/MunMunMiao/go-ckom"
)

func LogQueryFailure(ctx context.Context, logger *slog.Logger, err error) {
	if err == nil {
		return
	}
	safe := ckom.ClassifyError(err)
	logger.ErrorContext(ctx, "ClickHouse request failed",
		"error_type", safe.ErrorType, "error_kind", safe.Kind,
		"execution_state", safe.ExecutionState, "status_code", safe.StatusCode)
}
```

## 检查响应是否正常结束

HTTP 可能先返回 200 状态码和有效的结果行，之后才发出 ClickHouse 异常。服务器支持 25.11+ 的带标签格式时，带内异常帧以 `\r\n__exception__\r\n<tag>\r\n` 开头。读取器会验证响应声明的 `X-ClickHouse-Exception-Tag`、帧尾标签和消息的字节长度。遇到旧版帧格式时，读取器会回看响应尾部的 64 KiB，只在符合条件的边界检查异常是否从该处开始。单独出现的 `__exception__` 可能只是普通的行数据。

Native TCP 用带类型的 `Exception` 数据包报告服务器异常，包里包含错误码、名称、消息、堆栈和可选的嵌套异常。两种传输都可能在最终失败前返回开头的有效结果行。检查 `Rows.Err()` 或 `Stream` 返回的最终错误，提前退出时关闭结果行。[扫描与流式读取](10-scanning-and-streaming.md)

## 安全地构建和验证 SQL

用带类型的构建器或 `cksql.SQL` 绑定参数值，后者的模板只接受常量。单个标识符用 `cksql.Identifier`，限定标识符用 `cksql.QualifiedIdentifier`。`ValidateIdentifier` 验证单个标识符。`ValidateSingleStatement` 用词法分析器识别引号内的文本和注释，只接受一条语句，允许末尾带一个分号，拒绝额外的语句。这项检查限定了语句边界。允许执行哪些 SQL 操作仍由调用方决定。

要按字面量匹配子串，用 `ckom.Contains` 或 `ckom.ContainsIgnoreCase`。它们会先转义值中的 `%`、`_` 和反斜杠，再在两侧加上通配符并绑定参数。用 `ValidateSettings` 验证由输入拼成的设置。验证器会拒绝无效或保留的名称、忽略大小写后重复的名称，以及不支持的值。启用 `async_insert` 后，实际生效的设置也会强制要求写入确认。[用 cksql 编写原始 SQL](13-raw-sql-cksql.md)

### 只能接收可信输入的 API

这些 API 会把调用方传入的文本作为 SQL 发送。只传常量或由程序自身控制的文本，请求数据一律用绑定的实参和经过验证的标识符传入。

| API | 必须可信的输入 |
| --- | --- |
| `Exec`、`Command`、`ExecRaw`、`QueryRaw`、`RawQuery`、`QueryColumnMetadata` | `sql` 字符串。优先用 `ExecFragment`、`CommandFragment` 和 `RawQueryFragment` 搭配 `cksql.SQL`。 |
| `Session.CreateTemporaryTableRaw`、`ExplainOptions.RawStatement` | 完整的语句。 |
| `ExecCompiled` | 不是由构建器生成时的 `Statement` 和 `Body`。 |
| 通过 `sqlcompat` 执行的 `database/sql` 查询 | 查询文本。 |
| `cksql.Raw`、`ckom.RawFragment` | 整个字符串，作为 `cksql.SQL` 的实参时也一样。 |
| `cksql.Build` | 每个普通 `string` 部分。 |
| `cksql.Format` | 模板。 |

## 安全与可靠性约束

| ID | 必须满足的约束 |
| --- | --- |
| `F1` | 枚举描述符验证有符号 `Enum8` 和 `Enum16` 成员的取值范围，并单独转义标签。 |
| `SEC-002` | 同一个参数收集器分配 `{orm_paramN:Type}` 占位符，并在嵌套计划和外层计划之间保留类型、值和强制设置。 |
| `SEC-003` | 会话验证临时表名称，登记并清理自己创建的对象，同时保留回调返回的错误。 |
| `SEC-004` | HTTP 异常检测在支持标签格式时验证响应边界和带标签的帧，否则用范围受限的旧版检测。最终失败前已返回的有效结果行仍然可用。 |
| `SEC-005` | 遥测默认使用安全字段和取值范围有限的分类。按需启用 OTel 错误诊断后，插件会脱敏并限制消息长度。 |
| `SEC-006` | DSN 有效时，提取认证信息并去掉端点 URL 中的用户信息。DSN 无效时，只返回固定的 `invalid ClickHouse DSN` 诊断消息，不回显凭据。 |
| `REL-001` | 传输、限流、路由和事件统一使用同一个规范化的有效会话 ID。显式禁用会话与省略会话 ID 的行为不同。 |
| `REL-002` | 上传时先验证，再取得数据源。每个数据源只关闭一次，并保留主要错误。仅在关闭失败是唯一错误时返回这个错误。 |
| `REL-003` | 库会隔离日志记录器和钩子的故障，避免影响查询结束与其他钩子。 |
| `REL-004` | API 同步验证。流式上传的数据生产端出错时，错误会在操作边界返回。 |
| `REL-005` | HTTP 合并请求头前先规范化名称。单次调用的请求头覆盖默认值，受保护的传输、会话和路由请求头最后应用。 |

协议和验证细节见[架构](../../architecture.md)。
