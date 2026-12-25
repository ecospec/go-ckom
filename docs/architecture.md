# Architecture & Dependency DAG

`go-ckom` separates pure SQL compilation (zero external dependencies, zero networking, zero `unsafe`) from official-driver execution adapters.

## Package Layers

| Layer | Packages | Dependencies | Role |
| --- | --- | --- | --- |
| Root | `.` (`ckom`) | None | Version anchor |
| Layer 1 | `cktype` | stdlib | Exact ClickHouse Go types (`Decimal`, `DateTime64`/`Ticks64`, `Int128/256`, `BFloat16`, `JSONDoc`, `Variant`, `Dynamic`, `QBit`, `UUID`, `Nullable`) |
| Internals | `internal/{sqllex,chtype,ast,errcodes}` | stdlib + `cktype` | SQL lexer/validator, ClickHouse type parser/formatter, 64-byte AST IR + pooled renderer, ClickHouse error codes |
| Layer 2 | `expr`, `schema` | Layer 1 + internals | Typed SQL expressions/functions/windows; pointer-promoted tables, 3-tier engine caps (`CapPlain`, `CapMergeTree`, `CapFinalizable`), DDL compilers |
| Layer 3 | `query`, `cksql`, `ckadmin` | Layer 1–2 + internals | Immutable `Query[C]`, CTEs, `InsertInto`/`BatchSpec`, `CompiledPlan`; compile-time SQL & `embed.FS`; DDL/mutations/admin |
| Layer 4 Core | `ckexec`, `ckexec/internal/drvutil`, `ckexec/stdsql` | Layer 1–3 + stdlib (`database/sql` in `stdsql` only) | `Executor`/`BatchExecutor`/`SessionExecutor` contracts, 5-tier read stack, reusable `InsertBlock`, LIFO sessions/tx, `QueryPlugin`/`slog` |
| Layer 4 Drivers | `ckexec/clickhousev2`, `ckexec/chgo` | Layer 4 + official ClickHouse drivers | `clickhouse-go/v2` (Native TCP + HTTP) and `ch-go` (columnar Native TCP) adapters |
| Submodule | `contrib/otel` | `ckexec` + OpenTelemetry Go SDK | Optional tracing & metrics `QueryPlugin`s |

## Enforced Invariants

Verified automatically by `architecture_test.go`, `make check-deps`, and `make check-dag`:

1. Core packages (`cktype` through `ckexec/stdsql`) import zero third-party packages.
2. Layers 1–3 never import `net`, `net/http`, `database/sql`, `log/slog`, `unsafe`, or `ckexec`.
3. `ckexec` builds with zero `unsafe` under `CGO_ENABLED=0 go test -tags=purego ./...`.
4. `ckexec/chgo` never depends on `clickhouse-go/v2`.
5. Execution and transport packages (`ckexec`, `ckexec/internal/drvutil`, `ckexec/clickhousev2`, `ckexec/chgo`, `ckexec/stdsql`) never import SQL compiler internals (`internal/ast`, `internal/chtype`, `internal/sqllex`); all SQL generation and dialect lowering remain strictly inside Layers 1–3.
6. Exported APIs are locked by `testdata/exported_api.txt`.
