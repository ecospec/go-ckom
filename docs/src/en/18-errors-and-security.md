# Errors and security

Inspect `*ckexec.Error` to classify failures by `ErrorKind` and decide whether retry is safe using the 3-state `ExecutionState` model. Use `ckexec.ClassifyError` for bounded low-cardinality telemetry, keep SQL templates statically checked via `query`/`cksql`/`ckadmin`, and always check terminal stream errors even after valid prefix rows arrive.

## Inspect typed errors

| API in `ckexec` | What it exposes |
| --- | --- |
| `*ckexec.Error` | `Kind`, `ExecutionState`, sanitized `Message`, `Operation`, `QueryID`, `SessionID`, `HTTPStatus`, `ClickHouseCode`, `ClickHouseName`, `ResponseText`, `RequestTimeout`, `Exception`, and `Cause`. |
| `*ckexec.DecodeError` | `Path`, `Column`, `ExpectedType`, `RowIndex`, `CauseValue`, and wrapped cause. |
| `*ckexec.ServerException` | ClickHouse `Code`, `Name`, `Message`, `Stack`, and `Nested` exceptions on Native TCP (`Error.Exception`). |
| `AsClickHouseError(err)` / `IsClickHouseError(err)` | Finds a wrapped `*ckexec.Error` with a recognized kind and execution state. |
| `AsDecodeError(err)` / `IsDecodeError(err)` | Finds a wrapped `*ckexec.DecodeError`. |
| Sentinel errors | `ErrNoRows`, `ErrMultipleRows`, `ErrMissingCapability`, `ErrTransactionsUnsupported`, `ErrEmbeddedPointerField`. |

`ckexec.ErrorKind` is closed: `client_validation`, `session`, `internal`, `decode`, `request_failed`, `timeout`, and `aborted`. For server rejections, `Error.Message` and `err.Error()` are sanitized to the ClickHouse code/name or HTTP status. Bounded server diagnostics live explicitly in `Error.ResponseText` (cleared on HTTP auth failures) or `Error.Exception` (Native TCP).

## Decide whether to retry (`ExecutionState`)

| `ckexec.ExecutionState` | Meaning | Caller action |
| --- | --- | --- |
| `ExecutionStateNotSent` (`"not_sent"`) | Failed locally or before request bytes reached the server. | Fix validation/session errors; pre-send transport failures are safe to retry with a fresh context or alternate endpoint. |
| `ExecutionStateRejected` (`"rejected"`) | Definitive server rejection or local decode rejection. | Inspect `ClickHouseCode` / `HTTPStatus` / `Kind`. Note that a server error on a multi-block insert does not roll back previously acknowledged blocks. |
| `ExecutionStateUnknown` (`"unknown"`) | Timeout, cancellation, mid-commit disconnect, or truncated exchange left the server outcome uncertain. | **Never automatically replay writes.** Reconcile by `QueryID` or application idempotency key first; account for already-consumed prefix rows before restarting reads. |

## Use bounded error labels for telemetry

`ckexec.ClassifyError(err)` projects any error into a `ckexec.SafeErrorClassification` (`ErrorType`, `Kind`, `ExecutionState`, `StatusCode`, `ClickHouseCode`, `HTTPStatus`) backed by a closed table of **647 ClickHouse error codes** and **64 HTTP status codes**. Unknown codes map safely to `_OTHER` so dynamic server messages never explode metric cardinality or leak bound values.

Use `ckexec.RedactDiagnostic(msg, limit)` when explicitly opting in to diagnostic logs (`WithSlogUnsafeErrorDiagnostics`, `ckotel.WithIncludeErrorDiagnostics`); it strips control characters, scrubs credentials/URL userinfo, and bounds UTF-8 length.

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

## Mid-stream exceptions and termination

- **HTTP(S)**: ClickHouse can emit HTTP 200 and valid prefix rows before hitting an exception. `ckexec/ckhttp` verifies ClickHouse 25.11+ tagged `\r\n__exception__\r\n<tag>\r\n...` frames against `X-ClickHouse-Exception-Tag` and message byte length, falling back to an anchored 64 KiB legacy look-behind on older releases.
- **Native TCP**: Exceptions arrive as typed `Exception` packets.
- Always drain or close streams and check the terminal error from `StreamMapped` or `DynamicCursor.Err()`.
- To actively cancel a running server query, attach `ckexec.WithQueryID(id)` on the call and execute `ckadmin.KillQuery(id).Sync().ToSQL()` via `ckexec.Run`.

## Compile-time SQL safety and invariants

- **Constant & sealed templates**: `cksql.SQL` accepts only compile-time string constants; `cksql.Embed` accepts only compiler-sealed `embed.FS` plus a constant path. Passing runtime strings or arbitrary `fs.FS` fails at compile time.
- **Mutation `WHERE` guard**: `ckadmin.LightweightDelete`, `AlterDelete`, and `AlterUpdate` reject empty, omitted, or optional-filter-tainted predicates (`expr.Opt`, `expr.OptSlice`, `expr.When`). Use `expr.RequiredSlice` (fail-closed `0 = 1`) for tenant/RBAC authorization lists.
- **Literal escaping & settings validation**: `expr.Contains` escapes `\`, `%`, and `_` before adding wildcards. `query.ValidateSettings` rejects invalid/reserved keys and duplicate case-insensitive keys.

| ID | Security & reliability invariant |
| --- | --- |
| `F1` | `Enum8` and `Enum16` validate signed widths and escape labels independently. |
| `SEC-001` | Raw SQL requires compile-time constants (`cksql.SQL`) or sealed `embed.FS` (`cksql.Embed`); `ckadmin` mutations forbid empty/tainted `WHERE`. |
| `SEC-002` | One parameter collector assigns `{ckp_N:Type}` with pre-formatted `HTTPText`/`NativeText` and forced settings across CTEs, subqueries, unions, and `INSERT ... SELECT`. |
| `SEC-003` | `RunInSession` validates and registers temporary table names before creation, drops them in LIFO order under an independent deadline, and preserves callback errors. |
| `SEC-004` | HTTP detects tagged and legacy in-band exceptions at protocol boundaries while preserving valid prefix rows. |
| `SEC-005` | Default `slog` and `ckotel` telemetry uses closed classification tables and low-cardinality fields; opt-in diagnostics apply bounded redaction. |
| `SEC-006` | `ParseDSN` strips URL userinfo from endpoints and returns a fixed diagnostic without credentials on invalid DSNs. |
| `REL-001` | One normalized session ID drives wire parameters, O(1) FIFO queueing, endpoint affinity, and telemetry. |
| `REL-002` | Streaming batch writes validate inputs before sending, close idempotently, and preserve primary errors. |
| `REL-003` | Logger and `QueryPlugin` panics are isolated so query results and remaining finish hooks complete. |

See [Architecture](../../architecture.md) for the complete dependency and protocol verification record.
