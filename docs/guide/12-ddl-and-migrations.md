# DDL, migrations, and `ckadmin`

go-ckom v2 compiles deterministic table DDL in Layer 2b (`schema`) and operational/maintenance statements in Layer 3c (`ckadmin`) with zero network I/O. Runtime AutoMigrate and schema-diff engines are intentionally out of scope: export desired-state SQL for Atlas or run explicit SQL migrations with Goose over `ckexec/stdsql`.

## Compile and execute table DDL

Every table struct embedding `schema.Table[Self, C]` exposes deterministic DDL methods:

| Method on `schema.Table` | Output |
| --- | --- |
| `tbl.CreateDDL(ifNotExists ...bool) (string, error)` | `CREATE [TEMPORARY] TABLE [IF NOT EXISTS] [db.]name (...) ENGINE = ...` including `CODEC`, `DEFAULT`, `MATERIALIZED`, `ALIAS`, `EPHEMERAL`, `INDEX` (`SkipIndex`, `TextIndex`, `VectorIndex`), `PROJECTION`, `PARTITION BY`, `PRIMARY KEY`, `ORDER BY`, `SAMPLE BY`, `TTL`, and `SETTINGS`. |
| `tbl.CreateTemporaryDDL(ifNotExists ...bool) (string, error)` | `CREATE TEMPORARY TABLE [IF NOT EXISTS] name (...)` (rejects database-qualified tables). |
| `tbl.DropDDL(ifExists ...bool) (string, error)` | `DROP [TEMPORARY] TABLE [IF EXISTS] [db.]name`. |

Pass the compiled DDL string to `ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl})`, or pass the table directly to `session.CreateTemporaryTable(ctx, tbl)` for managed LIFO cleanup. For materialized views, compile `CREATE MATERIALIZED VIEW` statements cleanly with `cksql.SQL` (as shown in the `usage-metering` and `request-latency` examples).

## Migrations with Atlas and Goose

### Atlas desired state

Write deterministic `CreateDDL()` outputs into `schema.sql` (omitting `IF NOT EXISTS`) and diff against a disposable, version-matched ClickHouse dev database:

```sh
atlas migrate diff initial --to file://schema.sql --dev-url "$CKOM_ATLAS_DEV_URL"
```

Review the generated migration, apply it to a clean dev database, and verify that a second diff is empty. [Atlas ClickHouse guide](https://atlasgo.io/guides/clickhouse)

### Goose over `ckexec/stdsql`

Wrap any Layer 4 driver (`*native.Client` or `*ckhttp.Client`) with `stdsql.OpenDB(client)` to obtain a standard `*sql.DB` for Goose's ClickHouse dialect. Mark SQL migration files with `-- +goose NO TRANSACTION` so Goose executes each DDL statement outside a transaction. [stdsql and external drivers](17-stdsql-and-external-drivers.md)

## Pure-compile operations with `ckadmin`

Layer 3c (`ckadmin`) compiles mutations, partition maintenance, `OPTIMIZE`, `KILL QUERY`, and explicit transaction statements into `query.CompiledPlan` without performing network I/O or importing `ckexec` / `log/slog`:

| Builder in `ckadmin` | Compiled ClickHouse SQL & modifiers |
| --- | --- |
| `ckadmin.LightweightDelete(tbl, where)` | `DELETE FROM [db.]tbl [ON CLUSTER ...] [IN PARTITION ...] WHERE ...` — modifiers: `.InPartitionID(id)`, `.InPartitionExpr(ex)`, `.OnCluster(c)`, `.LightweightDeletesSync(0\|1\|2)`, `.MutationsSync(0\|1\|2)`, `.Settings(...)`. |
| `ckadmin.AlterDelete(tbl, where)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] DELETE [IN PARTITION ...] WHERE ...` — same partition/cluster/sync modifiers. |
| `ckadmin.AlterUpdate(tbl, assigns, where)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] UPDATE col = ... [IN PARTITION ...] WHERE ...` — takes `[]schema.Assignment` (`col.Set(...)`). |
| `ckadmin.Optimize(tbl, opts...)` | `OPTIMIZE TABLE [db.]tbl [ON CLUSTER ...] [PARTITION ...] [FINAL] [CLEANUP] [DEDUPLICATE [BY ...]]` via `ckadmin.OptimizeOptions`. |
| `ckadmin.DropPartition(tbl, partID)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] DROP PARTITION ID 'partID'` — modifiers: `.OnCluster(c)`, `.Sync()`, `.Settings(...)`. |
| `ckadmin.ReplacePartition(tbl, partID, fromTbl)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] REPLACE PARTITION ID 'partID' FROM [db.]fromTbl` — modifiers: `.OnCluster(c)`, `.Sync()`, `.Settings(...)`. |
| `ckadmin.KillQuery(queryID)` | `KILL QUERY [ON CLUSTER ...] WHERE query_id = {ckp_1:String} [SYNC\|ASYNC\|TEST]` — modifiers: `.Sync()`, `.Async()`, `.Test()`, `.OnCluster(c)`, `.Settings(...)`. |
| `ckadmin.BeginTransaction()`, `Commit()`, `Rollback()`, `SetTransactionSnapshot(csn)` | Pure-compile explicit ClickHouse transaction statements (prefer `session.RunInTx` / `session.BeginTx` in Layer 4). |

### Mandatory non-tainted `WHERE` safety guard

In `SELECT` queries, `expr.Opt` and `expr.OptSlice` produce omitted predicates that `Where` safely skips. In a `DELETE` or `UPDATE`, skipping an optional predicate would silently broaden the mutation (for example, deleting every row for a tenant when an ID slice is empty).

`ckadmin.LightweightDelete`, `AlterDelete`, and `AlterUpdate` therefore reject empty, omitted, or **optional-filter-tainted** `WHERE` predicates at `ToSQL()` time (`expr.Bool.IsOmitted()` or `IsTainted()`). Handle empty caller input explicitly before building a mutation.

```go id="ch12-ddl-and-ckadmin" kind="package"
package migrations

import (
	"context"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type eventsTable struct {
	schema.Table[eventsTable, schema.CapMergeTree]
	Tenant schema.Col[uint32]
	Status schema.Col[string]
}

var events = schema.Define("events", func(t *eventsTable, d *schema.Def[schema.CapMergeTree]) {
	t.Tenant = d.Col("tenant_id", schema.UInt32())
	t.Status = d.Col("status", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.Tenant)
})

func RetireTenant(ctx context.Context, drv ckexec.Executor, tenantID uint32) error {
	ddl, err := events.CreateDDL(true)
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}

	delPlan, err := ckadmin.LightweightDelete(events, events.Tenant.Eq(tenantID)).
		InPartitionID("202601").
		LightweightDeletesSync(1).
		ToSQL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, delPlan); err != nil {
		return err
	}

	optPlan, err := ckadmin.Optimize(events, ckadmin.OptimizeOptions{
		Final:       true,
		Cleanup:     true,
		PartitionID: "202601",
	}).ToSQL()
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, drv, optPlan)
	return err
}
```
