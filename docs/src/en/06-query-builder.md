# Query builder

Build a ClickHouse SELECT from typed columns and expressions, then choose how to decode its rows. Query methods return new builders, so a base query can supply a page, a count, or an aggregate without changing the original filters.

## Source and projection

Use `From(table)` for a table or aliased table. It returns `Query[E]` with the concrete engine type. Use package-level `Select(exprs ...AnyExpr)` for a SELECT without a source. On a query, `Select(exprs ...AnyExpr)` replaces the current projection. If you omit the projection, a schema-backed table expands its readable columns. A derived source without an explicit projection can fall back to `SELECT *`.

| Selection method | Result |
| --- | --- |
| `Select1(a)` | `QueryRows[T]` for the value type of `a`. |
| `Select2(a, b)`, `Select3(a, b, c)`, `Select4(a, b, c, d)`, `Select5(a, b, c, d, e)` | `QueryRows` of `Row2` through `Row5`, with typed fields `V1` through the final position. |
| `SelectRow[R](func(*RowBinder, *R))` | Bind each expression to a field on the supplied row. The callback must use the same projections and field bindings on each invocation. |
| `ScanStructs[R](cols ...AnyExpr)` | Match named projections to exported struct fields using the `db` tag, then the `ch` tag, then the Go field name. Omitting `cols` uses the current projection. |

`QueryRows[T]` exposes `All`, `One`, and `Stream`. Use `One` when exactly one row is expected. It returns `ErrNoRows` or `ErrMultipleRows` when the cardinality differs. [Scanning and streaming](10-scanning-and-streaming.md)

### Projection names and conflicts

A direct column uses its physical name or the logical name supplied by `.Key`. `As(expr, name)` supplies an explicit output name and preserves the Go expression type. Use `AsAny(expr, name)` when the expression is already an `AnyExpr`, such as an element of a heterogeneous projection slice. Alias computed expressions when you need named scanning or access from an outer query.

Give projections distinct names, especially when selecting the same physical name from two joined sources. The compiler rejects duplicate output keys or aliases even when the columns come from different tables. `ScanStructs` also requires every output name to resolve to a struct field. `CompiledQuery.Metadata.Projections` contains `ProjectionInfo{Key, Alias, Type, Column}` entries. `Column` is a `*ColumnInfo` for direct columns, with the source identity, physical name, logical key, type metadata, and role flags. [Joins and nullability](08-joins-and-nullability.md)

## Filters and source modifiers

`Where(predicates ...BoolExpr)` combines predicates with AND and appends them to earlier filters. The optional predicate helpers omit their conditions when the input is absent. Use `Or` for an alternative group. `Distinct()` adds `SELECT DISTINCT` over the projection. [Expressions and functions](07-expressions-and-functions.md)

| Modifier | Use |
| --- | --- |
| `Prewhere(q, predicates...)` | Add a `PREWHERE` filter. The package-level function requires `Query[E]` with `E` satisfying `MergeTreeFamily`. |
| `Final(q)` | Apply `FINAL` to the source table. The package-level function requires `FinalizableEngine`. Use it when the read needs the engine's merge semantics. |
| `Sample(q, ratio float64, offset ...float64)` | Sample a MergeTree-family source with a positive finite ratio and up to one nonnegative finite offset. |
| `SampleExpr(q, ratio AnyExpr, offset ...AnyExpr)` | Supply sampling expressions, such as a UInt64 literal for a target row count. The source still needs a compatible sampling key. |

## Grouping, order, and pagination

| Method | Use |
| --- | --- |
| `GroupBy(exprs ...AnyExpr)` | Group rows by one or more expressions. |
| `Having(predicates ...BoolExpr)` | Filter after aggregation. Use `Where` for filters that should apply to input rows. |
| `WithTotals()` | Add `WITH TOTALS` to a grouped query. Use `AllWithTotals(ctx, runner, opts...)` on its typed selection. |
| `OrderBy(orders ...Order)` | Append keys created with `Asc(expr)` or `Desc(expr)`. Add a unique tie-breaker for stable pagination. |
| `Limit(n uint64)`, `Offset(n uint64)` | Set the page size and row offset. |
| `LimitExpr(expr AnyExpr)`, `OffsetExpr(expr AnyExpr)` | Supply expressions for the row limit or offset. Literal inputs must be nonnegative integers. |
| `LimitBy(limit uint64, by ...AnyExpr)`, `LimitByOffset(limit, offset uint64, by ...AnyExpr)` | Limit rows per grouping key without collapsing them into aggregate rows. The offset applies per key. |
| `Settings(settings ...Setting)` | Add a SQL `SETTINGS` clause. Use `SettingKV(key, value)` for a value or `SettingExpr(key, expr)` for an expression. Distinct keys are required. |

`TotalsResult[T]` contains `Rows []T`, `HasTotals bool`, `Totals T`, and `Statistics QueryStatistics`. Check `HasTotals` before reading `Totals`. Use HTTP `JSON` or Native TCP when you need the separate totals row. Check ClickHouse's totals settings when combining `WITH TOTALS` with `HAVING`.

### Count the filtered rows or the complete result

`CountRows() QueryRows[uint64]` counts an ungrouped, non-distinct query before pagination. It keeps the source and filters, removes ordering and `LIMIT BY`, `LIMIT`, and `OFFSET`, and selects `count()`. It rejects grouping, `HAVING`, `WITH TOTALS`, `DISTINCT`, and unions. Use it for a total alongside an ordered page.

`CountQuery() QueryRows[uint64]` wraps the complete SELECT in an outer count. It counts the rows the inner query would yield, including the effects of grouping, distinct selection, set operations, and limits. Execute either count with `.One(ctx, runner)`.

The trace list builds optional filters, orders by timestamp and trace ID, and uses `CountRows` for the total before paging. [Trace list example](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

The website analytics example filters to a half-open time range and groups by path. It projects `Count` and `UniqExact` under explicit aliases so each aggregate maps to a struct field. [Website analytics example](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## Subqueries, CTEs, and set operations

| Operation | API |
| --- | --- |
| Read a SELECT as a relation | Use `AsSubquery(q, alias ...string)` to create the source and `FromSubquery(source)` to read it. `FromSubquery(q, alias)` also accepts a query directly. Both accept up to one alias. |
| Use a scalar subquery in an expression | Use `SubqueryExpr[T](q, typ ...TypeInfo)` with up to one result type descriptor. Select a single column and make sure the result has scalar cardinality for the expression. |
| Define a CTE | Use `NewCTE(name, q)` for a named CTE or `NewAnonymousCTE(q)` for a compiler-generated name. Use `CTE.As(alias)` to alias a source occurrence. |
| Add a CTE to a query | Use `Query.With(ctes ...CTE)` to declare CTEs in scope. `FromCTE(cte, alias ...string)` uses a CTE as the source and includes its definition automatically. |
| Combine SELECTs | Use `UnionAll(branches ...AnyQuery)` to retain all rows or `UnionDistinct(branches ...AnyQuery)` to deduplicate. Align projection counts, positions, and server-compatible types across branches. |

Use `DerivedCol(source, projectedExpr)` to reference an inner projection by its column key or alias. Use `DerivedColByName(source, name, typ)` when you have a known output name and type. If you need to bind a reference to an aliased relation, build the reference from the same relation occurrence you pass as the source. To sort or limit the combined result of a union, wrap it with `FromSubquery` and apply those clauses to the outer query.

## Expand arrays and read table functions

`ArrayJoin(items ...AnyExpr)` expands array elements into rows. `LeftArrayJoin(items ...AnyExpr)` preserves a row with an empty array by yielding a default element. Use `ArrayJoinElem(array, "item")` to get the aliased join expression and a typed `Col[T]`. Pass the first return value into the join clause and use the second in filters or projections on that query.

`NewTableFn(name, args ...AnyExpr)` builds a table function. Pass it to `FromTableFn` and use `DerivedColByName` for named outputs. `fn.Numbers(args ...any)` accepts one to three arguments, each a nonnegative integer or a query expression. It exposes a UInt64 column named `number`.

```go id="ch06-table-function" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	source := fn.Numbers(10)
	number := ckom.DerivedColByName(source, "number", ckom.UInt64())
	query := ckom.FromTableFn(source).
		Where(ckom.Gte(number, 5)).
		OrderBy(ckom.Asc(number)).
		Limit(3).
		Select1(number)
	compiled, err := query.ToSQL(ckom.PrettySQL())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(compiled.Statement)
}
```

## Inspect SQL and parameters

`ToSQL(opts ...ToSQLOption) (CompiledQuery, error)` validates and compiles a query offline. `Statement` contains the SQL with typed placeholders. `Params` holds Go values, `ParamTypes` holds the ClickHouse types by placeholder name, and `HTTPParams` holds ClickHouse-escaped text with unprefixed names. `DefaultSettings`, `ForcedSettings`, and `Metadata` describe runtime requirements and projections. `Body` is available for statements such as inserts with a separate payload.

| Compiler option | Use |
| --- | --- |
| `PrettySQL()` | Format the statement for inspection. |
| `WithCompilerSettings(settings ...Setting)` | Supply caller settings to the compiler for validation against settings the query requires. |
| `WithMaxASTDepth(n int)` | Bound expression and query nesting. The default is 128. |
| `WithMaxParams(n int)` | Bound the parameter count. The default is 10,000. |
| `WithMaxParamBytes(n int)` | Bound the total serialized parameter bytes. The default is 16 MiB. |

The literal search example binds a search term containing wildcard characters and a backslash. The capture shows the placeholder in the SQL and the separately escaped value sent over HTTP. [Literal search example](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->
