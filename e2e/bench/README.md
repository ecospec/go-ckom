# go-ckom benchmarks

Run the five-library comparison from the repository root with Go 1.27+, Bash, Docker Compose, and curl. All competitor dependencies are pinned in the isolated `e2e/bench` module. The root module retains its standard-library-only dependency graph.

```sh
make bench
# Equivalent:
bash ./e2e/bench/run.sh
```

The runner starts ClickHouse 26.3 in a unique Compose project using loopback ports assigned by Docker. It checks both endpoints, prints the full output and the path to its log, and removes the project's containers, network, and volumes on exit. It runs offline cases with `-benchtime=100ms -count=5` and live cases with `-benchtime=3x -count=3`. Both commands use `GOWORK=off` and `-benchmem`.

## Clients and workload

| Library | Version |
| --- | --- |
| go-ckom | Local checkout via `replace => ../..`. Measured library revision `5877eb6`. |
| `github.com/ClickHouse/ch-go` | `v0.76.0` |
| `github.com/ClickHouse/clickhouse-go/v2` | `v2.52.0` |
| `github.com/uptrace/go-clickhouse` | `v0.3.1` |
| `gorm.io/driver/clickhouse` | `v0.7.0`, with `gorm.io/gorm v1.31.2` and the same `clickhouse-go/v2` pin |

Each live operation writes or consumes the same 100,000 deterministic rows. The `Memory` table schema is `id UInt64, label String, delta Int64, weight Float64, event_at DateTime('UTC')`. The write cases each have a disposable table. The read cases query the same five columns from one prefilled table. Each case warms up with a complete operation. Writes check `count()` and truncate outside the timer after the warmup and after every measured batch. Reads consume every result and verify their row count. The results cover the local network and in-memory ingestion or retrieval. They exclude disk persistence and MergeTree merges.

- Writes start from generated Go data. TypedBatch copies plain typed slices. ch-go shares the numeric slices and fills its string and timestamp buffers within each timed operation, reusing capacity. HTTP JSONEachRow starts from prebuilt maps. The `sqlcompat-Values` path builds and executes 100 statements of 1,000 rows each in the timed operation. Both `database/sql` batch adapters prepare an insert in a transaction and submit it at commit. GORM runs one `CreateInBatches` batch of 100,000 rows.
- Reads do the work of their respective APIs. ch-go decodes full blocks into reusable column buffers and counts rows in the callback. Native Query and `database/sql` scan per row into a reusable destination. RowBinder, ScanStructs, Native Select, Uptrace Select, and GORM Find retain a full slice of row structs. HTTP JSON also materializes the row slice.
- Wire compression is disabled for the main live paths. The ch-go `Proto-LZ4` cases show the effect of enabling LZ4 for that client on the same fixture.

## Run selected benchmarks

From the repository root, enter the benchmark module. Offline cases replay prebuilt 1,024-row JSON and Native fixtures, build and serialize a 10,000-row TypedBatch, and measure Decimal operations and an IR compilation. The frame case sends 233,472 bytes through the public HTTP transport with LZ4 enabled in both directions. An in-process RoundTripper echoes the frame. The transport validates its CityHash128 and decompresses it, and the benchmark verifies the returned bytes.

```sh
cd e2e/bench
GOWORK=off go mod tidy
GOWORK=off go test -c ./...
GOWORK=off go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -count=5 -benchmem ./...
```

To use an existing ClickHouse instance, point both endpoints at the same disposable database. The benchmark user needs permission to create, drop, truncate, write, and read its benchmark tables. Omit an endpoint to skip cases for that transport.

```sh
export CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000
export CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123
export CKOM_BENCH_DATABASE=default
export CKOM_BENCH_USER=default
export CKOM_BENCH_PASSWORD=''
GOWORK=off go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchtime=3x -count=3 -benchmem ./...
```

An individual case can be selected with an anchored filter for each slash-separated component.

```sh
GOWORK=off go test -run='^$' -bench='^BenchmarkLiveWrite100k$/^go-ckom$/^Native-TypedBatch$' -benchtime=3x -count=3 -benchmem ./...
```

## Recorded environment

The recorded run used Go `1.27.4` on Apple M1 Max (`darwin/arm64`, 10 logical CPUs and 32 GiB RAM), macOS `27.2.1` (`26B131`), and Docker Desktop Engine `29.9.3` with 10 CPUs and 8,319,438,848 bytes reported by Docker. Compose was `v5.7.1`. ClickHouse reported `26.3.77.6`, Native revision `54584`, and timezone `UTC` on both endpoints. The image ran on `linux/arm64`. The benchmark process used `GOMAXPROCS=10`.

Set the image reference to reproduce this server patch if the `26.3` tag moves.

```sh
CKOM_BENCH_CLICKHOUSE_IMAGE=clickhouse/clickhouse-server@sha256:87196df3ffd59b4dc2652951cca8f7e4ba11440e5a261964603bac49d6ddccdf make bench
```

The tables select the sample with the median `ns/op` for each case and report its other metrics from the same sample. [Full benchmark output and environment](results/phase4.txt)

## Offline before and after optimization

The baseline is `9c32cfa`, immediately before the performance series beginning at `21b5ec6`. Both revisions use the same offline benchmark source, Go version, and five-sample flags. The optimized column uses the checkout's library at `5877eb6`. [Full offline baseline output](results/offline-baseline.txt)

| Offline case | ns/op baseline → optimized | B/op baseline → optimized | allocs/op baseline → optimized |
| --- | ---: | ---: | ---: |
| `DecimalParse/Parse` | 21.32 → 17.10 | 0 → 0 | 0 → 0 |
| `DecimalParse/Add` | 13.50 → 12.85 | 0 → 0 | 0 → 0 |
| `DecimalParse/AppendBinary` | 59.53 → 4.561 | 80 → 0 | 4 → 0 |
| `IRCompile` | 51,065 → 13,501 | 36,456 → 15,013 | 356 → 95 |
| `RowBinderDecode/JSON` | 9,203,865 → 1,060,606 | 6,199,543 → 942,506 | 105,808 → 187 |
| `RowBinderDecode/Native` | 6,697,463 → 331,480 | 5,190,848 → 529,126 | 75,868 → 173 |
| `TypedBatchBuild` | 6,468,796 → 307,452 | 8,744,706 → 491,757 | 230,296 → 28 |
| `LZ4CityHash` | 1,747,967 → 1,617,812 | 1,955,802 → 1,079,795 | 215 → 178 |

`git diff --shortstat 5877eb6^ 5877eb6` counted 45 files, 622 inserted lines, and 847 deleted lines, a net reduction of 225 lines in the consolidation commit. The full `9c32cfa..5877eb6` range counted 111 files, 6,605 inserted lines, and 4,423 deleted lines, a net addition of 2,182 lines. These are all tracked lines, including tests and documentation.

To run the current offline cases against the baseline from the repository root, use a detached worktree and an alternate module file. The checkout's pinned dependencies stay the same.

```sh
scratch=$(mktemp -d)
git worktree add --detach "$scratch/source" 9c32cfa
cp e2e/bench/go.mod "$scratch/baseline.mod"
cp e2e/bench/go.sum "$scratch/baseline.sum"
(
  cd e2e/bench
  export GOWORK=off
  go mod edit -modfile="$scratch/baseline.mod" -replace="github.com/MunMunMiao/go-ckom=$scratch/source"
  go test -modfile="$scratch/baseline.mod" -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -count=5 -benchmem ./...
)
git worktree remove "$scratch/source"
```

## Live writes of 100,000 rows

| Case | rows/s | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| `go-ckom/Native-TypedBatch` | 1,293,266 | 77,323,625 | 4,626,018 | 188 |
| `go-ckom/Native-BatchWriter` | 968,686 | 103,232,625 | 29,702,986 | 487,253 |
| `go-ckom/HTTP-Native` | 985,512 | 101,470,097 | 29,814,770 | 487,492 |
| `go-ckom/HTTP-JSONEachRow` | 67,439 | 1,482,824,055 | 21,728,152 | 1,800,353 |
| `go-ckom/sqlcompat-Native-TxBatch` | 817,533 | 122,319,208 | 55,305,138 | 787,294 |
| `go-ckom/sqlcompat-Values` | 15,388 | 6,498,404,139 | 37,764,237 | 601,382 |
| `ch-go/Proto` | 1,179,543 | 84,778,583 | 8,992 | 102 |
| `ch-go/Proto-LZ4` | 1,366,468 | 73,181,361 | 9,304 | 99 |
| `clickhouse-go-v2/Native-Batch` | 1,100,826 | 90,840,875 | 42,806,192 | 587,340 |
| `clickhouse-go-v2/AppendStruct` | 964,334 | 103,698,472 | 42,910,298 | 600,408 |
| `clickhouse-go-v2/OpenDB` | 900,801 | 111,012,305 | 76,406,160 | 987,346 |
| `uptrace-go-clickhouse/Insert` | 1,153,230 | 86,712,958 | 36,604,064 | 100,189 |
| `gorm-clickhouse/CreateInBatches` | 701,343 | 142,583,597 | 96,722,370 | 1,100,459 |

## Live reads of 100,000 rows

| Case | rows/s | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| `go-ckom/Native-RowBinder` | 952,239 | 105,015,680 | 367,380,450 | 504,813 |
| `go-ckom/Native-ScanStructs` | 2,477,912 | 40,356,555 | 64,624,834 | 1,814 |
| `go-ckom/HTTP-JSON` | 470,970 | 212,327,917 | 424,961,784 | 504,812 |
| `go-ckom/sqlcompat-Native` | 1,303,808 | 76,698,431 | 61,770,400 | 1,568,986 |
| `ch-go/Proto` | 4,414,153 | 22,654,403 | 6,856 | 91 |
| `ch-go/Proto-LZ4` | 9,007,792 | 11,101,500 | 7,672 | 92 |
| `clickhouse-go-v2/Native-Query` | 3,419,128 | 29,247,222 | 15,448,978 | 200,203 |
| `clickhouse-go-v2/Native-Select` | 1,980,446 | 50,493,681 | 58,760,781 | 400,233 |
| `clickhouse-go-v2/OpenDB` | 2,287,352 | 43,718,667 | 28,144,688 | 1,187,139 |
| `uptrace-go-clickhouse/Select` | 2,711,562 | 36,879,111 | 45,038,984 | 300,195 |
| `gorm-clickhouse/Find` | 1,146,667 | 87,209,305 | 69,898,386 | 1,787,266 |

### Native path observations

TypedBatch and uncompressed ch-go Proto handled 1,293,266 and 1,179,543 rows/s respectively. The ch-go path carries typed input and reuses encoding buffers across operations, while TypedBatch owns a new batch and its copied column data on each operation. For row materialization, compare go-ckom ScanStructs (2,477,912 rows/s) with clickhouse-go Native Select (1,980,446 rows/s). The Proto and Native Query readers do less result materialization.

RowBinder recorded 504,813 allocations per operation versus 1,814 for ScanStructs. RowBinder invokes the callback and validates its binding for each row. Passing concrete table columns through `Bind`'s expression interface boxes them in this fixture. `ScanStructs` uses a cached field mapping, and the row binder preserves each callback's row and binding state. These paths identify allocation work worth measuring separately.

The first live attempt exposed a missing model alias in the benchmark's Uptrace SELECT. ClickHouse returned `` DB::Exception: Unknown expression identifier `event.id` ``. The harness now supplies the same explicit projection as the other cases.
