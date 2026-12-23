# go-ckom benchmarks

Run the five-library comparison from the repository root with Go 1.27+, Bash, and either Docker Compose or an external ClickHouse server (`CKOM_E2E_EXTERNAL=1`). All competitor dependencies are pinned in the isolated `e2e/bench` submodule (`replace github.com/ecospec/go-ckom => ../..`). The root module retains its zero-external-dependency graph.

```sh
make bench
# Equivalent (Docker Compose):
bash ./e2e/bench/run.sh

# External ClickHouse server:
CKOM_E2E_EXTERNAL=1 \
CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000 \
CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123 \
CKOM_BENCH_DATABASE=default \
CKOM_BENCH_USER=default \
CKOM_BENCH_PASSWORD='' \
bash ./e2e/bench/run.sh
```

In Compose mode, the runner starts ClickHouse 26.3 in a unique Compose project using loopback ports assigned by Docker, checks both endpoints, prints the full output and log path, and removes containers, networks, and volumes on exit. With `CKOM_E2E_EXTERNAL=1`, it skips Docker lifecycle management and probes the supplied `CKOM_BENCH_*` (or `CKOM_E2E_*`) endpoints directly. It runs offline cases with `-benchtime=100ms -count=5` and live cases with `-benchtime=3x -count=3`, using `GOWORK=off` and `-benchmem`.

## Clients and workload

| Library | Version |
| --- | --- |
| go-ckom (v2 layered: `schema`, `expr`, `query`, `cksql`, `ckexec`, `ckexec/native`, `ckexec/ckhttp`, `ckexec/stdsql`) | Local checkout via `replace => ../..` |
| `github.com/ClickHouse/ch-go` | `v0.76.0` |
| `github.com/ClickHouse/clickhouse-go/v2` | `v2.52.0` |
| `github.com/uptrace/go-clickhouse` | `v0.3.1` |
| `gorm.io/driver/clickhouse` | `v0.7.0`, with `gorm.io/gorm v1.31.2` and the same `clickhouse-go/v2` pin |

### Offline benchmarks (`bench_offline_test.go`)

- `BenchmarkOfflineDecimalParse`: `cktype.ParseDecimal`, `Decimal.Add`, and `DecimalSpec.AppendBinary`.
- `BenchmarkOfflineSQLCompile`: `schema.Define` + `CreateDDL`, `query.FromCTE` + `LeftJoin` + `expr.Sum` + `expr.Nullable` + `ToSQL`, `query.InsertInto(...).Row(...).ToSQL`, `query.InsertInto(...).BatchSpec`, and `cksql.SQL(...).ToSQL`.
- `BenchmarkOfflineHTTPDecode`: replays prebuilt 1,024-row `JSON` and `Native` payloads through `ckexec/ckhttp` with an in-process `http.RoundTripper` across `ckexec.ReadInto` (reusing `[]benchmarkRow` capacity), `ckexec.ScanStructs`, and `ckexec.ReadBlocks` + `ckexec.ColSlice`.
- `BenchmarkOfflineMemBlockDecode`: pure Layer 4 columnar hydration over `ckexec.MemBlock` comparing `ckexec.ReadPlanInto`, `ckexec.ScanPlanStructs`, and `ckexec.ReadPlanBlocks` + `ckexec.ColSlice`.
- `BenchmarkOfflineInsertBlockReuse`: 10,000-row `ckexec.NewInsertBlock` + `ColWriter.AppendSlice` buffer reuse (`SliceReuse`) and end-to-end `ckexec/ckhttp` Native stream serialization (`HTTPNativeSerialize`).
- `BenchmarkOfflineLZ4CityHash`: 233 KB SQL payload roundtripping through `ckexec/ckhttp` with LZ4 request/response framing and CityHash128 checksum validation.

### Live benchmarks (`bench_live_test.go`)

Each live operation writes or consumes the same 100,000 deterministic rows in a disposable `Memory` table (`id UInt64, label String, delta Int64, weight Float64, event_at DateTime('UTC')`). Write cases each allocate a disposable table, warm up once, verify `count()` and `TRUNCATE TABLE` outside the timer, and measure throughput (`rows/s`) and allocations. Read cases query the same five columns from one prefilled table and verify the row count.

- Writes:
  - `go-ckom/Native-InsertBlock`: `ckexec/native` with `ckexec.NewInsertBlock` + `ColWriter.AppendSlice`
  - `go-ckom/Native-InsertBlock-Rows`: `ckexec/native` with `ckexec.NewInsertBlock` + per-row `ColWriter.Append`
  - `go-ckom/Native-InsertStructs`: `ckexec/native` with `ckexec.InsertStructs`
  - `go-ckom/HTTP-Native`: `ckexec/ckhttp` with `ckexec.NewInsertBlock` + `ColWriter.AppendSlice`
  - `go-ckom/HTTP-JSONEachRow`: `ckexec/ckhttp` with `InsertJSONEachRowStream` streaming NDJSON over `io.Pipe`
  - `go-ckom/stdsql-Native-TxBatch`: `ckexec/stdsql.OpenDB` over `ckexec/native` using `BeginTx` + `PrepareContext` + `ExecContext` + `Commit`
  - `go-ckom/stdsql-Values`: `ckexec/stdsql.OpenDB` over `ckexec/native` executing 100 multi-row `VALUES` statements of 1,000 rows each
  - Competitors: `ch-go/Proto`, `ch-go/Proto-LZ4`, `clickhouse-go-v2/Native-Batch`, `clickhouse-go-v2/AppendStruct`, `clickhouse-go-v2/OpenDB`, `uptrace-go-clickhouse/Insert`, `gorm-clickhouse/CreateInBatches`
- Reads:
  - `go-ckom/Native-ReadInto`: `ckexec/native` with pre-bound `ckexec.Bind` + `ckexec.ReadInto` reusing slice capacity
  - `go-ckom/Native-ReadBlocks`: `ckexec/native` with zero-copy `ckexec.ReadBlocks` + `ckexec.ColSlice`
  - `go-ckom/Native-ScanStructs`: `ckexec/native` with `ckexec.ScanStructs`
  - `go-ckom/HTTP-Native`: `ckexec/ckhttp` (`DefaultFormat: "Native"`) with `ckexec.ReadInto`
  - `go-ckom/HTTP-JSON`: `ckexec/ckhttp` (`DefaultFormat: "JSON"`) with `ckexec.ReadInto`
  - `go-ckom/stdsql-Native`: `ckexec/stdsql.OpenDB` over `ckexec/native` scanning rows via `database/sql`
  - Competitors: `ch-go/Proto`, `ch-go/Proto-LZ4`, `clickhouse-go-v2/Native-Query`, `clickhouse-go-v2/Native-Select`, `clickhouse-go-v2/OpenDB`, `uptrace-go-clickhouse/Select`, `gorm-clickhouse/Find`

## Run selected benchmarks

Run offline benchmarks and compilation checks directly from `e2e/bench`:

```sh
cd e2e/bench
GOWORK=off go test -run='^$' -bench=. -benchtime=1x -benchmem .
GOWORK=off go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -count=5 -benchmem .
GOWORK=off go test -tags=e2e -c -o /dev/null .
GOWORK=off go vet ./...
```

To run live benchmarks against an existing ClickHouse instance without `run.sh`, export `CKOM_BENCH_*` (or `CKOM_E2E_*`) variables and run:

```sh
export CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000
export CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123
export CKOM_BENCH_DATABASE=default
export CKOM_BENCH_USER=default
export CKOM_BENCH_PASSWORD=''
GOWORK=off go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchtime=3x -count=3 -benchmem .
```

An individual case can be selected with an anchored filter for each slash-separated component:

```sh
GOWORK=off go test -run='^$' -bench='^BenchmarkLiveWrite100k$/^go-ckom$/^Native-InsertBlock$' -benchtime=3x -count=3 -benchmem .
```

## Historical v1 baseline artifacts

The saved logs under `results/` record earlier v1 runs on Apple M1 Max (`darwin/arm64`, Go `1.27.4`, ClickHouse `26.3.77.6` at revision `5877eb6` and baseline `9c32cfa`) for historical reference:

- [v1 live & offline sample log](results/phase4.txt)
- [v1 offline baseline output](results/offline-baseline.txt)
