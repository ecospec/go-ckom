# Code generation with `ckgen`

Code generation in go-ckom v2 is strictly optional — hand-written `schema.Define` tables, `ckexec.Bind` row plans, and `ckexec.InsertBlock` column writers already provide full compile-time type safety with zero codegen. Use `cmd/ckgen` when you want generated select/insert row structs and atomic typed batch-inserter wrappers maintained from your schema declarations. Generated code imports only public packages and never connects to ClickHouse.

## Set up generation

Keep your table schema declaration in a file without build-tag exclusion (following `examples/codegen-typed-batch/schema.go`). [Example schema source](../../../examples/codegen-typed-batch/schema.go)

```go id="ch14-orders-schema" kind="package"
package orderschema

import (
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/schema"
)

type OrdersTable struct {
	schema.Table[OrdersTable, schema.CapMergeTree]
	ID           schema.Col[uint64]
	Quantity     schema.Col[uint32]
	Amount       schema.Col[cktype.Decimal]
	CreatedAt    schema.Col[time.Time]
	Channel      schema.Col[string]
	ChannelUpper schema.ComputedCol[string]
}

var Orders = schema.Define("ckom_example_codegen_orders", func(t *OrdersTable, d *schema.Def[schema.CapMergeTree]) {
	d.Engine(schema.MergeTree())
	t.ID = d.Col("id", schema.UInt64())
	t.Quantity = d.Col("quantity", schema.UInt32(), schema.Default(expr.Lit(schema.UInt32(), uint32(2))))
	t.Amount = d.Col("amount", schema.Decimal(18, 2))
	t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
	t.Channel = d.Col("channel", schema.LowCardinality(schema.String()))
	t.ChannelUpper = d.Materialized("channel_upper", schema.String(), expr.Upper(t.Channel))
	d.OrderBy(t.ID)
})
```

### CLI flags

| Flag | Meaning |
| --- | --- |
| `-dir` | Package directory to load (defaults to `.`). |
| `-out` | Output file path (defaults to `ckgen_gen.go` in the package directory). |
| `-tags` | Build tags passed to `go list` (for example `-tags ckgen` when consumer files carry `//go:build !ckgen`). |
| `-check` | Compare against the expected output without writing; exits nonzero if missing or out of date. |

## Use the v2 typed row and batch bindings

In `examples/codegen-typed-batch`, the generated bindings compose directly on top of v2 public Layer 3/4 primitives (`query.InsertInto`, `ckexec.Bind`, `ckexec.NewInsertBlock`, and Go 1.27 generic `block.Col[T any]`):

| Binding | Role |
| --- | --- |
| `<Table>SelectRow` | Struct with readable columns (`Col` + `ComputedCol`) tagged for `db` and `json`, compatible with `ckexec.ScanStructs` and `<Table>RowPlan`. |
| `<Table>InsertRow` | Struct with writable/ephemeral input fields; defaulted columns use 3-state `cktype.Option[T]` (`json:"...,omitzero"`) so callers explicitly distinguish omitted server defaults from explicit values or NULLs. |
| `<Table>RowPlan()` | Pre-compiled `*ckexec.RowPlan[<Table>SelectRow]` built via `ckexec.Bind` for zero-alloc `QueryMapped`, `ReadInto`, and `StreamMapped`. |
| `<Table>BatchInserter` | Wraps `*ckexec.InsertBlock` and typed `*ckexec.ColWriter[T]` handles bound via `block.Col(...)`, validating every row before mutating any column buffer. |
| `New<Table>BatchInserter(ctx, bx, cols...)` | Compiles `query.InsertInto(...).BatchSpec()`, opens a streaming `*ckexec.InsertBlock`, and binds the requested column subset. |
| `New<Table>BatchInserterFromBlock(block, spec)` | Attaches typed column writers to an existing `*ckexec.InsertBlock`. |

### Defaults and generated columns

- A Native block encodes a full vector for every selected column. To let ClickHouse apply a server-side `DEFAULT` (such as `DEFAULT 2` on `quantity`), omit that column from `cols...` when opening the batch and leave its `cktype.Option[T]` unset.
- `MATERIALIZED` and `ALIAS` (`schema.ComputedCol[T]`) appear in `<Table>SelectRow` and `<Table>RowPlan` only — never in `<Table>InsertRow` or `<Table>BatchInserter`.
- `EPHEMERAL` (`schema.EphemeralCol[T]`) appear in `<Table>InsertRow` and `<Table>BatchInserter` only — never in `<Table>SelectRow`.

The `codegen-typed-batch` example writes two Native batches over HTTP — the first omitting `quantity` to exercise `DEFAULT 2` and the second supplying `cktype.Some(uint32(4))` — then verifies both `ckexec.QueryMapped` and `ckexec.ScanStructs`. [codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

## Check generated code in CI

Commit generated bindings alongside schema declarations and verify drift in CI using `-check` with the same `-dir`, `-out`, and `-tags` flags used for generation:

```sh
go run ./cmd/ckgen -dir ./path/to/schema -out generated_schema_gen.go -tags ckgen -check
```
