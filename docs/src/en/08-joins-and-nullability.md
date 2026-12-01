# Joins and nullability

Join tables, subqueries, and CTEs with typed predicates. For outer joins, choose a nullable Go destination for scalar values on the side that can be absent. Add a match marker when you need to distinguish an absent row from a matched row whose value is NULL or empty.

## Choose a join

| Method | Scoped variant | Rows returned |
| --- | --- | --- |
| `InnerJoin(rel, on, opts...)` | `InnerJoinScoped` | Matching rows from both sides. |
| `LeftJoin(rel, on, opts...)` | `LeftJoinScoped` | Every left row, with an optional right match. |
| `RightJoin(rel, on, opts...)` | `RightJoinScoped` | Every right row, with an optional left match. |
| `FullJoin(rel, on, opts...)` | `FullJoinScoped` | Every row from both sides, including unmatched rows. |
| `CrossJoin(rel, opts...)` | `CrossJoinScoped` | The Cartesian product. There is no `ON` argument. |
| `AsofJoin(rel, on, opts...)` | `AsofJoinScoped` | Left rows with a closest right match. |
| `AsofLeftJoin(rel, on, opts...)` | `AsofLeftJoinScoped` | Every left row, with an optional closest right match. |

Each method also has a package-level helper that takes the query first. Each `Scoped` variant takes the same arguments as the corresponding join and returns `(Query[E], JoinScope)`. The returned scope refers to the newly joined relation. Use `Scope(rel)` to refer to an existing relation, such as the `FROM` side of a right join.

| `JoinOption` | Effect |
| --- | --- |
| `All()` | Keep all matches. A left row with three right matches produces three rows. |
| `Any()` | Use ClickHouse's `ANY` strictness to suppress match multiplication. Use ASOF or preselect a specific row if the choice must follow an ordering rule. |
| `Global()` | Emit `GLOBAL JOIN` so ClickHouse can build the joined input on the initiating server and send it to the participating servers. |
| `WithMatchMarker(name)` | Wrap the joined input with a `toUInt8(1)` projection under `name`. Choose a valid identifier distinct from the input's columns. |

Omitting strictness leaves the choice to ClickHouse for ordinary joins. The compiler rejects conflicting strictness options, `ANY` on a full join, and explicit `ALL` or `ANY` on cross and ASOF joins. [ClickHouse JOIN reference](https://clickhouse.com/docs/reference/statements/select/join)

## Preserve missing values

The builder forces `join_use_nulls = 1` for left, right, full, and ASOF left joins. This applies even when you only select from the preserved side. The requirement travels with the query into subqueries, CTEs, and expression subqueries. A conflicting `join_use_nulls = 0` in query, compiler, or runtime settings fails validation before execution, including conflicts in nested queries. For ClickHouse's type-default behavior, use [raw SQL](13-raw-sql-cksql.md) and set `join_use_nulls = 0` there.

For a left or ASOF left join, lift scalar projections from the right. For a right join, lift projections from the preceding left input. For a full join, lift projections from both. The compiler checks direct column projections, including aliased columns. For computed projections, choose a result type that reflects how the function handles NULL inputs.

| Helper | Use |
| --- | --- |
| `JoinedNullable(scope, x)` | Lift `Expr[T]` to `NullableExpr[T]`, read as `cktype.Option[T]`. The expression must refer to the scoped source. |
| `JoinedNullablePass(scope, x)` | Keep an existing `NullableExpr[T]` while checking its source. |
| `JoinedPtr(scope, x)` | Lift a scalar to `Expr[*T]`. SQL NULL scans as a nil pointer. |
| `LiftNullable(x)` | Lift a scalar outside a join scope, for example to give branches of an expression compatible Go types. |
| `PassNullable(x)` | Keep an existing `NullableExpr[T]` as-is. |
| `NullLiteral[T]()` | Represent SQL `NULL` as a `NullableExpr[T]` with `Nullable(Nothing)` SQL metadata. |

Go distinguishes `Expr[T]` from `Expr[cktype.Option[T]]`. The pass-through helpers retain a single `Option[T]` layer, so an already-nullable value avoids the `Option[Option[T]]` that a second lift would produce. `JoinedNullable` checks relation identity. `LiftNullable` works on an expression alone. Both describe the nullable result for binding and preserve the underlying SQL expression.

On the scope returned by a join with `WithMatchMarker`, `MatchMarker()` returns `NullableExpr[uint8]`. The value is `1` for a matched row and NULL when the marked input is absent. `IsMatched()` tests the marker with `IS NOT NULL`, and can be used as a predicate or selected as a Boolean. Use the returned scope for marker access. `Scope(rel)` carries relation identity only.

```go id="ch08-left-join-scope" kind="package"
package joins

import "github.com/MunMunMiao/go-ckom"

func missionQuery() (ckom.CompiledQuery, error) {
	probes := ckom.NewTableBuilder("probes", ckom.NewMemory())
	probeID := ckom.AddColumn(probes, ckom.Column("id", ckom.UInt64()))
	missions := ckom.NewTableBuilder("missions", ckom.NewMemory())
	missionProbeID := ckom.AddColumn(missions, ckom.Column("probe_id", ckom.UInt64()))
	missionName := ckom.AddColumn(missions, ckom.Column("name", ckom.Nullable(ckom.String())))

	q, mission := ckom.From(probes.Build()).LeftJoinScoped(missions.Build(),
		ckom.EqExpr(probeID, missionProbeID), ckom.WithMatchMarker("mission_present"))
	return q.Select3(probeID, ckom.JoinedNullablePass(mission, missionName),
		ckom.As(mission.IsMatched(), "matched")).ToSQL()
}
```

Use `matched` to distinguish a missing mission row from a mission row with a NULL name. An empty string is still a present `cktype.Option[string]` value. [Scanning and streaming](10-scanning-and-streaming.md)

<!-- docgen:example name="left-join" -->

## Identify each relation occurrence

Use `Alias(table, name)` or `table.As(name)` to create an `AliasedTable[E]` with its own source identity. In a self-join, give each occurrence a different alias and use `ColFrom(alias, column)` to bind the original column to that occurrence. Use those rebound columns in `ON`, projections, and scoped nullable helpers.

For a subquery or CTE, use `DerivedCol(rel, expr)` to look up the original expression's projected alias or column key. Use `DerivedColByName(rel, name, typ)` when you have the output name directly and need to provide fallback type metadata. When the builder knows the inner projection list it checks the name and uses the available projection metadata. In the compiled query, `Metadata.Joins` is a slice of `JoinInfo` values with fields `SourceID`, `SourceAlias`, and `MatchMarker`. [Query builder](06-query-builder.md)

## Match the closest row with ASOF

To price a trade with the latest quote at or before execution, put symbol equality first in `And(...)` and `GteExpr(tradeTime, quoteTime)` last. The resulting predicate is `trades.symbol = quotes.symbol AND trades.trade_time >= quotes.quote_time`. Use `GtExpr` for strictly earlier quotes. `LteExpr` and `LtExpr` choose the earliest quote at or after the trade and strictly after it, respectively. Supply exactly one closest-match inequality between left and right columns. ClickHouse validates the predicate and supported key types and join algorithms. The builder emits the `ON` form. [ClickHouse ASOF syntax](https://clickhouse.com/docs/reference/statements/select/join#asof-join-usage)

`AsofLeftJoin` retains trades with no qualifying quote. In outer joins with `join_use_nulls = 1`, a liftable unmatched scalar such as a Decimal price comes back as NULL. An unmatched `Array(T)` comes back as `[]` because ClickHouse cannot wrap an array in `Nullable`. Project the array directly and select `IsMatched()` if both an absent row and a matched row with an empty array matter.

<!-- docgen:example name="asof-price" -->
