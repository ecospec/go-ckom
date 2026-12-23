# Schemas and engines

Layer 2b (`schema`) defines ClickHouse tables as plain Go structs with zero reflection, compile-time column read/write roles, unified ClickHouse type descriptors, 3-tier open engine capabilities, and deterministic `CREATE` / `DROP` DDL compilers. `schema` imports zero `query`, `ckexec`, networking, or `database/sql` packages.

## Define a table

Embed `schema.Table[Self, C]` inside a Go struct with typed column fields, then instantiate it with `schema.Define`, `schema.DefineIn`, or `schema.DefineTemporary`. Pointer promotion binds the embedded `Table` automatically — no manual `d.Build()` assignment is required, and omitting the embedded `schema.Table` fails at compile time.

Inside the initializer, `*schema.Def[C]` provides Go 1.27 concrete generic methods (`Col[T any]`, `Materialized[T any]`, `Alias[T any]`, `Ephemeral[T any]`) that infer `T` directly from the `schema` type descriptor.

```go id="ch04-schema-ddl" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapFinalizable]
	ProbeID          schema.Col[string]
	Version          schema.Col[uint64]
	Source           schema.EphemeralCol[string]
	NormalizedSource schema.ComputedCol[string]
}

var probes = schema.DefineIn("telemetry", "probes", func(t *probesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
	t.Version = d.Col("version", schema.UInt64())
	t.Source = d.Ephemeral("source", schema.String())
	t.NormalizedSource = d.Materialized("normalized_source", schema.String(), expr.Lower(t.ProbeID))
	d.Engine(schema.ReplacingMergeTree(t.Version))
	d.OrderBy(t.ProbeID)
})

func main() {
	ddl, err := probes.CreateDDL(true)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ddl)
}
```

When a table appears more than once in a query (such as a self-join), call `t.As("alias")`. It returns a fresh `Self` with every column field rebound to `"alias"` and a distinct `SourceID` with zero reflection. [Joins and nullability](08-joins-and-nullability.md)

## Column roles and modifiers

| Go type | Declared via (`*schema.Def[C]`) | Compile-time permissions |
| --- | --- | --- |
| `schema.Col[T]` | `d.Col[T any](name, typ, opts...)` | Readable (`expr.Expr[T]` embedded: `.Eq`, `.Gt`, `.As`, `.Asc`, `.Cast[U]`) AND writable (`schema.InsertCol[T]`, `.Set`, `.SetDefault`, `.SetOptional`). |
| `schema.ComputedCol[T]` | `d.Materialized[T any](name, typ, ex, opts...)` · `d.Alias[T any](name, typ, ex, opts...)` | Readable (`expr.Expr[T]` embedded). Does NOT implement `schema.InsertColumn` and has no `.Set` — rejected by `InsertInto` and `InsertBlock.Col` at compile time. |
| `schema.EphemeralCol[T]` | `d.Ephemeral[T any](name, typ)` | Writable (`schema.InsertCol[T]`, `.Set`, `.SetDefault`, `.SetOptional`). Does NOT embed `expr.Expr[T]` or implement `expr.AnyExpr` — rejected by `Select`, `Where`, and `OrderBy` at compile time. |

Attach column DDL modifiers via `schema.ColOption`:

- `schema.Default(expr.AnyExpr)`: Declares a column `DEFAULT` expression (use `expr.Lit` for inline DDL constants).
- `schema.Codec(codecs...)`: Declares a compression codec chain using `schema.DoubleDelta`, `Delta`, `Gorilla`, `FPC`, `T64`, `LZ4`, `LZ4HC`, `ZSTD(level...)`, or `CustomCodec(name, args...)`.

## Engines and 3-tier open capabilities

Rather than encoding dozens of rigid engine types into `Query`, `schema` classifies engines into 3 open capability tags implementing `schema.Cap`:

| Capability tag | Constraint | Allowed query modifiers | Representative engines |
| --- | --- | --- | --- |
| `schema.CapPlain` | `Cap` | Standard SQL only (`PREWHERE`, `SAMPLE`, `FINAL` rejected at compile time) | `Memory()`, `View()`, `LogEngine()`, `TinyLog()`, `StripeLog()`, `NullEngine()` |
| `schema.CapMergeTree` | `MergeTreeCap` | `Pipe(query.Prewhere, ...)` and `Pipe(query.Sample, ...)` (`FINAL` rejected at compile time) | `MergeTree()`, `ReplicatedMergeTree(zkPath, replica)`, `SharedMergeTree()`, `Distributed(MergeTree(), cfg)` |
| `schema.CapFinalizable` | `MergeTreeCap` & `FinalizableCap` | `Pipe(query.Prewhere, ...)`, `Pipe(query.Sample, ...)`, AND `Pipe(query.Final)` | `ReplacingMergeTree`, `SummingMergeTree`, `AggregatingMergeTree`, `CollapsingMergeTree`, `VersionedCollapsingMergeTree`, `CoalescingMergeTree` (plus `Replicated*`, `Shared*`, and `Distributed[CapFinalizable]`) |

### Capability-preserving `Distributed` and `CustomEngine`

- **`schema.Distributed[C Cap](local Engine[C], cfg DistConfig) Engine[C]`**: Preserves the exact capability tag `C` of the underlying local engine. A local dev table using `ReplacingMergeTree()` and a production table using `Distributed(SharedReplacingMergeTree(), cfg)` share the identical Go type `schema.Table[MyTable, schema.CapFinalizable]`.
- **`schema.CustomEngine[C Cap](engineSQL string, colRefs ...EngineColRef) Engine[C]`**: Opens the type system to any specialized or future ClickHouse engine while still enforcing capability tag `C` and validating column references.

Per-source modifiers `schema.Final(tbl)` (requires `FinalizableCap`) and `schema.Sample(tbl, ratio, offset...)` (requires `MergeTreeCap`) return a `schema.ModifiedTable[C]` that preserves `FINAL`/`SAMPLE` across JOINs and `cksql` templates without reflection.

## Table clauses, indexes, projections, and TTL

Call these methods on `*schema.Def[C]` inside `schema.Define`:

| Method on `*schema.Def[C]` | ClickHouse DDL clause |
| --- | --- |
| `d.Engine(e Engine[C])` | `ENGINE = ...` (engine column arguments validated against the table schema) |
| `d.OrderBy(cols...)` | `ORDER BY ...` |
| `d.PartitionBy(ex)` | `PARTITION BY ...` |
| `d.PrimaryKey(cols...)` | `PRIMARY KEY ...` |
| `d.SampleBy(ex)` | `SAMPLE BY ...` |
| `d.Index(idx IndexDef)` | `INDEX ...` via `schema.SkipIndex(...)`, `schema.TextIndex(name, col, TextIndexConfig{...})` (ClickHouse 26.x native `TYPE text`), or `schema.VectorIndex(name, col, VectorIndexConfig{...})` (`TYPE vector_similarity`) |
| `d.Projection(p ProjectionDef)` | `PROJECTION name (SELECT ... [GROUP BY ...] [ORDER BY ...])` via `schema.Projection(name, exprs...)` (supports virtual `schema.PartOffset()` `_part_offset`) |
| `d.TTL(rules...)` | `TTL ...` via `schema.TTLDelete`, `TTLToDisk`, `TTLToVolume`, `TTLRecompress` |
| `d.Settings(kvs...)` | `SETTINGS ...` via `schema.Setting(key, val)` |

## DDL methods on `Table`

Every table struct inherits these methods from `schema.Table[Self, C]`:

- `CreateDDL(ifNotExists ...bool) (string, error)`
- `CreateTemporaryDDL(ifNotExists ...bool) (string, error)` (rejects database-qualified tables because ClickHouse temporary tables are session-scoped)
- `DropDDL(ifExists ...bool) (string, error)`
- `Validate() error`, `Columns() []ColumnMeta`, `TableName()`, `Database()`, `AliasName()`, `Temporary()`, `SourceID()`

Execute compiled DDL strings with `ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl})` or create managed temporary tables with `session.CreateTemporaryTable(ctx, tbl)`. [DDL and migrations](12-ddl-and-migrations.md)
