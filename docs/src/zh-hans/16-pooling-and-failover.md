# 连接池与故障转移

复用客户端，让多个操作共享传输连接。用 `PoolConfig` 配置 Native TCP 套接字的租用规则和 HTTP 连接，并列出建连失败时可用的备用端点。如果无法确定上一次操作的结果，先由应用判断能否重试写入或重新发起流式查询。

<!-- src:docs/src/en/16-pooling-and-failover.md:d3303df2 -->

## 连接数限制与超时

设置 `Config.Pool`，或在用 DSN 建立客户端时传入 `ckom.WithPool`。Native TCP 为每次协议交互独占租用一个已完成握手的套接字。查询会一直占用连接，直到关闭结果行。批处理会一直占用连接，直到完成或中止。连接池在复用空闲套接字前先用 Ping/Pong 验证连接。遇到异常、过期或协议状态失步的套接字，连接池会将它淘汰。

如果本次执行未指定角色，而租用的 Native 套接字上仍保留客户端上次设置的角色，客户端会先在该套接字上执行 `SET ROLE DEFAULT`，再发送新语句。[客户端与传输方式](03-clients-and-transports.md)

HTTP 使用 `http.Transport` 的连接池。读完结果行或关闭响应后，相关资源便会释放。自定义 `RoundTripper` 自行管理连接策略。

| `PoolConfig` 字段 | Native TCP | 默认 HTTP 传输 |
| --- | --- | --- |
| `MaxOpenConns` | 限制套接字总数，包括正在建立的套接字。0 表示不限。 | 用 `MaxConnsPerHost`。 |
| `MaxIdleConns` | 限制所有地址合计保留的空闲套接字数。0 表示不保留。 | 限制所有主机合计的空闲连接数。0 表示使用默认值 100。 |
| `ConnMaxLifetime` | 复用或归还套接字时，如果已超过最长寿命，就淘汰它。0 表示不限。 | 不覆盖连接寿命。 |
| `ConnMaxIdleTime` | 取出空闲套接字时，拒绝已超过空闲时限的套接字。0 表示不限。 | 设置 `IdleConnTimeout`。0 表示使用 90 秒。 |
| `MaxIdleConnsPerHost` | 仅用于 HTTP。 | 限制每台主机的空闲连接数。0 表示使用标准库默认值。 |
| `MaxConnsPerHost` | 仅用于 HTTP。 | 限制每台主机的连接总数，包括正在建立、活跃和空闲的连接。0 表示不限。 |
| `DialTimeout` | 限制每个端点的建连总耗时，包括拨号、TLS 握手和 Native Hello。0 表示使用 5 秒。 | 配置默认拨号器。0 表示使用 30 秒。 |
| `ReadTimeout` | 设置后，限制显式 Ping 和空闲套接字验证的耗时。 | 用请求上下文或 `RequestTimeout` 限制响应体的读取时间。 |
| `TLSHandshakeTimeout` | 使用 `DialTimeout` 的建连时限。 | 限制 TLS 握手的耗时。0 表示使用 10 秒。 |
| `ResponseHeaderTimeout` | 仅用于 HTTP。 | 限制写完请求后等待响应头的时间。0 表示不限。 |

用请求上下文或 `Config.RequestTimeout` 限制查询执行和读取结果行的时间。调用方停止读取时，及时关闭流。[扫描与流式读取](10-scanning-and-streaming.md)

## 配置多个端点

用 `Config.Endpoints` 配置 HTTP 或 HTTPS URL，或用 `Config.Addrs` 配置 Native TCP 的 `host:port` 地址。使用结构化字段配置端点时，用 `Config.Auth` 提供共享凭据。DSN 可以包含用逗号分隔的主机列表。[客户端与传输](03-clients-and-transports.md)

| 策略 | 起始端点 |
| --- | --- |
| `FailoverInOrder` | 从列表的第一项开始。这是默认策略。 |
| `FailoverRoundRobin` | 每次发起 HTTP 请求或建立新的 Native 连接时，向后移动一个位置。 |
| `FailoverRandom` | 每次发起 HTTP 请求或建立新的 Native 连接时，随机选择起始位置。 |

遇到符合故障转移条件的建连错误，传输层会按列表顺序尝试其余端点，到末尾后从头继续。复用 Native 连接时，地址保持不变。因此，轮询和随机策略分散的是新建的 Native 连接。

```go id="ch16-http-pool" kind="package"
package example

import (
	"time"

	ckom "github.com/ecospec/go-ckom"
)

func OpenReplicas() (*ckom.Client, error) {
	return ckom.Open(ckom.Config{
		Protocol:       ckom.ProtocolHTTP,
		Endpoints:      []string{"https://ch-a.example:8443", "https://ch-b.example:8443"},
		Failover:       ckom.FailoverRoundRobin,
		RequestTimeout: 15 * time.Second,
		Pool: ckom.PoolConfig{
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			MaxConnsPerHost:       32,
			DialTimeout:           2 * time.Second,
			ResponseHeaderTimeout: 5 * time.Second,
		},
	})
}
```

<a name="fail-over-before-sending"></a>

## 发送前的故障转移

Native 在发送查询之前，如果套接字连接建立失败或 Hello 交互失败，可以试另一个地址。HTTP 如果能确认建连失败发生在取得连接、写入请求头或读取请求体之前，可以试另一个端点。收到 HTTP 503 等服务器响应时，传输层会把请求被拒绝的结果返回给调用方。

只要请求可能已经发出，传输层就会直接返回错误，避免重放操作。即使服务器已经接受写入，或调用方已经收到部分结果行，响应丢失或流中断仍可能导致 `ExecutionStateUnknown`。重试前先确认操作具备幂等性，或核对上一次操作的结果。[错误与安全](18-errors-and-security.md#decide-whether-to-retry)

## 健康探测与自定义网络配置

`HealthCheck(ctx)` 是 `Ping(ctx)` 的别名，已弃用。HTTP 探测 `/ping`。Native 租用一个连接，发送 Ping 并等待 Pong。一次探测只检查端点当时的状态。如果应用想绕开明确返回 503 的端点，可以先用单端点客户端逐一探测，再选择端点。

- `DialContext` 为 Native TCP 和内置 HTTP 传输提供自定义拨号器。拨号器需要响应上下文取消。
- `RoundTripper` 替换内置 HTTP 往返传输，包括连接池、拨号器和代理配置。要触发 HTTP 故障转移，错误必须能表明建连失败发生在请求发送前。包装传输时，保留请求上下文和其中的追踪钩子。
- `ProxyURL` 显式指定 HTTP 代理。`DisableProxy` 优先，设置后会禁用代理。否则，内置传输使用 `http.ProxyFromEnvironment`。

`RunInSession` 把 HTTP 请求固定到同一个端点，整个会话都使用同一个有效会话 ID。Native 会话使用固定到一个地址的专用连接池，池中只有一个套接字。一旦这个套接字丢失，会话的临时状态就会失效。需要时新建会话并重建状态。会话内的请求不会把临时表迁移到其他副本。[会话与临时表](11-sessions-and-temp-tables.md)

连接池故障转移示例展示两种处理方式。端口关闭时，传输层会自动切换端点。收到 503 后，应用自行选择端点。[连接池与故障转移示例](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
