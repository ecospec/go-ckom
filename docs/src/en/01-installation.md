# Installation

Add go-ckom v2 to a Go 1.27+ module to define ClickHouse schemas, compile parameterized SQL plans with zero transport dependencies, and execute them through Native TCP, HTTP(S), `database/sql`, or external ClickHouse drivers. You can verify the installation offline by compiling a query without connecting to ClickHouse.

## Requirements

Use Go 1.27 or later. go-ckom v2 relies on Go 1.27 concrete generic methods (`Query[C].Pipe[A any]`, `Expr[T].Cast[U any]`, `(*Def[C]).Col[T any]`, `(*InsertBlock).Col[T any]`, `(*Binder[R]).Bind[T any]`) and `iter.Seq2`. The ClickHouse compatibility contract covers ClickHouse 24.x–26.x at Native TCP client revision `54460`. Check the server release and settings for individual engines, types, transactions, and serialization modes. [Compatibility and benchmarks](20-compatibility-and-benchmarks.md)

The root `go.mod` has zero external dependencies (`go 1.27`, zero `require` directives) and builds with `CGO_ENABLED=0`. In a checkout, run `make check-zerodep` and `make check-dag` to verify both constraints. [Architecture](../../architecture.md) · [Third-party notices](../../../THIRD_PARTY_NOTICES.md)

## Add the module

Run this inside the module that imports go-ckom (or create one first with `go mod init example.com/telemetry`):

```sh
go get github.com/ecospec/go-ckom
```

## Package map

All packages below live under `github.com/ecospec/go-ckom` in a strict 4-layer unidirectional DAG:

| Layer | Package or command | Responsibility |
| --- | --- | --- |
| Root Anchor | `.` (`ckom`) | Zero-import root anchor exporting `Version` |
| Layer 1 | `cktype` | Exact ClickHouse Go value types (`Decimal`, `Int128/256`, `UInt128/256`, `Date`/`Date32`, `Ticks64`, `UUID`, 2-state `Nullable[T]`, 3-state `Optional[T]`, `JSONDoc`, `Variant`, `Dynamic`, `QBit[T]`, `AggState[T]`) |
| Layer 2a | `expr` | Immutable `Expr[T]`, `Bool`, `Agg[T]`, `Window[T]`, kind-constrained functions, composable aggregates, `JSONPath`, keyset pagination, lazy filters |
| Layer 2b | `schema` | Pointer-promoted `Define`/`DefineIn`/`DefineTemporary`, 3-tier open `Engine[C]`, column roles (`Col`, `ComputedCol`, `EphemeralCol`), ClickHouse type descriptors, DDL compilers |
| Layer 3a | `query` | Immutable `Query[C]`, `Pipe[A any]`/`PipeWhen`/`Apply`, CTEs, `InsertInto`/`BatchSpec`, driver-agnostic `CompiledPlan` |
| Layer 3b | `cksql` | Compile-time constant `SQL` and compiler-sealed `Embed(embed.FS, ...)` templates producing `query.CompiledPlan` |
| Layer 3c | `ckadmin` | Pure-compile `LightweightDelete`, `AlterDelete`, `AlterUpdate`, `Optimize`, `DropPartition`, `ReplacePartition`, `KillQuery`, and explicit transaction statements |
| Layer 4 | `ckexec` | Open `Executor`/`BatchExecutor`/`SessionExecutor`, 5-tier read stack, `InsertBlock`, `InsertStructs`, pinned `Session` + `RunInTx`, `QueryPlugin`, `NewSlogPlugin` |
| Layer 4 | `ckexec/native`, `ckexec/ckhttp`, `ckexec/stdsql`, `ckexec/ckotel` | Built-in zero-dependency Native TCP and HTTP(S) drivers, sole `database/sql` adapter, zero-dependency W3C/OTel telemetry contracts |
| Tooling | `cmd/ckgen` | Optional schema row and typed `InsertBlock` code generator |

Third-party adapters live in independent Go modules under `contrib/` so root-module consumers never pull external dependencies:

- `github.com/ecospec/go-ckom/contrib/otel`: OpenTelemetry Go SDK tracing and metrics plugins. [Plugins and OpenTelemetry](15-plugins-and-otel.md)
- `github.com/ecospec/go-ckom/contrib/clickhousev2`: Adapter for `clickhouse-go/v2` `driver.Conn` and `BuildWireCall`. [stdsql and external drivers](17-stdsql-and-external-drivers.md)
- `github.com/ecospec/go-ckom/contrib/chgo`: Adapter for `ch-go` `*ch.Client` / `*chpool.Pool` and `BuildProtoQuery`. [stdsql and external drivers](17-stdsql-and-external-drivers.md)

## Verify without a server

Save this as `main.go` and run `go run .`. Layers 1–3 compile the query offline with zero transport imports and emit a parameterized ClickHouse SQL statement with `{ckp_1:String}`.

```go id="ch01-verify" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ProbeID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	d.Engine(schema.Memory())
})

func main() {
	plan, err := query.From(probes).
		Select(probes.ProbeID).
		Where(probes.ProbeID.Eq("alpha")).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

Connect to ClickHouse and run your first insert and query in the [quickstart](02-quickstart.md).
