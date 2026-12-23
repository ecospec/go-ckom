# go-ckom

[简体中文](README.zh-CN.md)

go-ckom v2 is a **generics-first ClickHouse SQL builder** and modular execution toolkit for Go 1.27+. Define ClickHouse tables as plain Go structs, compose immutable parameterized SQL queries with compile-time engine and column-role checks, and execute compiled plans through built-in Native TCP, HTTP(S), `database/sql`, or external ClickHouse drivers.

- **ClickHouse SQL Builder first**: Layers 1–3 (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`) compile immutable `query.CompiledPlan` and `query.InsertSpec` values with zero transport, `net/http`, `database/sql`, `log/slog`, or `unsafe` dependencies.
- **Zero external dependencies in root `go.mod`**: Declares `go 1.27` with zero `require` directives and builds cleanly with `CGO_ENABLED=0`. Third-party adapters (`contrib/otel`, `contrib/clickhousev2`, `contrib/chgo`) live in independent submodules.
- **Go 1.27 concrete generic methods**: `Query[C].Pipe[A any]`, `Expr[T].Cast[U any]`, `Expr[T].TryCast[U any]`, `(*Def[C]).Col[T any]`, `(*InsertBlock).Col[T any]`, and `(*Binder[R]).Bind[T any]` provide 100% compile-time type safety with zero `any` boxing.
- **Strict 4-layer unidirectional DAG**: Verified continuously by `make check-dag`, `architecture_test.go`, and `golangci-lint` `depguard` rules.
- **Decoupled Layer 4 execution (`ckexec`)**: Open `Executor`/`BatchExecutor` interfaces, 5-tier typed read stack (`Scalar`, `ScanStructs`, `QueryMapped`/`ReadInto`/`StreamMapped`, zero-copy `ReadBlocks`, `QueryDynamic`), reusable columnar `InsertBlock`, first-class `ctx` cancellation (`ClientCancel` / `KILL QUERY`), pinned sessions with LIFO temporary-table cleanup and explicit `RunInTx` transaction sessions, plus `log/slog` and layered OpenTelemetry (`ckexec/ckotel` + `contrib/otel`).

## Architecture and package map

| Layer | Package | Responsibility |
| --- | --- | --- |
| Root Anchor | `github.com/ecospec/go-ckom` | Zero-import module anchor (`Version`) |
| Layer 1 | `cktype` | Exact ClickHouse Go values (`Decimal`, `Int128/256`, `UInt128/256`, `Date`/`Date32`, `Ticks64`, `UUID`, 2-state `Nullable[T]`, 3-state `Optional[T]`, `JSONDoc`, `Variant`, `Dynamic`, `QBit[T]`, `AggState[T]`) |
| Layer 2a | `expr` | Immutable `Expr[T]`, `Bool`, `Agg[T]`, `Window[T]`, kind-constrained functions, composable aggregates, `JSONPath`, keyset cursors, lazy filters (`Opt`, `OptSlice`, `RequiredSlice`, `When`) |
| Layer 2b | `schema` | Pointer-promoted `Define` / `DefineTemporary`, 3-tier open `Engine[C]` (`CapPlain`, `CapMergeTree`, `CapFinalizable`, capability-preserving `Distributed[C]`), column roles (`Col`, `ComputedCol`, `EphemeralCol`), type descriptors, DDL |
| Layer 3a | `query` | Immutable `Query[C]`, `Pipe[A any]` / `PipeWhen` / `Apply`, CTEs (table, scalar, recursive), `InsertInto` / `BatchSpec`, driver-agnostic `CompiledPlan` |
| Layer 3b | `cksql` | Compile-time constant `SQL` and compiler-sealed `Embed(embed.FS, ...)` templates producing `query.CompiledPlan` |
| Layer 3c | `ckadmin` | Pure-compile `LightweightDelete`, `AlterDelete`, `AlterUpdate`, `Optimize`, `DropPartition`, `ReplacePartition`, `KillQuery`, explicit transaction statements |
| Layer 4 | `ckexec` | Open `Executor`/`BatchExecutor`/`SessionExecutor`, 5-tier read stack, `InsertBlock`, `InsertStructs`, `RunInSession` + `RunInTx`, `QueryPlugin`, `NewSlogPlugin` |
| Layer 4 | `ckexec/native`, `ckexec/ckhttp`, `ckexec/stdsql`, `ckexec/ckotel` | Built-in zero-dependency Native TCP and HTTP(S) drivers, sole `database/sql` bridge (`Compile`, `Wrap`, `OpenDB`), zero-dependency W3C/OTel contracts |
| Submodules | `contrib/otel`, `contrib/clickhousev2`, `contrib/chgo` | Independent `go.mod` adapters for OpenTelemetry Go SDK, `clickhouse-go/v2`, and `ch-go` |
| Tooling | `cmd/ckgen` | Optional schema row and typed `InsertBlock` code generator |

## Installation

```sh
go get github.com/ecospec/go-ckom
```

Requires Go 1.27 or later. The ClickHouse compatibility contract covers ClickHouse 24.x–26.x with Native TCP revision `54460`. Run `make check-zerodep` and `make check-dag` in a checkout to verify zero external dependencies and layer isolation. [Architecture](docs/architecture.md) · [Public API Reference](docs/api.md)

## Quickstart

Save as `main.go` and run `go run .`. It defines a `ReplacingMergeTree` temporary table with `schema.DefineTemporary`, builds a typed `FINAL` aggregation query with `query.From(...).Pipe(query.Final)`, prints the parameterized SQL, and executes it inside a pinned session with automatic LIFO temporary-table cleanup. Set `CKOM_DSN` to change the endpoint (defaults to `http://127.0.0.1:8123`).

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

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Version    schema.Col[uint64]
	DayBucket  schema.ComputedCol[cktype.Date]
}

var Probes = schema.DefineTemporary("probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.LowCardinality(schema.String()))
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	t.Version = d.Col("version", schema.UInt64())
	t.DayBucket = d.Materialized("day_bucket", schema.Date(), expr.ToDate(t.RecordedAt))
	d.Engine(schema.ReplacingMergeTree(t.Version))
	d.OrderBy(t.ProbeID, t.RecordedAt)
})

type ProbeSummary struct {
	ProbeID string         `db:"probe_id"`
	Total   cktype.Decimal `db:"total"`
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := ckhttp.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	since := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	total := expr.Sum(Probes.Signal).As("total")
	q := query.From(Probes).
		Pipe(query.Final).
		Select(Probes.ProbeID, total).
		Where(Probes.RecordedAt.Gte(since)).
		GroupBy(Probes.ProbeID).
		OrderBy(total.Desc(), Probes.ProbeID.Asc()).
		Limit(10)

	plan, err := q.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(plan.Statement)

	rows, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, s *ckexec.Session) ([]ProbeSummary, error) {
		if err := s.CreateTemporaryTable(ctx, Probes); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(Probes).
			Row(Probes.ProbeID.Set("alpha"), Probes.Signal.Set(cktype.MustParseDecimal("1.10001")), Probes.RecordedAt.Set(since), Probes.Version.Set(1)).
			Row(Probes.ProbeID.Set("alpha"), Probes.Signal.Set(cktype.MustParseDecimal("2.20002")), Probes.RecordedAt.Set(since.Add(time.Second)), Probes.Version.Set(1)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, s, insPlan); err != nil {
			return nil, err
		}
		res, err := ckexec.ScanStructs[ProbeSummary](ctx, s, q)
		return res.Rows, err
	})
	if err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.ProbeID, row.Total.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

## Core workflows: `cksql`, `ckadmin`, columnar read/write, sessions, transactions, and telemetry

The package below compiles against the root module and illustrates:

- Compile-time constant `cksql.SQL` and compiler-sealed `cksql.Embed(embed.FS, ...)` preserving `schema.Final(tbl)`.
- Pure-compile `ckadmin.LightweightDelete` (with mandatory non-tainted `WHERE`) and `ckadmin.KillQuery` paired with `ckexec.WithQueryID`.
- Pre-compiled `ckexec.Bind` + `ReadInto` / `StreamMapped`, zero-copy `ReadBlocks` (`ColSlice`), and reusable columnar `InsertBlock` with Go 1.27 generic `ib.Col(col)`.
- Pinned session workflows with `RunInSession` + LIFO temp tables and explicit `s.RunInTx` transaction sessions.
- Structured `log/slog` (`ckexec.NewSlogPlugin`) and zero-dependency OpenTelemetry contracts (`ckotel.NewTracingPlugin` / `ckotel.NewMetricsPlugin`; bridge to the OpenTelemetry Go SDK with `github.com/ecospec/go-ckom/contrib/otel`).

```go id="readme-workflows" kind="package"
package workflows

import (
	"context"
	"embed"
	"errors"
	"log/slog"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type EventsTable struct {
	schema.Table[EventsTable, schema.CapFinalizable]
	EventID    schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
}

var Events = schema.Define("events", func(t *EventsTable, d *schema.Def[schema.CapFinalizable]) {
	t.EventID = d.Col("event_id", schema.String())
	t.Amount = d.Col("amount", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.EventID, t.RecordedAt)
})

type EventRow struct {
	EventID string
	Amount  cktype.Decimal
}

var eventRowPlan = ckexec.Bind(func(b *ckexec.Binder[EventRow], r *EventRow) {
	b.Bind(Events.EventID, &r.EventID)
	b.Bind(Events.Amount, &r.Amount)
})

// Compile constant SQL, compiler-sealed //go:embed SQL, and ckadmin mutations/KILL QUERY.
func CompilePlans(sqlFS embed.FS, since time.Time, queryID string) (query.CompiledPlan, query.CompiledPlan, query.CompiledPlan, query.CompiledPlan, error) {
	inlinePlan, err := cksql.SQL(
		"SELECT event_id FROM ? WHERE recorded_at >= ?",
		schema.Final(Events), cksql.Param(schema.DateTime64(3, "UTC"), since),
	).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	// Caller declares //go:embed queries/events.sql on sqlFS; non-embed fs.FS fails at compile time.
	embedPlan, err := cksql.Embed(sqlFS, "queries/events.sql", schema.Final(Events)).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	delPlan, err := ckadmin.LightweightDelete(Events, Events.RecordedAt.Lt(since)).
		InPartitionID("202601").
		LightweightDeletesSync(1).
		ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	killPlan, err := ckadmin.KillQuery(queryID).Sync().ToSQL()
	return inlinePlan, embedPlan, delPlan, killPlan, err
}

// High-throughput reads (ReadInto, StreamMapped, ReadBlocks) and reusable InsertBlock writes.
func ColumnarIO(ctx context.Context, drv ckexec.Executor, bx ckexec.BatchExecutor, ids []string, amounts []cktype.Decimal, times []time.Time) error {
	spec, err := query.InsertInto(Events).Columns(Events.EventID, Events.Amount, Events.RecordedAt).BatchSpec()
	if err != nil {
		return err
	}
	ib, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { _ = ib.Close() }()

	idW, err := ib.Col(Events.EventID)
	if err != nil {
		return err
	}
	amtW, err := ib.Col(Events.Amount)
	if err != nil {
		return err
	}
	tsW, err := ib.Col(Events.RecordedAt)
	if err != nil {
		return err
	}
	idW.AppendSlice(ids)
	amtW.AppendSlice(amounts)
	tsW.AppendSlice(times)
	if err := ib.Flush(ctx); err != nil {
		return err
	}
	if err := ib.Commit(ctx); err != nil {
		return err
	}

	q := query.From(Events).
		Pipe(query.Final).
		Select(Events.EventID, Events.Amount).
		Where(expr.When(len(ids) > 0, func() expr.Bool { return Events.EventID.In(ids...) }))

	var reuse []EventRow
	if _, err := ckexec.ReadInto(ctx, drv, q, eventRowPlan, &reuse, ckexec.WithQueryID("events-read")); err != nil {
		return err
	}
	for _, err := range ckexec.StreamMapped(ctx, drv, q, eventRowPlan) {
		if err != nil {
			return err
		}
		break // early break cancels the stream cleanly
	}
	_, err = ckexec.ReadBlocks(ctx, drv, q, func(blk ckexec.ColumnBlock) error {
		_, _ = ckexec.ColSlice(blk, Events.EventID)
		return nil
	})
	return err
}

// Open a Native TCP client with slog + ckotel plugins and run an explicit transaction session.
func OpenAndRunTx(ctx context.Context, dsn string, logger *slog.Logger, tracer ckotel.Tracer, metrics ckotel.MetricsRecorder, stmt query.CompiledPlan) (err error) {
	client, err := native.OpenDSN(ctx, dsn,
		native.WithPlugins(
			ckexec.NewSlogPlugin(logger),
			ckotel.NewTracingPlugin(tracer),
			ckotel.NewMetricsPlugin(metrics),
		),
	)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	_, err = ckexec.RunInSession(ctx, client, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.Run(ctx, tx, stmt)
			return err
		})
	})
	return err
}
```

## Choose a driver path

| Path | Package | Use it for |
| --- | --- | --- |
| Built-in Native TCP | `ckexec/native` (`native.OpenDSN` / `native.Open`) | Zero-dependency Native TCP pooling, columnar `InsertBlock`, physical-lease sessions, and `ClientCancel` |
| Built-in HTTP(S) | `ckexec/ckhttp` (`ckhttp.OpenDSN` / `ckhttp.Open`) | Zero-dependency HTTP(S), proxies, `Native` / `JSON` / `JSONEachRow` / `RowBinaryWithNamesAndTypes`, tagged `__exception__` detection, FIFO named sessions |
| `database/sql` | `ckexec/stdsql` (`stdsql.Compile`, `stdsql.Wrap`, `stdsql.OpenDB`) | Sole `database/sql` importer: zero-wrapper SQL lowering, wrapping `*sql.DB` with `WITH TOTALS`, or exposing `*sql.DB` for Goose migrations |
| `clickhouse-go/v2` | `contrib/clickhousev2` (`clickhousev2.Wrap`, `BuildWireCall`) | Independent submodule bridging existing `driver.Conn` instances with pre-formatted `NativeText` parameters |
| `ch-go` | `contrib/chgo` (`chgo.Wrap`, `BuildProtoQuery`) | Independent submodule bridging existing `*ch.Client` / `*chpool.Pool` instances with FieldDump-safe `proto.Parameter` values |

## Development and verification commands

Run from the repository root:

```sh
make test:unit       # Offline unit/integration tests (-race and -tags=purego, 0 containers)
make test:e2e        # Live ClickHouse E2E suite over Native TCP and HTTP(S)
make lint            # golangci-lint v2 with depguard layer isolation rules
make check-dag       # Verify Layers 1-3 import zero transport, database/sql, or log/slog packages
make check-zerodep   # Verify root go.mod has zero require directives and builds with CGO_ENABLED=0
make docs-check      # Verify docgen output, EN/zh-hans parity, relative links, and Go fence compilation
```

## Documentation

- [Full English Reference](docs/reference.md) · [Simplified Chinese Reference](docs/zh-hans/reference.md)
- [Public API Reference (all layers & Go 1.27 generic methods)](docs/api.md)
- [Installation](docs/reference/01-installation.md) · [Compatibility and benchmarks](docs/reference/20-compatibility-and-benchmarks.md)
- [Architecture & Engineering Decision Record](docs/architecture.md) · [Documentation style guide](docs/src/STYLE.md)
- [Examples Catalog (18 runnable examples)](docs/examples/index.md) · [`examples/`](examples/decimal-sum/README.md)
- [LLM Index (`llms.txt`)](docs/llms.txt) · [Full Bundle (`llms-full.txt`)](docs/llms-full.txt)
- [E2E Guide](e2e/README.md) · [Benchmark Guide](e2e/bench/README.md)

## License

[License (Apache-2.0)](LICENSE). See the upstream license texts and attributions. [`LICENSES/`](LICENSES/) · [Third-party notices](THIRD_PARTY_NOTICES.md)
