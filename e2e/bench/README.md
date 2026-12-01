# go-ckom benchmarks

This standalone module uses Go 1.27 and replaces go-ckom with the repository checkout. The comparison driver's dependencies live in this module.

## Offline

From the repository root:

```sh
cd e2e/bench
GOWORK=off go mod tidy
GOWORK=off go vet ./...
GOWORK=off go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -benchmem ./...
```

Use a slash-separated filter to run one case:

```sh
GOWORK=off go test -run='^$' -bench='^BenchmarkOfflineRowBinderDecode$/^Native$' -benchmem ./...
```

The decode benchmarks replay prebuilt JSON and Native responses with 1,024 rows each. The TypedBatch benchmark builds and serializes 10,000 rows per iteration.

## Live ClickHouse

From `e2e/bench`, point the benchmarks at an existing ClickHouse server. Set either endpoint or both. Each sub-benchmark skips when its endpoint is unset.

```sh
export CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000
export CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123
export CKOM_BENCH_DATABASE=default  # Optional, defaults to default
export CKOM_BENCH_USER=default      # Optional, defaults to default
export CKOM_BENCH_PASSWORD=''        # Optional, defaults to empty

GOWORK=off go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchmem ./...
```

For one Native write case or the HTTP sqlcompat read case:

```sh
GOWORK=off go test -run='^$' -bench='^BenchmarkLiveWrite100k$/^go-ckom$/^Native-TypedBatch$' -benchmem ./...
GOWORK=off go test -run='^$' -bench='^BenchmarkLiveRead100k$/^go-ckom$/^sqlcompat$/^HTTP$' -benchmem ./...
```

Run the skip check with both endpoints unset:

```sh
env -u CKOM_BENCH_NATIVE_ADDR -u CKOM_BENCH_HTTP_URL GOWORK=off \
  go test -v -run='^$' -bench='^BenchmarkLive' -benchtime=1x ./...
```

Each operation writes or reads 100,000 rows. Write cases create and drop their own session-scoped `ENGINE = Null` table. The benchmark user needs permission to create temporary tables and insert into them. The sqlcompat write cases execute 100 prebuilt statements of 1,000 rows each. The read cases run the same projection from `numbers(100000)`. RowBinder and ScanStructs materialize a slice. The other cases scan one row at a time, with sqlcompat scanning the array and decimal as text. Setup, fixture generation, and table cleanup are outside the timed loops. Compare `rows/s`, `B/op`, and `allocs/op` on the same server and client machine.
