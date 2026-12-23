# Query builder

Layer 3a (`query`) provides the immutable, stateless ClickHouse `SELECT` and `INSERT` query builder. Every builder method returns a new `Query[C]` value, so one base query can safely derive a page, a count query, or an aggregate without mutating shared filters. `query` imports zero `ckexec`, networking, `database/sql`, `log/slog`, or `unsafe` packages.

## Source and projection

Start a query from a table (`query.From(tbl)`), a CTE (`query.FromCTE(cte)`), or an aliased subquery (`query.FromSubquery(sub)`).

- `Select(cols ...expr.SelectItem)` appends projections (columns, aliased expressions, aggregates, window functions).
- `ReplaceSelect(cols ...expr.SelectItem)` replaces the existing projection list (useful when deriving `expr.Count()` from a base filtered query).
- `ClearPagination()` clears `ORDER BY`, `LIMIT BY`, `LIMIT`, and `OFFSET` in one step.
- `Distinct()` and `DistinctOn(exprs...)` emit `SELECT DISTINCT` / `SELECT DISTINCT ON (...)`.

### Context-aware aliases and projection metadata

Call `.As("alias")` on any `expr.Expr[T]`, `expr.Agg[T]`, `expr.Window[T]`, or `expr.Bool`. Context-aware rendering automatically resolves declared `SELECT` aliases in `GROUP BY`, `HAVING`, `QUALIFY`, `ORDER BY`, `LIMIT BY`, and `INTERPOLATE` — no `.Ref()` helper is needed.

Compiled projection names, aliases, canonical `TypeSQL`, nullability, and `SourceID` are exposed in `CompiledPlan.Projections []query.ProjectionMeta`.

## Capability-gated modifiers (`Pipe`, `PipeWhen`, and `Apply`)

`Query[C]` carries the table's 3-tier capability tag (`CapPlain`, `CapMergeTree`, `CapFinalizable`). Apply capability-checked modifiers left-to-right using the Go 1.27 concrete generic method `Query[C].Pipe[A any]`:

```text
func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C]
```

| Modifier | Capability bound | SQL effect |
| --- | --- | --- |
| `q.Pipe(query.Final)` | `schema.FinalizableCap` | Emits `FINAL` on the `FROM` source. Rejected on plain `MergeTree` and `Memory` at compile time. |
| `q.Pipe(query.Prewhere, p1, p2)` | `schema.MergeTreeCap` | Emits `PREWHERE p1 AND p2`. Rejected on `CapPlain` tables at compile time. |
| `q.Pipe(query.Sample, ratio, offset...)` | `schema.MergeTreeCap` | Emits `SAMPLE ratio [OFFSET offset]`. |
| `q.PipeWhen(cond, fn)` | Same `C` | Lazily invokes `fn(q)` only when `cond` is true, avoiding eager nil-pointer dereference bugs. |
| `q.Apply(mods ...query.Mod)` | Any `C` (non-generic) | Applies reusable `query.Mod` helpers (`query.Where`, `query.OrderBy`, `query.Limit`, `query.Offset`, `query.Settings`, or custom tenant/pagination functions taking `query.Builder`) across any table capability. |

## Grouping, filtering, ordering, and pagination

| Method | SQL clause & behavior |
| --- | --- |
| `Where(preds ...expr.Bool)` | Accumulates predicates with `AND`. Omitted optional filters (`expr.Opt`, `expr.OptSlice`, `expr.When`) are skipped cleanly. |
| `GroupBy(cols ...expr.GroupItem)` / `GroupByAll()` | Groups rows; supports partial `query.Rollup(...)`, `query.Cube(...)`, `query.GroupingSets(...)`, and `expr.Grouping(...)`. |
| `Having(preds ...expr.Bool)` | Filters grouped rows after aggregation. |
| `Window(name, spec)` | Declares a named `WINDOW name AS (...)` clause referenced via `.OverNamed(name)`. |
| `Qualify(preds ...expr.Bool)` | Emits ClickHouse `QUALIFY` filtering after window evaluation. |
| `WithTotals()` | Emits `WITH TOTALS` (sets `CompiledPlan.WithTotals = true` and requires `CapTotals`). |
| `OrderBy(orders ...expr.Order)` / `OrderByAll()` | Uses `col.Asc()` / `col.Desc()` with optional `.NullsFirst()`, `.NullsLast()`, `.Collate(c)`, and `.WithFill(opts...)`. |
| `Interpolate(items ...query.InterpolateItem)` | Emits `INTERPOLATE (...)` using bare LOCF `query.Carry(col)` or `query.InterpolateAs(col, ex)`. |
| `Limit(n)`, `Offset(n)`, `LimitBy(n, cols...)`, `LimitByOffset(n, off, cols...)` | Standard pagination and ClickHouse per-key `LIMIT BY`. |
| `Settings(kvs ...query.SettingKV)` | Attaches query-level settings via `query.Setting(key, val)`. |
| `Format(name)` | Explicitly attaches a SQL `FORMAT` suffix when compiling standalone SQL. |

The trace-list example applies optional filters with `expr.Opt` and `expr.Has`, stable keyset-friendly ordering, and derives a separate `ckexec.Scalar[uint64]` count query from the same immutable base query. [Trace list example](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

The website-analytics example filters a half-open UTC window and groups `expr.Count()` and `expr.UniqExact(...)` by path. [Website analytics example](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## Subqueries, CTEs, and set operations

| Feature | API |
| --- | --- |
| Named table CTE | `query.CTE(name, q)`, `query.MaterializedCTE(name, q)`, `query.NotMaterializedCTE(name, q)`. Auto-hoisted into `WITH` whenever used in `FromCTE` or any `JOIN`. Derive typed columns via Go 1.27 generic methods `cte.Col[T any](col)` or `cte.ColByName[T any](name, typ)`. |
| Scalar CTE | `query.ScalarCTE[T](name, ex)` returns a `ScalarRef[T]` that embeds `expr.Expr[T]` and auto-hoists `WITH ex AS name` wherever referenced. |
| Recursive CTE | `query.RecursiveCTE[Self](name, defineCols, buildBody)` embeds `query.RecursiveTable` and binds forward columns via pointer promotion and `(*RecursiveDef).Col[T any]` (zero `self.Handle()`). |
| Explicit `WITH` | `q.With(defs ...query.CTEDef)` explicitly attaches CTE definitions when needed. |
| Aliased subquery | `sub := query.Subquery("alias", innerQ)`; read via `query.FromSubquery(sub)` or join against `sub`; derive columns via Go 1.27 generic `sub.Col[T any](col)`. |
| Set operations | `q.UnionAll(other)` and `q.UnionDistinct(other)` combine queries with branch-local scope and positional validation. |

## Array expansion and external tables

- **`ArrayJoin` / `LeftArrayJoin`**: Pair with `item, elem := query.ArrayElem(tbl.Tags, "tag")`. Pass `item` to `q.ArrayJoin(item)` or `q.LeftArrayJoin(item)` and use the typed `elem` (`expr.Expr[T]`) in `Select`, `Where`, or `GroupBy`. `ARRAY JOIN` always renders before `JOIN` clauses in ClickHouse-valid order.
- **`ExternalTables`**: Attach external lookup tables with `query.NewExternalTable(name, format, []query.ExternalTableColumn{query.ExternalCol(name, typ)}, data)` and `q.ExternalTables(ext)`.

```go id="ch06-cte-pipe" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type spansTable struct {
	schema.Table[spansTable, schema.CapFinalizable]
	Service    schema.Col[string]
	DurationMS schema.Col[uint64]
	Tags       schema.Col[[]string]
}

var spans = schema.Define("spans", func(t *spansTable, d *schema.Def[schema.CapFinalizable]) {
	t.Service = d.Col("service", schema.LowCardinality(schema.String()))
	t.DurationMS = d.Col("duration_ms", schema.UInt64())
	t.Tags = d.Col("tags", schema.Array(schema.String()))
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.Service)
})

func main() {
	tagItem, tag := query.ArrayElem(spans.Tags, "tag")
	slow := query.CTE("slow_spans",
		query.From(spans).
			Pipe(query.Final).
			Pipe(query.Prewhere, spans.DurationMS.Gte(100)).
			ArrayJoin(tagItem).
			Select(spans.Service, tag),
	)
	plan, err := query.FromCTE(slow).
		Select(slow.Col(spans.Service), slow.Col(tag), expr.Count().As("hits")).
		GroupBy(slow.Col(spans.Service), slow.Col(tag)).
		OrderBy(expr.Count().Desc()).
		Limit(20).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

## Compile to `CompiledPlan`

`q.ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error)` validates and compiles the query offline with zero driver coupling:

- **`Statement`**: Single-statement-verified ClickHouse SQL with `{ckp_N:Type}` placeholders by default.
- **`OrderedParams []query.BoundParam`**: Each parameter carries `Name`, `Ordinal`, `TypeSQL`, raw `Value`, and pre-formatted `HTTPText` (TSV-escaped) and `NativeText` (FieldDump-quoted).
- **`ForcedSettings` / `UserSettings` / `EffectiveSettings()`**: Controlled by `query.WithTarget(target)` (`query.DefaultTarget()`, `query.HTTPTarget()`, `query.StdSQLTarget(positional...)`), `query.WithParamDialect(...)`, `query.WithParamPrefix(...)`, and `query.WithSettingsMode(...)` (`SettingsWireOutOfBand`, `SettingsInlineForced`, `SettingsInlineAll`).
- **`RequiredCaps`**: Bitmask (`CapTotals`, `CapJSON`, `CapVariant`, `CapDynamic`, `CapQBit`, `CapStreaming`, `CapBatch`, `CapExternalTables`, `CapNativeParams`) checked fail-fast by Layer 4 drivers before execution.

The literal-search example binds a substring containing `%`, `_`, and `\`, demonstrating separate SQL placeholder compilation and escaped parameter transport. [Literal search example](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->
