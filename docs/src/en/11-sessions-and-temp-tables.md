# Sessions, temporary tables, and transactions

Use `ckexec.RunInSession` whenever operations must stay on the same ClickHouse session — such as populating session-scoped temporary tables, joining them against permanent tables, or executing explicit ClickHouse transactions with `s.RunInTx`. Every dependent call receives `*ckexec.Session` (or `*ckexec.Tx`) as its `ckexec.Executor` and `ckexec.BatchExecutor`, guaranteeing transport affinity and LIFO cleanup on exit.

## Run a scoped temporary-table workflow

`ckexec.RunInSession[T](ctx, drv, fn, opts...)` opens a pinned `SessionHandle` on a `SessionExecutor` (`*native.Client` or `*ckhttp.Client`), runs `fn(ctx, session)`, and closes the session on exit. By default it generates a unique ClickHouse session identifier with `ckexec.CreateSessionID()` (read via `session.ID()`).

```go id="ch11-session-stage" kind="package"
package staging

import (
	"context"
	"errors"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type stageIDsTable struct {
	schema.Table[stageIDsTable, schema.CapPlain]
	ID schema.Col[uint64]
}

var stageIDs = schema.DefineTemporary("stage_ids", func(t *stageIDsTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	d.Engine(schema.Memory())
})

type stageRow struct {
	ID uint64 `db:"id"`
}

func StagedIDs(ctx context.Context, drv ckexec.Executor, ids []uint64) ([]stageRow, error) {
	return ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (rows []stageRow, err error) {
		if err := session.CreateTemporaryTable(ctx, stageIDs); err != nil {
			return nil, err
		}
		spec, err := query.InsertInto(stageIDs).Columns(stageIDs.ID).BatchSpec()
		if err != nil {
			return nil, err
		}
		ib, err := ckexec.NewInsertBlock(ctx, session, spec)
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, ib.Close()) }()
		idW, err := ib.Col(stageIDs.ID)
		if err != nil {
			return nil, err
		}
		idW.AppendSlice(ids)
		if err := ib.Commit(ctx); err != nil {
			return nil, err
		}
		q := query.From(stageIDs).Select(stageIDs.ID).OrderBy(stageIDs.ID.Asc())
		res, err := ckexec.ScanStructs[stageRow](ctx, session, q)
		return res.Rows, err
	})
}
```

- `session.CreateTemporaryTable(ctx, tbl, opts...)`: Compiles `CreateTemporaryDDL()` from any `schema.Table`, validates and registers the table name **before** sending DDL, and executes it on the pinned session.
- `session.CreateTemporaryTableRaw(ctx, name, ddl, opts...)`: Registers `name` before running a single-statement trusted temporary DDL string.
- `session.RegisterTempTable(name)`: Registers an already-created temporary table for LIFO cleanup (duplicate registrations are deduplicated).

<!-- docgen:example name="session-temp-table" -->

## Configure a session

| `ckexec.SessionOption` | Effect |
| --- | --- |
| `WithSessionID(id)` | Select an explicit ClickHouse `session_id` (empty generates one via `CreateSessionID`). |
| `WithSessionCheck(check)` | Enable ClickHouse `session_check = 1` (requires explicit `WithSessionID` on a top-level session). |
| `WithSessionTimeout(seconds)` | Set ClickHouse `session_timeout` in seconds (zero leaves server default). |
| `WithSessionSettings(kvs...)` | Attach default `query.SettingKV` values to all statements in the session. |
| `WithSessionCleanupTimeout(d)` | Independent context deadline for LIFO temporary-table cleanup on exit. |
| `WithSessionOnCleanupError(fn)` | Hook `func(errs []error, sessionID string)` receiving cleanup and lease-close errors. |

Nested `RunInSession` calls open a distinct child session with its own ID, pin, and temporary-table registry, and reject reuse of ancestor session IDs or nested `session_check = 1`.

## Transport pinning, FIFO concurrency, and cleanup

- **Native TCP (`ckexec/native`)**: Pins a single physical TCP socket lease for the lifetime of the session. If the physical socket drops or `Retire()` is called, the handle refuses to silently reconnect to a fresh stateless socket because temporary state and active transactions would be lost.
- **HTTP(S) (`ckexec/ckhttp`)**: Pins one endpoint, attaches `session_id`, and gates overlapping requests through a per-session FIFO `ckexec.SessionQueue` with O(1) doubly-linked-list waiter removal on context cancellation (`SessionMaxConcurrentRequests` defaults to `1`). When a streaming query in a named session is closed early, background recovery issues an out-of-session `KILL QUERY WHERE query_id = {ckp_1:String} SYNC` and polls `SELECT 1` with 10 ms → 250 ms backoff while `SESSION_IS_LOCKED` persists before releasing the queue slot.
- **LIFO cleanup**: When the callback returns, `RunInSession` closes the session to new operations and issues `DROP TEMPORARY TABLE IF EXISTS` in **reverse registration order (LIFO)** using a fresh context bounded by `WithSessionCleanupTimeout`. Callback errors are always preserved; if the callback succeeded and cleanup failed without an `OnCleanupError` hook, the cleanup errors are returned wrapped in a session error.

## Explicit ClickHouse transaction sessions (`RunInTx` and `BeginTx`)

ClickHouse explicit transactions (`BEGIN TRANSACTION`, `COMMIT`, `ROLLBACK`, `SET TRANSACTION SNAPSHOT`) are **server-experimental, session-scoped, and engine-constrained** (non-replicated MergeTree family; not supported on Distributed tables or mixed engines; requires server-side transaction configuration). go-ckom models this boundary honestly rather than pretending ClickHouse offers general OLTP ACID:

- Transaction APIs live strictly on `*ckexec.Session` (`s.RunInTx` and `s.BeginTx`) — never on stateless pooled clients — making it impossible at compile time for `BEGIN` and `COMMIT` to drift onto different connections.
- `s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error, opts...)` executes `BEGIN TRANSACTION` (plus optional `SET TRANSACTION SNAPSHOT` via `ckexec.WithTxSnapshot(csn)` and settings via `ckexec.WithTxSettings(...)`), runs the callback with `*ckexec.Tx` (which implements `Executor`, `BatchExecutor`, and `CreateTemporaryTable`), automatically calls `Rollback` on error or panic, and calls `Commit` when the callback returns `nil`.
- Server errors (such as transactions disabled or unsupported engine) are propagated verbatim with their ClickHouse error code. If the connection drops or `ctx` cancels mid-commit, the returned error carries `ckexec.ExecutionStateUnknown` and the physical session lease is retired.

```go id="ch11-session-tx" kind="package"
package txworkflow

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
)

func ApplyAtomicBatch(ctx context.Context, drv ckexec.Executor, insertPlan query.CompiledPlan) error {
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.Run(ctx, tx, insertPlan)
			return err
		})
	})
	return err
}
```
