# Pooling and failover

Reuse one `*native.Client` or `*ckhttp.Client` across goroutines to share connection pools. Configure pool limits, timeouts, and multi-endpoint failover in `native.Config` or `ckhttp.Config`. Pre-send establishment failures fail over automatically; once a request may have reached ClickHouse (`ExecutionStateUnknown`), the drivers never replay writes automatically.

## Connection limits and timeouts

- **Native TCP (`ckexec/native`)**: Checks out a handshaken TCP socket exclusively for each query or `InsertBlock`. Idle sockets are validated with `Ping`/`Pong` before reuse, and sockets left at an unsynchronized boundary or interrupted by a cancel deadline are permanently retired.
- **HTTP(S) (`ckexec/ckhttp`)**: Uses a pooled `http.Transport`. Consuming a stream to `io.EOF` or calling `Close()` releases the response body and returns the connection to the pool.

| Config field | `native.Config` (Native TCP) | `ckhttp.Config` (HTTP/S) |
| --- | --- | --- |
| `MaxOpenConns` | Caps open and dialing sockets (0 = unlimited). | Use `MaxConnsPerHost`. |
| `MaxIdleConns` | Caps idle sockets across addresses. | Caps idle connections across hosts (0 = 100). |
| `MaxIdleConnsPerHost` | Native uses `MaxIdleConns`. | Caps idle connections per host. |
| `MaxConnsPerHost` | Native uses `MaxOpenConns`. | Caps active + dialing + idle connections per host (0 = unlimited). |
| `ConnMaxLifetime` | Retires sockets older than this duration. | Managed by transport/idle time. |
| `ConnMaxIdleTime` | Rejects expired idle sockets on checkout. | Sets `IdleConnTimeout` (0 = 90 s). |
| `DialTimeout` | Covers TCP dial, TLS handshake, and Native Hello. | Configures default dialer timeout. |
| `ReadTimeout` | Bounds Ping and idle-socket checks. | Use `ctx` or `RequestTimeout`. |
| `TLSHandshakeTimeout` | Covered by `DialTimeout`. | Bounds TLS handshake (0 = 10 s). |
| `ResponseHeaderTimeout` | HTTP only. | Bounds wait for response headers. |
| `RequestTimeout` | Default per-operation deadline. | Default per-operation deadline. |

## Multi-endpoint failover strategies

Configure multiple endpoints via `native.Config.Addrs`, `ckhttp.Config.Endpoints`, or a comma-separated DSN host list. Both drivers support the same failover strategies:

| Strategy | Starting endpoint |
| --- | --- |
| `FailoverInOrder` | Starts at index 0 (default). |
| `FailoverRoundRobin` | Advances starting index on each HTTP request or new Native dial. |
| `FailoverRandom` | Picks a random starting index on each HTTP request or new Native dial. |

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

## Fail over before sending

On an eligible pre-send establishment failure (such as TCP dial refused or Native Hello failure before sending a query), the transport advances through the remaining endpoints in list order.

- A server response such as HTTP 503 returns immediately as `ckexec.ExecutionStateRejected` rather than retrying silently.
- Any failure after request bytes may have reached ClickHouse returns `ckexec.ExecutionStateUnknown` without automatic replay. [Errors and security](18-errors-and-security.md#decide-whether-to-retry)

## Health probes, custom networking, and session pinning

- Call `client.Ping(ctx)` to probe endpoint liveness (`GET /ping` over HTTP or `Ping`/`Pong` over Native TCP). Applications that want to route around HTTP 503 nodes can probe endpoints before issuing queries.
- Supply `DialContext` on either driver, or `RoundTripper`, `ProxyURL`, and `DisableProxy` on `ckhttp.Config` (by default `ckhttp` uses `http.ProxyFromEnvironment`).
- `ckexec.RunInSession` pins HTTP sessions to a single endpoint and Native sessions to a dedicated single-socket lease; losing a pinned socket ends session continuity rather than silently migrating temporary tables or active transactions to another replica. [Sessions, temporary tables, and transactions](11-sessions-and-temp-tables.md)

The `pool-failover` example demonstrates automatic in-order failover past a closed port alongside application-level probing around an HTTP 503 replica. [Pool and failover example](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
