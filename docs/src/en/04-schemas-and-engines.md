# Schemas and engines

Define each ClickHouse table once and reuse its typed column handles in DDL, queries, and inserts. The table's engine type controls which query methods Go allows, and each column's role controls where you can use it.

## Define a table

Use `NewTableBuilder(name, engine)` or `NewTableBuilderIn(database, name, engine)`. Call `AddColumn(builder, column)` for each column and keep the returned bound handle. Supply up to one `TableOptions` value to `builder.Build`. The result is a `Table[E]` that carries the engine type `E` and can be passed to `From`, `Insert`, or DDL helpers.

```go id="ch04-schema-ddl" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	builder := ckom.NewTableBuilderIn("telemetry", "probes",
		ckom.NewReplacingMergeTree("version", ""))
	id := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	ckom.AddColumn(builder, ckom.Column("version", ckom.UInt64()))
	source := ckom.AddColumn(builder, ckom.Column("source", ckom.String()).Ephemeral())
	ckom.AddColumn(builder, ckom.Column("normalized_source", ckom.String()).
		Materialized(fn.Lower(source.Ref())))

	probes := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	schema := ckom.NewSchema()
	if err := schema.RegisterTable(probes); err != nil {
		log.Fatal(err)
	}
	ddl, err := ckom.ExportDDL(schema, ckom.ExportOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(string(ddl))
}
```

`NewTable(name, engine, opts ...TableOptions)` and `NewTableIn(database, name, engine, opts ...TableOptions)` construct a table directly. Set `TableOptions.Columns` to supply declarations. Use `ColFrom(table, col)` to bind a column handle when you did not obtain it from `AddColumn`. `BindWritable`, `BindComputed`, and `BindEphemeral` are role-specific forms of `ColFrom`.

`table.WithOptions(opts)` returns a table with the same identity and replacement options. A nil `opts.Columns` keeps the existing columns. Validation is surfaced by consumers such as DDL compilation and schema registration. Creating or exporting a definition does not alter existing tables. [DDL and migrations](12-ddl-and-migrations.md)

Use `Alias(table, name)` or `table.As(name)` when the same table appears more than once in a query. Rebind the original columns to the aliased source with `ColFrom(alias, col)` before referencing that occurrence. A column bound to one table cannot be rebound to an unrelated table. [Joins and nullability](08-joins-and-nullability.md)

## Column roles and modifiers

| Go type | How to declare it | Where to use it |
| --- | --- | --- |
| `WritableCol[T]` | Start with `Column(name, DataType[T])`. Use `.Default(v T)` for a literal default or `.DefaultExpr(e Expr[T])` for an expression default. | Select it or pass it to insert helpers. |
| `ComputedCol[T]` | Call `.Materialized(e Expr[T])` or `.Alias(e Expr[T])` on a writable declaration. | Select it. The insert column interface excludes it at compile time. |
| `EphemeralCol[T]` | Call `.Ephemeral()` or `.Ephemeral(e Expr[T])` with a single default expression. | Supply it on insert. Use `.Ref()` to reference it from another column's DDL expression. It is unavailable as a readable projection. |

`Insert(...).Values` and `InsertFromSelect` require every ordinary column without a declared default. A `DEFAULT` value or expression makes the column optional and describes what ClickHouse supplies for omitted data. `.RequiredOnInsert()` also requires a defaulted, `Nested`, or ephemeral column, rejects an explicit `DEFAULT`, and keeps the column mandatory in a batch projection. [Inserts and batches](09-inserts-and-batches.md)

`.Key(key string)` sets the logical projection key while keeping the physical ClickHouse column name. `.TTL(expr AnyExpr)` and `.Comment(text string)` attach column DDL metadata. `.Codec(codecs ...CodecSpec)` declares a storage codec chain in order. Use `CodecDelta`, `CodecDoubleDelta`, or `CodecGorilla` with an optional integer width, `CodecLZ4HC` or `CodecZSTD` with an optional level, or the no-argument constructors `CodecLZ4()`, `CodecNone()`, and `CodecT64()`. Use `NewCodec(name string, args ...AnyExpr)` for an explicit codec name and DDL arguments. ClickHouse determines which codec and column combinations it supports.

## Engines and capabilities

Keep the concrete engine type through `Table[E]` and `Query[E]` so Go can check the available methods.

| Interface | Capability |
| --- | --- |
| `Engine` | A supported table engine. |
| `MergeTreeFamily` | Enables `Prewhere` and `Sample` or `SampleExpr`. The server still needs a sampling key for sampling. |
| `FinalizableEngine` | Enables `Final` for the supported Replacing, Summing, Aggregating, Collapsing, and VersionedCollapsing engines and their replicated forms. |
| `AlterableEngine` | Marks the MergeTree-family engines as eligible for column alteration. |
| `ReplicatedEngine` | Marks the replicated MergeTree variants. |

### MergeTree family

| Engine | Constructor and role |
| --- | --- |
| `MergeTree` | `NewMergeTree()` stores sorted parts. |
| `ReplacingMergeTree` | `NewReplacingMergeTree(versionColumn, isDeletedColumn)` supports replacement by sorting key. Pass empty strings to omit both arguments. The deletion flag requires a version column. Supply physical column names, including `is_deleted` when that is the name of your deletion flag. |
| `SummingMergeTree` | `NewSummingMergeTree(columns ...string)` optionally names columns to sum during merges. |
| `AggregatingMergeTree` | `NewAggregatingMergeTree()` merges aggregate state columns. |
| `CollapsingMergeTree` | `NewCollapsingMergeTree(signColumn)` uses a sign column to collapse rows. |
| `VersionedCollapsingMergeTree` | `NewVersionedCollapsingMergeTree(signColumn, versionColumn)` adds a version column to the collapse rules. |
| `CoalescingMergeTree` | `NewCoalescingMergeTree(columns ...string)` optionally names columns to coalesce during merges. Check server support. |
| `GraphiteMergeTree` | `NewGraphiteMergeTree(configName)` names a server-side Graphite rollup configuration. |

Each replicated constructor takes `zooKeeperPath, replicaName string` first, followed by the corresponding engine arguments. The types are `ReplicatedMergeTree`, `ReplicatedReplacingMergeTree`, `ReplicatedSummingMergeTree`, `ReplicatedAggregatingMergeTree`, `ReplicatedCollapsingMergeTree`, `ReplicatedVersionedCollapsingMergeTree`, `ReplicatedCoalescingMergeTree`, and `ReplicatedGraphiteMergeTree`. The DDL compiler requires a nonempty coordination path and replica name.

### Other engines

| Engine | Constructor and role |
| --- | --- |
| `Memory` | `NewMemory()` keeps rows in memory. Use it for the temporary-table workflow in the [quickstart](02-quickstart.md). |
| `Log`, `TinyLog`, `StripeLog` | `NewLog()`, `NewTinyLog()`, and `NewStripeLog()` select the corresponding log-family storage engine. |
| `Buffer` | `NewBuffer(database, table, numLayers, minTime, maxTime, minRows, maxRows, minBytes, maxBytes)` buffers writes to a destination. The layer count and all thresholds are `uint64`. |
| `Distributed` | `NewDistributed(cluster, database, table, shardingKey, policy)` addresses a cluster table. The sharding key is an `AnyExpr`. Pass `nil` and an empty policy to omit both. A policy requires a sharding key. |
| `NullEngine` | `NewNullEngine()` renders ClickHouse's `Null` engine, which discards stored rows. |

## Table options

| Field | Type and use |
| --- | --- |
| `Columns` | `[]AnyColumn` supplies declarations. `Build` places columns registered with `AddColumn` first. |
| `OrderBy`, `PartitionBy`, `PrimaryKey` | `[]AnyExpr` describes the MergeTree sorting, partition, and primary-key expressions. A non-nil empty `OrderBy` emits `ORDER BY tuple()`. The compiler also emits that clause when both sorting and primary keys are absent. |
| `SampleBy` | `AnyExpr` defines the MergeTree sampling key. |
| `TTL` | `[]AnyExpr` specifies table-level MergeTree TTL rules. |
| `Settings` | `[]Setting` supplies engine settings. Construct entries with `SettingKV` or `SettingExpr`. |
| `OnCluster` | `string` names the cluster for table DDL. |
| `Indices` | `[]IndexDef` declares data-skipping indexes. Use `Index(name, expr, kind, granularity, args...)`, where granularity is `uint64` and extra arguments are `AnyExpr` values. |
| `Projections` | `[]ProjectionDef` declares stored projections, each with a `Name string` and a `Select AnyQuery` over columns of this table. |
| `Comment` | `string` attaches a table comment. |
| `Temporary` | `bool` marks a session-local table. Use an unqualified name and an engine supported for temporary tables. |
| `DependsOn` | `[]TableRef` records explicit dependencies for ordering during schema export. |

## Registry and views

Create a registry with `NewSchema()`. `RegisterTable(AnyTable) error` and `RegisterMaterializedView(MaterializedView) error` register definitions and reject duplicate database and object names. `MustRegisterTable` and `MustRegisterMaterializedView` panic on invalid registration. Export the registry with `ExportDDL` or `ExportSchemaSQL`. [DDL and migrations](12-ddl-and-migrations.md)

Use `NewMaterializedView(name, opts)` or `NewMaterializedViewIn(database, name, opts)` for a materialized view. Provide `Select AnyQuery` and choose either `To MaterializedViewTarget` (a table or `TableRef`) or `Engine Engine` for view-owned storage. Set `Populate` only with view-owned storage. `MaterializedViewOptions` also accepts `IfNotExists bool`, `OnCluster string`, `Settings []Setting`, and `Comment string`. When using `To`, alias each computed SELECT expression to its physical destination column name.

For an ordinary ClickHouse view, issue `CREATE VIEW` with a command. Describe its readable columns with `NewTable` or `NewTableIn` for SELECT queries, and use commands for the view's DDL. The typed view constructor and registry entry are for `MaterializedView`. [Raw SQL with cksql](13-raw-sql-cksql.md)
