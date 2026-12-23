# Raw SQL with `cksql`

Layer 3b (`cksql`) is the compile-time safe escape hatch for ClickHouse SQL statements and expressions that fall outside `query` or `expr`. Every template must be either a Go string constant (`cksql.SQL`) or a static file in a compiler-sealed `embed.FS` (`cksql.Embed`). `cksql` uses typed AST interfaces with **zero `reflect`**, preserving `schema.Final(tbl)` and `schema.Sample(tbl, ...)` verbatim and compiling directly to `query.CompiledPlan`.

## Compile-time constant templates (`cksql.SQL`)

`cksql.SQL(tmpl constantSQL, args ...any) cksql.Fragment` takes an unexported string constant type (`constantSQL`). Passing a runtime `var s string` or `fmt.Sprintf(...)` result fails to compile.

- Each `?` in SQL code consumes one argument; use `??` for a literal question mark.
- Question marks inside quotes, backticks, comments, and `$tag$...$tag$` heredocs are left untouched.
- Table sources (`schema.Table`, `schema.Final(tbl)`, `schema.Sample(tbl, ratio)`), subqueries, CTEs, and `expr.AnyExpr` values render directly through AST interfaces.
- Plain Go values bind as typed `{ckp_N:Type}` parameters with pre-formatted `HTTPText` and `NativeText`.

## Compiler-sealed `.sql` files (`cksql.Embed`)

Keep large or reviewable SQL templates in `.sql` files loaded via `//go:embed`:

```text
func Embed(fsys embed.FS, path constantPath, args ...any) Fragment
```

Because `Embed` requires the concrete `embed.FS` type and a compile-time constant `path`, arbitrary `fs.FS` implementations (`os.DirFS`, `fstest.MapFS`) and runtime path strings are rejected at compile time. Security teams can audit every raw SQL boundary across a repository with a single search for `github.com/ecospec/go-ckom/cksql`.

## Interpolation, lifting, and keyword helpers

| Helper in `cksql` | Purpose |
| --- | --- |
| `cksql.SQL(tmpl, args...)` | Build a verified `Fragment` from a compile-time constant SQL template. |
| `cksql.Embed(embedFS, path, args...)` | Build a verified `Fragment` from a static `//go:embed` file path. |
| `cksql.Join(parts, sep)` | Concatenate `[]Fragment` using a compile-time constant separator (e.g. `", "`, `" AND "`). |
| `cksql.Ident(name)` | Validate and backtick-quote an inline SQL identifier. |
| `cksql.IdentParam(name)` | Bind `name` as a ClickHouse `{ckp_N:Identifier}` parameter (unquoted HTTP param text; FieldDump-quoted Native TCP text). |
| `cksql.Param[T](typ, val)` | Bind `val` with an explicit `cktype.Type[T]` descriptor (from `schema`). |
| `cksql.RawParam(typ, val)` | Bind an untyped `val` with an explicit `cktype.AnyType` descriptor. |
| `cksql.Keyword(kw)` / `IsKeyword(s)` / `AllKeywords()` | Validate and embed a canonical ClickHouse keyword from the `system.keywords` catalog. |
| `cksql.Expr[T](frag, typ)` | Lift a `Fragment` into a typed `expr.Expr[T]` usable inside `query.Select`, `Where`, `GroupBy`, etc. |
| `cksql.Bool(frag)` | Lift a `Fragment` into a typed `expr.Bool` predicate. |
| `cksql.WindowExpr[T](frag, typ)` | Lift a `Fragment` into a typed `expr.Window[T]`. |

## Statement boundary check and execution

`frag.ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error)` verifies that the rendered SQL is a single non-empty statement (scanning quotes, backticks, comments, and matching heredocs while rejecting multiple statements or unterminated tokens) and collects all bound parameters under the shared `{ckp_N:Type}` namespace.

Pass the resulting `query.CompiledPlan` to any Layer 4 executor helper:

- `ckexec.ScalarPlan[T](ctx, drv, plan, opts...)`
- `ckexec.ScanPlanStructs[R](ctx, drv, plan, opts...)`
- `ckexec.QueryPlanMapped(ctx, drv, plan, rowPlan, opts...)` / `ReadPlanInto` / `StreamPlanMapped`
- `ckexec.ReadPlanBlocks(ctx, drv, plan, fn, opts...)` / `QueryPlanDynamic`
- `ckexec.Run(ctx, drv, plan, opts...)`

```go id="ch13-cksql-embed" kind="package"
package rawsql

import (
	"context"
	"embed"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapFinalizable]
	ProbeID schema.Col[string]
	Status  schema.Col[int16]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Status = d.Col("status", schema.Int16())
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.ProbeID)
})

func CountActive(ctx context.Context, drv ckexec.Executor, status int16) (uint64, error) {
	plan, err := cksql.SQL(
		"SELECT count() FROM ? WHERE ? = ?",
		schema.Final(probes), cksql.Ident("status"), cksql.Param(schema.Int16(), status),
	).ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return 0, err
	}
	return ckexec.ScalarPlan[uint64](ctx, drv, plan)
}

// CompileFromEmbed loads a static //go:embed file and preserves schema.Final(probes).
func CompileFromEmbed(sqlFS embed.FS, colName string, status int16) (query.CompiledPlan, error) {
	return cksql.Embed(
		sqlFS, "queries/active_probes.sql",
		cksql.IdentParam(colName), schema.Final(probes), cksql.Param(schema.Int16(), status),
	).ToSQL()
}
```
