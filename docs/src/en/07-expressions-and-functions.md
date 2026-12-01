# Expressions and functions

Compose ClickHouse expressions from typed columns, bound values, predicates, and functions. The Go result type controls typed selection and scanning. SQL type metadata carries ClickHouse details such as a Decimal scale or the input signature of an aggregate state.

## Build a typed expression

`Expr[T]` represents an expression whose Go result is `T`. `BoolExpr` is `Expr[bool]` and `NullableExpr[T]` is `Expr[cktype.Option[T]]`. Use `AnyExpr` for a collection of expressions with different result types.

| Builder | Use |
| --- | --- |
| `Param(typ DataType[T], value T)` | Bind a value as a typed ClickHouse parameter. Use it for runtime inputs. |
| `Literal(typ DataType[T], value T)` | Render a typed inline literal. Use it for constants, including values in persisted DDL, where bound parameters are forbidden. |
| `As(expr Expr[T], alias string)` | Assign a projection alias while preserving `T`. |
| `Cast(expr AnyExpr, target DataType[T])`, `CastToTypeInfo[T](expr, target TypeInfo)` | Emit SQL `CAST` with a typed declaration or a parsed type descriptor. |
| `BinaryExpr[T](op string, left, right AnyExpr)` | Build a comparison, arithmetic, or concatenation expression. The operators are `=`, `!=`, `<`, `<=`, `>`, `>=`, `<=>`, `+`, `-`, `*`, `/`, `%`, and `\|\|`. Choose a Go result type that matches what ClickHouse returns. |
| `UnaryExpr[T](op string, expr AnyExpr)` | Apply unary `-`, `+`, or `~`. |
| `FuncExpr[T](name string, args ...AnyExpr)` | Emit a function call with a Go result type. |
| `TypedFuncExpr[T](name string, typ TypeInfo, args ...AnyExpr)` | Emit a call with explicit ClickHouse result metadata. |
| `ParametricFuncExpr[T](name string, params []AnyExpr, args ...AnyExpr)` | Emit `name(params)(args)`, with separate parameter and argument lists. |
| `DistinctFuncExpr[T](name string, args ...AnyExpr)` | Emit a call whose argument list starts with `DISTINCT`. |
| `WithExprType(expr Expr[T], typ TypeInfo)` | Attach result metadata without adding a SQL cast. Read available metadata with `ExprTypeInfo(expr)`. |

Function builders validate function names as identifiers. The server resolves overloads and determines the actual SQL result type. Supply result metadata when another builder needs it for type-dependent behavior, such as `SumDecimal`. [Types and values](05-types-and-values.md)

## Predicates

Use `Eq`, `Neq`, `Gt`, `Gte`, `Lt`, or `Lte` with a typed expression and a Go value. They bind the value as a parameter. Use the corresponding `EqExpr`, `NeqExpr`, `GtExpr`, `GteExpr`, `LtExpr`, or `LteExpr` for two expressions of the same Go type. The `EqOpt`, `NeqOpt`, `GtOpt`, `GteOpt`, `LtOpt`, and `LteOpt` variants accept a `*T` and omit the predicate when the pointer is nil.

| Predicate | Behavior |
| --- | --- |
| `IsNull(x)`, `IsNotNull(x)` | Test for SQL NULL. Ordinary comparison helpers reject an explicitly NULL operand. |
| `NullSafeEq(left, value)`, `NullSafeEqExpr(left, right)` | Emit `<=>` for null-safe equality. An explicit null value is allowed. |
| `Between(x, low, high)`, `BetweenExpr(x, low, high)` | Test inclusive bounds supplied as values or expressions. Bounds must be non-null. |
| `And(predicates...)`, `Or(predicates...)`, `Not(predicate)` | Compose boolean expressions. Omitted predicates are skipped. An empty group or the negation of an omitted predicate is itself omitted. |
| `Exists(q)`, `NotExists(q)` | Test whether a subquery yields any rows. |

### Membership and bound lists

- `In(x, values)` and `NotIn(x, values)` accept a `[]T`. An empty slice makes `In` false and `NotIn` true. `InOpt` and `NotInOpt` omit the predicate for an empty or nil slice.
- `InExprs(x, exprs...)` and `NotInExprs(x, exprs...)` accept expressions of the left operand's Go type.
- `InSubquery(x, q)` and `NotInSubquery(x, q)` compare against the results of a single-column query. Select a compatible type.

The normal value-list path binds a typed array. The compiler measures the escaped HTTP parameter text in UTF-16 code units, counting supplementary characters as two units. It targets at most 40,000 code units per chunk, including the array delimiters and separators. It preserves whole elements, so one oversized element can exceed that target on its own. Multiple chunks are joined with `arrayConcat` in the SQL and retain the original order. If the type is unknown and the values infer different types, the compiler uses individual parameters. The compiler's overall parameter limits still apply. [Query builder](06-query-builder.md)

### Literal search, patterns, and arrays

Use the literal match helpers for search text. Each escapes backslash, percent, and underscore before adding the wildcards for its match position. The case-insensitive helpers use `ILIKE` with the same escaping.

| Match | Case-sensitive | Case-insensitive |
| --- | --- | --- |
| Anywhere | `Contains`, `ContainsOpt` | `ContainsIgnoreCase`, `ContainsIgnoreCaseOpt` |
| Prefix | `StartsWith`, `StartsWithOpt` | `StartsWithIgnoreCase`, `StartsWithIgnoreCaseOpt` |
| Suffix | `EndsWith`, `EndsWithOpt` | `EndsWithIgnoreCase`, `EndsWithIgnoreCaseOpt` |

The `Opt` forms accept `*string`. A nil pointer omits the filter, while a pointer to an empty string supplies an empty search term.

Use `Like`, `ILike`, `NotLike`, or `NotILike` when the input is a ClickHouse pattern. These bind the whole pattern and preserve wildcard and escape semantics. Their `Expr` forms accept a pattern expression, and their `Opt` forms omit a nil pattern. [Literal search example](06-query-builder.md#inspect-sql-and-parameters)

For an array expression, `Has` tests for a single item, `HasAny` and `HasAll` test any or all items in a slice, and `HasSubstr` tests for a contiguous subsequence in the same order. Use `HasExpr`, `HasAnyExpr`, `HasAllExpr`, or `HasSubstrExpr` when the right side is an expression.

## Window expressions

A `WindowExpr[T]` can serve as an `Expr[T]` or take an `OVER` clause. Attach `OVER` to window functions such as `RowNumber`, and to aggregates when computing over a frame. `WindowOver(w, spec WindowSpec)` attaches a specification directly. `fn.Over(w, spec ...ckom.WindowSpec)` accepts up to one specification and emits `OVER ()` when omitted. Build a specification with `fn.Window(fn.PartitionBy(...), fn.OrderBy(...), fn.Frame(...))`. Window ordering is independent of the outer query's result ordering.

Use `Rows(start)` or `Range(start)` for a single-bound frame with an implicit end at the current row. Use `RowsBetween(start, end)` or `RangeBetween(start, end)` for both bounds. `ROWS` counts row positions and `RANGE` uses the ordering values and their peers. The bound constructors are `UnboundedPreceding()`, `Preceding(n uint64)`, `CurrentRow()`, `Following(n uint64)`, and `UnboundedFollowing()`. The compiler rejects invalid bound ordering. ClickHouse checks whether the frame is compatible with the ordering expressions.

`CastWindow(w, target TypeInfo)` keeps a call window-capable and puts the cast around the result of the call with `OVER`. `WithWindowType(w, typ)` attaches metadata without adding a cast. For unwrapped SQL functions, use `FuncWindowExpr[T]`, `DistinctWindowExpr[T]`, or `ParametricWindowExpr[T]` when you need to attach `OVER`.

```go id="ch07-running-total" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	builder := ckom.NewTableBuilder("usage_samples", ckom.NewMemory())
	account := ckom.AddColumn(builder, ckom.Column("account", ckom.String()))
	sequence := ckom.AddColumn(builder, ckom.Column("sequence", ckom.UInt64()))
	units := ckom.AddColumn(builder, ckom.Column("units", ckom.UInt32()))
	samples := builder.Build()

	window := fn.Window(
		fn.PartitionBy(account),
		fn.OrderBy(ckom.Asc(sequence)),
		fn.Frame(ckom.RowsBetween(ckom.UnboundedPreceding(), ckom.CurrentRow())),
	)
	running := ckom.As(fn.Over(fn.Sum[uint64](units), window), "running_units")
	query, err := ckom.From(samples).OrderBy(ckom.Asc(account), ckom.Asc(sequence)).
		Select3(account, sequence, running).ToSQL(ckom.PrettySQL())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(query.Statement)
}
```

| Function in `fn` | Result |
| --- | --- |
| `RowNumber()`, `Rank()`, `DenseRank()` | `uint64`. Number rows from 1, rank tied rows with gaps after ties, or rank with no gaps. |
| `LagInFrame(x, offsetAndDefault ...any)`, `LeadInFrame(x, offsetAndDefault ...any)` | Read an earlier or later row within the frame. The optional offset is a nonnegative integer or expression. The optional default follows the offset and can be an expression or a value of the exact Go type of `x`. |
| `FirstValue(x)`, `LastValue(x)` | Read the first or last value in the frame. Include the end of the partition in the frame when you need the partition's last value. |

## Aggregates in fn

The aggregate helpers in this table return `WindowExpr` values. Use them directly with `GroupBy` or pass them to `fn.Over` when the server supports that aggregate as a window function.

| Function | Result and behavior |
| --- | --- |
| `Count()`, `CountOf(x)`, `CountIf(pred)` | `uint64` count of all rows, rows where `x` is non-NULL, or rows that satisfy the predicate. |
| `Sum[R](x)`, `SumIf[R](x, pred)` | Sum with a widened result. Use `int64` for standard signed integers, `uint64` for standard unsigned integers, and `float64` for ordinary floats and BFloat16. Wide integers keep their width. The conditional form sums matching rows. |
| `SumDecimal(x)`, `SumIfDecimal(x, pred)` | `cktype.Decimal`. Preserve the input scale and widen the precision using a SQL cast. |
| `Avg(x)` | `float64` arithmetic mean. |
| `Min(x)`, `Max(x)` | The smallest or largest value, with the Go type of `x`. |
| `ArgMax(value, key)`, `ArgMin(value, key)` | A value associated with the extreme key. Use a key that breaks ties if the choice must be deterministic. |
| `GroupArray(x)`, `GroupArrayLimit(limit uint64, x)` | Collect non-NULL values. The second form requires a positive limit. Avoid relying on aggregate input order. |
| `Quantile[R](level float64, x)`, `Quantiles[R](levels []float64, x)` | Estimate one quantile or a slice of quantiles in level order. Levels must be in `[0, 1]`, and the plural form requires at least one. Choose `R` for the server result, commonly `float64` for numeric inputs. |
| `Uniq(args...)`, `UniqExact(args...)`, `UniqCombined64(args...)` | Approximate, exact, or combined 64-bit-hash distinct counts of argument combinations, as `uint64`. Each requires at least one expression. |
| `WindowFunnel(window uint64, timestamp AnyExpr, conds ...BoolExpr)` | `uint8` length of the longest successive sequence matched within the window. Supply at least one condition. |
| `Retention(conds ...BoolExpr)` | `[]uint8` flags for the first condition and its co-occurrence with each later condition in the group. Supply 1–32 conditions. |

### Aggregate state and merge

Use `State` to produce `Expr[cktype.AggState[T]]` for partial aggregation. Store it in a matching `AggregateFunction` column, then use `Merge` to return the final value of type `T`. Use `MergeState` when another aggregation stage still needs a state. Keep the function signature, input types, and any parameters consistent across stages.

| Family | Build a state | Finalize merged states | Keep a merged state |
| --- | --- | --- | --- |
| Count | `CountState()`, `CountOfState(x)` | `CountMerge(x)` | `CountMergeState(x)` |
| Sum | `SumState[R](x)` | `SumMerge(x)` | `SumMergeState(x)` |
| Average | `AvgState(x)` | `AvgMerge(x)` | `AvgMergeState(x)` |
| Minimum | `MinState(x)` | `MinMerge(x)` | `MinMergeState(x)` |
| Maximum | `MaxState(x)` | `MaxMerge(x)` | `MaxMergeState(x)` |
| Value by maximum key | `ArgMaxState(value, key)` | `ArgMaxMerge(x)` | Use `fn.Call[cktype.AggState[T]]("argMaxMergeState", x)`. |
| Quantile | `QuantileState[R](level, x)` | `QuantileMerge(level, x)` | Use `fn.ParametricCall[cktype.AggState[R]]("quantileMergeState", params, x)` with the matching level. |
| Approximate distinct | `UniqState(args...)` | `UniqMerge(x)` | `UniqMergeState(x)` |

The request-latency example stores count, average, and exact quantile states. It uses parametric expressions for the exact quantile combinators and projects the p95 and p99 elements individually after merging. [Request latency example](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

The usage-metering example writes count and sum states through a materialized view and merges them by tenant, user, and minute when reading the rollup. [Usage metering example](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

## Date and interval functions

`fn.DateUnit` defines `UnitNanosecond`, `UnitMicrosecond`, `UnitMillisecond`, `UnitSecond`, `UnitMinute`, `UnitHour`, `UnitDay`, `UnitWeek`, `UnitMonth`, `UnitQuarter`, and `UnitYear`. `fn.Interval{Value, Unit}` pairs a `uint64` count with a `DateUnit`. Use `fn.NewInterval(5, fn.UnitMinute)` to describe a five-minute bucket. The consuming helper validates the unit and requires a positive count.

| Function in `fn` | Result and behavior |
| --- | --- |
| `Now(tz ...string)`, `ToDateTime(x, tz ...string)` | `time.Time` for the current query-analysis time or a converted DateTime. |
| `ToDate(x, tz ...string)` | `cktype.Date`. |
| `ToUnixTimestamp(x, tz ...string)` | `uint32` seconds since the Unix epoch. |
| `ToYYYYMM(x, tz ...string)`, `ToYYYYMMDD(x, tz ...string)` | `uint32` calendar values in the given numeric form. |
| `ToStartOfMinute`, `ToStartOfFiveMinutes`, `ToStartOfFifteenMinutes`, `ToStartOfHour`, `ToStartOfDay` | Round an instant down to a bucket and return an expression typed as `time.Time`. These helpers accept an optional timezone. |
| `ToStartOfWeek(x, opts ...any)`, `ToStartOfMonth(x)` | Expressions typed as `cktype.Date`. The week helper accepts an optional `int` mode from 0 to 9, an optional timezone string, or both in that order. |
| `ToStartOfInterval(x, interval, tz ...string)`, `ToStartOfIntervalAs[R](x, interval, tz ...string)` | Round down to an interval. The first returns `Expr[time.Time]`. The second lets you choose an `Instant` result type for the server overload and settings in use. |
| `DateDiff(unit, start, end, tz ...string)` | `int64` count of unit boundaries crossed from start to end. |

Use at most one timezone where the signature accepts `tz ...string`. `ckom.Instant` includes `time.Time`, `cktype.DateTime64`, `cktype.Date`, and `cktype.Date32`. Date rounding overloads and server settings can affect the SQL result type. Use `ckom.Cast` to pin it when a downstream column requires a specific type, as the latency and metering examples do for `DateTime64`.

## Scalar and collection functions

| Function in `fn` | Use |
| --- | --- |
| `If(cond, thenVal, elseVal)`, `MultiIf[T](args...)` | Choose a branch. `If` takes two results of the same Go type. `MultiIf` takes condition/value pairs followed by a fallback. Make sure ClickHouse can find a common SQL type for the results. |
| `Coalesce[T](args...)`, `NullIf(left, right)` | Return the first non-NULL value, or return NULL when the two arguments are equal. `NullIf` has a nullable result. |
| `Length(x)`, `Empty(x)`, `NotEmpty(x)` | Measure a string in bytes or a collection in elements, or test whether its length is zero or nonzero. |
| `Lower(x)`, `Upper(x)`, `Trim(x)` | Convert ASCII letter case or trim leading and trailing ASCII whitespace. |
| `Substring(x, offset, length ...any)`, `Concat(args...)` | Slice bytes using a one-based offset and optional length, or concatenate arguments. Offset and length may be integers or expressions. |
| `ReplaceAll(x, pattern, replacement)`, `Match(x, pattern)`, `Extract(x, pattern)` | Replace literal text, test a regular expression, or extract a regex match. The pattern and replacement arguments accept strings or expressions. Strings are bound as parameters. |
| `ArrayJoin(arr)`, `ArrayMap[R](lambda, arr, more...)`, `ArrayFilter(lambda, arr, more...)` | Expand elements into rows, map elements through a lambda, or keep matching elements. Pass lambdas as `ckom.Fragment` and keep SQL lambda syntax developer-authored. |
| `ArrayDistinct(arr)`, `ArraySort(arr, lambda ...ckom.Fragment)` | Deduplicate elements or sort them ascending, with an optional lambda for the sort key. |
| `ArraySlice(arr, offset, length ...any)`, `ArrayElement(arr, index)` | Slice or select by a one-based position. Negative element indexes count from the end. Pass positions as integers or expressions. |
| `ArrayFlatten(arr)`, `ArrayConcat(first, rest...)`, `ArrayExcept(source, except)`, `ArrayRemove(arr, elem)` | Flatten nested arrays, concatenate, remove elements present in a second array, or remove every occurrence of one element. |
| `MapContains(m, key)`, `MapKeys(m)`, `MapValues(m)` | Test key presence or read the key or value array. The map expression uses ordered `cktype.MapEntry` values, and `MapContains` takes a typed key expression. |
| `JSONExtract(x, typ, path...)`, `JSONPath[T](col, path, typ ...ckom.DataType[T])`, `JSONAllPaths(col)` | Extract a typed value with keys, indices, or path expressions, project a native JSON path, or list native JSON paths as `[]string`. |
| `DynamicType(x)`, `VariantType(x)` | Read the active type name as a string. |
| `Tuple2(a, b)`, `Tuple3(a, b, c)`, `TupleElement[R](tuple, indexOrName, defaultVal...)` | Build a typed pair or triple, or read a field by name or one-based index with an optional fallback expression. |
| `CityHash64(args...)` | Hash one or more arguments to a `uint64` with ClickHouse's CityHash function. |
| `Numbers(args ...any)` | Build a table function for `FromTableFn`. [Query builder](06-query-builder.md#expand-arrays-and-read-table-functions) |
| `Call[T](name, args...)`, `ParametricCall[T](name, params, args...)` | Build an ordinary or parametric call for a function without a dedicated helper. The caller supplies the correct result type and arguments. |
