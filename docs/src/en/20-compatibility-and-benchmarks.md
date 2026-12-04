# Compatibility and benchmarks

go-ckom targets ClickHouse 24.x–26.x with a Native TCP client baseline of revision `54460`. The root module requires Go 1.27 and has zero external module dependencies. Check the server release, transport, and serialization mode for individual features. The earlier E2E verification used ClickHouse `26.3.76.2`, server revision `54583`, from `clickhouse/clickhouse-server:26.3`.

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

These figures come from the earlier E2E verification run. The live harness probes HTTP and Native capabilities on the test server before seeding data. It covers both protocols, cancellation and recovery, and the industry fixtures and examples. [E2E guide](../../../e2e/README.md)

| Suite | Recorded result |
| --- | --- |
| Root unit and integration | 1,819 passing checks across 19 packages, 96.7% aggregate statement coverage |
| `contrib/otel` | 16 passing checks, 100.0% coverage |
| Live E2E, `CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 1,014 passing assertions (104 top-level and 910 subtests) in 77.75 s |
| `TestLoadStreamingMillion`, HTTP | 3.94 s, 2.76 MB peak sampled heap growth, 122.77 MB total allocation |
| `TestLoadStreamingMillion`, Native | 6.68 s, 2.54 MB peak sampled heap growth, 158.03 MB total allocation |
| Proxy, HTTPS, Native TLS, and mTLS, `bash ./e2e/run-proxy.sh` | 23 passing assertions (4 top-level and 19 subtests) |

## Comparative 100,000-row benchmarks

Five-library benchmarks ran on Apple M1 Max with Go `1.27.4` and Docker ClickHouse `26.3.77.6` (revision `54584`). Each operation processes 100,000 rows using the same `Memory` schema and fixture. The table reports the median-time sample from three runs of three iterations. [Benchmark guide and raw samples](../../../e2e/bench/README.md)

### Write 100,000 rows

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

Each case warms up with a complete operation. The timer excludes server-side row counts and truncation after each batch. `sqlcompat-Values` builds and executes 100 statements of 1,000 rows each within the timed operation. Both `database/sql` batch adapters submit their inserts at transaction commit. [Inserts and batches](09-inserts-and-batches.md)

### Read 100,000 rows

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

All paths read the same prefilled table and validate the number of rows consumed. ch-go decodes into reusable column buffers. Native Query and `database/sql` scan into a reusable row. RowBinder, ScanStructs, Native Select, Uptrace Select, GORM Find, and HTTP JSON materialize a slice of structs.

## Reproduce the benchmarks

From the repository root, use `make bench` or `bash ./e2e/bench/run.sh`. The runner starts a dedicated Compose project, checks HTTP and Native endpoints, captures full output and environment metadata, and removes the project on exit. Offline cases run five times and can be run without Docker. Live cases use `-benchtime=3x -count=3`. The separate `e2e/bench` module pins every competitor. [Existing-server mode, image digest, and offline baseline reproduction](../../../e2e/bench/README.md)
