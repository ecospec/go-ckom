# 客户端与传输

Layer 4 将执行契约（`ckexec`）与具体传输驱动彻底解耦：Native TCP 使用 `ckexec/native`，HTTP(S) 使用 `ckexec/ckhttp`，`database/sql` 使用 `ckexec/stdsql`，第三方驱动使用独立 `contrib/` 子模块（`contrib/clickhousev2`、`contrib/chgo`）。将端点、认证、TLS、连接池与默认设置写入驱动 `Config`，单次调用的覆盖项通过 `ckexec.ExecOption` 传入。

<!-- src:docs/src/en/03-clients-and-transports.md:b1aaad13 -->

## 打开客户端

两个内置驱动都提供结构化 `Open` 与基于 DSN 的 `OpenDSN` 构造器，并同时实现 `ckexec.Executor`、`ckexec.BatchExecutor` 和 `ckexec.SessionExecutor`：

| 驱动包 | 构造器 | 协议方案与默认端口 |
| --- | --- | --- |
| `ckexec/native` | `native.Open(ctx, native.Config{...})` · `native.OpenDSN(ctx, dsn, opts...)` | `clickhouse://`（`9000`） · `clickhouses://`（`9440`，TLS） |
| `ckexec/ckhttp` | `ckhttp.Open(ckhttp.Config{...})` · `ckhttp.OpenDSN(dsn, opts...)` | `http://`（`8123`） · `https://`（`8443` 或显式端口） |

### DSN 语法

多个主机以逗号分隔，前面可附带一组可选 userinfo，路径部分为 `/database`，查询参数作为默认 ClickHouse 设置：

```text
clickhouses://reader@ch-a:9440,ch-b:9440/telemetry?max_threads=4
https://reader:secret@ch-a:8443,ch-b:8443/telemetry?max_threads=4
```

`native.ParseDSN(dsn)` 和 `ckhttp.ParseDSN(dsn)` 会将凭据提取进 `Config` 并从端点 URL 中剥离 userinfo；若解析失败，返回固定的 `invalid ClickHouse DSN` 诊断而不回显凭据（`SEC-006`）。返回的 `Config` 仍含敏感凭据，需妥善保管。`OpenDSN` 会在解析结果上叠加函数式 `Option`（`WithSettings`、`WithCompression`、`WithTLS`、`WithRoles`、`WithPlugins`、`WithLogger` 等）。

## 选择传输方式与数据格式

- **`ckexec/native`**：所有查询读取和列式 `InsertBlock` 写入均走 ClickHouse Native TCP（客户端修订号 `54460`），并支持有界分块的 `InsertJSONEachRowStream`。会话独占一条物理 TCP 套接字租约。
- **`ckexec/ckhttp`**：默认使用 `DefaultFormat: "Native"`（读路径发送 `client_protocol_version=54460`，写路径发送修订号 `0` 的 `FORMAT Native` 块），同时支持 `"JSON"`、`"JSONEachRow"` 与 `"RowBinaryWithNamesAndTypes"`。天然适配 HTTP 代理与反向网关。会话绑定单个端点并由 FIFO 并发队列调度（`SessionMaxConcurrentRequests` 默认为 `1`）。

| 通用客户端项 | `native.Config` / `native.Option` | `ckhttp.Config` / `ckhttp.Option` |
| --- | --- | --- |
| 客户端标识 | `ClientName` / `WithClientName` | `Application` / `WithApplication` |
| 配额键 | `QuotaKey` / `WithQuotaKey` | `QuotaKey` / `WithQuotaKey` |
| 默认 RBAC 角色 | `Roles` / `WithRoles` | `Roles` / `WithRoles` |
| 默认查询设置 | `Settings []query.SettingKV` / `WithSettings` | `Settings []query.SettingKV` / `WithSettings` |
| 单请求超时 | `RequestTimeout` / `WithRequestTimeout` | `RequestTimeout` / `WithRequestTimeout` |
| 插件与 `slog` | `Plugins`、`Logger` / `WithPlugins`、`WithLogger` | `Plugins`、`Logger` / `WithPlugins`、`WithLogger` |
| 故障转移与连接池 | `Addrs`、`Failover`、连接池上限 | `Endpoints`、`Failover`、连接池上限、`ProxyURL`、`RoundTripper` |

[连接池与故障转移](16-pooling-and-failover.md)

## 认证与 TLS

在 `ckexec/ckhttp` 中通过 `ckhttp.Config.Auth` 与 `AuthMode` 配置认证：

| `ckhttp.AuthMode` | 行为 |
| --- | --- |
| `AuthAuto` | 提供 `BearerToken`/`GetJWT` 时用 Bearer，提供 `Username`/`Password` 时用 Basic，否则不附加认证头。 |
| `AuthBasic` | 发送 HTTP Basic 凭据。 |
| `AuthHeaders` | 发送 `X-ClickHouse-User` 与 `X-ClickHouse-Key`。 |
| `AuthBearer` | 发送 `Authorization: Bearer <token>`（若提供 `GetJWT(ctx)` 则按请求刷新）。 |
| `AuthMTLS` | 使用 HTTPS 客户端证书认证并携带用户名头。 |

在 `ckexec/native` 中配置 `Username`/`Password`、`JWT` 或 `GetJWT func(context.Context) (string, error)`（建连时调用），以及 `TLS`（客户端证书认证使用 TLS 客户端证书）。

两个驱动共享 `TLSConfig`（`Enabled`、`CAFile`/`CAPEM`、`CertFile`/`CertPEM`、`KeyFile`/`KeyPEM`、`ServerName`、`Config *tls.Config`、`InsecureSkipVerify`）。安全 DSN 方案（`clickhouses://`、`https://`）会自动启用 TLS，默认最低 TLS 1.2。

## 压缩

| 模式 | `ckexec/ckhttp` | `ckexec/native` |
| --- | --- | --- |
| `CompressionNone` | 不压缩（默认）。 | 不压缩（默认）。 |
| `CompressionGzip`、`CompressionDeflate` | HTTP `Accept-Encoding` / `Content-Encoding`（标准库）。 | 不适用。 |
| `CompressionLZ4` | ClickHouse 校验和帧压缩（`compress=1` / `decompress=1`）。 | ClickHouse 校验和 Native 压缩块。 |
| `CompressionZSTD` | 带 ZSTD 钩子的 ClickHouse 帧压缩。 | 带 ZSTD 钩子的 ClickHouse Native 块。 |

使用 ZSTD 需通过 `WithZSTDCodecs` 同时提供 `ZSTDCompress` 与 `ZSTDDecompress` 钩子。ClickHouse 帧写入器每帧限制最多 1 MiB 未压缩输入，读取器校验 16 字节 `CH128` 校验和与有界长度（默认上限 128 MiB）。`ckhttp.Config` 区分响应 `Compression` 与请求 `RequestCompression`。

## 设置与执行选项

用 `query.Setting(key, value)` 构造 `query.SettingKV`。`query.ValidateSettings` 会拒绝非法键或保留键（`query`、`query_id`、`database`、`session_id`、`session_timeout`、`session_check`、`role`、`default_format`、`user`、`username`、`password` 及 `param_*`）。启用 `async_insert` 时，驱动强制注入 `wait_for_async_insert = 1` 并拒绝显式置为 false。

单次调用通过 `ckexec.ExecOption` 覆盖：

| `ckexec.ExecOption` | 用途 |
| --- | --- |
| `WithQueryID(id)` | 绑定显式 ClickHouse `query_id`，用于关联日志或 `ckadmin.KillQuery(id)`。 |
| `WithSettings(kvs...)` / `WithSettingsMap(m)` | 合并单次调用的 ClickHouse 设置。 |
| `WithTimeout(d)` | 设置单次操作超时。 |
| `WithFormat(format)` | 在多格式驱动（如 `ckhttp`）上覆盖响应格式。 |
| `WithRoles(roles...)` | 覆盖本次调用的 RBAC 角色。传零参数时 Native TCP 显式执行 `SET ROLE NONE`（HTTP 查询参数无法表达 `NONE`，发送前即报校验错误）。 |
| `WithQuotaKey(key)` | 覆盖本次调用的 ClickHouse 配额键。 |
| `WithProgress(fn)` | 接收 Native TCP 增量 `ckexec.Progress` 进度包。 |
| `WithProfileInfo(fn)` | 接收 Native TCP `ckexec.ProfileInfo` 包。 |
| `WithProfileEvents(fn)` | 接收 Native TCP `ProfileEvents` `ColumnBlock`。 |
| `WithLogs(fn)` | 接收 Native TCP 服务端日志 `ColumnBlock`。 |

## 探活与关闭客户端

调用 `client.Ping(ctx)` 检查端点连通性（HTTP 调用 `GET /ping`，Native TCP 交换 `Ping`/`Pong`）。使用完毕务必调用 `Close()`：`Close` 是幂等的，会取消后台任务、释放连接池并等待在途 HTTP 会话恢复协程退出。

```go id="ch03-ping" kind="program"
package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/query"
)

func check() (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:      []string{"http://127.0.0.1:8123"},
		Application:    "telemetry-worker",
		RequestTimeout: 5 * time.Second,
		Settings:       []query.SettingKV{query.Setting("max_threads", 4)},
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.Ping(ctx)
}

func main() {
	if err := check(); err != nil {
		log.Fatal(err)
	}
}
```
