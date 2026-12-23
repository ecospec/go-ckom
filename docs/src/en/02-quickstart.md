# Quickstart

Define a temporary ClickHouse table as a Go struct, insert two decimal measurements, and query an exact `Decimal` total inside a single pinned session. The program prints the parameterized SQL before contacting ClickHouse and drops the temporary table automatically on session exit.

## Run the example

Save this as `main.go` in the module from [Installation](01-installation.md) and run `go run .`. The default URL is `http://127.0.0.1:8123`. Set `CKOM_DSN` to use another ClickHouse HTTP(S) endpoint or credentials. Use an account permitted to create and drop temporary tables.

1. Declare `measurementsTable` embedding `schema.Table[measurementsTable, schema.CapPlain]` and construct it with `schema.DefineTemporary`. Column descriptors (`schema.String()`, `schema.Decimal(20, 5)`, `schema.DateTime64(3, "UTC")`) live in `schema`; `DateTime64` binds directly to Go `time.Time`.
2. Open a built-in HTTP(S) client with `ckhttp.OpenDSN` (or `ckhttp.Open(ckhttp.Config{...})` for structured configuration, or `native.OpenDSN` for Native TCP). [Clients and transports](03-clients-and-transports.md)
3. Build an immutable `query.From(measurements)` query using `expr.Sum(measurements.Signal).As("total")`. Context-aware alias rendering emits `` `total` `` automatically in `ORDER BY` with zero `.Ref()` boilerplate. Inspect `plan.Statement` offline with `ToSQL()`.
4. Run the temporary-table workflow inside `ckexec.RunInSession`. Create the temporary table with `session.CreateTemporaryTable`, execute `query.InsertInto(...).Row(...).ToSQL(...)` via `ckexec.Run`, and hydrate results with `ckexec.ScanStructs`.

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

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type measurementsTable struct {
	schema.Table[measurementsTable, schema.CapPlain]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
}

var measurements = schema.DefineTemporary("quickstart_measurements", func(t *measurementsTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	d.Engine(schema.Memory())
})

type probeTotal struct {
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

	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	total := expr.Sum(measurements.Signal).As("total")
	q := query.From(measurements).
		Select(measurements.ProbeID, total).
		Where(measurements.RecordedAt.Gte(start)).
		GroupBy(measurements.ProbeID).
		OrderBy(total.Desc(), measurements.ProbeID.Asc())

	plan, err := q.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(plan.Statement)

	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, session *ckexec.Session) ([]probeTotal, error) {
		if err := session.CreateTemporaryTable(ctx, measurements); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(measurements).
			Row(measurements.ProbeID.Set("alpha"), measurements.Signal.Set(cktype.MustParseDecimal("1.10001")), measurements.RecordedAt.Set(start)).
			Row(measurements.ProbeID.Set("alpha"), measurements.Signal.Set(cktype.MustParseDecimal("2.20002")), measurements.RecordedAt.Set(start)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, insPlan); err != nil {
			return nil, err
		}
		res, err := ckexec.ScanStructs[probeTotal](ctx, session, q)
		return res.Rows, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) {
		cleanupErr = errors.Join(errs...)
	}))
	if err := errors.Join(err, cleanupErr); err != nil {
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

After printing the parameterized statement with its `{ckp_1:DateTime64(3, 'UTC')}` placeholder, the program prints:

```text
alpha 3.30003
```

The repository example also projects `toTypeName(total)` and captures the create, insert, select, and drop statements. [Decimal sum example](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

## Mental model

- **Builder and execution are strictly separated**: `schema`, `expr`, and `query` hold no client, pool, or context. Compile to a `query.CompiledPlan` offline, then pass `ctx` and any Layer 4 `ckexec.Executor` (`*native.Client`, `*ckhttp.Client`, `*ckexec.Session`, `*ckexec.Tx`, `*stdsql.Wrapper`, or `contrib/` drivers) when executing.
- **Compile-time safety without codegen**: Table structs embed `schema.Table[Self, C]` where `C` (`CapPlain`, `CapMergeTree`, or `CapFinalizable`) gates `Pipe(query.Final)`, `Pipe(query.Prewhere, ...)`, and `Pipe(query.Sample, ...)`. Column roles (`Col`, `ComputedCol`, `EphemeralCol`) prevent writes to computed columns and reads from ephemeral columns at compile time.
- **Raw SQL stays statically bounded**: Use `cksql.SQL` (compile-time string constants) or `cksql.Embed(embed.FS, ...)` (compiler-sealed embedded files) whenever ClickHouse syntax falls outside the builder. [Raw SQL with cksql](13-raw-sql-cksql.md)
- **Sessions and transactions are explicit**: `ckexec.RunInSession` pins transport affinity and cleans up temporary tables in LIFO order. Explicit ClickHouse transactions (`s.RunInTx` / `s.BeginTx`) are scoped strictly to `*ckexec.Session` and follow ClickHouse's experimental transaction rules rather than pretending to be general OLTP ACID. [Sessions and temporary tables](11-sessions-and-temp-tables.md)
- **Outer-join nullability is explicit**: `LeftJoin`, `RightJoin`, `FullJoin`, and `AsofLeftJoin` force `join_use_nulls = 1` by default and audit projections for unhandled nullable columns. Lift right-side columns with `expr.Nullable(col)` (2-state `cktype.Nullable[T]`), apply a 1-call barrier such as `expr.IfNull(col, fallback)`, or opt into ClickHouse default values with `.JoinUseDefaults()`. [Joins and nullability](08-joins-and-nullability.md)
- **Exact precision by default**: `cktype.Decimal`, `Int128/256`, `UInt128/256`, `Date`/`Date32`, `Ticks64`, and `UUID` avoid lossy float conversions. [Types and values](05-types-and-values.md)
