# Expressions and functions

Layer 2a (`expr`) merges expressions, predicates, kind-constrained scalar functions, composable aggregates, window frames, JSON paths, and lazy dynamic filters into one zero-transport package. `expr` imports zero `schema`, `query`, `ckexec`, networking, `database/sql`, or `unsafe` packages.

## `Expr[T]` universal methods and Go 1.27 generic casts

`expr.Expr[T]` is a concrete immutable value carrying static Go type `T` (embedded by `schema.Col[T]`, `schema.ComputedCol[T]`, `expr.Agg[T]`, and `expr.Window[T]`). Only universal SQL operations live as methods on `Expr[T]` so domain-specific functions never pollute autocomplete on unrelated types:

| Category | Methods on `Expr[T]` |
| --- | --- |
| Value comparisons | `Eq(v)`, `Neq(v)`, `Lt(v)`, `Lte(v)`, `Gt(v)`, `Gte(v)`, `Between(lo, hi)` |
| Expression comparisons | `EqExpr(e)`, `NeqExpr(e)`, `LtExpr(e)`, `LteExpr(e)`, `GtExpr(e)`, `GteExpr(e)`, `BetweenExpr(lo, hi)` |
| Variadic set membership | `In(vals...)`, `NotIn(vals...)`, `GlobalIn(vals...)`, `GlobalNotIn(vals...)` (binds one typed `Array(T)` parameter) |
| Subquery membership | `InSubquery(q)`, `NotInSubquery(q)`, `GlobalInSubquery(q)`, `GlobalNotInSubquery(q)` |
| Nullability checks | `IsNull()`, `IsNotNull()` (also recognized as outer-join null barriers) |
| Alias & ordering | `As(alias)` (context-aware; zero `.Ref()`), `Asc()`, `Desc()`, `ResultName()`, `AliasName()` |
| Go 1.27 generic casts | `Cast[U any](typ cktype.Type[U]) Expr[U]` · `TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]]` (`accurateCastOrNull`) |

Build inline constants with `expr.Lit(typ, val)`, explicit bound parameters with `expr.Param(typ, val)`, arbitrary scalar functions with `expr.Call(name, retType, args...)`, tuples with `expr.Tuple(items...)`, and searched `CASE` expressions with `expr.Case[T]().When(cond, then).Else(fb).End()`.

## Arithmetic: `Number` vs exact `Decimal`

Standard arithmetic (`expr.Add`, `expr.Sub`, `expr.Mul`, `expr.Div`, `expr.SafeDiv`) is constrained to `expr.Number` (Go integers and floats only — rejecting `string`, `bool`, and `cktype.Decimal` at compile time). `expr.SafeDiv` emits `(a / nullIf(b, 0))` returning 2-state `Expr[cktype.Nullable[float64]]`.

Exact ClickHouse `Decimal` arithmetic uses dedicated precision-preserving helpers:

| Function | Return type & behavior |
| --- | --- |
| `expr.AddDecimal(a, b, scale...)` | `Expr[cktype.Decimal]` (no float coercion; optional output scale) |
| `expr.SubDecimal(a, b, scale...)` | `Expr[cktype.Decimal]` |
| `expr.MultiplyDecimal(a, b, scale)` | `Expr[cktype.Decimal]` (`multiplyDecimal(a, b, scale)`) |
| `expr.DivideDecimal(a, b, scale)` | `Expr[cktype.Decimal]` (`divideDecimal(a, b, scale)`) |
| `expr.DivideDecimalOpt(a, b, scale)` | Accepts `Decimal` or `Nullable[Decimal]` (`DecimalLike`) and returns `Expr[cktype.Nullable[cktype.Decimal]]` |
| `expr.SafeDivideDecimal(a, b, scale)` | Guards against ClickHouse vectorized division-by-zero (`Code 153`) and returns SQL `NULL` (`Expr[cktype.Nullable[cktype.Decimal]]`) when `b` is 0 or `NULL` |

## Lazy dynamic filters, keyset pagination, and search

`expr.Bool` supports `.And(others...)`, `.Or(others...)`, `.Not()`, and `.As(alias)`, plus package-level `expr.And`, `expr.Or`, `expr.Not`, `expr.True()`, `expr.False()`, and `expr.Omitted()`.

| Filter helper | Empty / false behavior | Security & safety contract |
| --- | --- | --- |
| `expr.Opt(ptr, fn)` | Returns `Omitted()` when `ptr == nil` | Fail-open optional UI filter; taints predicate so `ckadmin` rejects it on `DELETE`/`UPDATE`. |
| `expr.OptSlice(vals, fn)` | Returns `Omitted()` when `len(vals) == 0` | Accepts variadic method values directly (e.g. `expr.OptSlice(statuses, tbl.Status.In)`). |
| `expr.When(cond, func() expr.Bool)` | Returns `Omitted()` when `!cond` | Lazy closure prevents eager nil-pointer dereference bugs (`expr.When(p != nil, func() expr.Bool { ... })`). |
| `expr.RequiredSlice(vals, fn)` | Returns `expr.False()` (`0 = 1`) when `len(vals) == 0` | Fail-closed authorization filter for tenant/RBAC lists — never silently drops the constraint. |

For MergeTree primary-key-pruning-safe pagination (preserving index granules where tuple comparisons break them), use OR-expanded keyset helpers:

- `expr.KeysetLt2(c1, v1, c2, v2)` emits `((c1 < v1) OR ((c1 = v1) AND (c2 < v2)))`.
- `expr.KeysetGt2(c1, v1, c2, v2)` emits `((c1 > v1) OR ((c1 = v1) AND (c2 > v2)))`.
- `expr.KeysetCursor(c1, c2, cursor, desc)` accepts `*expr.Cursor2[A, B]` and returns `Omitted()` when `cursor == nil`.

String and ClickHouse 26.x full-text search predicates: `expr.Contains` (escapes `\`, `%`, `_` before adding wildcards), `expr.Like`, `expr.ILike`, `expr.Regexp`, `expr.HasToken`, `expr.HasTokenCaseInsensitive`, `expr.HasAnyTokens`, `expr.HasAllTokens`, `expr.StartsWith`, `expr.EndsWith`, and `expr.MultiSearchAnyCaseInsensitive`.

## Window expressions

`expr.Window[T]` embeds `expr.Expr[T]` and exposes `.Over(spec)`, `.OverNamed(name)`, `.IgnoreNulls()`, and `.RespectNulls()`. Built-in window functions include `expr.RowNumber()`, `expr.Rank()`, `expr.DenseRank()`, and `expr.LagInFrame(ex, offset...)`; any `expr.Agg[T]` also supports `.Over(spec)` and `.OverNamed(name)`.

Build window specifications with `expr.WindowDef().PartitionBy(...).OrderBy(...)` and frame clauses:

- `RowsBetween(start, end)`, `RangeBetween(start, end)`, `GroupsBetween(start, end)`, `Ref(name)`
- Numeric bounds: `UnboundedPreceding()`, `Preceding(n)`, `CurrentRow()`, `Following(n)`, `UnboundedFollowing()`
- Time-based `RANGE` interval bounds: `expr.PrecedingInterval(5, cktype.Minute)` and `expr.FollowingInterval(5, cktype.Minute)`

```go id="ch07-running-total" kind="program"
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type usageTable struct {
	schema.Table[usageTable, schema.CapPlain]
	Account    schema.Col[string]
	RecordedAt schema.Col[time.Time]
	Units      schema.Col[uint64]
}

var usage = schema.Define("usage_samples", func(t *usageTable, d *schema.Def[schema.CapPlain]) {
	t.Account = d.Col("account", schema.String())
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	t.Units = d.Col("units", schema.UInt64())
	d.Engine(schema.Memory())
})

func main() {
	w5m := expr.WindowDef().
		PartitionBy(usage.Account).
		OrderBy(usage.RecordedAt.Asc()).
		RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())

	rolling := expr.Sum(usage.Units).OverNamed("w5m").As("rolling_5m")
	plan, err := query.From(usage).
		Select(usage.Account, usage.RecordedAt, rolling).
		Window("w5m", w5m).
		OrderBy(usage.Account.Asc(), usage.RecordedAt.Asc()).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

## Composable aggregates and Code 43 state safety

`expr.Agg[T]` embeds `expr.Expr[T]` and supports ClickHouse combinators cleanly without exponential function proliferation:

- Constructors: `expr.Count()`, `expr.CountCol(ex)`, `expr.Sum(ex)` (works uniformly on `Number` and `cktype.Decimal`), `expr.SumArray(arr)`, `expr.Avg(ex)`, `expr.Min(ex)`, `expr.Max(ex)`, `expr.ArgMax(val, by)`, `expr.ArgMin(val, by)`, `expr.UniqExact(ex)`, `expr.UniqCombined(ex)`, `expr.QuantileTDigest(level, ex)`, `expr.QuantilesTDigest(levels, ex)`, and `expr.WindowFunnel(windowSec, ts, conds...).Modes(expr.FunnelStrictOrder, expr.FunnelStrictDeduplication, ...)`.
- Combinators on `Agg[T]`: `.If(cond)` (e.g. `expr.Count().If(cond)` emits `countIf`), `.Distinct()`, `.OrDefault()`, `.OrNull()` (returns `Window[cktype.Nullable[T]]`), `.Filter(cond)` (`FILTER (WHERE ...)`), `.Over(spec)`, `.OverNamed(name)`.

### Aggregate state and merge (fail-fast Code 43 protection)

- `.State()` produces `Expr[cktype.AggState[T]]` preserving the exact pre-state aggregate name (e.g. `sum` vs `sumIf` vs `quantileTDigest(0.99)`).
- `.StateIf(cond)` appends `-StateIf` (`sumStateIf(x, cond)`), which produces `AggregateFunction(sum, T)` mergeable with `sumMerge` (distinct from `sumIfState` which requires `sumIfMerge`).
- `expr.Merge(st)` automatically derives `<AggFunc>Merge` (including parametric prefixes like `quantileTDigestMerge(0.99)`) directly from `st`'s `AggregateFunction` descriptor. Explicit `expr.SumMerge`, `expr.SumIfMerge`, `expr.ArgMaxMerge`, and `expr.QuantileTDigestMerge` fail fast in `ToSQL()` if the state signature mismatches, catching ClickHouse `Code 43` before hitting the server.

The request-latency example merges count, average, and exact quantile states via `expr.Merge`. [Request latency example](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

The usage-metering example writes `sumState` and `countState` through a materialized view and merges them with `expr.SumMerge` and `expr.Merge`. [Usage metering example](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

## Temporal, collection, JSON, Dynamic, and vector functions

| Area | Functions in `expr` |
| --- | --- |
| Temporal | `Now(tz...)`, `Now64(prec, tz...)`, `ToDate(ts)`, `ToDateTime(ts, tz...)`, `ToDateTime64(ts, prec, tz...)`, `ToYYYYMM(ts)`, `ToStartOfInterval(ts, iv, opts...)` (`Origin`, `OriginTime`, `IntervalTZ`), `Interval(n, unit)`, `AddInterval(ts, iv)`, `SubInterval(ts, iv)` |
| Strings & nulls | `Lower`, `Upper`, `Nullable` (2-state lift), `IfNull`, `IfNullExpr`, `IfNullOpt`, `IfNullOptExpr`, `Coalesce`, `CoalesceOpt`, `NullIf`, `NullIfExpr` |
| Arrays & lambdas | `Has`, `ArrayConcat`, `ArraySort(fn, primary, parallel...)`, `ArrayFold(fn, init, arrs...)`, `LambdaParam`, `Lambda1`, `Lambda2` |
| Maps, JSON & Dynamic | `MapAt`, `MapContains`, `JSONPath(doc, typ, segments...)`, `JSONSubobject(doc, segments...)`, `ExtractType(col, typ)` |
| Vectors | `CosineDistance(col, target)`, `CosineDistanceTransposed(col, target, bits)` (for `QBit`) |
| Decimal conversions | `ToDecimal128(ex, scale)`, `ToDecimal256(ex, scale)` |
