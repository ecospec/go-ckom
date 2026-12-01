# Compatibility and benchmarks

go-ckom targets ClickHouse 24.x–26.x with a Native TCP client baseline of revision `54460`. The root module requires Go 1.27 and has zero external module dependencies. Check the server release, transport, and serialization mode for individual features. The Phase 4 live verification used ClickHouse `26.3.76.2`, server revision `54583`, from `clickhouse/clickhouse-server:26.3`.

## Protocol compatibility

| Feature | Revision or mode | Behavior |
| --- | --- | --- |
| `ClientHello` and `ServerHello` | Client advertises `54460` | Negotiates the lower client/server revision and requires a peer at or above the baseline. The Hello exchange covers client version, database and auth, and returns server version, timezone, display name, and patch at the baseline. |
| Client Addendum | `54458+` | Sends the connection quota-key string after Hello. |
| Native data block | Baseline `BlockInfo`, per-column `has_custom_serialization` at `54454+` | `BlockInfo` precedes column and row counts. The codec writes the default serialization marker and rejects unsupported custom layouts. |
| `Progress` | `54460+` | Includes elapsed nanoseconds. |
| `query_parameters` | `54459+` | Sends typed query parameters in the Native Query exchange. |
| TCP packet chunking | `54470` | Above the advertised revision. Native packet exchanges use the baseline framing. |
| HTTP Native format | Read revision `54460`, write revision `0` | Reads request `client_protocol_version=54460`. Insert blocks omit the TCP packet envelope, `BlockInfo`, and revision-gated serialization marker. |
| HTTP in-band exceptions | Tagged format in 25.11+ | Verifies the announced tag and frame boundaries. Uses a bounded legacy fallback for older responses. |

### Compression frames

A ClickHouse frame uses a 16-byte CityHash128 checksum (`CH128`, low word followed by high word in little-endian order), a method byte, compressed and uncompressed sizes, and the payload. LZ4 uses raw independent blocks. The writer limits each compression frame to 1 MiB of uncompressed input, addressing the large-block interoperability case tracked in ClickHouse #135099. A wire frame includes overhead, and its boundary may split a Native value or packet payload. The reader caps compressed payloads and uncompressed sizes at 128 MiB each by default and verifies checksums and decoded lengths. [ClickHouse issue #135099](https://github.com/ClickHouse/ClickHouse/issues/135099)

Configure `Config.ZSTDCompress` and `Config.ZSTDDecompress` for optional ZSTD support. HTTP gzip and deflate content coding use the standard library and are independent of ClickHouse wire compression. Attribution and license details for adapted codecs and fixtures are in the notice inventory. [THIRD_PARTY_NOTICES.md](../../../THIRD_PARTY_NOTICES.md)

## Type and engine compatibility

Check the server's feature settings as well as its release. For Native output, the column serialization mode can depend on the client revision and output settings. The compatibility contract covers the codec modes listed here. [Architecture](../../architecture.md)

| Type or engine | Server gate | go-ckom boundary |
| --- | --- | --- |
| `BFloat16` | 24.11+ test floor | Preserves the 16-bit representation in binary formats. |
| `Variant` | Introduced in 24.1, production-ready in 25.3 | Supports Native mode `0` with typed alternatives, their discriminators, and NULL. [ClickHouse 24.1](https://clickhouse.com/blog/clickhouse-release-24-01), [ClickHouse 25.3](https://clickhouse.com/blog/clickhouse-release-25-03) |
| `Dynamic` | Introduced in 24.5, production-ready in 25.3, flattened Native mode available from 25.6 | Supports legacy mode `1` and flattened mode `3`. Legacy shared-member values are unsupported. V2 mode `2` requires revision `54473` on the server and is outside the client baseline. Use `output_format_native_use_flattened_dynamic_and_json_serialization=1` where available to read flattened output. [ClickHouse 24.5](https://clickhouse.com/blog/clickhouse-release-24-05) |
| `JSON` | Introduced in 24.8, production-ready in 25.3, flattened Native mode available from 25.6 | Supports legacy object `0`, String `1`, and flattened `3`. Legacy mode with overflow paths is unsupported. V2 object mode `2` is gated at revision `54473` and is outside the client baseline. Where the server supports it, `output_format_native_write_json_as_string=1` selects String mode. RowBinary has independent JSON settings. [ClickHouse 24.8](https://clickhouse.com/blog/clickhouse-release-24-08), [ClickHouse 25.3](https://clickhouse.com/blog/clickhouse-release-25-03) |
| `QBit` | Experimental in 25.10, production-ready in 26.2 and exercised on 26.3 | Supports two-argument `QBit(T,N)` for `BFloat16`, `Float32`, and `Float64`. Older experimental servers can require `allow_experimental_qbit_type`. Three-argument stride layouts and `Int8` from newer servers are outside the codec baseline. [ClickHouse 25.10](https://presentations.clickhouse.com/2025-release-25.10/), [ClickHouse 26.2](https://clickhouse.com/blog/clickhouse-release-26-02), [ClickHouse 26.7](https://clickhouse.com/blog/clickhouse-release-26-07) |
| `Time` and `Time64` | Introduced in 25.6 with `enable_time_time64_type` | Require server support for the type and applicable format. The codecs handle clock times, including negative values and scaled `Time64` fractions. [ClickHouse 25.6](https://clickhouse.com/blog/clickhouse-release-25-06) |
| `FinalizableEngine` | Builder capability determined by the engine | Engines such as `ReplacingMergeTree` and `AggregatingMergeTree` support `FINAL`. Ordinary `MergeTree` supports MergeTree-family query features such as `PREWHERE`, while the builder rejects `FINAL` for it. |

## Verified test and coverage snapshot

These figures record the Phase 4 run. The live harness probes HTTP and Native capabilities on the test server before seeding data. It covers both protocols, cancellation and recovery, and the industry fixtures and examples. [E2E guide](../../../e2e/README.md)

| Suite | Recorded result |
| --- | --- |
| Root unit and integration | 1,819 passing checks across 19 packages, 96.7% aggregate statement coverage |
| `contrib/otel` | 16 passing checks, 100.0% coverage |
| Live E2E, `CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 1,014 passing assertions (104 top-level and 910 subtests) in 77.75 s |
| `TestLoadStreamingMillion`, HTTP | 3.94 s, 2.76 MB peak sampled heap growth, 122.77 MB total allocation |
| `TestLoadStreamingMillion`, Native | 6.68 s, 2.54 MB peak sampled heap growth, 158.03 MB total allocation |
| Proxy, HTTPS, Native TLS, and mTLS, `bash ./e2e/run-proxy.sh` | 23 passing assertions (4 top-level and 19 subtests) |

## Comparative 100,000-row benchmarks

The recorded run used an Apple M1 Max (`darwin/arm64`), the `ckom-bench-26-3` container running `clickhouse/clickhouse-server:26.3`, and `-benchtime=2x -benchmem` in `e2e/bench/`. Each operation reads or writes 100,000 rows. The tables report milliseconds per operation and Go benchmark allocation metrics. [Benchmark guide](../../../e2e/bench/README.md)

### Write 100,000 rows

| Case | rows/s | ms/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| `go-ckom/Native-TypedBatch` | 642,609 | 155.6 | 141,426,520 | 3,700,675 |
| `go-ckom/Native-BatchWriter` | 346,620 | 288.5 | 358,428,984 | 5,900,413 |
| `go-ckom/HTTP-Native` | 346,407 | 288.7 | 289,931,576 | 4,500,519 |
| `go-ckom/HTTP-JSONEachRow` | 48,618 | 2,056.8 | 254,417,460 | 5,909,827 |
| `go-ckom/sqlcompat/Native` | 14,810 | 6,752.4 | 27,434,548 | 20,109 |
| `go-ckom/sqlcompat/HTTP` | 15,060 | 6,640.1 | 13,359,412 | 23,694 |
| `clickhouse-go-v2/Native-PrepareBatch-Append` | 1,009,339 | 99.1 | 62,927,568 | 1,000,188 |
| `clickhouse-go-v2/Native-PrepareBatch-AppendStruct` | 935,924 | 106.8 | 62,929,612 | 1,000,443 |
| `clickhouse-go-v2/database-sql-OpenDB` | 935,269 | 106.9 | 96,528,420 | 1,400,196 |

Writes use session-scoped `ENGINE = Null` tables, which discard the inserted rows and leave storage and merges outside the workload. The `sqlcompat` writer executes 100 prebuilt statements of 1,000 rows each. The comparison driver's `OpenDB` writer uses its transaction-style batch submission path, so the two SQL adapters do different work. Within go-ckom, `TypedBatch` appends typed columns in bulk. The measured `BatchWriter` path calls `AppendRow` with boxed arguments for each row. [Inserts and batches](09-inserts-and-batches.md)

### Read 100,000 rows

| Case | rows/s | ms/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| `go-ckom/Native-ScanStructs` | 578,469 | 172.9 | 211,977,272 | 3,600,434 |
| `go-ckom/sqlcompat/Native` | 680,284 | 147.0 | 110,485,264 | 3,799,995 |
| `go-ckom/Native-RowBinder` | 268,448 | 372.5 | 330,377,328 | 5,400,437 |
| `go-ckom/sqlcompat/HTTP` | 256,732 | 389.5 | 169,641,532 | 5,901,621 |
| `go-ckom/HTTP-JSON` | 160,863 | 621.6 | 387,198,632 | 8,002,177 |
| `clickhouse-go-v2/Native-Query` | 2,101,320 | 47.6 | 24,787,260 | 2,100,221 |
| `clickhouse-go-v2/database-sql-OpenDB` | 1,149,260 | 87.0 | 45,587,576 | 3,399,976 |

Every read runs one streaming query with the same projection from `numbers(100000)`. RowBinder and `ScanStructs` materialize a slice. The SQL adapter and the comparison driver scan one row at a time, and `sqlcompat` scans the array and decimal as text. Fixture preparation, setup, and cleanup are outside the timed loops. The root module uses in-tree protocol and codec implementations to stay dependency-free. The benchmark module pulls in the comparison driver separately. Each measurement includes the chosen client path's wire, conversion, and materialization costs, so it cannot isolate the cost of the dependency choice.

## Reproduce the benchmarks

From the repository root, enter the standalone benchmark module. The offline run needs no ClickHouse server. Decode fixtures contain 1,024 rows, and the offline TypedBatch case builds and serializes 10,000 rows.

```sh
cd e2e/bench
GOWORK=off go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -benchmem ./...
```

For the live run, stay in `e2e/bench/` and use an existing ClickHouse server. Configure both transports to run the full comparison. Each case skips when its endpoint is unset. Set `CKOM_BENCH_DATABASE`, `CKOM_BENCH_USER`, and `CKOM_BENCH_PASSWORD` as needed. The benchmark user needs permission to create temporary tables and insert into them. [Benchmark guide](../../../e2e/bench/README.md)

```sh
export CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000
export CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123
GOWORK=off go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchtime=2x -benchmem ./...
```
