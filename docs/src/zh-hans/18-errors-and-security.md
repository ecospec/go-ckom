# 错误与安全

通过 `*ckexec.Error` 的 `ErrorKind` 定位故障阶段，依据 3 态 `ExecutionState` 判断重试是否安全。遥测指标使用 `ckexec.ClassifyError` 保持低基数，SQL 模板通过 `query`/`cksql`/`ckadmin` 静态把关，并在消费流式结果后始终检查终端错误。

<!-- src:docs/src/en/18-errors-and-security.md:303080ae -->

## 检查类型化错误

| `ckexec` API | 暴露信息 |
| --- | --- |
| `*ckexec.Error` | `Kind`、`ExecutionState`、脱敏 `Message`、`Operation`、`QueryID`、`SessionID`、`HTTPStatus`、`ClickHouseCode`、`ClickHouseName`、`ResponseText`、`RequestTimeout`、`Exception` 与 `Cause`。 |
| `*ckexec.DecodeError` | `Path`、`Column`、`ExpectedType`、`RowIndex`、`CauseValue` 与底层原因。 |
| `*ckexec.ServerException` | Native TCP 服务端异常的 `Code`、`Name`、`Message`、`Stack` 与 `Nested` 嵌套链（`Error.Exception`）。 |
| `AsClickHouseError(err)` / `IsClickHouseError(err)` | 提取包含合法种类和执行状态的 `*ckexec.Error`。 |
| `AsDecodeError(err)` / `IsDecodeError(err)` | 提取包装的 `*ckexec.DecodeError`。 |
| 哨兵错误 | `ErrNoRows`、`ErrMultipleRows`、`ErrMissingCapability`、`ErrTransactionsUnsupported`、`ErrEmbeddedPointerField`。 |

`ckexec.ErrorKind` 为封闭集合：`client_validation`、`session`、`internal`、`decode`、`request_failed`、`timeout` 与 `aborted`。服务端拒绝时，`Error.Message` 与 `err.Error()` 均已脱敏为 ClickHouse 错误码/名称或 HTTP 状态码；需要详细排障文本时，显式读取 `Error.ResponseText`（HTTP 认证失败时已清空）或 `Error.Exception`（Native TCP）。

## 依据 `ExecutionState` 决定是否重试

| `ckexec.ExecutionState` | 含义 | 调用方动作 |
| --- | --- | --- |
| `ExecutionStateNotSent`（`"not_sent"`） | 本地失败或请求字节尚未抵达服务端。 | 修正参数/会话错误；发送前网络建连失败可安全切换端点或用新上下文重试。 |
| `ExecutionStateRejected`（`"rejected"`） | 明确的服务端拒绝或本地解码拒绝。 | 检查 `ClickHouseCode` / `HTTPStatus` / `Kind`。注意多块批量插入中途报错并不会回滚此前已确认的块。 |
| `ExecutionStateUnknown`（`"unknown"`） | 超时、取消、提交中途断连或截断响应导致服务端结果未知。 | **严禁自动重放写入。** 先通过 `QueryID` 或业务幂等键对账；重跑读请求前考虑已消费的前缀行。 |

## 使用封闭低基数错误标签

`ckexec.ClassifyError(err)` 将任意错误映射为 `ckexec.SafeErrorClassification`（`ErrorType`、`Kind`、`ExecutionState`、`StatusCode`、`ClickHouseCode`、`HTTPStatus`），底层查表覆盖 **647 个 ClickHouse 错误码** 与 **64 个 HTTP 状态码**。未识别代码归入 `_OTHER`，避免动态服务端消息拉爆指标基数或泄露绑定值。

显式开启诊断导出（`WithSlogUnsafeErrorDiagnostics`、`ckotel.WithIncludeErrorDiagnostics`）时，`ckexec.RedactDiagnostic(msg, limit)` 会剔除控制字符、擦除凭据/URL userinfo 并限制 UTF-8 字节长度。

```go id="ch18-safe-error-log" kind="package"
package errlog

import (
	"context"
	"log/slog"

	"github.com/ecospec/go-ckom/ckexec"
)

func LogQueryFailure(ctx context.Context, logger *slog.Logger, err error) {
	if err == nil {
		return
	}
	safe := ckexec.ClassifyError(err)
	logger.ErrorContext(ctx, "ClickHouse request failed",
		"error_type", safe.ErrorType,
		"error_kind", safe.Kind,
		"execution_state", safe.ExecutionState,
		"status_code", safe.StatusCode,
	)
}
```

## 流中异常与主动终止

- **HTTP(S)**：ClickHouse 可能先返回 HTTP 200 和若干有效前缀行再抛出异常。`ckexec/ckhttp` 会依据 `X-ClickHouse-Exception-Tag` 校验 25.11+ 带标签 `\r\n__exception__\r\n<tag>\r\n...` 帧与消息字节长度，旧版服务器则回退到有锚点的 64 KiB 尾部检测。
- **Native TCP**：异常以类型化 `Exception` 包送达。
- 无论是否读到有效前缀行，务必关闭流并检查 `StreamMapped` 终端错误或 `DynamicCursor.Err()`。
- 需主动终止服务端长查询时，调用侧绑定 `ckexec.WithQueryID(id)`，再用 `ckexec.Run` 执行 `ckadmin.KillQuery(id).Sync().ToSQL()`。

## 编译期 SQL 安全与工程不变量

- **常量与密封模板**：`cksql.SQL` 仅接受编译期字符串常量；`cksql.Embed` 仅接受编译器密封 `embed.FS` 与常量路径。传入运行期字符串或任意 `fs.FS` 在编译期即报错。
- **变更 `WHERE` 守卫**：`ckadmin.LightweightDelete`、`AlterDelete` 与 `AlterUpdate` 拒绝空谓词、省略谓词或受可选过滤污染的谓词（`expr.Opt`、`expr.OptSlice`、`expr.When`）。租户/RBAC 鉴权列表请使用 fail-closed 的 `expr.RequiredSlice`（空列表输出 `0 = 1`）。
- **字面量转义与设置校验**：`expr.Contains` 在添加通配符前先转义 `\`、`%` 与 `_`；`query.ValidateSettings` 拒绝非法/保留键与大小写重复键。

| 编号 | 安全与可靠性不变量 |
| --- | --- |
| `F1` | `Enum8` 与 `Enum16` 校验有符号位宽并独立转义枚举标签。 |
| `SEC-001` | 原始 SQL 强制编译期常量（`cksql.SQL`）或密封 `embed.FS`（`cksql.Embed`）；`ckadmin` 变更禁止空/污染 `WHERE`。 |
| `SEC-002` | 单一参数收集器跨 CTE、子查询、联合查询与 `INSERT ... SELECT` 统一分配 `{ckp_N:Type}`、预格式化 `HTTPText`/`NativeText` 与强制设置。 |
| `SEC-003` | `RunInSession` 在建表前校验并登记临时表名，在独立超时下按 LIFO 逆序清理，并保留回调主错误。 |
| `SEC-004` | HTTP 在协议边界识别带标签与旧版流内异常，并在报告终端错误前完整保留有效前缀行。 |
| `SEC-005` | 默认 `slog` 与 `ckotel` 遥测仅输出封闭分类与低基数字段；显式开启诊断导出时强制有界脱敏。 |
| `SEC-006` | `ParseDSN` 从端点剥离 URL userinfo，并在解析失败时返回固定诊断而不泄露凭据。 |
| `REL-001` | 统一归一化后的有效会话 ID 同时驱动线协议参数、O(1) FIFO 队列、端点亲和性与遥测字段。 |
| `REL-002` | 流式批量写入在发送前校验输入、幂等关闭底层接收器并保留主错误。 |
| `REL-003` | 日志器与 `QueryPlugin` 的 panic 均被隔离，不影响查询结果与其余 finish 钩子执行。 |

完整的依赖门禁与协议细节见[架构文档](../../architecture.md)。
