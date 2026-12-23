# Examples guide

All 18 runnable examples in `examples/` use the v2 layered public packages (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckexec`, `ckexec/native`, `ckexec/ckhttp`, `ckexec/ckotel`). Every example supports offline SQL capture via `-capture-json`, offline race-checked unit tests, and tagged live E2E tests against ClickHouse.

## Run the examples

Run all offline example tests with the race detector (zero containers or server required):

```sh
GOWORK=off go test -count=1 -race ./examples/...
```

Capture deterministic JSON for any example with `-capture-json`:

```sh
GOWORK=off go run ./examples/decimal-sum -capture-json
```

Run the live tagged E2E suite against ClickHouse:

```sh
make test:e2e
# Or against an existing disposable ClickHouse instance:
CKOM_E2E=1 go test -tags=e2e -v ./examples/...
```

See [E2E guide](../../../e2e/README.md) for environment variables and credentials.

## Capture SQL offline

Because Layer 4 `ckexec.Executor` is an open interface, tests can record every compiled `query.CompiledPlan` offline with a few lines of Go and zero network I/O:

```go id="ch19-capture-pattern" kind="program"
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probeTable struct {
	schema.Table[probeTable, schema.CapPlain]
	ID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probeTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.String())
	d.Engine(schema.Memory())
})

type recorder struct{ plans []query.CompiledPlan }

func (r *recorder) Capabilities() ckexec.DriverCap   { return ckexec.CapNativeParams }
func (r *recorder) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (r *recorder) QueryBlocks(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return nil, ckexec.ErrNoRows
}
func (r *recorder) ExecPlan(_ context.Context, p query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	r.plans = append(r.plans, p)
	return ckexec.ExecSummary{}, nil
}

func main() {
	plan, err := query.InsertInto(probes).Row(probes.ID.Set("alpha")).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	rec := &recorder{}
	if _, err := ckexec.Run(context.Background(), rec, plan); err != nil {
		log.Fatal(err)
	}
	for _, p := range rec.plans {
		fmt.Println(p.Statement)
	}
}
```

## Core SQL and types

### Exact decimal totals

Sum active probe readings with `expr.Sum` + `.Cast(schema.Decimal(38, 5))` and scan exact `cktype.Decimal` results via `ckexec.Bind` + `QueryMapped`. [decimal-sum](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

### Literal search

Search a case-sensitive substring containing `%`, `_`, and `\` using `expr.Contains`, paired with a bound `DateTime64(3, 'UTC')` `time.Time` parameter. [literal-search](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->

### Trace list

Page through project traces with `expr.Opt`, `expr.Has`, stable ordering, and a separate `ckexec.Scalar[uint64]` count query derived from the immutable base query. [trace-list](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

### Website analytics

Group pageviews and exact distinct visitors by path in a half-open UTC window using `expr.Count()`, `expr.UniqExact(...)`, and `ckexec.ScanStructs`. [website-analytics](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## Joins and semi-structured data

### Left join

Keep unmatched probes under `join_use_nulls = 1`, lift right-side columns to 2-state `cktype.Nullable[string]` via `expr.Nullable`, and project `missions.ProbeID.IsNotNull()`. [left-join](../../../examples/left-join/README.md)

<!-- docgen:example name="left-join" -->

### ASOF price

Match each trade to the latest quote at or before the trade time with `AsofLeftJoin` and preserve exact `cktype.Nullable[cktype.Decimal]` prices. [asof-price](../../../examples/asof-price/README.md)

<!-- docgen:example name="asof-price" -->

### Support tickets

Build an open ticket queue using `Enum8` priority and status, normalized email, and typed `expr.JSONPath` extraction. [support-tickets](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

### Dynamic signals

Filter `Map(String, Float64)` scores with `expr.MapContains` and `expr.MapAt` to distinguish absent keys from explicit zero scores. [dynamic-signals](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

### Bluesky events

Group created commits by collection and project hinted JSON paths, dynamic string subtypes with `expr.JSONPath`, and full commit subobjects with `expr.JSONSubobject`. [bluesky-events](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## Batches and rollups

### Native TCP batch

Stream two columnar blocks over `ckexec/native` with `ckexec.NewInsertBlock`, Go 1.27 generic `ib.Col(col)`, `AppendSlice`, `Flush`, alignment validation + `Reset`, and `ckexec.StreamMapped` / `QueryMapped` reads. [native-tcp-batch](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

### Generated typed batch

Bind typed `InsertBlock` wrappers and `RowPlan` bindings over HTTP Native batches, exercising omitted server `DEFAULT` vs explicit `cktype.Some(...)` values. [codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

### CDC rollup

Resolve versioned orders and delete tombstones with `query.From(ordersCDC).Pipe(query.Final)` into `InsertInto(...).FromSelect(...)` daily revenue rollups. [cdc-rollup](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

### Usage metering

Feed a materialized view from synchronous event inserts and merge `AggregatingMergeTree` minute states via `expr.SumMerge` and `expr.Merge`. [usage-metering](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

### Request latency

Filter HTTP 2xx requests into a materialized view and merge count, average, and exact quantile states via `expr.Merge`. [request-latency](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

## Observability and resilience

### Query plugins

Compose a custom `ckexec.QueryPlugin`, `ckexec.NewSlogPlugin`, and `ckotel.NewMetricsPlugin` across an HTTP temporary-table session. [query-plugins](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

### OpenTelemetry tracing

Create child spans with `ckexec/ckotel`, propagate W3C `traceparent` headers over HTTP, and correlate `trace_id`/`span_id` in `log/slog` records. [otel-tracing](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

### Session temporary table

Stage two temporary tables in `ckexec.RunInSession`, join them through a `query.CTE` to a permanent lookup table, and verify visibility isolation and LIFO cleanup. [session-temp-table](../../../examples/session-temp-table/README.md)

<!-- docgen:example name="session-temp-table" -->

### Pool failover

Fail over automatically past a closed port with `ckhttp.FailoverInOrder` and route around an HTTP 503 endpoint using `client.Ping`. [pool-failover](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
