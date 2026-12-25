# Types, ClickHouse Dialect, cksql, ckadmin & Observability

## ClickHouse 26.3 Types & Dialect

- **Exact numerics & temporals**:
  - `cktype.Decimal` (pointer-free `[4]uint64` representation), `Int128/256`, `UInt128/256`, `BFloat16`, `UUID`, `Nullable[T]` (`cktype.Some(v)` / `cktype.Null[T]()`).
  - `schema.DateTime64(precision, tz...)` binds `schema.Col[time.Time]`; `schema.Ticks64(precision, tz...)` binds `schema.Col[cktype.Ticks64]` when preserving the declared sub-second precision metadata and 64-bit tick integer directly.
- **Semi-structured, composites & vectors**:
  - `cktype.JSONDoc`, `cktype.Variant`, and `cktype.Dynamic` support direct `ScanStructs`, `InsertStructs`, `InsertBlock`, and `InsertInto(...).Row(...)` parameters (`clickhousev2` and `stdsql` support all three; `chgo` supports `JSONDoc`). Extract typed paths or members in SQL via `expr.JSONPath[T]` (automatically respects static `JSON(path Type)` hints) and `expr.ExtractType[T]`.
  - `schema.SimpleAggregateFunction`, `schema.AggregateFunction`, `schema.Tuple`, and `schema.NamedTuple` model ClickHouse aggregate and tuple columns directly (tuples scan into `[]any`, `map[string]any`, or matching Go structs).
  - Vector similarity: use `expr.CosineDistance(col, refVec)` on `Array(Float32/64)` columns and `expr.CosineDistanceQBit(col, refVec, precision)` (`cosineDistanceTransposed`, ClickHouse 26.1+) on `QBit[E]` columns.
- **ClickHouse SQL, Optional Filters, Analytics & CTEs**:
  - `FINAL` (restricted to `CapFinalizable`), `SAMPLE`, `PREWHERE`, `DISTINCT ON`, `ARRAY JOIN` / `LEFT ARRAY JOIN` (`query.Unnest`), `ASOF`/`ANTI`/`ANY`/`SEMI`/`GLOBAL` joins + `CrossJoin`, `GROUP BY ALL` / `WITH ROLLUP` / `WITH CUBE` / `WITH TOTALS`, `ORDER BY ALL` / `WITH FILL` + `Interpolate`, `LIMIT BY`, `WINDOW` (`ROWS`/`RANGE BETWEEN`), `QUALIFY`, `UNION`/`INTERSECT`/`EXCEPT`, `expr.StarExcept`, `expr.AggParam`, `expr.Case`, `Between`, `Exists`, `ScalarSubquery`, `IN`/`NOT IN`/`GLOBAL IN` subqueries, and typed `query.ExternalCol` + `query.NewExternalTable`.
  - `query.CTE`, `query.ScalarCTE`, and `query.RecursiveCTE` (`WITH RECURSIVE`) are automatically topologically hoisted and deduplicated into the outer `WITH` clause whenever referenced in `FromCTE`, `Join`, or subqueries.
  - `expr.When(cond, pred)` and `expr.Opt(ptr, fn)` omit disabled filters in `Query.Where`, while taint-marking (`pred.IsTainted()`) blocks accidental full-table `ckadmin.LightweightDelete`/`ckadmin.Update` mutations when every optional filter is omitted.
  - `d.Ephemeral` + `d.EphemeralRef` wire ingest-time `EPHEMERAL` columns into `MATERIALIZED` or `ALIAS` expressions; `d.Index`, `d.Projection`, `d.TTL`, and `schema.ColTTL` declare skipping indexes, projections, and TTL rules directly in `schema.Define`.

## Safe Raw SQL (`cksql`), DDL/Admin (`ckadmin`), Error Inspection & Plugins

- `cksql.SQL` enforces a compile-time string literal template and binds typed expressions, identifiers (`cksql.Ident`), tables, and parameters (`cksql.Param`). Use `cksql.Embed` for embedded `.sql` files.
- `ckadmin` compiles `CreateTable`, `DropTable`, `CreateMaterializedView`, `CreateView`, `DropView`, `AddColumn`, `DropColumn`, `AddIndex`, `MaterializeIndex`, `ModifyTTL`, `DropPartition`, `DetachPartition`, `AttachPartition`, `LightweightDelete`, `Update`, `Optimize`, `KillQuery`, and transaction statements.
- `ckexec.AsClickHouseError(err)` extracts `*ckexec.Error` with `ce.Kind`, `ce.ClickHouseCode`, `ce.ErrorName()` (resolved via `errcodes` even when drivers report generic `DB::Exception`), and `ce.Exception.Message` (`ce.Error()` itself omits raw server messages to uphold `SEC-005`).
- `ckexec.NewSlogPlugin` and the standalone `github.com/ecospec/go-ckom/contrib/otel` submodule (`ckotel.NewTracingPlugin(ckotel.WithIncludeErrorDiagnostics(true))`, `ckotel.NewMetricsPlugin()`) implement `ckexec.QueryPlugin` with W3C `traceparent` propagation and credential redaction.

```go
package guide

import (
	"log/slog"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type spanTable struct {
	schema.Table[spanTable, schema.CapMergeTree]
	ID      schema.Col[uint64]
	TsNs    schema.Col[cktype.Ticks64]
	Payload schema.Col[cktype.JSONDoc]
	Embed   schema.Col[cktype.QBit[cktype.BFloat16]]
}

func DemoDialectAndAdmin() (query.CompiledPlan, query.CompiledPlan, ckexec.QueryPlugin, error) {
	spans := schema.Define("spans", func(t *spanTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.UInt64())
		t.TsNs = d.Col("ts_ns", schema.Ticks64(9, "UTC"))
		t.Payload = d.Col("payload", schema.JSON())
		t.Embed = d.Col("embed", schema.QBit(schema.BFloat16(), 3))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
	avgLat := expr.AvgOpt(expr.JSONPath[int64](spans.Payload, schema.Int64(), "http", "latency_ms")).As("avg_lat")
	dist := expr.CosineDistanceQBit(spans.Embed, []float32{1, 0, -1}, 16).As("dist")
	qPlan, err := cksql.SQL("SELECT ?, ?, ? FROM ? WHERE ? > ?", expr.ToYYYYMM(spans.TsNs), avgLat, dist, spans, spans.ID, uint64(0)).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, nil, err
	}
	ddlPlan, err := ckadmin.AddColumn(spans, "env", schema.LowCardinality(schema.String()), schema.Default(expr.Lit(schema.String(), "prod"))).ToSQL()
	return qPlan, ddlPlan, ckexec.NewSlogPlugin(slog.Default()), err
}
```
