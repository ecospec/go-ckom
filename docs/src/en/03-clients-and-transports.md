# Clients and transports

Layer 4 decouples execution contracts (`ckexec`) from concrete transports. Choose `ckexec/native` for Native TCP, `ckexec/ckhttp` for HTTP(S), `ckexec/stdsql` for `database/sql`, or an independent `contrib/` driver module (`contrib/clickhousev2`, `contrib/chgo`). Put endpoint, authentication, TLS, pool, and default settings in the driver `Config`, then pass `ckexec.ExecOption` values on individual calls.

## Open a client

Both built-in drivers expose structured `Open` and DSN-based `OpenDSN` constructors and satisfy `ckexec.Executor`, `ckexec.BatchExecutor`, and `ckexec.SessionExecutor`:

| Driver package | Constructors | Scheme & default port |
| --- | --- | --- |
| `ckexec/native` | `native.Open(ctx, native.Config{...})` · `native.OpenDSN(ctx, dsn, opts...)` | `clickhouse://` (`9000`) · `clickhouses://` (`9440`, TLS) |
| `ckexec/ckhttp` | `ckhttp.Open(ckhttp.Config{...})` · `ckhttp.OpenDSN(dsn, opts...)` | `http://` (`8123`) · `https://` (`8443` or explicit port) |

### DSN syntax

List comma-separated hosts with one optional userinfo prefix and a `/database` path, plus query parameters for default ClickHouse settings:

```text
clickhouses://reader@ch-a:9440,ch-b:9440/telemetry?max_threads=4
https://reader:secret@ch-a:8443,ch-b:8443/telemetry?max_threads=4
```

`native.ParseDSN(dsn)` and `ckhttp.ParseDSN(dsn)` extract credentials into `Config`, strip URL userinfo from endpoints, and return a fixed `invalid ClickHouse DSN` diagnostic without echoing credentials if parsing fails (`SEC-006`). Treat the returned `Config` as sensitive. `OpenDSN` applies functional `Option`s (`WithSettings`, `WithCompression`, `WithTLS`, `WithRoles`, `WithPlugins`, `WithLogger`, etc.) on top of the parsed `Config`.

## Pick a transport and format

- **`ckexec/native`**: Uses ClickHouse Native TCP (client revision `54460`) for all reads and columnar `InsertBlock` writes, plus bounded-chunk `InsertJSONEachRowStream`. Sessions pin a dedicated physical TCP socket lease.
- **`ckexec/ckhttp`**: Defaults to `DefaultFormat: "Native"` (reading at `client_protocol_version=54460` and writing `FORMAT Native` blocks at revision `0`), and also accepts `"JSON"`, `"JSONEachRow"`, and `"RowBinaryWithNamesAndTypes"`. Works cleanly through HTTP proxies and reverse gateways. Sessions pin one endpoint with a FIFO concurrency queue (`SessionMaxConcurrentRequests`, default `1`).

| Shared client setting | `native.Config` / `native.Option` | `ckhttp.Config` / `ckhttp.Option` |
| --- | --- | --- |
| Client label | `ClientName` / `WithClientName` | `Application` / `WithApplication` |
| Quota key | `QuotaKey` / `WithQuotaKey` | `QuotaKey` / `WithQuotaKey` |
| Default RBAC roles | `Roles` / `WithRoles` | `Roles` / `WithRoles` |
| Default query settings | `Settings []query.SettingKV` / `WithSettings` | `Settings []query.SettingKV` / `WithSettings` |
| Per-request timeout | `RequestTimeout` / `WithRequestTimeout` | `RequestTimeout` / `WithRequestTimeout` |
| Plugins & `slog` | `Plugins`, `Logger` / `WithPlugins`, `WithLogger` | `Plugins`, `Logger` / `WithPlugins`, `WithLogger` |
| Failover & pooling | `Addrs`, `Failover`, pool limits | `Endpoints`, `Failover`, pool limits, `ProxyURL`, `RoundTripper` |

[Pooling and failover](16-pooling-and-failover.md)

## Authentication and TLS

In `ckexec/ckhttp`, configure `ckhttp.Config.Auth` with `AuthMode`:

| `ckhttp.AuthMode` | Behavior |
| --- | --- |
| `AuthAuto` | Uses Bearer when `BearerToken`/`GetJWT` is set, Basic when `Username`/`Password` is set, otherwise sends no auth header. |
| `AuthBasic` | Sends HTTP Basic credentials. |
| `AuthHeaders` | Sends `X-ClickHouse-User` and `X-ClickHouse-Key`. |
| `AuthBearer` | Sends `Authorization: Bearer <token>` (calling `GetJWT(ctx)` per request when supplied). |
| `AuthMTLS` | Uses HTTPS client certificate authentication alongside the username header. |

In `ckexec/native`, configure `Username`/`Password`, `JWT` or `GetJWT func(context.Context) (string, error)` (evaluated when dialing each socket), and `TLS` (client certificate authentication uses TLS client certs).

Both drivers share `TLSConfig` (`Enabled`, `CAFile`/`CAPEM`, `CertFile`/`CertPEM`, `KeyFile`/`KeyPEM`, `ServerName`, `Config *tls.Config`, `InsecureSkipVerify`). Secure DSN schemes (`clickhouses://`, `https://`) enable TLS automatically with TLS 1.2 minimum by default.

## Compression

| Mode | `ckexec/ckhttp` | `ckexec/native` |
| --- | --- | --- |
| `CompressionNone` | No compression (default). | No compression (default). |
| `CompressionGzip`, `CompressionDeflate` | HTTP `Accept-Encoding` / `Content-Encoding` (stdlib). | Not applicable. |
| `CompressionLZ4` | ClickHouse checksummed framing (`compress=1` / `decompress=1`). | ClickHouse checksummed Native blocks. |
| `CompressionZSTD` | ClickHouse framing with ZSTD hooks. | ClickHouse Native blocks with ZSTD hooks. |

For ZSTD, supply both `ZSTDCompress` and `ZSTDDecompress` hooks (`WithZSTDCodecs`). ClickHouse frame writers cap each frame at 1 MiB of uncompressed input, and readers verify 16-byte `CH128` checksums and bounded lengths (128 MiB default cap). `ckhttp.Config` separates response `Compression` from `RequestCompression`.

## Settings and execution options

Build ClickHouse settings with `query.Setting(key, value)` (`query.SettingKV`). `query.ValidateSettings` rejects invalid or reserved keys (`query`, `query_id`, `database`, `session_id`, `session_timeout`, `session_check`, `role`, `default_format`, `user`, `username`, `password`, and `param_*`). When `async_insert` is enabled, the drivers enforce `wait_for_async_insert = 1` and reject an explicit false value.

Customize individual calls with `ckexec.ExecOption`:

| `ckexec.ExecOption` | Use |
| --- | --- |
| `WithQueryID(id)` | Bind an explicit ClickHouse `query_id` for correlation or `ckadmin.KillQuery(id)`. |
| `WithSettings(kvs...)` / `WithSettingsMap(m)` | Merge per-call ClickHouse settings onto the operation. |
| `WithTimeout(d)` | Set a per-call timeout deadline. |
| `WithFormat(format)` | Override response format on multi-format drivers such as `ckhttp`. |
| `WithRoles(roles...)` | Override RBAC roles for the call. Passing zero arguments explicitly selects `SET ROLE NONE` on Native TCP (rejected before send on HTTP because query parameters cannot express `NONE`). |
| `WithQuotaKey(key)` | Override the ClickHouse quota key. |
| `WithProgress(fn)` | Receive incremental Native TCP `ckexec.Progress` packets. |
| `WithProfileInfo(fn)` | Receive Native TCP `ckexec.ProfileInfo` packets. |
| `WithProfileEvents(fn)` | Receive Native TCP `ProfileEvents` `ColumnBlock`s. |
| `WithLogs(fn)` | Receive Native TCP server log `ColumnBlock`s. |

## Check and close the client

Call `client.Ping(ctx)` to verify reachability (`GET /ping` over HTTP or `Ping`/`Pong` over Native TCP). Always `Close()` the client when done; `Close` is idempotent, cancels background work, releases pooled connections, and drains in-flight HTTP session recovery goroutines.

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
