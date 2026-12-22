# DDL and migrations

Compile or execute a single DDL statement from a table or materialized view definition. Register related objects in a `Schema` to export deterministic desired-state SQL for a migration tool. Track changes to existing tables and migration history in that tool.

## Compile or run one statement

Each compiler returns `(CompiledDDL, error)`. `CompiledDDL.Statement` contains SQL and `CompiledDDL.TableName` contains the object name. Compilation requires no connection. The `Client` and `Session` runtime methods accept a context and send the statement to ClickHouse.

| Compiler | Runtime method |
| --- | --- |
| `CompileCreateTable(table, opts...)` | `CreateTable(ctx, table, opts...)` |
| `CompileCreateTemporaryTable(table, opts...)` | `Session.CreateTemporaryTable(ctx, table, opts...)` registers the table for cleanup. |
| `CompileCreateMaterializedView(view, opts...)` | `CreateMaterializedView(ctx, view, opts...)` |
| `CompileDropTable(table, opts...)` | `DropTable(ctx, table, opts...)` |
| `CompileDropTableName(database, name, opts...)` | `DropTableRef(ctx, ckom.TableRef{Database: database, Name: name}, opts...)` |

Create methods use `ExportOptions`. Pass one options value when you need deployment flags. `IfNotExists` allows an existing object and leaves its definition as it is. `OnCluster` supplies the fallback cluster for persistent objects. An object's own cluster takes precedence. `CompileCreateTable` honors `TableOptions.Temporary`, and `CompileCreateTemporaryTable` sets it explicitly. Use an unqualified name and a temporary-compatible engine such as `Memory`. For managed cleanup, use the session-specific method. [Schemas and engines](04-schemas-and-engines.md) · [Sessions and temporary tables](11-sessions-and-temp-tables.md)

Drop methods use `DropOptions`.

| Field | SQL and behavior |
| --- | --- |
| `IfExists` | Emit `IF EXISTS` so a missing object is allowed. |
| `Sync` | Emit `SYNC` to request synchronous drop completion from ClickHouse. |
| `Temporary` | Emit `DROP TEMPORARY TABLE` for a session-local table. |
| `OnCluster` | Emit `ON CLUSTER` for a cluster-wide drop. It is incompatible with `Temporary`. |

The table-based drop APIs inherit `Temporary` from the definition when you omit options. If you supply options for a temporary table, set `Temporary: true` in that value. Name and reference drops use the supplied options directly. Use a view's `Ref()` for `DropTableRef` when dropping a materialized view. Dropping a view with a `TO` target leaves the target table and its rows in place.

## Create an insert-triggered materialized view

`NewMaterializedView(name, opts)` uses an unqualified name. `NewMaterializedViewIn(database, name, opts)` qualifies it. Both take `MaterializedViewOptions`.

| Field | Use |
| --- | --- |
| `To` | Write to an existing table from a schema definition or `TableRef`. Create the target first. |
| `Engine` | Give the view its own storage engine. Use it when there is no `To` target. A MergeTree-family engine here renders `ORDER BY tuple()`. |
| `Select` | Supply the SELECT that transforms newly inserted source rows. |
| `Populate` | Emit `POPULATE` for an engine-backed view so it can read existing data during CREATE. The compiler rejects it with `To`. |
| `IfNotExists` | Add `IF NOT EXISTS`. |
| `OnCluster` | Choose the view's deployment cluster. |
| `Settings` | Persist SELECT settings as `[]Setting` in the view statement. Settings forced by its query builder, such as `join_use_nulls`, are also carried into the DDL. |
| `Comment` | Add a view comment. |

ClickHouse matches the view's SELECT output to the `TO` table by column name. When `To` is a schema table, compilation applies the rules of `InsertFromSelect`: each projection must name a target column by its key or physical name, and an unknown column or a missing column without a default fails. A projection whose name differs from the physical column is renamed in an outer SELECT. A SELECT with `Star()`, `ColumnsMatch`, or an unnamed raw SQL projection cannot be checked, so the server reports any mismatch. When `To` is a `TableRef`, there is no schema to check, so alias each expression to the target's physical name. Supply compatible output types and account for any destination defaults. For a view with `To`, backfill existing rows explicitly with `InsertFromSelect`. When seeding the source for an immediate readback, use `WithExecSettings(ckom.Settings{"async_insert": 0})` on the insert to exercise the synchronous path. [Inserts and batches](09-inserts-and-batches.md)

## Export a schema in dependency order

Register tables and views with `RegisterTable` and `RegisterMaterializedView`. `MustRegisterTable` and `MustRegisterMaterializedView` are the panic-on-error forms. Register each database and object name once. `ExportDDL(schema, opts)` returns the SQL as `[]byte`. `ExportSchemaSQL(w, schema, opts)` writes the same bytes to an `io.Writer`.

```go id="ch12-export-view-schema" kind="package"
package migrations

import (
	"io"

	"github.com/ecospec/go-ckom"
)

func exportSchema(out io.Writer) error {
	raw := ckom.NewTableBuilder("raw_usage", ckom.NewMergeTree())
	units := ckom.AddColumn(raw, ckom.Column("units", ckom.UInt64()))
	source := raw.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{units}})

	usage := ckom.NewTableBuilder("usage", ckom.NewMergeTree())
	usedUnits := ckom.AddColumn(usage, ckom.Column("used_units", ckom.UInt64()))
	target := usage.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{usedUnits}})
	view := ckom.NewMaterializedView("usage_mv", ckom.MaterializedViewOptions{
		To:     target,
		Select: ckom.From(source).Select(ckom.As(units, "used_units")),
	})

	schema := ckom.NewSchema()
	if err := schema.RegisterMaterializedView(view); err != nil {
		return err
	}
	if err := schema.RegisterTable(target); err != nil {
		return err
	}
	if err := schema.RegisterTable(source); err != nil {
		return err
	}
	return ckom.ExportSchemaSQL(out, schema, ckom.ExportOptions{Plain: true})
}
```

The exporter topologically sorts objects and uses qualified-name order for objects that are ready at the same time. It accounts for view SELECT sources and `TO` targets, Distributed and Buffer targets, and explicit `TableOptions.DependsOn` references. It rejects duplicate registrations, dependency cycles, unresolved dependencies by default, and persistent objects that depend on temporary objects. The output has one semicolon-terminated statement per object and zero parameter slots. DDL expressions render typed values as SQL literals.

| `ExportOptions` field | Effect |
| --- | --- |
| `IfNotExists` | Add the idempotent create clause. |
| `OnCluster` | Supply a fallback cluster for persistent objects. |
| `IncludeTemporary` | Include registered temporary objects in the export. By default their statements are omitted. |
| `AllowExternalDependencies` | Allow references to objects managed outside the registry. |
| `Plain` | Omit `IF NOT EXISTS` and `ON CLUSTER`, including flags set on an object, for canonical desired-state SQL. |

## Generate and apply migrations

### Atlas desired state

Export the registry with `Plain: true` to `schema.sql`. Give Atlas a disposable ClickHouse dev database with the same version as the deployment target. Set `CKOM_ATLAS_DEV_URL` to that database's Atlas URL and run the diff from the directory containing `schema.sql`. [Atlas ClickHouse guide](https://www.atlasgo.io/guides/clickhouse)

```sh
atlas migrate diff initial --to file://schema.sql --dev-url "$CKOM_ATLAS_DEV_URL"
```

Review the migration, apply it to a clean dev database, and check that a subsequent diff against the same desired state is empty. ClickHouse can normalize equivalent expressions and engine clauses in `SHOW CREATE`, so compare schema semantics when inspecting the replay. [DDL verification in the architecture record](../../architecture.md#deterministic-ddl-and-atlas)

### Goose over `database/sql`

Use `sqlcompat.OpenDB(client)` to pass a `*sql.DB` to goose with its ClickHouse dialect. Mark SQL migration files with `-- +goose NO TRANSACTION` so goose executes the statements outside a transaction. Use `-- +goose Up` and, when applicable, `-- +goose Down` to delimit the migration directions. The adapter executes one statement per call and reports `sqlcompat.ErrTransactionsUnsupported` for DDL inside a Native insert batch. A later failure can leave earlier migration statements applied. [SQL compatibility](17-sqlcompat-database-sql.md) · [Goose SQL annotations](https://pressly.github.io/goose/documentation/annotations/)

## Compile other statements with `ckadmin`

The root package compiles the statements that create and drop the tables and views a schema declares. The `ckadmin` package compiles the other statements a migration or an operations tool sends. It only compiles. Nothing in it sends a statement.

| Area | Compilers |
| --- | --- |
| Databases, views, dictionaries, functions | `CompileCreateDatabase`, `CompileAlterDatabase`, `CompileDropDatabase`, `CompileCreateView`, `CompileDropView`, `CompileRefreshView`, `CompileCreateDictionary`, `CompileDropDictionary`, `CompileCreateFunction`, `CompileDropFunction` |
| Table changes | `CompileAlterTable` with `AlterTableAction` values such as `AlterAddColumn` and `AlterModifyColumn`, `CompileRenameTable`, `CompileExchangeTables`, `CompileTruncateTable`, `CompileOptimizeTable`, `CompileAttachTable`, `CompileDetachTable`, `CompileUndropTable` |
| Row changes | `CompileDeleteFrom`, `CompileUpdate`, and the `AlterDeleteWhere` and `AlterUpdateWhere` actions |
| Introspection | `CompileExists`, `CompileShow`, `CompileDescribe`, `CompileExplain`, `CompileCheckTable` |
| Server and session | `CompileSystem`, `CompileKill`, `CompileSet`, `CompileUse` |
| Access control | `CompileCreateUser`, `CompileCreateRole`, `CompileGrant`, `CompileRevoke`, `CompileCreateQuota`, `CompileCreateRowPolicy`, `CompileCreateSettingsProfile`, and their `Drop` forms |
| Transactions and backups | `CompileBeginTransaction`, `CompileCommit`, `CompileRollback`, `CompileBackup`, `CompileRestore` |

Most compilers return `ckom.CompiledDDL`. Send it with `Exec(ctx, ddl.Statement)`. A `CompiledDDL` carries no parameters, so build its expressions from `Literal` and the `Expr` comparison forms such as `EqExpr`. `CompileDeleteFrom` and `CompileUpdate` return `ckom.CompiledQuery` and can bind values. Send it with `ExecCompiled(ctx, query)`.

```go id="ch12-ckadmin-alter-delete" kind="package"
package migrations

import (
	"context"

	"github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/ckadmin"
)

func retireTenant(ctx context.Context, client *ckom.Client, tenantID uint32) error {
	events := ckom.NewTableBuilder("events", ckom.NewMergeTree())
	tenant := ckom.AddColumn(events, ckom.Column("tenant_id", ckom.UInt32()))
	table := events.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenant}})

	alter, err := ckadmin.CompileAlterTable(table.Ref(), []ckadmin.AlterTableAction{
		ckadmin.AlterAddColumn{Column: ckom.Column("note", ckom.String()), IfNotExists: true},
	})
	if err != nil {
		return err
	}
	if err := client.Exec(ctx, alter.Statement); err != nil {
		return err
	}

	del, err := ckadmin.CompileDeleteFrom(table.Ref(), ckom.Eq(tenant, tenantID))
	if err != nil {
		return err
	}
	_, err = client.ExecCompiled(ctx, del)
	return err
}
```

`CompileDeleteFrom`, `CompileUpdate`, `AlterDeleteWhere`, `AlterUpdateWhere`, and `CompileKill` require a complete `WHERE` predicate. In a SELECT, `And` and `Or` skip a predicate that an `Opt` helper omitted. In these statements that would widen the effect: `And(Eq(tenant, 7), InOpt(id, ids))` with an empty `ids` would delete every row of the tenant. They return an error instead, so decide what an empty input means before you build the statement. [Expressions and functions](07-expressions-and-functions.md)
