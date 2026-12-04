# 客户端与传输

创建客户端时选择连接 ClickHouse 的传输方式。在 `Config` 中配置端点、认证、TLS 和连接默认值，再用执行选项设置单次请求。

<!-- src:docs/src/en/03-clients-and-transports.md:4ee531a2 -->

## 创建客户端

使用结构化配置时调用 `Open(cfg Config) (*Client, error)`，已有连接字符串时调用 `OpenDSN(dsn string, opts ...Option) (*Client, error)`。两者都会验证配置并创建传输对象。调用 `Ping` 检查连接是否可达。

| 结构化配置 | 行为 |
| --- | --- |
| `Protocol: ProtocolHTTP` | 填写 `Host`，可选填 `Pathname`，也可以在 `Endpoints` 中列出各自带路径的端点。默认地址是 `http://localhost:8123`。 |
| `Protocol: ProtocolNative` | 在 `Addrs` 中列出 `host:port` 地址。使用结构化配置时，默认地址是 `localhost:9000`。 |
| `Protocol` 为空 | 默认使用 HTTP。如果提供了 `Addrs` 列表，且没有配置 HTTP 端点或自定义 `RoundTripper`，则选用 Native 传输。 |
| `Database` | 默认为 `default`。在表定义中带上数据库名，就可以访问指定的数据库。 |
| `DatabaseURL` | 用 `Open` 打开 DSN，`Host`、`Pathname`、`Endpoints`、`Addrs`、`Database` 和 `Auth` 都留空。显式指定的协议必须与 DSN 一致。 |

### DSN 语法

| URL 协议 | 传输方式 |
| --- | --- |
| `http://`、`https://` | 分别使用 HTTP 和 HTTPS。如果 ClickHouse 的端口与对应协议的标准端口不同，就在 URL 中写明端口。 |
| `clickhouse://`、`clickhouses://` | 分别使用 Native TCP 和启用 TLS 的 Native TCP。这两种 DSN 的默认端口分别是 `9000` 和 `9440`。 |

例如，`clickhouses://reader@ch-a:9440,ch-b:9440/telemetry?max_threads=4` 指定了 2 个地址、共用的用户名、`telemetry` 数据库和一项查询设置。主机之间用逗号分隔。需要提供用户信息时，只在列表开头写一次。凭据中的保留字符要做 URL 编码。DSN 的路径用来指定数据库名。需要指定 HTTP 代理路径时，使用结构化端点配置。

`ParseDSN(dsn string) (Config, error)` 把 URL 中的用户信息提取到 `Auth`，从 HTTP `Endpoints` 中移除这些信息，返回值也不保留原始的 `DatabaseURL`。返回的 `Config` 仍可能包含凭据，要按敏感信息处理。解析失败时，函数会返回通用的验证错误。用 `Open` 打开 `DatabaseURL` 时，DSN 设置会与显式指定的 `Config.Settings` 合并，显式设置优先。`OpenDSN` 会先将每个 `Option` 应用到解析出的配置，再打开客户端。其中，构造选项 `WithSettings` 会替换解析出的整个设置映射。

## 选择传输方式和格式

HTTP 可以连接 HTTP 端点和代理。用 Native TCP 建立 Native 协议连接或批量写入列式数据。HTTP 也能传输 `Native` 格式的结果。`ProtocolNative` 选择传输方式，而作为格式名称的 `Native` 指结果的编码方式。[插入与批处理](09-inserts-and-batches.md) · [扫描与流式读取](10-scanning-and-streaming.md)

| 字段 | 行为 |
| --- | --- |
| `DefaultHTTPFormat` | 默认为 `JSON`。可选值为 `JSON`、`JSONEachRow` 和 `Native`。默认值为 `JSON` 且没有显式指定其他格式时，流式读取使用 `JSONEachRow`。Native TCP 的查询结果使用 `Native`。 |
| `Application` | 设置默认的 HTTP `User-Agent` 或 Native 客户端名称。 |
| `QuotaKey` | 为 HTTP 或 Native 传输提供 ClickHouse 配额键。 |
| `Roles` | 为 HTTP 和 Native TCP 语句设置默认角色。用 DSN 打开客户端时，可用 `WithRoles` 设置。 |
| `Headers` | 用 `http.Header` 提供默认的 HTTP 请求头。传输层负责管理的请求头和认证有各自的配置项。 |
| `RequestTimeout` | 设置单次请求的超时时长。设为 0 时，客户端不设置请求超时。Go 上下文的截止时间也可以限制等待会话名额的时长。 |
| `Pool`、`Failover` | 设置连接池上限、传输超时和端点选择策略。[连接池与故障转移](16-pooling-and-failover.md) |

## 认证与 TLS

在 `Config.Auth` 中设置凭据。根据要连接的服务器或网关选择认证模式。

| 模式 | HTTP 行为 | Native TCP 行为 |
| --- | --- | --- |
| `AuthAuto` | 提供令牌或令牌提供函数时，使用 Bearer 认证。如果没有令牌或提供函数，但提供了用户名或密码，就用 Basic 认证。都未提供时，保留现有认证头。 | 握手时使用用户名和密码，也可使用提供的 JWT 凭据。 |
| `AuthBasic` | 发送 HTTP Basic 凭据。 | 在 Native 握手时发送用户名和密码。 |
| `AuthHeaders` | 发送 `X-ClickHouse-User` 和 `X-ClickHouse-Key`。 | 拒绝这种模式。 |
| `AuthBearer` | 用 `Authorization: Bearer` 发送令牌。 | 使用 ClickHouse 的 JWT 握手。 |
| `AuthMTLS` | 使用 HTTPS，并在 ClickHouse 的证书认证请求头中填写用户名。 | 需要 TLS。客户端证书取自 TLS 配置。 |

在 `BearerToken string` 和 `GetJWT func(context.Context) (string, error)` 中选一项设置。令牌需要轮换时，用 `GetJWT`。HTTP 传输在准备请求时调用它，Native 传输在建立连接时调用它。连接池中的 Native 连接在整个生命周期内沿用认证时的身份。经网络发送凭据时使用 TLS。

将 `Config.TLS` 设为一个 `TLSConfig`。使用安全协议的 DSN 会自动启用 TLS。使用结构化配置连接 Native TLS 地址，或需要将结构化配置中的 HTTP 端点升级为 HTTPS 时，设置 `Enabled`。

- `CAFile` 或 `CAPEM` 将根 CA 证书加入配置的根证书池或系统根证书池。
- 用 `CertFile` 或 `CertPEM` 提供客户端证书，用 `KeyFile` 或 `KeyPEM` 提供与证书匹配的私钥。证书和私钥各选一种输入形式。
- `ServerName` 指定 TLS 要验证的服务器身份。`Config *tls.Config` 提供基础配置，客户端会复制这份配置。库创建的默认配置最低使用 TLS 1.2。
- `InsecureSkipVerify` 会关闭服务器证书和主机名验证。依赖 TLS 验证服务器身份时，保持这个选项为 false。

## 压缩

使用 HTTP 时，`Compression` 选择响应压缩方式，`RequestCompression` 选择请求压缩方式。两者均默认为 `CompressionNone`。

| 值 | HTTP | Native TCP |
| --- | --- | --- |
| `CompressionNone` | 不请求压缩。 | 两个方向都未设置压缩方式时，往返数据都不压缩。 |
| `CompressionGzip`、`CompressionDeflate` | 使用 HTTP 内容编码。客户端用 `Accept-Encoding` 指定可接受的响应编码，用 `Content-Encoding` 标明请求体的编码。 | 不支持。 |
| `CompressionLZ4` | 使用 ClickHouse 帧格式，由 URL 中的 `compress` 和 `decompress` 参数控制。 | 使用 ClickHouse 压缩块。 |
| `CompressionZSTD` | 使用 ZSTD 压缩的 ClickHouse 帧。 | 使用 ZSTD 压缩的 ClickHouse 块。 |

使用 ZSTD 时，同时提供 `ZSTDCompress func(dst, src []byte) ([]byte, error)` 和 `ZSTDDecompress func(dst, src []byte, uncompressedSize int) ([]byte, error)`。ClickHouse 的帧写入器默认将未压缩的数据切分成不超过 1 MiB 的块。这个大小限制适用于 ClickHouse 帧。Native TCP 在两个传输方向上使用同一种压缩方式。只需设置其中一个方向，也可以将两个方向设为同一种压缩方式。绑定到固定连接的 Native 会话不能为单次操作更换压缩方式或认证。

## 设置与执行选项

`Settings` 的类型是 `map[string]any`。值可以是字符串、布尔值、整数或有限浮点数。`MergeSettings(layers ...Settings) (Settings, error)` 把键统一转为小写，把值统一转为字符串。后面的设置层覆盖前面的同名设置。`ValidateSettings(settings Settings) error` 验证单个映射。

保留键 `query`、`query_id`、`database`、`session_id`、`session_timeout`、`session_check`、`role`、`default_format`、`user`、`username`、`password` 及以 `param_` 开头的键都要用专用 API 设置。同一层中，仅大小写不同的键视为重复。启用 `async_insert` 后，库会自动加入 `wait_for_async_insert=1`，并拒绝显式指定的 false 值。

`client.WithSettings(settings)` 返回一个与父客户端共用传输对象的派生客户端。经派生客户端发出的每个新请求都会应用这些默认设置。如果设置无效，下次执行时会报错。执行时按顺序合并编译后的默认设置、连接默认设置、会话默认设置、派生客户端的默认设置、单次调用的设置，以及编译器要求的设置。

| 执行选项 | 用途 |
| --- | --- |
| `WithExecSettings(Settings)` | 为单次执行应用设置。 |
| `WithQueryID(string)` | 指定 ClickHouse 查询 ID，方便关联或取消查询。 |
| `WithExecTimeout(time.Duration)` | 传入正的时长可覆盖已配置的超时。设为 0 时沿用客户端默认值。 |
| `WithExecFormat(string)` | 请求传输方式和执行方法都支持的结果格式。 |
| `WithExecHeaders(http.Header)` | 覆盖或补充本次请求的 HTTP 请求头。 |
| `WithExecRoles(...string)` | 覆盖单次 HTTP 或 Native TCP 执行的默认角色。 |
| `WithExecAuth(Auth)` | 覆盖凭据。如果凭据来自 DSN，客户端会拒绝覆盖。 |
| `WithExecCompression(Compression)`、`WithExecRequestCompression(Compression)` | 覆盖响应或请求的压缩方式。传入 `CompressionNone` 可显式清除默认的压缩设置。 |
| `WithExecTrace(TraceContext)` | 显式设置追踪上下文。运行时默认从 Go 上下文查找追踪信息。 |
| `WithIgnoreErrorResponse(...bool)` | 省略参数时取 true。如果 HTTP 命令被拒绝，且归类为请求失败，`ExecRaw` 会在 `ExecResult` 中返回响应体和状态。先检查状态，再判断命令是否成功。 |

不带参数调用 `WithRoles()` 或 `WithExecRoles()`，或者把 `Config.Roles` 设为 `[]string{}`，都会显式选择空角色列表。Native TCP 会执行 `SET ROLE NONE`。HTTP 通过查询参数发送角色名，这些参数无法表达 `SET ROLE NONE`，因此语句使用空角色列表时，客户端会在发送请求前返回验证错误。仍然可以创建 HTTP 客户端、调用 `Ping`，或用 `WithExecRoles("analyst")` 为单次执行覆盖空的默认角色列表。

Native TCP 会在查询或批处理开始前，在租用的套接字上应用请求指定的角色。如果后续执行未指定角色，Native 会用 `SET ROLE DEFAULT` 清除缓存的客户端角色设置。手动执行 `SET ROLE` 或 `SET DEFAULT ROLE` 会使该缓存失效。在 `RunInSession` 的固定连接中，下一次指定了客户端角色的执行会重新应用这些角色。没有此类角色覆盖时，手动执行的 `SET ROLE` 会在固定连接中继续生效。在固定会话之外，传输层会在上述任一手动角色语句执行后关闭该套接字。

## 检查并关闭客户端

`Client.Ping(ctx)` 调用 HTTP 的 ping 端点，或用 Native 协议收发 ping 和 pong 数据包。`Client.HealthCheck(ctx)` 会调用 `Ping`。检查成功说明传输可达。要验证能否访问数据库或表，执行一条查询。

`Client.Close() error` 会取消尚未完成的操作，关闭实现了 `io.Closer` 的传输对象，并等待已跟踪的操作结束。这个方法是幂等的。等所有调用方都用完共享客户端，再关闭它。关闭派生客户端也会关闭父客户端和其他派生客户端。

```go id="ch03-ping" kind="program"
package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/MunMunMiao/go-ckom"
)

func check() (err error) {
	client, err := ckom.Open(ckom.Config{
		Protocol:       ckom.ProtocolHTTP,
		Host:           "http://127.0.0.1:8123",
		Application:    "telemetry-worker",
		RequestTimeout: 5 * time.Second,
		Settings:       ckom.Settings{"max_threads": 4},
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.HealthCheck(ctx)
}

func main() {
	if err := check(); err != nil {
		log.Fatal(err)
	}
}
```
