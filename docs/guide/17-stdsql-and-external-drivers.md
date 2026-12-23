# `ckexec/stdsql` and external drivers

Because Layer 3 (`query`, `cksql`, `ckadmin`) compiles driver-agnostic `query.CompiledPlan` and `query.InsertSpec` values and Layer 4 (`ckexec`) exposes open `Executor`/`BatchExecutor` interfaces, go-ckom interoperates cleanly with Go's standard `database/sql` as well as `clickhouse-go/v2` and `ch-go` — without pulling any third-party driver or `database/sql` into the SQL builder layers.

## `ckexec/stdsql` (sole `database/sql` importer)

`github.com/ecospec/go-ckom/ckexec/stdsql` is the **only** package in the entire repository permitted to import `database/sql` and `database/sql/driver` (enforced by `TestStrictUnidirectionalDAG` and `.golangci.yml`). It provides three complementary workflows:

| Workflow | API in `ckexec/stdsql` | Purpose |
| --- | --- | --- |
| 1. Zero-wrapper lowering | `stdsql.Target(positional...)` + `stdsql.Compile(plan, positional...)` | Lowers any Layer 3 `query.CompiledPlan` into `stdsql.Call{SQL, Args}` with `SettingsInlineForced` (inlining `SETTINGS join_use_nulls = 1`, etc.), `ckp_` parameter names, and eagerly validated `driver.Valuer` arguments for direct use with `*sql.DB.QueryContext` / `ExecContext`. |
| 2. Wrap existing `*sql.DB` / `*sql.Conn` / `*sql.Tx` | `stdsql.Wrap(db, opts...)` (`WithBlockSize`, `WithCapabilities`, `WithPositional`) | Adapts any `stdsql.DBTX` into a Layer 4 `ckexec.Executor` (and `ckexec.BatchExecutor` when `BeginTx` is supported), preserving ClickHouse `WITH TOTALS` via `rows.NextResultSet()`. |
| 3. Expose `*sql.DB` over any `ckexec.Executor` | `stdsql.OpenDB(drv, opts...)` · `stdsql.NewConnector(drv, opts...)` | Adapts `*native.Client`, `*ckhttp.Client`, or any `ckexec.Executor` into a standard `*sql.DB` / `driver.Connector` implementing `RowsNextResultSet` (`WITH TOTALS`). |

### `OpenDB` / `NewConnector` options and transactions

| `stdsql.DriverOption` | Effect |
| --- | --- |
| `WithCloseExecutor(bool)` | Controls whether `Connector.Close` closes the underlying `ckexec.Executor` (default `false` — borrowed). |
| `WithExecOptions(opts...)` | Supplies default `ckexec.ExecOption`s applied to queries and commands. |
| `WithUInt64OverflowError(bool)` | Fails `UInt64 > math.MaxInt64` conversions instead of returning base-10 text. |
| `WithSessionTransactions()` | Opts into ClickHouse explicit session transactions (`BEGIN TRANSACTION` / `COMMIT` / `ROLLBACK` on a pinned `SessionHandle`) for `db.BeginTx`, instead of the default ClickHouse Native insert-batch `BeginTx` contract (`Begin -> Prepare INSERT -> Exec -> Commit`). |

```go id="ch17-stdsql-bridge" kind="package"
package stdsqlbridge

import (
	"context"
	"database/sql"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ProbeID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	d.Engine(schema.Memory())
})

type probeRow struct {
	ProbeID string `db:"probe_id"`
}

// Lower a Layer 3 plan directly into *sql.DB arguments with zero wrapper overhead.
func QueryDirect(ctx context.Context, db *sql.DB, id string) (*sql.Rows, error) {
	plan, err := query.From(probes).
		Select(probes.ProbeID).
		Where(probes.ProbeID.Eq(id)).
		ToSQL(query.WithTarget(stdsql.Target()))
	if err != nil {
		return nil, err
	}
	call, err := stdsql.Compile(plan)
	if err != nil {
		return nil, err
	}
	return db.QueryContext(ctx, call.SQL, call.Args...)
}

// Or wrap an existing *sql.DB as a ckexec.Executor to use ScanStructs / QueryMapped.
func QueryWrapped(ctx context.Context, db *sql.DB, id string) ([]probeRow, error) {
	drv := stdsql.Wrap(db)
	q := query.From(probes).Select(probes.ProbeID).Where(probes.ProbeID.Eq(id))
	res, err := ckexec.ScanStructs[probeRow](ctx, drv, q)
	return res.Rows, err
}
```

### Non-transactional migrations with Goose

Pass `stdsql.OpenDB(client)` to Goose with its ClickHouse dialect and mark SQL migration files with `-- +goose NO TRANSACTION` so each statement runs outside a transaction block:

```sql
-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE report_ids (id UInt64) ENGINE = MergeTree ORDER BY id;

-- +goose Down
DROP TABLE report_ids;
```

## External ClickHouse driver submodules (`contrib/`)

Both external driver bridges live in independent Go modules under `contrib/` so root-module builds remain zero-dependency. Both inject Layer 3's pre-formatted `NativeText` parameters out of band, bypassing third-party SQL placeholder lexing and escaping bugs.

### `contrib/clickhousev2` (`clickhouse-go/v2`)

```sh
go get github.com/ecospec/go-ckom/contrib/clickhousev2
```

- `clickhousev2.Wrap(conn driver.Conn, opts...) *Driver`: Implements `ckexec.Executor` and `ckexec.BatchExecutor` (supporting `ScanStructs`, `ReadInto`, `StreamMapped`, `ReadBlocks`, `InsertBlock`, `InsertStructs`, `QueryPlugin`, and `slog`). Options: `WithBlockSize`, `WithDatabase`, `WithServerAddress`, `WithSettings`, `WithTimeout`, `WithLogger`, `WithPlugins`.
- `clickhousev2.BuildWireCall(plan query.CompiledPlan) (WireCall, error)`: Pure-compile bridge converting `plan.OrderedParams` (`NativeText`) and `EffectiveSettings()` into `clickhouse.Parameters` and `clickhouse.Settings`. Call `call.Context(ctx)` to attach parameters via `clickhouse.Context` without placeholder lexing or `clickhouse.Named`/`big.Int` issues.

### `contrib/chgo` (`ch-go`)

```sh
go get github.com/ecospec/go-ckom/contrib/chgo
```

- `chgo.Wrap(runner chgo.Doer, opts...) *Driver`: Wraps `*ch.Client` or `*chpool.Pool` as a Layer 4 `ckexec.Executor` and `ckexec.BatchExecutor` (streaming columnar `MemBlock`s and `proto.Input` batch writes). Options: `WithDatabase`, `WithServerAddress`, `WithSettings`, `WithTimeout`, `WithLogger`, `WithPlugins`.
- `chgo.BuildProtoQuery(plan query.CompiledPlan) (ProtoQuery, error)`: Converts `plan` into a validated SQL body paired with FieldDump-safe `[]proto.Parameter` and `[]ch.Setting` (`pq.Query()` returns a ready `ch.Query`), preventing unescaped parameter injection (`ch-go#1198`).
