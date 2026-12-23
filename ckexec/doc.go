// Package ckexec implements Layer 4 of go-ckom: open, unsealed ClickHouse execution
// contracts (Executor, BatchExecutor, SessionExecutor, BlockStream, ColumnBlock,
// ColumnSliceSink), a 5-tier typed read stack, reusable columnar InsertBlock writes,
// pinned temp-table and transaction sessions, and zero-overhead QueryPlugin / slog
// observability.
//
// Package ckexec imports ZERO database/sql, database/sql/driver, or net/http.
// Under -tags=purego it also imports ZERO unsafe.
package ckexec
