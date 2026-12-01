# Code generation with ckgen

Use `cmd/ckgen` when you want Go result structs and typed batch writers generated from your schema declarations. Generation is optional. The generated batch code uses public APIs such as `NewTypedBatch` and `BindBatchColumn`, and the generated result structs work with `RowBinder` and `ScanStructs`. Generated bindings do not import go-ckom's `internal/` packages or connect to ClickHouse.

## Set up generation

Keep declarations visible during generation. The following `schema.go` follows the pattern from `examples/codegen-typed-batch/schema.go`, using the module path in the directive so it works from a consumer package. The example in the repository uses `../../cmd/ckgen` to invoke the local generator. [Example schema source](../../../examples/codegen-typed-batch/schema.go)

```go id="ch14-orders-schema" kind="package"
package orderschema

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

//go:generate go run github.com/MunMunMiao/go-ckom/cmd/ckgen -out generated_schema_gen.go -tags ckgen

var (
	ordersBuilder = ckom.NewTableBuilder("ckom_example_codegen_orders", ckom.NewMergeTree())
	orderID       = ckom.AddColumn(ordersBuilder, ckom.Column("id", ckom.UInt64()).Key("ID").RequiredOnInsert())
	quantity      = ckom.AddColumn(ordersBuilder, ckom.Column("quantity", ckom.UInt32()).Default(2))
	amount        = ckom.AddColumn(ordersBuilder, ckom.Column("amount", ckom.Decimal(18, 2)))
	createdAt     = ckom.AddColumn(ordersBuilder, ckom.Column("created_at", ckom.DateTime64(3, "UTC")))
	channel       = ckom.AddColumn(ordersBuilder, ckom.Column("channel", ckom.LowCardinality(ckom.String())))
	channelUpper  = ckom.AddColumn(ordersBuilder, ckom.Column("channel_upper", ckom.String()).Materialized(fn.Upper(channel)))
	orders        = ordersBuilder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{orderID}})
)
```

Put `//go:build !ckgen` followed by a blank line at the top of files that refer to generated symbols, such as the example's `main.go`. Run `go generate` in the package directory. The `ckgen` build tag makes `go list` omit those consumers during discovery, and the generator skips the output file and other files it recognizes as its own generated code. A normal build sees both the generated bindings and their consumers. Keep the schema itself free of the `!ckgen` constraint so discovery can resolve it on the first run. [Example application source](../../../examples/codegen-typed-batch/main.go)

`ckgen` reads and type-checks source. Give it declarations it can resolve statically, such as the table builder and columns in the example. The generated prefix comes from the Go declaration, so `orders` produces `OrdersSelectRow` even when the physical table name starts with `ckom_example_`.

| Flag | Meaning |
| --- | --- |
| `-dir` | Package directory to load. Defaults to `.`. |
| `-out` | Output file. Defaults to `ckgen_gen.go` in the package directory. A bare filename is resolved there. A relative path with directories is resolved from the command's working directory. |
| `-tags` | Build tags passed to `go list`. Use `ckgen` for the `!ckgen` workflow. |
| `-check` | Compare with the expected output and exit nonzero if the file is missing or stale. This mode writes no file. |

## Use the generated bindings

| Generated symbol | Use |
| --- | --- |
| `<Table>SelectRow` | Readable fields with Go types from the schema. Pass the struct to `ScanStructs` or bind its fields explicitly in a `SelectRow` callback. |
| `<Table>InsertRow` | Input fields for writable and ephemeral columns. |
| `<Table>BatchInserter` | Typed row appends over public `TypedBatch` and `BatchColumn[T]` handles. |
| `New<Table>BatchInserter(ctx, runner, table, cols...)` | Create a batch and bind the requested write projection. |
| `New<Table>BatchInserterFromBatch(batch)` | Bind an existing `*ckom.TypedBatch` with a compatible table and projection. |

`Append(row)` takes a checkpoint, appends the selected fields, and calls `CommitRow`. If an append or commit fails, it rolls back to the checkpoint. `AppendRows(rows)` restores the buffered state from before the group if any row fails. The inserter forwards `Flush`, `Send`, `Abort`, and `Rows`. For direct checkpoint operations, `Batch()` exposes the underlying `*TypedBatch` with `Checkpoint`, `CommitRow`, and `Rollback`. Coordinate direct batch operations with calls to the inserter if you share it across goroutines. [Inserts and batches](09-inserts-and-batches.md) · [Scanning and streaming](10-scanning-and-streaming.md)

### Defaults and generated columns

- A writable column declared with `Default` or `DefaultExpr` uses an insert field of type `cktype.Option[T]`, or keeps its existing option type when already nullable. Its JSON tag includes `,omitzero` so an unset value can be omitted from JSON.
- A Native block needs a value or allowed NULL for every selected column. To use a server default, exclude the column from the whole batch projection and leave its option unset. If it is selected, pass `cktype.Some(value)` or an explicit NULL for a nullable column. Appending an unset value to a selected column fails.
- `RequiredOnInsert()` keeps the column mandatory in the batch projection, even when the column also declares a default.
- `MATERIALIZED` and `ALIAS` columns appear in the select struct only. `EPHEMERAL` columns appear in the insert struct only and bind through `BindBatchEphemeralColumn`.

The example sends two separate Native-format inserts over HTTP. The first projection omits `quantity` so ClickHouse uses its default of `2`. The second includes `quantity` and supplies `cktype.Some(uint32(4))`. Both read paths check the Decimal and millisecond timestamp fields and the server-generated uppercase channel. [codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

## Check generated code in CI

Commit generated bindings with the schema declarations. Run the generator with `-check` using the same output path and tags as the generation directive. For the repository example, run these commands from the repository root.

```sh
go generate ./examples/codegen-typed-batch
go run ./cmd/ckgen -dir ./examples/codegen-typed-batch -out generated_schema_gen.go -tags ckgen -check
```

Run the second command in CI to detect drift. After editing the schema, run the first command locally and review the generated diff before committing.
