# Clients and transports

Choose a ClickHouse transport when you open a client. Put endpoint, authentication, TLS, and connection defaults in `Config`, then use execution options for request-level settings.

## Open a client

Use `Open(cfg Config) (*Client, error)` for structured configuration, or `OpenDSN(dsn string, opts ...Option) (*Client, error)` to start with a connection string. Both validate configuration and construct a transport. Call `Ping` to check connectivity.

| Structured configuration | Behavior |
| --- | --- |
| `Protocol: ProtocolHTTP` | Supply `Host` and optional `Pathname`, or a list of `Endpoints` with their own paths. The default host is `http://localhost:8123`. |
| `Protocol: ProtocolNative` | Supply `Addrs` as a list of `host:port` values. The structured default is `localhost:9000`. |
| Empty `Protocol` | Defaults to HTTP. A list of `Addrs` with no HTTP endpoint configuration or custom `RoundTripper` selects Native. |
| `Database` | Defaults to `default`. Database-qualified table definitions can address a specific database. |
| `DatabaseURL` | Supply a DSN with `Open`. Keep `Host`, `Pathname`, `Endpoints`, `Addrs`, `Database`, and `Auth` empty. An explicit protocol must match the DSN. |

### DSN syntax

| Scheme | Transport |
| --- | --- |
| `http://`, `https://` | HTTP and HTTPS. Include the ClickHouse port if it differs from the scheme's standard port. |
| `clickhouse://`, `clickhouses://` | Native TCP and Native TCP over TLS. The default ports for these DSNs are `9000` and `9440`. |

For example, `clickhouses://reader@ch-a:9440,ch-b:9440/telemetry?max_threads=4` sets two addresses, a shared username, the `telemetry` database, and a query setting. List hosts with commas and put a single optional userinfo prefix before the list. URL-encode reserved characters in credentials. The DSN path names the database. To set an HTTP proxy path, use a structured endpoint instead.

`ParseDSN(dsn string) (Config, error)` extracts URL userinfo into `Auth`, removes it from HTTP `Endpoints`, and returns no original `DatabaseURL`. Treat the returned `Config` as sensitive because it can still hold credentials. Parse failures report a generic validation error. `Open` with `DatabaseURL` merges DSN settings with explicit `Config.Settings`, giving explicit settings priority. `OpenDSN` applies each `Option` to the parsed configuration before opening it. In particular, the constructor option `WithSettings` replaces the parsed settings map.

## Pick a transport and format

HTTP works with HTTP endpoints and proxies. Use Native TCP for Native protocol connections and columnar batch writes. HTTP can also carry the `Native` result format. `ProtocolNative` selects the transport, while `Native` as a format describes the result encoding. [Inserts and batches](09-inserts-and-batches.md) · [Scanning and streaming](10-scanning-and-streaming.md)

| Field | Behavior |
| --- | --- |
| `DefaultHTTPFormat` | Defaults to `JSON`. Accepted values are `JSON`, `JSONEachRow`, and `Native`. Streaming uses `JSONEachRow` when the default is `JSON` and there is no explicit format override. Native TCP query results use `Native`. |
| `Application` | Sets the default HTTP `User-Agent` or the Native client name. |
| `QuotaKey` | Supplies the ClickHouse quota key over HTTP or Native. |
| `Roles` | Sets default roles for HTTP and Native TCP statements. Use `WithRoles` to set them when opening a DSN. |
| `Headers` | Supplies default HTTP headers as `http.Header`. Transport-managed headers and authentication have their own configuration. |
| `RequestTimeout` | Sets a per-request duration. Zero leaves the client request timeout unset. A context deadline can also bound time spent waiting for a session slot. |
| `Pool`, `Failover` | Set pool limits, transport timeouts, and endpoint selection. [Pooling and failover](16-pooling-and-failover.md) |

## Authentication and TLS

Set credentials in `Config.Auth`. Select the mode for the server or gateway you are connecting to.

| Mode | HTTP behavior | Native TCP behavior |
| --- | --- | --- |
| `AuthAuto` | Selects bearer authentication when a token or provider is supplied, Basic authentication when username or password is supplied, and otherwise leaves authentication headers alone. | The handshake uses username and password, or JWT credentials when supplied. |
| `AuthBasic` | Sends HTTP Basic credentials. | Sends username and password in the Native handshake. |
| `AuthHeaders` | Sends `X-ClickHouse-User` and `X-ClickHouse-Key`. | Rejected. |
| `AuthBearer` | Sends `Authorization: Bearer` with the token. | Uses ClickHouse's JWT handshake. |
| `AuthMTLS` | Uses HTTPS and sets ClickHouse's certificate-auth header with the username. | Requires TLS. The client certificate comes from the TLS configuration. |

Set either `BearerToken string` or `GetJWT func(context.Context) (string, error)`. Use `GetJWT` for rotating tokens. HTTP calls it while preparing a request, while Native calls it when opening a connection. A pooled Native connection keeps its authenticated identity for the life of the connection. Use TLS for credentials sent across the network.

Set `Config.TLS` to a `TLSConfig`. A secure DSN enables TLS automatically. Use `Enabled` for a structured Native TLS address or to promote structured HTTP endpoints to HTTPS.

- `CAFile` or `CAPEM` adds CA roots to the configured root pool or the system roots.
- `CertFile` or `CertPEM` supplies the client certificate. `KeyFile` or `KeyPEM` supplies its matching private key. For each item, choose one input form.
- `ServerName` sets the expected TLS server identity. `Config *tls.Config` supplies a base configuration that the client clones. The default configuration constructed by the library uses TLS 1.2 as the minimum.
- `InsecureSkipVerify` disables server certificate and hostname verification. Leave it false when you rely on TLS to authenticate the server.

## Compression

`Compression` selects response compression and `RequestCompression` selects request compression over HTTP. Both default to `CompressionNone`.

| Value | HTTP | Native TCP |
| --- | --- | --- |
| `CompressionNone` | No requested compression. | No compressed exchange when both directions are unset. |
| `CompressionGzip`, `CompressionDeflate` | HTTP content encoding. The client sets `Accept-Encoding` for responses or `Content-Encoding` for request bodies. | Unsupported. |
| `CompressionLZ4` | ClickHouse framing controlled by the `compress` and `decompress` URL flags. | ClickHouse compressed blocks. |
| `CompressionZSTD` | ClickHouse framing with ZSTD. | ClickHouse compressed blocks with ZSTD. |

For ZSTD, provide both `ZSTDCompress func(dst, src []byte) ([]byte, error)` and `ZSTDDecompress func(dst, src []byte, uncompressedSize int) ([]byte, error)`. ClickHouse frame writers split uncompressed data into chunks of at most 1 MiB by default. This chunk size applies to ClickHouse framing. Native TCP uses one method for the exchange. Set either direction, or set both to the same method. A pinned Native session cannot switch compression or authentication for an operation.

## Settings and execution options

`Settings` is `map[string]any`. Use a string, boolean, integer, or finite float for a value. `MergeSettings(layers ...Settings) (Settings, error)` normalizes keys to lowercase and values to strings. Later layers win. `ValidateSettings(settings Settings) error` checks a single map.

Use dedicated APIs for reserved keys `query`, `query_id`, `database`, `session_id`, `session_timeout`, `session_check`, `role`, `default_format`, `user`, `username`, `password`, and names beginning with `param_`. Keys that differ only by case are duplicates within a layer. When `async_insert` is enabled, the library injects `wait_for_async_insert=1` and rejects an explicit false value.

`client.WithSettings(settings)` returns a derived client that shares the parent transport. It applies defaults to each new request through that client. If the settings are invalid, the next execution reports the error. Execution combines compiled defaults, connection defaults, session defaults, derived defaults, per-call settings, and required compiler settings in that order.

| Execution option | Use |
| --- | --- |
| `WithExecSettings(Settings)` | Apply settings to one execution. |
| `WithQueryID(string)` | Assign a ClickHouse query ID for correlation or cancellation. |
| `WithExecTimeout(time.Duration)` | Override the configured timeout with a positive duration. Zero falls back to the client default. |
| `WithExecFormat(string)` | Request a result format supported by the transport and execution method. |
| `WithExecHeaders(http.Header)` | Override or extend HTTP headers for the request. |
| `WithExecRoles(...string)` | Override the default roles for an HTTP or Native TCP execution. |
| `WithExecAuth(Auth)` | Override credentials. The client rejects overrides when the DSN supplied credentials. |
| `WithExecCompression(Compression)`, `WithExecRequestCompression(Compression)` | Override response or request compression. Pass `CompressionNone` to explicitly clear a default. |
| `WithExecTrace(TraceContext)` | Set trace context explicitly. By default the runtime checks the Go context. |
| `WithIgnoreErrorResponse(...bool)` | Omit the argument for true. For a rejected HTTP command classified as a request failure, `ExecRaw` returns the response body and status in `ExecResult`. Check the status before treating the command as successful. |

Calling `WithRoles()` or `WithExecRoles()` with zero arguments, or setting `Config.Roles` to `[]string{}`, selects an explicit empty role list. Native TCP enforces it with `SET ROLE NONE`. HTTP sends named roles as query parameters, which cannot express `SET ROLE NONE`, so a statement with an effective empty role list returns a client validation error before sending a request. You can still open the HTTP client, call `Ping`, or override the empty default for an execution with `WithExecRoles("analyst")`.

Native TCP applies the requested roles on the leased socket before a query or batch. If a later execution omits roles, Native clears a cached client-managed selection with `SET ROLE DEFAULT`. Manual `SET ROLE` and `SET DEFAULT ROLE` invalidate the role cache. A pinned `RunInSession` reapplies client-managed roles on the next execution that specifies them. Without such an override, a manual `SET ROLE` remains in effect on the pinned connection. Outside a pinned session, the transport retires the socket after either manual role statement.

## Check and close the client

`Client.Ping(ctx)` calls the HTTP ping endpoint or exchanges Native ping and pong packets. `Client.HealthCheck(ctx)` is a deprecated alias for `Ping`. A successful check establishes transport reachability. Use a query to verify access to a database or table.

`Client.Close() error` cancels outstanding work, closes the transport when it implements `io.Closer`, and waits for tracked work. It is idempotent. Close the shared client when its owners are done. Closing a derived client also closes its parent and other derived clients.

```go id="ch03-ping" kind="program"
package main

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/ecospec/go-ckom"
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
	return client.Ping(ctx)
}

func main() {
	if err := check(); err != nil {
		log.Fatal(err)
	}
}
```
