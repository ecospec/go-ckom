# Scanning and streaming

Choose a typed projection when you know the result shape and raw rows when you need to inspect it at runtime. Read a bounded result with `All` or `One`. For a large result, use `Stream` or a streaming raw format and process each row before advancing.

## Execute a typed projection

`QueryRows[T]` pairs a SELECT with a Go destination. Its execution methods accept a context, a `Runner` such as `*Client` or `*Session`, and optional `ExecOption` values.

| Method | Result |
| --- | --- |
| `All(ctx, runner, opts...)` | A slice of decoded `T` values. Check the error even when the slice contains rows. |
| `One(ctx, runner, opts...)` | A single `T`. `ErrNoRows` means the result was empty, and `ErrMultipleRows` means a second row arrived. Use `errors.Is` to test the sentinels. |
| `Stream(ctx, runner, opts...)` | A lazy `iter.Seq2[T, error]`. Iteration opens the query and yields each decoded row. |
| `AllWithTotals(ctx, runner, opts...)` | A `TotalsResult[T]` with `Rows`, `Totals`, `HasTotals`, and `Statistics`. Read `Totals` when `HasTotals` is true. |
| `ToSQL(opts...)` | A `CompiledQuery` without contacting ClickHouse. Accepts `ToSQLOption` values. |

For grouped queries, request totals with `WithTotals()` and use a format that carries them, such as HTTP `JSON` or the Native TCP result stream. `QueryStatistics` can include elapsed time, result rows, read rows and bytes, and a rows-before-limit estimate. `HasRowsBeforeLimit` indicates whether that estimate is available.

## Bind without generated code

Use `Select1(expr)` for a scalar `T`. `Select2`, `Select3`, `Select4`, and `Select5` return `Row2` through `Row5` with typed fields `V1` through `V5` in expression order. The full five-column shape is `Row5[A, B, C, D, F]`.

Use `SelectRow[R](func(*RowBinder, *R))` when you want named fields with explicit expression-to-field bindings. `RowBinder.Bind(expr, &row.Field)` ties the expression and destination to the same Go type. The builder invokes the callback on two prototype rows to validate a consistent projection and bindings to distinct fields of the supplied row. The callback runs again for each decoded row to bind that row's field addresses. Keep binding order and expressions stable and only bind fields on the supplied row.

```go id="ch10-stream-bound-rows" kind="package"
package scans

import (
	"context"

	"github.com/ecospec/go-ckom"
)

type reading struct {
	ID    uint64
	Units uint32
}

func visitReadings(ctx context.Context, runner ckom.Runner, visit func(reading) bool) error {
	b := ckom.NewTableBuilder("readings", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	units := ckom.AddColumn(b, ckom.Column("units", ckom.UInt32()))
	query := ckom.From(b.Build()).OrderBy(ckom.Asc(id)).SelectRow(func(bind *ckom.RowBinder, row *reading) {
		bind.Bind(id, &row.ID)
		bind.Bind(units, &row.Units)
	})
	for row, err := range query.Stream(ctx, runner) {
		if err != nil {
			return err
		}
		if !visit(row) {
			break
		}
	}
	return nil
}
```

Use `ScanStructs[R](cols...)` when matching named projections to an existing struct is simpler. `R` must be a struct. The scanner caches the reflected field layout by type. It uses `db` tags, then `ch` tags, then exported Go field names. Use `db:"-"` to skip a field. A projection must have a unique alias or key that maps to a field. Missing or duplicate projection names, unknown aliases, and ambiguous struct field names are validation errors. Unselected fields keep their zero values. Without explicit columns, a joined query projects only its root table. A struct with a field outside that table fails validation, so list the columns to read from both sides. Use `As(expr, "name")` to name a computed expression or distinguish columns with the same name. `ScanStructs` reduces binding declarations. `SelectRow` makes each mapping explicit and checks the expression and field types at compile time.

Reading an integer or `Decimal` column into a `float32` or `float64` returns a decode error when the value would be rounded. This also covers pointers, `cktype.Option`, slices, and map values. `12.34` fits a `float64`, and the `UInt64` value `9007199254740993` does not. Decode the exact type, or cast to `Float64` in SQL when rounding is acceptable. The check needs the column's type, so it does not cover `Dynamic` and `Variant` values, structs filled through `json` tags, or `sql.Scanner` destinations such as `sql.NullFloat64`.

## Read raw rows or execute a command

`Client` and `Session` implement `Runner`. `QueryRaw(ctx, sql, opts...)` accepts trusted SQL text. `RawQueryFragment(ctx, fragment, opts...)` accepts a composable `Fragment`. Both return `*RawRows`. `RawQuery` is a deprecated alias for `QueryRaw`. [Raw SQL with cksql](13-raw-sql-cksql.md)

| `RawRows` method | Use |
| --- | --- |
| `Columns()` | Read `[]ColumnMeta`, each with `Name` and `Type` (`TypeInfo`). This can read ahead to obtain metadata. `JSONEachRow` supplies column names without server type metadata. |
| `Next()` | Advance to the next row. When it returns false, check `Err()`. |
| `Row()` | Read the current row as `[]any` in result column order. |
| `ScanRow(dst...)` | Decode into destination pointers in result column order. Supply one pointer per column and check the returned error. |
| `Totals()` | Return the totals row and a presence flag when the response carries totals. |
| `Extremes()` | Return the extremes rows and a presence flag when the response carries extremes. |
| `Statistics()` | Read available query statistics. Read after draining for complete server metadata. |
| `Err()` | Read a terminal iteration or close error. |
| `Close()` | Release the stream, including when stopping early. Defer it after opening rows successfully. |

`QueryColumnMetadata(ctx, sql, opts...)` returns `[]ColumnMeta`. It runs and drains the supplied query, so use a metadata-only query such as a SELECT with `LIMIT 0` and a format that sends column metadata if you only need the shape.

`Exec` runs a statement and returns an error. `Command` is a deprecated alias for `Exec`. `ExecRaw` returns `ExecResult` with `QueryID`, `Body`, `HTTPStatus`, `Headers`, and `Statistics` as available. For a result set you need to scan, use a query method. For typed DDL and commands, see [DDL and migrations](12-ddl-and-migrations.md).

## Bound memory and handle terminal errors

On HTTP, `QueryRaw` defaults to eager `JSON` unless the client sets another default. For raw streaming, pass `WithExecFormat("JSONEachRow")` to read records or `WithExecFormat("Native")` to read binary blocks. Typed `Stream` chooses `JSONEachRow` with the standard HTTP defaults. Native TCP uses Native blocks. Streaming retains working buffers for a record or block. Application code that collects all the yielded rows still grows with the result size. Choose reasonable block sizes for wide rows or large cell values.

The recorded `TestLoadStreamingMillion` run on ClickHouse `26.3.76.2` measured HTTP at `3.94 s` with `2.76 MB` peak sampled heap growth and Native TCP at `6.68 s` with `2.54 MB`. The test seeds one million `UInt64` values in batches, scans with Native format and `max_block_size = 4096`, and verifies both complete consumption and early close. These are whole-test timings and sampled Go heap measurements for that fixture. [Architecture verification](../../architecture.md#6-verification-and-zero-rot-documentation) · [Load test source](../../../e2e/load_e2e_test.go)

Breaking a range loop makes `yield` return false and closes the typed stream. Context cancellation or a later ClickHouse error can end a query after it has delivered valid rows. `Stream` yields the terminal error with the zero value of `T`. The raw iterator stops and exposes the error through `RawRows.Err()`. For a named session, closing an unfinished stream can trigger recovery before the next request can acquire the session slot. [Sessions and temporary tables](11-sessions-and-temp-tables.md)
