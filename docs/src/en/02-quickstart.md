# Quickstart

Create a temporary ClickHouse table, insert two measurements, and read an exact decimal total. The program prints the compiled SQL before it sends the query and uses a single session for the three database operations.

## Run the example

Save the program as `main.go` in the module from [Installation](01-installation.md) and run `go run .`. The default URL is `http://127.0.0.1:8123`. Set `CKOM_DSN` to use another ClickHouse endpoint or credentials. Use an account with permission to create and drop temporary tables and read and write their rows.

1. Define a `Memory` table with `NewTableBuilder` and `AddColumn`. Use the bound column handles to build inserts and queries. This table stores the measurement as `Decimal(20, 5)` and the timestamp as `DateTime64(3, 'UTC')`.
2. Set up the client with `OpenDSN`. For structured connection fields, the equivalent local setup is `ckom.Open(ckom.Config{Host: "http://127.0.0.1:8123"})`. Both return a client and an error. [Clients and transports](03-clients-and-transports.md)
3. Use `RunInSession` to create the temporary table and execute `Insert(...).Values(...).Exec(...)` on the session. `Value` pairs a writable column with a Go value of the matching type.
4. Filter and group the rows, calculate `fn.SumDecimal`, and use `Select2` to get a typed pair. Inspect `ToSQL` offline, then execute `All` with the session that owns the table.

```go id="ch02-temporary-decimal-sum" kind="program"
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

	builder := ckom.NewTableBuilder("quickstart_measurements", ckom.NewMemory())
	probe := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(builder, ckom.Column("signal", ckom.Decimal(20, 5)))
	recordedAt := ckom.AddColumn(builder, ckom.Column("recorded_at", ckom.DateTime64(3, "UTC")))
	measurements := builder.Build(ckom.TableOptions{Temporary: true})

	client, err := ckom.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	start := cktype.MustParseDateTime64("2026-01-01T00:00:00.000Z", 3)
	total := ckom.As(fn.SumDecimal(signal), "total")
	query := ckom.From(measurements).
		Where(ckom.Gte(recordedAt, start)).
		GroupBy(probe).
		OrderBy(ckom.Asc(probe)).
		Select2(probe, total)
	compiled, err := query.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(compiled.Statement)

	type result = ckom.Row2[string, cktype.Decimal]
	var cleanupErr error
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]result, error) {
		if err := session.CreateTemporaryTable(ctx, measurements); err != nil {
			return nil, err
		}
		insert := ckom.Insert(measurements).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("1.10001")), ckom.Value(recordedAt, start)).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("2.20002")), ckom.Value(recordedAt, start))
		if err := insert.Exec(ctx, session); err != nil {
			return nil, err
		}
		return query.All(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) {
		cleanupErr = errors.Join(errs...)
	}))
	if err := errors.Join(err, cleanupErr); err != nil {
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

After printing the statement with its bound timestamp placeholder, the program prints the following result.

```text
alpha 3.30003
```

The repository example also selects the aggregate's ClickHouse type. Its capture shows the create, insert, select, and cleanup requests. [Decimal sum example](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

## Mental model

- Schema definitions describe tables and columns independently of the client. An unqualified table uses the current database. Use a database-qualified definition when a query needs a specific database.
- Use the builder for typed projections, conditions, and inserts. Use `cksql` to compose SQL fragments and bind values when you need syntax outside the builder. [Raw SQL with cksql](13-raw-sql-cksql.md)
- `RunInSession` keeps operations in the same ClickHouse session and tracks temporary tables for cleanup. SQL transaction semantics such as rollback do not apply to the callback. [Sessions and temporary tables](11-sessions-and-temp-tables.md)
- A left join can produce missing values on its right side. The typed join helpers use SQL-style null semantics by default. Use `JoinedNullable` to project right-side values as `cktype.Option[T]`, or `JoinedPtr` to scan into a pointer. [Joins and nullability](08-joins-and-nullability.md)
- Decoding preserves values that could lose precision through a floating-point conversion. Decimal results use `cktype.Decimal`, wide integers have dedicated value types, and typed scans report incompatible conversions. [Types and values](05-types-and-values.md)
