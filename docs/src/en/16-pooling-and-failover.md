# Pooling and failover

Reuse a client to share transport connections across operations. Configure Native TCP socket leases and HTTP connections through `PoolConfig`, and list alternate endpoints for failures during connection establishment. Treat an ambiguous outcome as a separate application decision before retrying a write or restarting a stream.

## Connection limits and timeouts

Set `Config.Pool` or pass `ckom.WithPool` when opening a DSN. Native TCP checks out a handshaken socket exclusively for one exchange. A query holds its lease while rows are open. A batch holds its lease through completion or abort. Before reusing an idle socket, the pool checks it with Ping/Pong. It retires sockets that are unhealthy, expired, or left at an unsynchronized protocol boundary.

If an execution supplies no roles and its Native lease retains a client-managed role selection from earlier work, the client runs `SET ROLE DEFAULT` on that socket before sending the new statement. [Clients and transports](03-clients-and-transports.md)

HTTP uses the connection pool in `http.Transport`. Consuming rows to completion or closing the response releases its resources. A custom `RoundTripper` owns its own connection policy.

| `PoolConfig` field | Native TCP | Default HTTP transport |
| --- | --- | --- |
| `MaxOpenConns` | Caps all open sockets, including sockets being established. Zero is unlimited. | Use `MaxConnsPerHost`. |
| `MaxIdleConns` | Caps retained idle sockets across addresses. Zero retains none. | Caps idle connections across hosts. Zero selects 100. |
| `ConnMaxLifetime` | Retires a socket on reuse or release if its age exceeds the limit. Zero disables the limit. | No lifetime override. |
| `ConnMaxIdleTime` | Rejects an expired idle socket on checkout. Zero disables the limit. | Sets `IdleConnTimeout`. Zero selects 90 seconds. |
| `MaxIdleConnsPerHost` | HTTP only. | Caps idle connections per host. Zero uses the standard library default. |
| `MaxConnsPerHost` | HTTP only. | Caps dialing, active, and idle connections per host. Zero is unlimited. |
| `DialTimeout` | Covers each endpoint's dial, TLS handshake, and Native Hello. Zero selects five seconds. | Configures the default dialer. Zero selects 30 seconds. |
| `ReadTimeout` | Bounds explicit Ping and idle-socket validation when configured. | Use the request context or `RequestTimeout` for the response body. |
| `TLSHandshakeTimeout` | Uses the establishment budget from `DialTimeout`. | Bounds the TLS handshake. Zero selects 10 seconds. |
| `ResponseHeaderTimeout` | HTTP only. | Bounds the wait for response headers after writing the request. Zero disables the limit. |

Use the request context or `Config.RequestTimeout` to bound query execution and row consumption. Close a stream promptly if a caller stops reading. [Scanning and streaming](10-scanning-and-streaming.md)

## Configure multiple endpoints

Set `Config.Endpoints` to HTTP or HTTPS URLs, or `Config.Addrs` to Native TCP `host:port` addresses. Supply shared credentials with `Config.Auth` for structured endpoints. A DSN can use a comma-separated host list. [Clients and transports](03-clients-and-transports.md)

| Strategy | Starting endpoint |
| --- | --- |
| `FailoverInOrder` | Starts with the first entry. This is the default. |
| `FailoverRoundRobin` | Advances the starting position on each HTTP request or new Native dial. |
| `FailoverRandom` | Picks a random starting position on each HTTP request or new Native dial. |

On an eligible establishment failure, the transport tries the remaining entries in list order, wrapping at the end. A reused Native lease keeps its address. Round-robin and random therefore distribute new Native connections.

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

## Fail over before sending

Native can try another address after a failed socket establishment or Hello exchange, before sending the query. HTTP can try another endpoint when it can identify an establishment failure before obtaining a connection, writing request headers, or consuming the request body. A server response such as HTTP 503 returns to the caller as a rejected request.

Once the request may have been sent, the transport returns the failure without replaying the operation. A lost reply or broken stream can produce `ExecutionStateUnknown` even if the server accepted the write or the caller received some rows. Use the operation's idempotency or reconcile its outcome before retrying. [Errors and security](18-errors-and-security.md#decide-whether-to-retry)

## Health probes and custom networking

`HealthCheck(ctx)` is a deprecated alias for `Ping(ctx)`. HTTP probes `/ping`. Native sends a Ping and waits for Pong on a lease. A probe checks the endpoint at that moment. An application that wants to route around explicit 503 responses can probe individual endpoints with single-endpoint clients before selecting one.

- `DialContext` supplies a custom dialer for Native TCP and the built-in HTTP transport. Honor context cancellation in the dialer.
- `RoundTripper` replaces the built-in HTTP round tripper, including its pool, dialer, and proxy configuration. HTTP failover requires an error that identifies a pre-send establishment failure. Preserve the request context and its tracing hooks in wrappers.
- `ProxyURL` selects an explicit HTTP proxy. `DisableProxy` takes precedence and disables proxying. Otherwise the built-in transport uses `http.ProxyFromEnvironment`.

`RunInSession` pins HTTP requests to one endpoint and uses the same effective session ID throughout. A Native session uses a dedicated single-socket pool pinned to one address. Losing that session socket invalidates its temporary state. Create a new session and rebuild the state when appropriate. Session-scoped requests do not migrate temporary tables to a different replica. [Sessions and temporary tables](11-sessions-and-temp-tables.md)

The pool-failover example contrasts automatic recovery from a closed port with application-level routing after a 503. [Pool and failover example](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
