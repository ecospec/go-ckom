# Types, ClickHouse Dialect, cksql, ckadmin & Observability

## ClickHouse 26.3 Types & Dialect

- Exact numerics & temporals: `cktype.Decimal` (pointer-free `[4]uint64` representation), `Int128/256`, `UInt128/256`, `BFloat16`, `Date`, `Date32`, `DateTime64`, `Ticks64`, `UUID`, `Nullable[T]`, `Optional[T]`.
- Semi-structured & vectors: `cktype.JSONDoc` with `expr.JSONPath[T]`, `Variant`, `Dynamic`, `QBit[E]`.
- ClickHouse SQL: `FINAL` (restricted to `CapFinalizable`), `SAMPLE`, `PREWHERE`, `IN`/`NOT IN` subqueries (including tuple arity checks & external-table propagation), `IfNullOpt`/`CoalesceOpt`, `HasAny`/`ArrayAt`/`Lambda1..3`/`ArrayExists`, `WITH TOTALS`, `WINDOW` (`ROWS`), `QUALIFY`.

## Safe Raw SQL (`cksql`), Admin (`ckadmin`), and Plugins

- `cksql.SQL` requires a compile-time string constant (`SQLText`) and binds typed expressions, identifiers (`cksql.Ident`), tables, and parameters (`cksql.Param`). Use `cksql.Embed` for embedded `.sql` templates.
- `ckadmin` compiles `LightweightDelete`, `Optimize`, `KillQuery`, and transaction statements.
- `ckexec.NewSlogPlugin` and `contrib/otel` implement `ckexec.QueryPlugin` with W3C `traceparent` propagation and diagnostic redaction.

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
	Payload schema.Col[cktype.JSONDoc]
}

func DemoDialectAndAdmin() (query.CompiledPlan, query.CompiledPlan, ckexec.QueryPlugin, error) {
	spans := schema.Define("spans", func(t *spanTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.UInt64())
		t.Payload = d.Col("payload", schema.JSON())
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
	status := expr.JSONPath[int64](spans.Payload, schema.Int64(), "http", "status")
	qPlan, err := cksql.SQL("SELECT ?, ? FROM ? WHERE ? > ?", spans.ID, status, spans, spans.ID, uint64(0)).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, nil, err
	}
	delPlan, err := ckadmin.LightweightDelete(spans, spans.ID.Eq(1)).ToSQL()
	return qPlan, delPlan, ckexec.NewSlogPlugin(slog.Default()), err
}
```
