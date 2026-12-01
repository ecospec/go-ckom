# go-ckom

[简体中文](README.zh-CN.md)

go-ckom is a typed ClickHouse query and schema library for Go. Define tables in Go, build parameterized SQL, and read or write ClickHouse data over Native TCP or HTTP(S).

- Define columns, keys, views, and table engines such as MergeTree and Memory with the schema DSL.
- Build typed queries with joins, CTEs, and aggregates from `fn`. Use `cksql` for ClickHouse-specific SQL fragments with checked identifiers and bound values.
- Stream results and write columnar batches over Native TCP or HTTP in Native format. HTTP also supports row-oriented formats such as `JSONEachRow`.
- Use `RunInSession` to create, query, and clean up temporary tables in one session.
- Instrument queries with lifecycle plugins, `slog`, and the dependency-free `otel` tracer interface. The optional `contrib/otel` module supplies the OpenTelemetry bridge.
- Use `sqlcompat` for `database/sql` tooling and non-transactional migrations. Use `cmd/ckgen` to generate optional row types and typed batch helpers from Go schema declarations.

## Installation

```sh
go get github.com/MunMunMiao/go-ckom
```

Use Go 1.27 or later. The ClickHouse compatibility contract covers 24.x–26.x with Native client revision `54460`. Live verification used ClickHouse `26.3.76.2` (server revision `54583`, Docker image `clickhouse/clickhouse-server:26.3`). Engine, type, and serialization features depend on the server release and settings.

The root module has zero external dependencies. Its `go.mod` declares `go 1.27` and has zero `require` directives. `make check-zerodep` checks the module graph and builds the root module with `GOWORK=off` and `CGO_ENABLED=0`. The OpenTelemetry SDK v1.47.0 dependency lives in the separate `github.com/MunMunMiao/go-ckom/contrib/otel` module. [Architecture and module boundaries](docs/architecture.md#1-zero-external-dependency-philosophy-and-package-dag)

## Quickstart

Save this as `main.go` in a Go module and run `go run .`. It connects to `http://127.0.0.1:8123` by default. Set `CKOM_DSN` to use another endpoint or credentials. The ClickHouse user needs permission to create temporary tables.

```go id="readme-quickstart" kind="program"
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := ckom.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	builder := ckom.NewTableBuilder("probes", ckom.NewMemory())
	probeID := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(builder, ckom.Column("signal", ckom.Decimal(20, 5)))
	recordedAt := ckom.AddColumn(builder, ckom.Column("recorded_at", ckom.DateTime64(3, "UTC")))
	probes := builder.Build(ckom.TableOptions{Temporary: true})
	start := cktype.MustParseDateTime64("2026-01-01T00:00:00.000Z", 3)

	total := ckom.As(fn.SumDecimal(signal), "total")
	query := ckom.From(probes).Where(ckom.Gte(recordedAt, start)).
		GroupBy(probeID).OrderBy(ckom.Desc(total), ckom.Asc(probeID)).Limit(10).
		Select2(probeID, total)
	compiled, err := query.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(compiled.Statement)

	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]ckom.Row2[string, cktype.Decimal], error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}
		insert := ckom.Insert(probes).
			Values(ckom.Value(probeID, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("1.10001")), ckom.Value(recordedAt, start)).
			Values(ckom.Value(probeID, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("2.20002")), ckom.Value(recordedAt, start))
		if err := insert.Exec(ctx, session); err != nil {
			return nil, err
		}
		return query.All(ctx, session)
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.V1, row.V2.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

`ToSQL` prints the parameterized statement. `All` binds the timestamp, executes the query in the temporary table's session, and returns the exact Decimal total.

```text
alpha 3.30003
```

## Choose a connection path

| Path | Open it with | Use it for |
| --- | --- | --- |
| Native TCP | `ckom.OpenDSN` with `clickhouse://127.0.0.1:9000` or `clickhouses://` for TLS | Typed batches, Native blocks, and sessions pinned to a socket |
| HTTP(S) | `ckom.OpenDSN` with `http://127.0.0.1:8123` or `https://` for TLS | HTTP proxies, Native or row-oriented formats, and endpoint-affine HTTP sessions |
| `database/sql` | `sqlcompat.OpenDB` with an existing `*ckom.Client` | Tools that require `*sql.DB`, scalar queries, and non-transactional migrations over either transport |

## Verified test and benchmark snapshot

The live suites ran against ClickHouse `26.3.76.2` (revision `54583`). Heap values are peak sampled growth for the one-million-row streaming test. [E2E guide](e2e/README.md)

| Check | Recorded result |
| --- | --- |
| Root unit and integration | 1,819 passing checks across 19 packages, 96.7% aggregate statement coverage |
| `contrib/otel` | 16 passing checks, 100.0% coverage |
| Live E2E · `CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 1,014 passing assertions (104 top-level, 910 subtests) |
| Proxy, HTTPS, Native TLS, and mTLS · `bash ./e2e/run-proxy.sh` | 23 passing assertions (4 top-level, 19 subtests) |
| `TestLoadStreamingMillion` | HTTP 3.94 s / 2.76 MB heap growth. Native 6.68 s / 2.54 MB heap growth. |

Live benchmarks used an Apple M1 Max (`darwin/arm64`), `ckom-bench-26-3`, and `-benchtime=2x -benchmem`. Each operation processed 100,000 rows. The write cases use session-scoped `ENGINE = Null` tables. The read cases consume the same projection, with different row materialization and conversion work by API. [Benchmark guide](e2e/bench/README.md)

| Path | Write rows/s | Read rows/s |
| --- | ---: | ---: |
| go-ckom Native `TypedBatch` / Native `ScanStructs` | 642,609 (155.6 ms) | 578,469 (172.9 ms) |
| go-ckom Native `BatchWriter` / Native `RowBinder` | 346,620 | 268,448 |
| go-ckom HTTP Native | 346,407 | |
| go-ckom HTTP `JSONEachRow` write / HTTP JSON read | 48,618 | 160,863 |
| go-ckom `sqlcompat` over Native | 14,810 | 680,284 (147.0 ms) |
| go-ckom `sqlcompat` over HTTP | 15,060 | 256,732 |
| `clickhouse-go/v2` Native `PrepareBatch` + `Append` / Native `Query` | 1,009,339 (99.1 ms) | 2,101,320 (47.6 ms) |
| `clickhouse-go/v2` `database/sql` `OpenDB` | 935,269 | 1,149,260 |

## Documentation

- [Full English Reference](docs/reference.md) · [Simplified Chinese Reference](docs/zh-hans/reference.md)
- [Installation](docs/reference/01-installation.md) · [Compatibility and benchmarks](docs/reference/20-compatibility-and-benchmarks.md)
- [Architecture & Engineering Decision Record](docs/architecture.md) · [Documentation style guide](docs/src/STYLE.md)
- [Examples Catalog (18 runnable examples)](docs/examples/index.md) · [`examples/`](examples/decimal-sum/README.md)
- [LLM Index (`llms.txt`)](docs/llms.txt) · [Full Bundle (`llms-full.txt`)](docs/llms-full.txt)
- [E2E Guide](e2e/README.md) · [Benchmark Guide](e2e/bench/README.md)

## License

[License (Apache-2.0)](LICENSE). See the upstream license texts and attributions. [`LICENSES/`](LICENSES/) · [Third-party notices](THIRD_PARTY_NOTICES.md)
