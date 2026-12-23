# Compatibility and benchmarks

go-ckom v2 requires Go 1.27+ (with zero external module dependencies in the root `go.mod`) and targets ClickHouse 24.x–26.x at Native TCP client revision `54460`. Feature availability for specific engines, types, serialization modes, and explicit transactions depends on the server release and settings.

## Protocol compatibility

| Feature | Revision or mode | Behavior |
| --- | --- | --- |
| `ClientHello` and `ServerHello` | Client advertises `54460` | Negotiates `min(peer, client)` and rejects peers below the floor. |
| Client Addendum | `54458+` | Sends connection quota key after Hello. |
| Native data block | Baseline `BlockInfo`, `has_custom_serialization` at `54454+` | Writes the default serialization marker and rejects unsupported custom layouts. |
| `Progress` | `54460+` | Includes elapsed nanoseconds and feeds `ckexec.WithProgress`. |
| `query_parameters` | `54459+` | Sends pre-formatted FieldDump `NativeText` parameters out of band under `{ckp_N:Type}`. |
| HTTP Native format | Read revision `54460`, write revision `0` | Reads request `client_protocol_version=54460`; `FORMAT Native` insert bodies omit TCP packet wrapping and `BlockInfo`. |
| HTTP in-band exceptions | Tagged format in 25.11+ | Verifies `X-ClickHouse-Exception-Tag`, footer tag, and byte length, with a 64 KiB anchored legacy fallback. |

### Compression frames

ClickHouse frames carry a 16-byte pure-Go CityHash128 checksum (`CH128`, low word then high word little-endian), 1-byte method (`0x02` none, `0x82` LZ4, `0x90` ZSTD), compressed size, uncompressed size, and payload. Frame writers cap each frame at 1 MiB of uncompressed input ([ClickHouse #135099](https://github.com/ClickHouse/ClickHouse/issues/135099)), and readers enforce a 128 MiB default cap per frame. Supply ZSTD hooks via `WithZSTDCodecs` on `ckexec/native` or `ckexec/ckhttp`. [THIRD_PARTY_NOTICES.md](../../../THIRD_PARTY_NOTICES.md)

## Type, engine, and transaction compatibility

| Feature | Server gate | go-ckom v2 boundary |
| --- | --- | --- |
| `BFloat16` | 24.11+ | Preserves exact 16-bit pattern in binary formats. |
| `Variant` | 24.1 (GA 25.3) | Native mode `0` with canonical alternative discriminators and NULL. |
| `Dynamic` | 24.5 (GA 25.3, flattened 25.6+) | Legacy mode `1` and flattened mode `3` (`output_format_native_use_flattened_dynamic_and_json_serialization=1`). |
| `JSON` | 24.8 (GA 25.3, flattened 25.6+) | Legacy object `0`, String `1`, and flattened `3`; `expr.JSONPath` variadic OTel segments. |
| `QBit` | Experimental 25.10, GA 26.2+ | `schema.QBit[E](elem, dim, stride...)`; Native bit-plane codec covers 2-arg floating `QBit(T, N)`. |
| `Time` / `Time64` | 25.6+ (`enable_time_time64_type`) | Exact signed clock values and scaled fractions in `cktype`. |
| 3-tier `schema.Cap` | Compile-time engine capability | `CapPlain`, `CapMergeTree` (`PREWHERE`/`SAMPLE`), `CapFinalizable` (`FINAL` including `CoalescingMergeTree`, `Shared*MergeTree`, and capability-preserving `Distributed[C]`). |
| Explicit transactions | Experimental ClickHouse server feature | Scoped strictly to pinned `*ckexec.Session` (`RunInTx`/`BeginTx`); requires server-side transaction enablement and non-replicated MergeTree tables. |

## v2 verification gates

| Check | Command | Enforced invariant |
| --- | --- | --- |
| Zero external dependencies | `make check-zerodep` | Zero `require` in root `go.mod`, single module in `GOWORK=off go list -m all`, `CGO_ENABLED=0 go build ./...`. |
| Strict 4-layer DAG | `make check-dag` | Layers 1–3 (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`) import zero `net`, `net/http`, `crypto/tls`, `database/sql`, `log/slog`, `ckexec`, or `internal/pool`. |
| Static analysis & `depguard` | `make lint` | `golangci-lint` v2 rules across the repository with 0 issues. |
| Offline unit & purego tests | `make test:unit` | `go test -race ./...` and `CGO_ENABLED=0 go test -tags=purego ./...` (verifying zero `unsafe` in `ckexec` under `purego` and pinned API snapshot in `testdata/exported_api.txt`: 1,648 symbols across 12 root-module packages). |
| Documentation & Go fences | `make docs-check` | `cmd/docgen --check`, `cmd/docgen --check-i18n`, and `go test ./docs/...` (compiling every authored Go fence and checking all relative links). |
| Live ClickHouse E2E | `make test:e2e` / `make e2e-proxy` | Dual-transport Native TCP and HTTP(S) live suites, TLS/mTLS/proxy routing, and 1M-row streaming memory checks. |

## Comparative 100,000-row benchmarks

The five-library benchmark harness lives in the isolated `e2e/bench` module comparing go-ckom against `ch-go`, `clickhouse-go/v2`, `uptrace/go-clickhouse`, and `gorm.io/driver/clickhouse` on a shared 100,000-row `Memory` workload.

The table below preserves the recorded v1 baseline snapshot from `e2e/bench/README.md` (Apple M1 Max, Go `1.27.4`, ClickHouse `26.3.77.6`, revision `54584`, median of three 3x runs). Note that v2 replaces v1's per-row `RowBinder` (which recorded 504,813 allocs/op) with pre-compiled `ckexec.Bind` + `ReadInto` / zero-copy `ReadBlocks` and replaces `TypedBatch` with reusable `ckexec.InsertBlock`. Run `make bench` to collect fresh v2 measurements on your hardware. [Full benchmark guide and raw v1 baseline samples](../../../e2e/bench/README.md)

| Baseline path (v1 recorded snapshot) | Write rows/s | Read rows/s |
| --- | ---: | ---: |
| go-ckom Native columnar batch / ScanStructs | 1,293,266 | 2,477,912 |
| ch-go Proto (uncompressed) | 1,179,543 | 4,414,153 |
| clickhouse-go/v2 Native Batch / Select | 1,100,826 | 1,980,446 |
| Uptrace Insert / Select | 1,153,230 | 2,711,562 |
| GORM CreateInBatches / Find | 701,343 | 1,146,667 |

## Reproduce the benchmarks

From the repository root, run:

```sh
make bench
# Or directly:
bash ./e2e/bench/run.sh
```

The runner starts a disposable ClickHouse container, runs offline and live benchmarks with `-benchmem` and `GOWORK=off`, verifies live row counts, and tears down its resources on exit. [Benchmark guide](../../../e2e/bench/README.md)
