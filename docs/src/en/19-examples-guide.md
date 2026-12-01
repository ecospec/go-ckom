# Examples guide

Run the examples to see the public API build, send, and scan ClickHouse queries. All 18 commands support an offline SQL capture. Their tagged tests run the workflows against a live server, with each example's README describing its inputs and setup.

## Run the examples

From the repository root, run the offline tests with the race detector. These tests require no ClickHouse server.

```sh
go test -count=1 -race ./examples/...
```

Capture deterministic JSON for any example with `go run ./examples/<dir> -capture-json`. For example, the following command prints the requests from the Decimal report.

```sh
go run ./examples/decimal-sum -capture-json
```

Use the Docker harness for live tests, or point the tagged tests at an existing disposable ClickHouse instance. Set `CKOM_E2E_HTTP_URL`, `CKOM_E2E_NATIVE_ADDR`, `CKOM_E2E_USER`, and `CKOM_E2E_PASSWORD` for that instance. The Native TCP batch example needs the Native address. Several tests create and drop disposable databases. [E2E guide](../../../e2e/README.md)

```sh
make e2e
# With live endpoints and credentials already configured:
CKOM_E2E=1 go test -tags=e2e -v ./examples/...
```

## Capture SQL offline

Wrap a transport with `ckom.NewRecordingTransport` to inspect what the client sends. This program uses a nil inner transport to acknowledge a command offline and prints its SQL. Examples that scan rows can wrap a scripted transport or a local HTTP fixture to supply a response.

```go id="ch19-capture-pattern" kind="program"
package main

import (
	"context"
	"fmt"
	"log"

	ckom "github.com/MunMunMiao/go-ckom"
)

func main() {
	recorder := ckom.NewRecordingTransport(nil)
	client, err := ckom.Open(ckom.Config{
		Protocol:  ckom.ProtocolHTTP,
		Transport: recorder,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	if err := client.Exec(context.Background(), "SELECT 1"); err != nil {
		log.Fatal(err)
	}
	for _, request := range recorder.Requests() {
		fmt.Println(request.SQL)
	}
}
```

## Core SQL and types

### Exact decimal totals

Sum active probe readings with `fn.SumDecimal` and scan an exact `Decimal(38, 5)` result. [decimal-sum](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

### Literal search

Search a case-sensitive substring containing wildcard characters and a backslash, with a separate UTC timestamp parameter. [literal-search](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->

### Trace list

Page through project traces with optional filters, stable ordering, and a separate count of all filtered rows. [trace-list](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

### Website analytics

Group pageviews and exact distinct visitors by path in a half-open UTC window. [website-analytics](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## Joins and semi-structured data

### Left join

Keep unmatched probes and use nullable values and a match marker to distinguish missing missions from matched empty names. [left-join](../../../examples/left-join/README.md)

<!-- docgen:example name="left-join" -->

### ASOF price

Match each trade to the most recent quote at or before the trade time and preserve exact decimal prices. [asof-price](../../../examples/asof-price/README.md)

<!-- docgen:example name="asof-price" -->

### Support tickets

Build an open ticket queue using enum-backed priority and status, normalized email, and a typed JSON plan path. [support-tickets](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

### Dynamic signals

Filter model scores in a Map by key and threshold. Combine key existence with lookup to distinguish absent and zero scores. [dynamic-signals](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

### Bluesky events

Group created commits by collection and project hinted JSON paths, dynamically typed post text, and commit subobjects. [bluesky-events](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## Batches and rollups

### Native TCP batch

Flush two columnar blocks through one Native insert, roll back a partial row with a batch checkpoint, and stream the inserted rows back. [native-tcp-batch](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

### Generated typed batch

Generate a batch inserter and row structs, then write Native-format batches over HTTP with omitted or explicit quantities. [codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

### CDC rollup

Resolve versioned orders and delete tombstones with `FINAL`, then roll up the surviving records through `INSERT SELECT`. [cdc-rollup](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

### Usage metering

Feed a materialized view from synchronous event inserts and merge per-minute count and sum states. [usage-metering](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

### Request latency

Filter successful requests in a materialized view and merge average and exact quantile states for latency reports. [request-latency](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

## Observability and resilience

### Query plugins

Record query lifecycle events and correlate structured logs across an HTTP session report. [query-plugins](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

### OpenTelemetry tracing

Create child spans through the root telemetry adapter, propagate sampled W3C context, and collect latency samples. [otel-tracing](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

### Session temporary table

Join session-local staging rows to a permanent lookup and check temporary table visibility and cleanup. [session-temp-table](../../../examples/session-temp-table/README.md)

<!-- docgen:example name="session-temp-table" -->

### Pool failover

Use an alternate HTTP endpoint on a pre-send dial failure and choose a healthy endpoint at the application level after a 503. [pool-failover](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
