# Errors and security

Use the error kind to locate a failure and the execution state to decide whether retrying is safe. Check stream completion even after receiving valid rows. Use bound values, validated identifiers, and bounded error labels at application boundaries.

## Inspect typed errors

| API | What it exposes |
| --- | --- |
| `*ckom.Error` | Kind, execution state, operation, query and session IDs, HTTP status or ClickHouse code, and underlying cause when available. |
| `*ckom.DecodeError` | The failed value, row index, column or path, expected type, and cause. It also matches `*ckom.Error`. |
| `*ckom.ServerException` | ClickHouse code and any available name, message, stack, and nested exceptions. Inspect `ckom.Error.Exception`. |
| `AsClickHouseError(err)`, `IsClickHouseError(err)` | Find a wrapped `*ckom.Error` with a recognized kind and execution state. Client errors can also match. |
| `AsDecodeError(err)`, `IsDecodeError(err)` | Find a wrapped decode error. |

`ErrorKind` is closed. Its values are `client_validation`, `session`, `internal`, `decode`, `request_failed`, `timeout`, and `aborted`. Inspect the fields to distinguish a local validation failure, a transport failure, a server rejection, or a decode error after a response arrived.

For server rejections over HTTP and Native TCP, `Error.Message` and `err.Error()` are sanitized. The rendered error uses the ClickHouse code and name or HTTP status where available. For explicit diagnostic inspection, HTTP retains bounded server text in `Error.ResponseText` and clears it on authentication failures. Native TCP retains bounded exception details in `Error.Exception`. These diagnostic fields can contain SQL or bound values from the server.

## Decide whether to retry

| `ExecutionState` | What it tells you | Caller action |
| --- | --- | --- |
| `not_sent` (`ExecutionStateNotSent`) | The operation failed before the request could be sent. | Correct a validation or session problem first. Transient establishment failures may be retried with a fresh context or alternate endpoint. |
| `rejected` (`ExecutionStateRejected`) | The request failed with a server rejection, or the client rejected a response, for example on decode. | Inspect the code and kind. Fix the failed condition. A decode failure can occur after execution, and a server exception does not establish rollback. |
| `unknown` (`ExecutionStateUnknown`) | The transport cannot determine the server outcome. | Reconcile writes by query ID or application key before retrying, or use a verified idempotency policy. Account for any rows already consumed before restarting a read. |

A timeout or cancellation can occur before or after sending. Read the execution state instead of inferring it from the error text. Treat an unclassified error conservatively. The built-in failover path only tries another endpoint when it identifies a pre-send establishment failure. [Pooling and failover](16-pooling-and-failover.md#fail-over-before-sending)

## Use bounded error labels

`ClassifyError(err)` returns a `SafeErrorClassification` for telemetry. The vocabulary includes 647 recognized ClickHouse error codes and 64 assigned HTTP status codes. A recognized ClickHouse code supplies its canonical name and code label. An assigned HTTP status supplies the status label when there is no ClickHouse code. Unrecognized codes are omitted. Unknown kind or state values map to `_OTHER`, and an untyped error gets the generic `Error` type. A nil error yields an empty classification.

Log the classification fields for low-cardinality error reporting. Raw errors can include server messages, stack traces, SQL fragments, or input values. The root OTel plugin redacts recognized credential patterns and bounds diagnostic messages when both diagnostic gates allow them. Explicit unsafe slog options expose the original error. [Plugins and OpenTelemetry](15-plugins-and-otel.md)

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

## Check the end of a response

HTTP can send status 200 and valid rows before emitting a ClickHouse exception. On servers with the 25.11+ tagged format, the in-band frame starts with `\r\n__exception__\r\n<tag>\r\n`. The reader checks the announced `X-ClickHouse-Exception-Tag`, the footer tag, and the message byte length. For legacy framing it uses a 64 KiB tail look-behind and an anchored exception check at an eligible boundary. The text `__exception__` alone can be ordinary row data.

Native TCP reports server exceptions in typed `Exception` packets with code, name, message, stack, and optional nested entries. Both transports can yield valid prefix rows before a terminal failure. Check `Rows.Err()` or the terminal error from `Stream`, and close rows on early exit. [Scanning and streaming](10-scanning-and-streaming.md)

## Build and validate SQL safely

Bind values through the typed builder or `cksql.SQL`, whose template only accepts a constant. Use `cksql.Identifier` or `cksql.QualifiedIdentifier` for the corresponding identifier roles. `ValidateIdentifier` checks a single identifier. `ValidateSingleStatement` uses a lexer that respects quoted text and comments, accepts one statement with an optional terminal semicolon, and rejects additional statements. This check controls statement boundaries. Callers still choose which SQL operations to authorize.

For literal substring matching, use `ckom.Contains` or `ckom.ContainsIgnoreCase`. They escape `%`, `_`, and backslash in the value before adding wildcard delimiters and binding it. Use `ValidateSettings` for settings assembled from input. The validator rejects invalid or reserved names, case-insensitive duplicates, and unsupported values. Effective settings also enforce acknowledgement when `async_insert` is enabled. [Raw SQL and cksql](13-raw-sql-cksql.md)

### Trusted-only APIs

These APIs send caller text as SQL. Pass constants or text your program controls, and keep request data in bound arguments and checked identifiers.

| API | Trusted input |
| --- | --- |
| `Exec`, `Command`, `ExecRaw`, `QueryRaw`, `RawQuery`, `QueryColumnMetadata` | The `sql` string. Prefer `ExecFragment`, `CommandFragment`, and `RawQueryFragment` with `cksql.SQL`. |
| `Session.CreateTemporaryTableRaw`, `ExplainOptions.RawStatement` | The complete statement. |
| `ExecCompiled` | `Statement` and `Body`, when a builder did not produce them. |
| `database/sql` queries through `sqlcompat` | The query text. |
| `cksql.Raw`, `ckom.RawFragment` | The whole string, including when it is an argument of `cksql.SQL`. |
| `cksql.Build` | Every plain `string` part. |
| `cksql.Format` | The template. |

## Security and reliability invariants

| ID | Invariant |
| --- | --- |
| `F1` | Enum descriptors validate signed `Enum8` and `Enum16` member bounds and escape labels independently. |
| `SEC-002` | A single parameter collector assigns `{orm_paramN:Type}` placeholders and preserves types, values, and forced settings across nested and outer plans. |
| `SEC-003` | Sessions validate temporary table names, register the objects they create, and clean up their objects while preserving the callback error. |
| `SEC-004` | HTTP exception detection verifies the response boundary and tagged framing when available, or uses the bounded legacy fallback. Valid prefix rows survive terminal failures. |
| `SEC-005` | Telemetry defaults to safe fields and closed classifications. Opted-in OTel error diagnostics apply bounded redaction. |
| `SEC-006` | Valid DSNs extract auth and strip URL userinfo from endpoints. Invalid DSNs return the fixed `invalid ClickHouse DSN` diagnostic without echoing credentials. |
| `REL-001` | One normalized effective session ID drives the wire, limiter, routing, and events. Explicit disable and omission have distinct behavior. |
| `REL-002` | Upload paths validate before acquiring sources, close each source once, and preserve the primary failure. A close error surfaces when it is the only failure. |
| `REL-003` | The library isolates logger and hook failures from query completion and other hooks. |
| `REL-004` | The API validates synchronously. Streamed upload producer failures surface at the operation boundary. |
| `REL-005` | HTTP canonicalizes names before merging headers. Per-call headers override defaults, and protected transport, session, and routing headers apply last. |

See the protocol and verification details in [Architecture](../../architecture.md).
