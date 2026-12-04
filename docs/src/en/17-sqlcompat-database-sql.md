# sqlcompat and database/sql

Use `sqlcompat` when a migration tool or application interface needs a standard `*sql.DB`. It wraps the go-ckom client for DDL, non-transactional migrations, commands, scalar queries, and Native insert batches. Use the primary client for typed ClickHouse columns, incremental batch flushing, sessions, and protocol metadata.

## Why go-ckom has a columnar API

The primary client owns columnar Native TCP and HTTP execution. It can send multi-column blocks, flush a batch incrementally, and consume a stream with its ClickHouse metadata. The standard SQL driver boundary consumes and produces one row at a time. Its seven standard value forms are `nil`, `int64`, `float64`, `bool`, `[]byte`, `string`, and `time.Time`.

Going through that boundary boxes values per cell and adds a conversion pass in `Rows.Scan`, which can copy data or use reflection depending on the source and destination. A typed batch can populate columns in bulk. Arrays, ordered maps, tuples, nested values, and aggregate states need a ClickHouse-aware representation or an explicit conversion to text. The adapter exposes the ordinary row stream through `sql.Rows`. Use `RawRows.Totals()` and `RawRows.Extremes()` for the primary client's separate results. Standard SQL also lacks callbacks for ClickHouse Progress and ProfileInfo packets.

The standard library can retry a driver call after `driver.ErrBadConn`. Returning that signal after sending a write could repeat an operation whose outcome is unknown. The adapter reserves retry signaling for eligible pre-send failures with a usable context, or stale logical connections detected before execution. It preserves ambiguous errors and suppresses `ErrBadConn` from stream failures. [Errors and security](18-errors-and-security.md#decide-whether-to-retry)

The recorded benchmarks show the cost of the API choices for their specific workloads. The adapter's write case issues multiple statements, while its read case consumes one streaming query. [Compatibility and benchmarks](20-compatibility-and-benchmarks.md)

## Open a database handle

| Entry point | Behavior |
| --- | --- |
| `sqlcompat.OpenDB(client, opts...)` | Returns a `*sql.DB` over an existing client. |
| `sqlcompat.NewConnector(client, opts...)` | Returns a `driver.Connector` to pass to `sql.OpenDB`. The connector also implements `io.Closer`. |
| `sqlcompat.OpenConnectorDSN(dsn, opts...)` | Opens a client from a DSN and returns its connector. Pass it to `sql.OpenDB`. |
| `sqlcompat.Driver{Options: opts}` | Implements the driver entry points for DSNs. To use `sql.Open`, call `sql.Register("ckom", sqlcompat.Driver{})` once in your application, or register an instance with options. |

Close the `*sql.DB` when done. Connectors borrow an existing `*ckom.Client` by default and own a client they create from a DSN. `WithCloseClient(bool)` overrides ownership. A closed owning connector lets active connections finish before the last connection closes the client. The `database/sql` pool manages logical connections. The client manages the underlying HTTP connections and Native leases. [Pooling and failover](16-pooling-and-failover.md)

| Option | Effect |
| --- | --- |
| `WithClientOptions(opts ...ckom.Option)` | Configures the client opened from a DSN. Use it with DSN-based constructors. |
| `WithExecOptions(opts ...ckom.ExecOption)` | Sets default execution options for queries and commands. |
| `WithSettings(settings ckom.Settings)` | Sets connector-wide ClickHouse settings. |
| `WithUInt64OverflowError(true)` | Returns a conversion error for a `UInt64` greater than `math.MaxInt64`. |

## Bind and scan values

Use `sql.Named("id", value)` with `{id:UInt64}` to bind an explicit ClickHouse type. The adapter also accepts `@name`, `?`, and `$1` placeholders and infers their types from the input. A statement uses either named or positional parameters. Values travel as typed parameters through the underlying transport. Use an explicit `Nullable(T)` placeholder for a nil value, such as `cktype.Null[T]()`. A present `cktype.Option[T]` binds its inner value, and an unset option returns an error.

In `IN (...)` and `NOT IN (...)`, the adapter combines a list of two or more plain placeholders, such as `IN (?, ?)` or `NOT IN ($1, $2)`, into a single bound `Array(T)` parameter when all values are non-nil and have the same inferred scalar type. Lists with mixed types, nulls, or expressions keep their scalar bindings.

```go id="ch17-named-parameter" kind="program"
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func main() {
	connector, err := sqlcompat.OpenConnectorDSN(os.Getenv("CKOM_DSN"))
	if err != nil {
		log.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var id uint64
	err = db.QueryRowContext(ctx, "SELECT {id:UInt64}", sql.Named("id", uint64(42))).Scan(&id)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(id)
}
```

Set `CKOM_DSN` to an HTTP or Native DSN for your server. The query prints `42`. [Clients and transports](03-clients-and-transports.md)

| ClickHouse result | Value returned to `database/sql` |
| --- | --- |
| Signed integers through `Int64`, `UInt8`, `UInt16`, `UInt32` | `int64` |
| `UInt64` | `int64` through `math.MaxInt64`. Larger values return exact decimal text unless strict overflow handling is enabled. |
| `Float32`, `Float64`, `BFloat16`, `Bool` | Floating values become `float64`. Bool becomes `bool`. |
| `String`, `FixedString`, enums | Text, or bytes when the transport exposes bytes. |
| `Int128`, `UInt128`, `Int256`, `UInt256`, decimals, `UUID`, `IPv4`, `IPv6`, `Time`, `Time64` | Exact strings. Decimal output preserves scale. |
| `Date`, `Date32`, `DateTime`, `DateTime64` | `time.Time`. Dates represent midnight UTC. |
| Arrays, maps, tuples, and other composites | JSON text. Native maps retain an ordered entry list. Native `Variant` and `Dynamic` retain type/value tags. Pre-serialized JSON and opaque aggregate state text or bytes can pass through as strings. |
| SQL NULL | `nil`. Use a nullable destination such as `sql.NullString` when scanning. |

`Rows.ColumnTypes()` exposes the ClickHouse type name, Go scan type, and nullability when metadata is available. It also reports `FixedString` length and decimal precision and scale. `ScanType()` for `UInt64` describes a scan destination, while the driver still supplies one of the value forms above.

`RowsAffected()` uses `written_rows` from HTTP's `X-ClickHouse-Summary` when present. Otherwise it uses a positive row count from the client's result statistics. Native has no HTTP summary and often has no usable affected-row count. In that case `RowsAffected()` returns an error matching `errors.ErrUnsupported`. `LastInsertId()` is unsupported.

## Batch prepared inserts over Native TCP

Begin with `db.BeginTx(ctx, nil)` and prepare a single-row placeholder statement such as `INSERT INTO events (id, label) VALUES (?, ?)`. Each statement execution buffers one row. The adapter uses the schema returned by ClickHouse, including when the statement omits the column list. Commit sends the batch. Rollback or closing the driver connection discards buffered rows. Closing the prepared statement leaves its buffered rows available to commit.

A batch scope accepts one prepared INSERT shape over Native TCP with default transaction options. Queries, raw execution, and additional INSERT shapes return `ErrTransactionsUnsupported` inside this scope. ClickHouse applies its normal INSERT guarantees when the batch reaches the server. A failed commit can report an unknown outcome, so use the error's execution state when deciding whether to retry.

## Run non-transactional migrations

Use the ClickHouse dialect in goose with a `*sql.DB` from the adapter. Put `-- +goose NO TRANSACTION` at the top of each SQL migration so both directions run without `Begin`. Give goose separate statements to execute, and account for changes already applied if a later statement fails. [Goose SQL migrations](https://github.com/pressly/goose#sql-migrations)

```sql
-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE report_ids (id UInt64) ENGINE = MergeTree ORDER BY id;

-- +goose Down
DROP TABLE report_ids;
```

| Sentinel | Meaning |
| --- | --- |
| `ErrTransactionsUnsupported` | An operation is outside the Native insert batch contract. |
| `ErrUnsupportedValue` | A value cannot be bound or represented. |
| `ErrNilClient` | A constructor that wraps an existing client received nil. |
| `ErrClosed` | The connector is closed. A closed prepared statement also returns this error. |

Check wrapped sentinel errors with `errors.Is`. [DDL and migrations](12-ddl-and-migrations.md)
