# Scanning and streaming

Layer 4 (`ckexec`) provides a 5-tier read stack over any `ckexec.Executor` (`*native.Client`, `*ckhttp.Client`, `*ckexec.Session`, `*ckexec.Tx`, `*stdsql.Wrapper`, `contrib/clickhousev2`, or `contrib/chgo`). Every read function has both a query variant (`q query.AnyQuery`) and a pre-compiled plan variant (`*Plan*`, accepting a `query.CompiledPlan` from `query`, `cksql`, or `ckadmin`).

## The 5-tier read stack

| Tier | Functions in `ckexec` | Best for | Allocation & safety profile |
| --- | --- | --- | --- |
| Tier 1 — Scalar | `Scalar[T]`, `ScalarPlan[T]` | Single-column, single-row results (e.g. `count()`, `EXISTS`) | Returns `ckexec.ErrNoRows` when empty. |
| Tier 2 — Struct scan | `ScanStructs[R]`, `ScanPlanStructs[R]` | Ergonomic struct hydration using `ch` / `db` tags or snake_case names | Caches compiled `*RowPlan[R]` by struct type; returns `Result[R]` (`Rows`, `Totals`, `Extremes`, `Stats`). |
| Tier 3a — Mapped result | `Bind[R]` + `QueryMapped`, `QueryPlanMapped` | Compile-time column-to-field type checks with zero per-row callbacks | Validates field offsets once against `reflect.TypeFor[R]()`; rejects embedded pointer fields. |
| Tier 3b — Reusable buffer | `Bind[R]` + `ReadInto`, `ReadPlanInto` | Repeated batch reads reusing `(*dst)[:0]` | Zero allocations per row on native columnar slices; `-tags=purego` drops `unsafe` completely. |
| Tier 3c — Pull stream | `Bind[R]` + `StreamMapped`, `StreamPlanMapped` | Constant-memory row streaming via Go 1.27 `iter.Seq2[R, error]` | Lazy pull; breaking out of `for row, err := range ...` cancels the stream immediately. |
| Tier 4 — Column blocks | `ReadBlocks`, `ReadPlanBlocks` | Maximum throughput, analytics, Arrow/Parquet export | Zero-copy `ColumnBlock` callback (`ColSlice`, `ColTicks`, `ColBytes`); 100% `unsafe`-free. |
| Tier 5 — Dynamic cursor | `QueryDynamic`, `QueryPlanDynamic` | Runtime-chosen columns and ad-hoc dashboards | `*DynamicCursor` with `Columns()`, `Next(ctx)`, `Get(name)`, `Row()`, `Totals()`, `Extremes()`, `Stats()`, `Err()`, `Close()`. |

## Pre-compiled `RowPlan[R]` and Go 1.27 `Binder[R]`

Compile a `*ckexec.RowPlan[R]` once (typically at package initialization) using `ckexec.Bind[R]`. Inside the callback, `*ckexec.Binder[R]` provides three Go 1.27 concrete generic methods that check `T` against `*T` at compile time:

- `func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T)` — binds by column or aliased expression handle.
- `func (b *Binder[R]) BindAt[T any](colIdx int, dst *T)` — binds by 0-based projection position.
- `func (b *Binder[R]) BindName[T any](colName string, dst *T)` — binds by explicit output column name.

`Bind` computes and validates every field offset once against `reflect.TypeFor[R]()` and returns `ckexec.ErrEmbeddedPointerField` via `rp.Err()` if `R` contains an embedded pointer struct. Under `-tags=purego`, the binder switches cleanly to a pure-Go reflection path with zero `unsafe` imports.

```go id="ch10-stream-mapped" kind="package"
package scans

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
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
	t.Units = d.Col("units", schema.UInt32())
	d.Engine(schema.Memory())
})

type Reading struct {
	ID    uint64
	Units uint32
}

var readingPlan = ckexec.Bind(func(b *ckexec.Binder[Reading], r *Reading) {
	b.Bind(readings.ID, &r.ID)
	b.Bind(readings.Units, &r.Units)
})

func VisitReadings(ctx context.Context, drv ckexec.Executor, visit func(Reading) bool) error {
	q := query.From(readings).Select(readings.ID, readings.Units).OrderBy(readings.ID.Asc())
	for row, err := range ckexec.StreamMapped(ctx, drv, q, readingPlan) {
		if err != nil {
			return err
		}
		if !visit(row) {
			break
		}
	}
	return nil
}

func SumUnitsZeroCopy(ctx context.Context, drv ckexec.Executor) (uint64, error) {
	q := query.From(readings).Select(readings.Units)
	var sum uint64
	_, err := ckexec.ReadBlocks(ctx, drv, q, func(blk ckexec.ColumnBlock) error {
		units, ok := ckexec.ColSlice(blk, readings.Units)
		if !ok {
			return nil
		}
		for _, u := range units {
			sum += uint64(u)
		}
		return nil
	})
	return sum, err
}
```

## Column-block lifetime, `Totals`, `Extremes`, and commands

- **Zero-copy slice lifetime in `ReadBlocks`**: Slices returned by `ckexec.ColSlice`, `ckexec.ColSliceAt`, `ckexec.ColTicks`, and `ckexec.ColBytes` (or `ColumnData.RawSlice`/`RawTicks`/`RawBytes`) are valid **only during the current callback invocation**. Explicitly copy any data retained beyond the callback.
- **`Result[R]` side channels**: `ScanStructs` and `QueryMapped` return `ckexec.Result[R]` containing `Rows []R`, `Totals []R` (when `WithTotals()` is requested), `Extremes []R`, and `Stats ckexec.QueryStats` (`Elapsed`, `Rows`, `ReadRows`, `ReadBytes`, `BlocksRead`, `RowsBeforeLimitAtLeast`, `HasRowsBeforeLimit`).
- **Non-row commands**: Execute DDL, `INSERT`, `ckadmin` mutations, or `cksql` commands with `summary, err := ckexec.Run(ctx, drv, plan, opts...)`, returning `ckexec.ExecSummary` (`QueryID`, `WrittenRows`, `WrittenBytes`, `Stats`, `HTTPStatus`).

## Bounded memory, `ctx` cancellation, and terminal errors

- `StreamMapped`, `ReadBlocks`, and `QueryDynamic` pull one ClickHouse `ColumnBlock` at a time so heap usage remains bounded independently of total result row count.
- Breaking early from a `StreamMapped` range loop or calling `cursor.Close()` immediately cancels the underlying stream: Native TCP sends `ClientCancel` (or forces a socket deadline and retires the connection if I/O is blocked); HTTP closes the response body and schedules out-of-session `KILL QUERY SYNC` recovery for named sessions.
- If a ClickHouse server exception arrives mid-stream (Native `Exception` packet or HTTP 25.11+ tagged `__exception__` frame) after valid prefix rows were yielded, `StreamMapped` yields the terminal error once with a zero `R` and `DynamicCursor` stops `Next(ctx)` and surfaces the error via `Err()`. Always check the terminal error. [Errors and security](18-errors-and-security.md)
