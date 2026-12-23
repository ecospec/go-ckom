// Package ckom is the zero-dependency root anchor for go-ckom v2, a layered,
// generics-first ClickHouse SQL builder and modular execution toolkit for Go 1.27+.
//
// Core SQL compilation layers import zero transport, networking, or database/sql
// packages and follow a strict unidirectional dependency DAG:
//
//   - Layer 1: [github.com/ecospec/go-ckom/cktype] — exact ClickHouse Go value types
//     (Decimal, Int128/256, UInt128/256, Date/Date32, Ticks64, UUID, Nullable, Optional).
//   - Layer 2a: [github.com/ecospec/go-ckom/expr] — immutable typed SQL expressions,
//     kind-constrained operators, aggregations, window frames, and JSONPath builders.
//   - Layer 2b: [github.com/ecospec/go-ckom/schema] — pointer-promoted table definitions,
//     3-tier open engine capabilities, ClickHouse type descriptors, and DDL compilers.
//   - Layer 3a: [github.com/ecospec/go-ckom/query] — immutable Query[C], Pipe/Apply,
//     CTEs, InsertInto/BatchSpec, and driver-agnostic CompiledPlan compilation.
//   - Layer 3b: [github.com/ecospec/go-ckom/cksql] — compile-time constant SQL and
//     compiler-sealed embed.FS templates producing CompiledPlan.
//   - Layer 3c: [github.com/ecospec/go-ckom/ckadmin] — pure-compile mutations,
//     partition/optimize maintenance, KILL QUERY, and explicit transaction statements.
//   - Layer 4: [github.com/ecospec/go-ckom/ckexec] — open Executor/BatchExecutor
//     contracts, 5-tier typed read stack, reusable columnar InsertBlock, pinned
//     sessions, and QueryPlugin/slog observability, with optional transports in
//     ckexec/native, ckexec/ckhttp, ckexec/stdsql, and ckexec/ckotel.
//
// Third-party driver and OpenTelemetry SDK adapters live in independent
// submodules under contrib/ (contrib/otel, contrib/clickhousev2, contrib/chgo).
package ckom

// Version identifies the go-ckom v2 module series.
const Version = "2.0.0-dev"
