# Installation

Add go-ckom to a Go module to define ClickHouse schemas, compile typed queries, and run them over HTTP or Native TCP. You can verify the installation by compiling a query before you connect to a server.

## Requirements

Use Go 1.27 or later. The ClickHouse compatibility contract covers 24.x–26.x at Native client revision `54460`. The recorded live verification used ClickHouse `26.3.76.2` at server revision `54583`. Check the server release and settings for the particular engines, types, and formats you use. [Compatibility and benchmarks](20-compatibility-and-benchmarks.md)

The root `go.mod` has zero external dependencies and the library builds with `CGO_ENABLED=0`. In a source checkout, `make check-zerodep` checks the module graph with `GOWORK=off` and builds the root module with CGO disabled. [Architecture](../../architecture.md) · [Third-party notices](../../../THIRD_PARTY_NOTICES.md)

## Add the module

Run this from the module that will import go-ckom. If you are starting in an empty directory, create a module first with `go mod init example.com/telemetry`.

```sh
go get github.com/ecospec/go-ckom
```

## Package map

The following paths are relative to `github.com/ecospec/go-ckom`.

| Package or command | Use it for |
| --- | --- |
| Root package `ckom` | Clients, schemas, typed expressions, query and insert builders, and execution |
| `cktype` | Go values for ClickHouse types such as Decimal, wide integers, UUID, and nullable values |
| `fn` | Typed SQL functions, aggregates, window functions, and table functions |
| `cksql` | SQL fragments, identifiers, and parameter binding |
| `otel` | The dependency-free query tracing plugin and its tracer interfaces |
| `sqlcompat` | The `database/sql` adapter |
| `ckadmin` | Compilers for management statements such as `ALTER TABLE`, `DELETE`, grants, and backups |
| `cmd/ckgen` | The schema and batch code generation command |

The SDK-backed adapter in `github.com/ecospec/go-ckom/contrib/otel` is a separate Go module. It owns the OpenTelemetry dependencies so applications that import the root module or its `otel` package keep a standard-library-only dependency graph. [Plugins and OpenTelemetry](15-plugins-and-otel.md)

## Verify without a server

Save this as `main.go` and run `go run .`. `ToSQL` compiles the builder and returns a statement with a typed placeholder for the search value.

```go id="ch01-verify" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom"
)

func main() {
	builder := ckom.NewTableBuilder("probes", ckom.NewMemory())
	id := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	probes := builder.Build()

	query, err := ckom.From(probes).Where(ckom.Eq(id, "alpha")).Select1(id).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(query.Statement)
}
```

Connect to ClickHouse and run your first insert and query in the [quickstart](02-quickstart.md).
