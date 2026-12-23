# Inserts and batches

Layer 3 (`query.InsertInto`) compiles typed `VALUES` inserts, `INSERT SELECT` plans, and decoupled `query.InsertSpec` batch metadata while rejecting `schema.ComputedCol[T]` (`MATERIALIZED` / `ALIAS`) at compile time. Layer 4 (`ckexec`) executes small inserts with `ckexec.Run`, struct slices with `ckexec.InsertStructs`, high-throughput reusable columnar blocks with `ckexec.InsertBlock`, and streaming newline-delimited JSON with `InsertJSONEachRowStream`.

## Insert typed rows (`VALUES`)

Build a `VALUES` plan with `query.InsertInto(tbl).Columns(...).Row(...)` using column assignment methods:

| Method on `Col[T]` / `EphemeralCol[T]` | Behavior |
| --- | --- |
| `col.Set(v T)` | Assigns a typed Go value `v`. |
| `col.SetDefault()` | Emits SQL `DEFAULT`. |
| `col.SetOptional(opt cktype.Optional[T])` | Maps 3-state `Optional[T]`: `None` -> `DEFAULT`, `Null` -> SQL `NULL`, `Some(v)` -> `v`. |

`schema.ComputedCol[T]` does not implement `schema.InsertColumn` and has no `.Set` method, preventing writes to `MATERIALIZED` or `ALIAS` columns at compile time. Compile with `ToSQL(opts...)` (use `query.WithParamDialect(query.ParamInlineLiteral)` when sending inline `VALUES` literals directly) and execute with `ckexec.Run`.

```go id="ch09-values-defaults" kind="package"
package writes

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type readingsTable struct {
	schema.Table[readingsTable, schema.CapPlain]
	ID    schema.Col[uint64]
	Units schema.Col[uint32]
}

var readings = schema.Define("readings", func(t *readingsTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	t.Units = d.Col("units", schema.UInt32(), schema.Default(expr.Lit(schema.UInt32(), uint32(1))))
	d.Engine(schema.Memory())
})

func InsertReadings(ctx context.Context, drv ckexec.Executor) error {
	plan, err := query.InsertInto(readings).
		Columns(readings.ID, readings.Units).
		Row(readings.ID.Set(1), readings.Units.SetDefault()).
		Row(readings.ID.Set(2), readings.Units.SetOptional(cktype.Some(uint32(4)))).
		Settings(query.Setting("async_insert", 0)).
		ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, drv, plan)
	return err
}
```

## Insert from a `SELECT`

`query.InsertInto(target).Columns(...).FromSelect(sel).ToSQL()` compiles `INSERT INTO target (cols...) SELECT ...`. When target columns include `schema.AggregateFunction[T]`, `ToSQL()` checks that the `SELECT` expressions produce matching aggregate state signatures (`sumState` / `sumStateIf` vs `sumIfState`), catching ClickHouse `Code 43` mismatches before execution.

The CDC rollup example runs `Pipe(query.Final)` into `FromSelect` to resolve versioned tombstones and compute daily revenue rollups. [cdc-rollup](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

## Ergonomic struct slices (`InsertStructs`)

For moderate batches where struct ergonomics beat manual column writers, build a `query.InsertSpec` with `.BatchSpec()` and call:

```text
err := ckexec.InsertStructs(ctx, batchExec, spec, rows, opts...)
```

`InsertStructs` matches struct fields by `ch:"col"`, `db:"col"`, or snake_case name against `spec.Columns`, pushes columnar slices through `BatchExecutor.OpenInsert`, and commits.

## High-throughput reusable columnar `InsertBlock`

For high-throughput ingestion with zero per-row boxing and zero slice reallocation across flushes:

1. Build an immutable `query.InsertSpec` once via `query.InsertInto(tbl).Columns(...).BatchSpec()`.
2. Open a streaming block writer on any `ckexec.BatchExecutor` (`*native.Client`, `*ckhttp.Client`, `*ckexec.Session`, `*ckexec.Tx`, `*stdsql.Wrapper`, or `contrib/{clickhousev2,chgo}`) with `ckexec.NewInsertBlock(ctx, bx, spec, opts...)`.
3. Defer `ib.Close()` (idempotently aborts uncommitted streams and releases resources).
4. Bind statically typed `*ckexec.ColWriter[T]` handles using the Go 1.27 concrete generic method `func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error)`. Passing a `ComputedCol[T]` fails at compile time.
5. Append values with `w.Append(v)` / `w.AppendSlice(vs)`, or use zero-copy packed helpers `ckexec.AppendBytes(strW, [][]byte)` and `ckexec.AppendTicks(tsW, []int64)`.
6. Monitor `ib.Rows()` and `ib.Bytes()`, call `ib.Flush(ctx)` to stream a block and reset buffers while retaining backing slice capacity, `ib.Reset()` to discard staged rows without closing the stream, and `ib.Commit(ctx)` to flush remaining rows and await server acknowledgement.

```go id="ch09-insert-block" kind="package"
package batches

import (
	"context"
	"errors"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type metricsTable struct {
	schema.Table[metricsTable, schema.CapMergeTree]
	ID    schema.Col[uint64]
	Label schema.Col[string]
	Units schema.Col[uint32]
}

var metrics = schema.Define("metrics", func(t *metricsTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID = d.Col("id", schema.UInt64())
	t.Label = d.Col("label", schema.String())
	t.Units = d.Col("units", schema.UInt32())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func StreamChunks(ctx context.Context, bx ckexec.BatchExecutor, ids []uint64, labels [][]byte, units []uint32) (err error) {
	spec, err := query.InsertInto(metrics).Columns(metrics.ID, metrics.Label, metrics.Units).BatchSpec()
	if err != nil {
		return err
	}
	ib, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, ib.Close()) }()

	idW, err := ib.Col(metrics.ID)
	if err != nil {
		return err
	}
	labelW, err := ib.Col(metrics.Label)
	if err != nil {
		return err
	}
	unitsW, err := ib.Col(metrics.Units)
	if err != nil {
		return err
	}

	idW.AppendSlice(ids)
	if err := ckexec.AppendBytes(labelW, labels); err != nil {
		return err
	}
	unitsW.AppendSlice(units)
	if err := ib.Flush(ctx); err != nil {
		return err
	}
	return ib.Commit(ctx)
}
```

The Native TCP batch example streams two columnar blocks through `InsertBlock`, demonstrates alignment validation and `Reset()`, and streams the written rows back with `StreamMapped`. [native-tcp-batch](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

## Streaming `JSONEachRow` inserts

Both built-in drivers support bounded-memory `JSONEachRow` streaming:

- `(*ckhttp.Client).InsertJSONEachRowStream(ctx, spec, producer, opts...)`: Streams newline-delimited JSON objects over HTTP using `io.Pipe` backpressure.
- `(*native.Client).InsertJSONEachRowStream(ctx, spec, r io.Reader, chunkRows int, opts...)`: Streams newline-delimited JSON from `r` over Native TCP in bounded row chunks (never buffering the whole input with `io.ReadAll`).

## Wait for async inserts

When effective settings enable `async_insert = 1`, drivers enforce `wait_for_async_insert = 1` and reject an explicit `wait_for_async_insert = 0` so a successful return acknowledges flush completion and surfaces ClickHouse write errors. Set `query.Setting("async_insert", 0)` when tests require synchronous visibility immediately after insert.
