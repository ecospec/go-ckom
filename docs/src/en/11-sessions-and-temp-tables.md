# Sessions and temporary tables

Use `RunInSession` when several operations need the same ClickHouse session, such as loading a temporary staging table and joining it to a permanent table. Execute every dependent operation through the callback's `*Session` so it uses the same pinned transport, and let the session drop its registered temporary tables on exit.

## Run a scoped workflow

`RunInSession[T](ctx, runner, fn, opts...)` takes a `Runner` and a callback of type `func(context.Context, *Session) (T, error)`. It returns the callback's result and any relevant error. By default it generates an ID with `CreateSessionID()`, which returns `ckom_` followed by a UUID with underscores in place of hyphens. Read the active ID through `ID()` or `SessionID()`.

`Session` implements the same `Runner` methods as `Client`, including SQL execution and row queries, persistent DDL, `Ping`, and `HealthCheck`. Pass the session to typed query and insert builders as their runner. `session.WithSettings(settings)` creates a view of the same session with additional defaults. Both handles share the lifetime, transport pin, and temporary-table registry. A session handle is closed when its callback exits.

```go id="ch11-session-stage" kind="package"
package staging

import (
	"context"

	"github.com/MunMunMiao/go-ckom"
)

func stagedIDs(ctx context.Context, runner ckom.Runner, ids []uint64) ([]uint64, error) {
	b := ckom.NewTableBuilder("stage_ids", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	table := b.Build(ckom.TableOptions{Temporary: true})
	return ckom.RunInSession(ctx, runner, func(ctx context.Context, session *ckom.Session) ([]uint64, error) {
		if err := session.CreateTemporaryTable(ctx, table); err != nil {
			return nil, err
		}
		batch, err := ckom.Batch(ctx, session, table, id)
		if err != nil {
			return nil, err
		}
		defer batch.Abort(ctx)
		if err := ckom.AppendColumn(batch, id, ids); err != nil {
			return nil, err
		}
		if err := batch.Send(ctx); err != nil {
			return nil, err
		}
		return ckom.From(table).OrderBy(ckom.Asc(id)).Select1(id).All(ctx, session)
	})
}
```

`CreateTemporaryTable(ctx, table, opts...)` compiles a temporary CREATE from the schema and registers its name for cleanup. Temporary tables use unqualified names. `Memory` is a common engine for scoped staging. `CreateTemporaryTableRaw(ctx, name, sql, opts...)` takes a name and the complete trusted statement, such as `CREATE TEMPORARY TABLE stage_ids (id UInt64) ENGINE = Memory`. Keep the name and the statement's target in agreement. It validates one statement and requires the owning session. Both helpers register before sending the command so cleanup can still attempt a drop if the outcome is uncertain. If your own command creates a temporary table, call `RegisterTempTable(name)` to include it in cleanup. Re-registering the same name is harmless.

<!-- docgen:example name="session-temp-table" -->

## Configure a session

| `SessionOption` | Effect |
| --- | --- |
| `WithSession(id)`, `WithSessionName(id)`, `WithSessionIDOpt(id)` | Equivalent ways to choose an explicit ID. An empty ID generates one. |
| `WithSessionCheck(check)` | Request an existing HTTP server session with `session_check = 1`. `true` requires an explicit ID and a top-level `RunInSession` call. |
| `WithSessionTimeout(seconds)` | Set the HTTP server session timeout in seconds. The zero value leaves the server default in effect. |
| `WithSessionSettings(settings)` | Add ClickHouse settings for this session. |
| `WithSessionHeaders(headers)` | Add HTTP headers through an `http.Header`. |
| `WithSessionParams(params)` | Add default named query parameters through a `map[string]any`. |
| `WithSessionOnCleanupError(func([]error, string))` | Receive all cleanup errors and the session ID. |
| `WithSessionCleanupTimeout(duration)` | Give cleanup its own deadline. Zero uses the configured request timeout, or 30 seconds if no timeout is configured. |

Nested sessions inherit settings, headers, and default parameters. Child options can override the inherited values. A nested session has its own ID, pin, table registry, and per-ID queue entry. It cannot reuse any active ancestor's ID or set `session_check = 1`. The parent session's temporary tables stay with the parent.

## Transport pinning and concurrency

Native TCP pins a physical connection lease for the session. If that connection is lost, temporary state is lost with it. HTTP pins one configured endpoint and sends the session ID on requests to it. HTTP can use different pooled connections to that same endpoint. These pins keep a session workflow on the server that owns its state. A nested Native session needs a separate connection. [Clients and transports](03-clients-and-transports.md)

The root client maintains a FIFO queue per effective session ID. A client with derived settings and its sessions share the root queue. `Config.SessionMaxConcurrentRequests`, also settable with `WithSessionMaxConcurrentRequests`, defaults to `1`. Cancelling a queued request removes its waiter in O(1). Distinct session IDs use separate entries, and requests without an ID bypass the queue. Keep the default for dependent work within a session. Raising the local limit can still lead to ClickHouse's `SESSION_IS_LOCKED` when requests overlap.

A streaming query holds its slot until it finishes or closes. For an abandoned named-session stream, the runtime attempts `KILL QUERY WHERE query_id = {id:String} SYNC` outside the session. It then probes the original session with `SELECT 1` and retries `SESSION_IS_LOCKED` with exponential backoff from `10 ms` up to `250 ms` per delay. Recovery is best effort and bounded by the request timeout. The slot stays held during recovery so the next queued request waits for the lock to clear. Consume or close rows before starting a dependent operation. [Scanning and streaming](10-scanning-and-streaming.md)

## Cleanup and errors

On callback exit, `RunInSession` closes the session to normal requests and drops registered names in reverse registration order with `DROP TEMPORARY TABLE IF EXISTS`. Cleanup uses a fresh context with its own timeout, so cancellation of the callback context still allows cleanup to run. It attempts all registered drops and then releases the pin. Only registered temporary tables are managed by this lifecycle. Create and remove persistent objects through the [DDL methods](12-ddl-and-migrations.md).

If configured, `WithSessionOnCleanupError` receives the collected drop and pin-close errors. A caller can log them or retain them for separate reporting. Without a hook, a successful callback followed by failed cleanup returns a session error wrapping the joined cleanup errors. If the callback already returned an error, that primary error remains the returned error in either case.
