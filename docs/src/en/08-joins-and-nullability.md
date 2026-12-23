# Joins and nullability

Join tables, aliased self-joins, subqueries, and CTEs with typed predicates. Outer joins (`LeftJoin`, `RightJoin`, `FullJoin`, `AsofLeftJoin`) enforce `join_use_nulls = 1` by default and audit projections across the entire AST so unmatched nullable columns cannot silently decode into non-nullable Go types.

## Choose a join

| Method on `Query[C]` | Semantics |
| --- | --- |
| `InnerJoin(rel, on, opts...)` | Matching rows from both sides. |
| `LeftJoin(rel, on, opts...)` | All left rows, with optional right matches. |
| `RightJoin(rel, on, opts...)` | All right rows, with optional left matches. |
| `FullJoin(rel, on, opts...)` | All rows from both sides. |
| `CrossJoin(rel, opts...)` | Cartesian product (no `ON` predicate). |
| `AsofJoin(rel, on, opts...)` | Inner closest-match join (equality keys + one inequality). |
| `AsofLeftJoin(rel, on, opts...)` | Outer closest-match join retaining unmatched left rows. |
| `LeftSemiJoin(rel, on, opts...)` / `LeftAntiJoin(rel, on, opts...)` | Semi-join and anti-join (illegal `INNER SEMI`/`ANTI` is disallowed by construction). |
| `PasteJoin(rel)` | ClickHouse positional `PASTE JOIN`. |

Customize joins with `query.JoinOption`: `query.All()`, `query.Any()`, `query.Semi()`, `query.Anti()`, `query.Global()`, `query.Local()`, and `query.Using(cols...)`. Per-source `FINAL` or `SAMPLE` modifiers can be attached directly to joined tables with `schema.Final(tbl)` and `schema.Sample(tbl, ratio)`. When combining `ArrayJoin`/`LeftArrayJoin` with `JOIN`, the compiler always emits `ARRAY JOIN` before `JOIN` in ClickHouse-valid order.

## Outer-join nullability audit and 1-call barriers

On `LeftJoin`, `RightJoin`, `FullJoin`, and `AsofLeftJoin`, the compiler forces `join_use_nulls = 1` by default (stored in `CompiledPlan.ForcedSettings` and inlined automatically when targeting `database/sql` via `SettingsInlineForced`). It then walks the AST of projected expressions and fails `ToSQL()` if a column from a nullable side is projected raw without handling NULL:

| Handling strategy | API | Go result type |
| --- | --- | --- |
| Preserve SQL NULL (2-state) | `expr.Nullable(rightTbl.Col)` | `cktype.Nullable[T]` (`Valid bool`, `Val T`) |
| 1-call non-null fallback barrier | `expr.IfNull(rightTbl.Col, fallback)` or `expr.IfNullExpr(col, fbExpr)` | Concrete `T` (eliminates nested null-lifting boilerplate) |
| Multi-branch fallback barrier | `expr.Coalesce(first, more...)` | Concrete `T` |
| Row-match presence predicate | `rightTbl.KeyCol.IsNotNull()` / `.IsNull()` | `bool` (recognized as a null barrier) |
| Explicit ClickHouse default-value mode | `q.JoinUseDefaults()` | Sets `join_use_nulls = 0` explicitly so unmatched rows return ClickHouse type defaults without barriers |

```go id="ch08-left-join-barrier" kind="package"
package joins

import (
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ID schema.Col[uint64]
}

type missionsTable struct {
	schema.Table[missionsTable, schema.CapPlain]
	ProbeID schema.Col[uint64]
	Name    schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	d.Engine(schema.Memory())
})

var missions = schema.Define("missions", func(t *missionsTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.UInt64())
	t.Name = d.Col("name", schema.String())
	d.Engine(schema.Memory())
})

func MissionQuery() (query.CompiledPlan, error) {
	return query.From(probes).
		LeftJoin(missions, probes.ID.EqExpr(missions.ProbeID)).
		Select(
			probes.ID,
			expr.Nullable(missions.Name).As("mission_name"),
			expr.Upper(expr.IfNull(missions.Name, "UNASSIGNED")).As("mission_label"),
			missions.ProbeID.IsNotNull().As("matched"),
		).
		ToSQL()
}
```

Use `matched` (`missions.ProbeID.IsNotNull()`) to distinguish an absent mission row from a matched mission row whose name is empty. [Scanning and streaming](10-scanning-and-streaming.md)

<!-- docgen:example name="left-join" -->

## Zero-reflection self-joins and aliases

Call `t.As("alias")` on any `schema.Table[Self, C]` struct to create an aliased copy with every column field automatically rebound to `"alias"` and a distinct `SourceID` — zero reflection and zero manual column rebinding:

```text
parent, child := Spans.As("parent"), Spans.As("child")
query.From(parent).
    LeftJoin(child, child.ParentID.EqExpr(parent.SpanID)).
    Select(parent.SpanID.As("parent_id"), expr.Nullable(child.SpanID).As("child_id"))
```

For CTEs and subqueries, derive bound column handles with Go 1.27 generic methods `cte.Col[T any](col)`, `cte.ColByName[T any](name, typ)`, or `sub.Col[T any](col)`. [Query builder](06-query-builder.md)

## Match the closest row with `ASOF`

Combine equality keys first in `.And(...)` and a single closest-match inequality last (e.g. `Trades.Symbol.EqExpr(Quotes.Symbol).And(Trades.TradeTs.GteExpr(Quotes.QuoteTs))`). `AsofLeftJoin` preserves unmatched trades under `join_use_nulls = 1`, where `expr.Nullable(Quotes.Price)` returns `cktype.Nullable[cktype.Decimal]`.

<!-- docgen:example name="asof-price" -->
