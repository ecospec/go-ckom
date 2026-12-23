# 连接池与故障转移

跨协程复用单个 `*native.Client` 或 `*ckhttp.Client` 以共享连接池。在 `native.Config` 或 `ckhttp.Config` 中配置连接数上限、超时时间与多端点故障转移策略。发送前的建连失败会自动切换备用端点；一旦请求字节可能已抵达 ClickHouse（`ExecutionStateUnknown`），驱动绝不自动重放写入。

<!-- src:docs/src/en/16-pooling-and-failover.md:fe352516 -->

## 连接上限与超时

- **Native TCP（`ckexec/native`）**：每次查询或 `InsertBlock` 独占借出一条已完成握手的 TCP 套接字。空闲连接复用前通过 `Ping`/`Pong` 探活；处于非同步协议边界或被取消超时打断的套接字会永久退役。
- **HTTP(S)（`ckexec/ckhttp`）**：复用 `http.Transport` 连接池。将流读至 `io.EOF` 或调用 `Close()` 后响应体释放、连接归还连接池。

| 配置字段 | `native.Config`（Native TCP） | `ckhttp.Config`（HTTP/S） |
| --- | --- | --- |
| `MaxOpenConns` | 限制已打开与建连中的套接字总数（0 表示不限）。 | 请使用 `MaxConnsPerHost`。 |
| `MaxIdleConns` | 限制跨地址保留的空闲套接字数。 | 限制跨主机保留的空闲连接数（0 默认 100）。 |
| `MaxIdleConnsPerHost` | Native 使用 `MaxIdleConns`。 | 限制单主机最大空闲连接数。 |
| `MaxConnsPerHost` | Native 使用 `MaxOpenConns`。 | 限制单主机活跃、建连中与空闲连接总数（0 表示不限）。 |
| `ConnMaxLifetime` | 超过该存活时长后淘汰套接字。 | 由传输与空闲超时管理。 |
| `ConnMaxIdleTime` | 借出时丢弃空闲超时的套接字。 | 对应 `IdleConnTimeout`（0 默认 90 秒）。 |
| `DialTimeout` | 覆盖 TCP 拨号、TLS 握手与 Native Hello。 | 配置默认拨号器超时。 |
| `ReadTimeout` | 约束 Ping 与空闲连接探活超时。 | 响应体受 `ctx` 或 `RequestTimeout` 约束。 |
| `TLSHandshakeTimeout` | 纳入 `DialTimeout` 预算。 | 约束 TLS 握手超时（0 默认 10 秒）。 |
| `ResponseHeaderTimeout` | 仅 HTTP。 | 约束等待响应头的最长时间。 |
| `RequestTimeout` | 默认单次操作超时。 | 默认单次操作超时。 |

## 多端点故障转移策略

通过 `native.Config.Addrs`、`ckhttp.Config.Endpoints` 或逗号分隔的 DSN 主机列表配置多个端点。两个驱动提供相同的故障转移策略：

| 策略 | 起始端点 |
| --- | --- |
| `FailoverInOrder` | 每次从索引 0 开始（默认）。 |
| `FailoverRoundRobin` | 每次 HTTP 请求或新建 Native 拨号顺次轮转起始位置。 |
| `FailoverRandom` | 每次 HTTP 请求或新建 Native 拨号随机选择起始位置。 |

```go id="ch16-http-pool" kind="package"
package pooling

import (
	"time"

	"github.com/ecospec/go-ckom/ckexec/ckhttp"
)

func OpenReplicas() (*ckhttp.Client, error) {
	return ckhttp.Open(ckhttp.Config{
		Endpoints:             []string{"https://ch-a.example:8443", "https://ch-b.example:8443"},
		Failover:              ckhttp.FailoverRoundRobin,
		RequestTimeout:        15 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		MaxConnsPerHost:       32,
		DialTimeout:           2 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
	})
}
```

## 仅在发送前故障转移

遇到符合条件的发送前建连失败（例如 TCP 拒连或发送查询前的 Native Hello 失败）时，传输层按列表顺序尝试剩余端点。

- HTTP 503 等明确的服务端响应会以 `ckexec.ExecutionStateRejected` 立即返回调用方，不会静默重试。
- 请求字节可能已发出后的任何失败均返回 `ckexec.ExecutionStateUnknown`，绝不自动重放。[错误与安全](18-errors-and-security.md#decide-whether-to-retry)

## 健康检查、自定义网络与会话绑定

- 调用 `client.Ping(ctx)` 探测端点活性（HTTP 走 `GET /ping`，Native TCP 走 `Ping`/`Pong`）。若需绕过返回 HTTP 503 的节点，可在发起查询前由应用层先探活选点。
- 两个驱动均支持自定义 `DialContext`；`ckhttp.Config` 还支持 `RoundTripper`、`ProxyURL` 与 `DisableProxy`（默认沿用 `http.ProxyFromEnvironment`）。
- `ckexec.RunInSession` 将 HTTP 会话绑定到单个端点、将 Native 会话绑定到独占单套接字租约；固定套接字断开即结束会话连续性，不会静默把临时表或事务迁移到其他副本。[会话、临时表与事务](11-sessions-and-temp-tables.md)

`pool-failover` 示例演示了 `ckhttp.FailoverInOrder` 自动绕过关闭端口，以及应用层借助 `client.Ping` 绕过 HTTP 503 副本。[连接池与故障转移示例](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
