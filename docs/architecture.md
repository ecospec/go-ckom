# go-ckom Architecture and Engineering Decision Record

## Overview

**Status** The library and verification harness are implemented. The recorded release snapshot covers 19 root-module packages and the separate `contrib/otel` module. The E2E harness and 18 runnable examples exercise the public API, and `cmd/docgen` captures example SQL and builds the reference. The live verification baseline is ClickHouse `26.3.76.2` (Native revision `54583`, Docker image `clickhouse/clickhouse-server:26.3`). See [verification results](#6-verification-and-zero-rot-documentation).

go-ckom is a typed ClickHouse query, schema, and execution library. It uses a columnar core over Native TCP and HTTP(S), a shared type registry, and a parameterized SQL compiler in a Go standard library-only root module. The compatibility contract covers ClickHouse 24.x–26.x. Individual engine, type, and serialization features depend on the server release and settings. [Quickstart](../README.md) · [Compatibility and benchmarks](reference/20-compatibility-and-benchmarks.md)

Four reference audits informed the implementation. The parity audit recorded the TypeScript behavior of ck-orm v0.0.34 at `d705b67791d3ca988db89ae01d5ad133e1cb5242`. The protocol audit covered pinned Go clients, codecs, server source, published benchmarks, and licenses. The DSL audit recorded the original compiler and SQL probes. The verification audit recorded the upstream Docker verification, E2E inventory, and documentation controls. The audit documents are not part of this repository. The upstream measurements below retain their baselines, and [Relationship to ck-orm](#7-relationship-to-ck-orm) records where go-ckom differs from ck-orm on purpose.

1. [Zero-external-dependency philosophy and package DAG](#1-zero-external-dependency-philosophy-and-package-dag)
2. [Dual-transport protocol architecture](#2-dual-transport-protocol-architecture)
3. [`database/sql` evaluation](#3-databasesql-evaluation)
4. [Go 1.27 type system and dual-path query and write architecture](#4-go-127-type-system-and-dual-path-query-and-write-architecture)
5. [Security, sessions, errors, telemetry, and Atlas DDL export](#5-security-sessions-errors-telemetry-and-atlas-ddl-export)
6. [Verification and zero-rot documentation](#6-verification-and-zero-rot-documentation)
7. [Relationship to ck-orm](#7-relationship-to-ck-orm)

## 1. Zero-external-dependency philosophy and package DAG

The root `go.mod` declares `go 1.27` and has zero `require` directives. With `GOWORK=off`, the only selected module is `github.com/ecospec/go-ckom`. Both transports, the DSL, `sqlcompat`, and the root-module tools build with `CGO_ENABLED=0`. `make check-zerodep` verifies these constraints.

| Audited root | Go directive | Direct requirements | Declared indirect requirements | Selected external modules | External modules in root package import closure |
| --- | --- | ---: | ---: | ---: | ---: |
| `go-ckom` | `1.27` | 0 | 0 | 0 | 0 |
| `ClickHouse/ch-go` | `1.26.0` | 20 | 10 | 46 | 20 |
| `ClickHouse/clickhouse-go/v2` | `1.26.0` | 12 | 47 | 98 | 14 |

The audit's selected-module figures exclude the main module and include modules selected for tooling and tests. The import-closure figures measure the root package on Darwin/arm64, excluding the main module and standard library. The upstream clients share compression dependencies through `ch-go`, including LZ4, CityHash, and Zstandard. go-ckom uses in-tree portable LZ4 and CityHash implementations and exposes a codec hook for Zstandard.

### Package DAG

The table lists direct project imports in topological order for the core and tools. It reflects `go list -f '{{.ImportPath}}: {{.Imports}}' ./...`. A dash identifies a package with only standard library imports.

| Package | Direct project imports | Responsibility |
| --- | --- | --- |
| `cktype/` | — | Exact Go values and value-level conversion, independent of grammar and transport |
| `internal/wire/` | — | Bounded varints, length-prefixed strings, little-endian binary reads and writes, reusable buffers |
| `internal/cityhash/` | — | ClickHouse CH128 checksum |
| `internal/lz4block/` | — | Portable independent raw LZ4 block codec |
| `internal/pool/` | — | Context-aware Native socket leases, open and idle limits, health and retirement bookkeeping |
| `internal/sqllex/` | — | Identifiers, single-statement SQL lexer, escapers, and statement fingerprint |
| `internal/errcodes/` | — | Closed lookup tables for 647 ClickHouse error codes and 64 HTTP status codes |
| `internal/chtype/` | `cktype`, `internal/wire`, `internal/sqllex` | Canonical type grammar, descriptors, bounds, recursive parameter and column/field codecs |
| `internal/ir/` | `cktype`, `internal/chtype`, `internal/sqllex` | Immutable expression, query, and schema nodes, SQL/parameter compiler, and deterministic DDL compiler |
| `internal/chframe/` | `internal/wire`, `internal/cityhash`, `internal/lz4block` | Checksum-verified compression frames, chunking and optional codec dispatch |
| `internal/nativeblock/` | `cktype`, `internal/chframe`, `internal/chtype`, `internal/wire` | Native block envelope, column metadata, state prefixes, and column buffers |
| `internal/tcp/` | `internal/wire`, `internal/chtype`, `internal/chframe`, `internal/nativeblock`, `internal/pool`, `internal/sqllex`, `internal/errcodes` | Native handshake, packets, and exchange lifecycle |
| `internal/httpch/` | `internal/wire`, `internal/chtype`, `internal/chframe`, `internal/nativeblock`, `internal/sqllex`, `internal/errcodes` | HTTP(S) request envelopes, format readers, body ownership, and terminal errors |
| `internal/irbridge/` | `internal/chtype`, `internal/ir` | The interface through which `ckadmin` reads the internal form of root values. The root package registers its implementation at initialization. |
| Root `ckom` | `cktype`, `internal/chframe`, `internal/chtype`, `internal/errcodes`, `internal/httpch`, `internal/ir`, `internal/irbridge`, `internal/nativeblock`, `internal/pool`, `internal/sqllex`, `internal/tcp` | Public client, schema, queries, binding, batches, sessions, and plugin contracts |
| `cksql/` | Root `ckom`, `cktype` | Composable SQL fragments with typed holes and identifiers |
| `fn/` | Root `ckom`, `cktype` | Typed ClickHouse functions, aggregate descriptors, and result inference |
| `otel/` | Root `ckom` | Dependency-free tracer interface and W3C trace propagation through the public plugin contract |
| `sqlcompat/` | Root `ckom`, `cktype` | Stdlib `database/sql` compatibility over the primary client |
| `ckadmin/` | Root `ckom`, `cktype`, `internal/chtype`, `internal/ir`, `internal/irbridge`, `internal/sqllex` | Compile-only management statements: object DDL, `ALTER TABLE`, `DELETE` and `UPDATE`, introspection, access control, transactions, and backups |
| `cmd/ckgen` | — | Optional Go schema generator using standard tooling and the Go command. Generated files use public APIs. |
| `cmd/docgen` | — | Standard library reference generation, example capture, and translation checks |
| `e2e/proxy` | — | Local forward CONNECT and reverse proxy for transport tests |

The 18 example commands use the public packages `ckom`, `cktype`, `fn`, `cksql`, and `otel` as needed. The tagged E2E tests exercise the client and transport behavior against a live server through public APIs.

`contrib/otel/go.mod` isolates the optional OpenTelemetry SDK v1.47.0 bridge. `e2e/bench/go.mod` isolates the five-library comparative benchmarks and pins ch-go, clickhouse-go/v2, Uptrace, and the GORM ClickHouse driver. Both modules import go-ckom through their own module graphs. Run their checks with `GOWORK=off` to verify them independently of the root graph.

### In-tree source and provenance

The project license is Apache-2.0. Attributed ports and fixtures retain their Apache-2.0, MIT, or BSD-3-Clause terms. The notice inventory records upstream revisions, original and local paths, modifications, and PR head SHAs where applicable. `LICENSES/` contains the corresponding upstream texts. Redistributable artifacts carry the applicable license and attribution materials, including BSD-3-Clause binary notices and applicable Apache-2.0 §4 notices. [License](../LICENSE) · [Third-party notices](../THIRD_PARTY_NOTICES.md)

## 2. Dual-transport protocol architecture

Native TCP and HTTP Native share scalar and column codecs. HTTP RowBinary field codecs and typed JSON hydration use the same type descriptors. The transports own their envelopes, authentication, connection reuse, cancellation, and completion. Packet revision, server release, query format, and a type's serialization mode are separate inputs to compatibility checks.

### Native TCP

- **Negotiation** The client advertises `54460`, the contract floor for 24.x–26.x. It records the peer revision and negotiates `min(peer, client)`. It reads invariant `ServerHello` fields before applying field gates and rejects peers below the floor. `ClientHello` sends client name and version, revision, database, username, and password. `ServerHello` supplies server name and version, revision, timezone, display name, and patch at this baseline. The succeeding Client Addendum carries the quota-key string at `54458` and above.
- **Packet state** Packet IDs are unsigned varints. The audited server enum describes client codes `0..14` and server codes `0..18`. The client implements the baseline subset and treats an unexpected packet as a protocol failure. An exchange begins with Hello (`0` in each direction). The client sends Query (`1`), optional external Data (`2`), and a zero-column, zero-row Data delimiter. For inserts, it consumes the server's Data (`1`) sample schema and `TableColumns` (`11`) metadata as applicable before sending typed input. A zero-row block with columns still conveys schema. An empty Data delimiter ends insert input. `EndOfStream` (`5`) or a terminal `Exception` (`2`) ends the response. Premature EOF surfaces as an error.
- **Blocks and side channels** At the baseline, the TCP Data envelope carries a temporary/external table name outside compression. The Native block starts with `BlockInfo`, then the column count and row count. `BlockInfo` has overflow flag tag `1`, signed bucket tag `2`, and terminator `0`. Each column has name and type followed by `has_custom_serialization` at `>=54454`. The writer emits a zero marker, and the reader rejects unsupported custom layouts. Recursive type state prefixes, including dictionary and advanced-type state, are independent of that marker. The client consumes `Progress` (`3`) with elapsed nanoseconds at `54460`, `ProfileInfo` (`6`), `Totals` (`7`), `Extremes` (`8`), `Log` (`10`), and `ProfileEvents` (`14`) even when observers are absent. Totals and extremes have separate result accessors. Baseline Log and ProfileEvents blocks are uncompressed. `Exception` carries the code, name, message, stack, and nested flag. The typed error preserves the server code.
- **ClientInfo and parameters** ClientInfo encodes the revision-gated initial identity, timestamp, client metadata, quota key, distributed depth, trace information, and replica fields. W3C tracing uses a presence byte, 16 trace-ID bytes, 8 span-ID bytes, trace-state String, and a flags byte. The wire encoding reverses bytes within each 64-bit ID word and preserves word order. The client sends typed settings and revision `54459+` query parameters. Native binding applies ClickHouse escaped-text encoding followed by quoted Field dump escaping (`fieldDumpEscaper`).
- **Statement bodies** The Native encoder validates the SQL as a single UTF-8 statement with no NUL bytes. It accepts a separate body only for statements starting with `INSERT`, rejects NUL bytes in that body, and preserves other format payload bytes in the length-prefixed query string.
- **Roles** Native applies client-selected roles on the leased socket before a query or batch, and runs `SET ROLE DEFAULT` when a later execution omits a cached client-managed selection. Zero-argument `WithRoles()` and `WithExecRoles()`, or `Roles: []string{}`, select `SET ROLE NONE` on Native. HTTP query parameters cannot express `SET ROLE NONE`, so an effective empty role list fails client validation before the statement is sent. Manual `SET ROLE` and `SET DEFAULT ROLE` invalidate the role cache. A pinned session reapplies client-managed roles when the next execution specifies them, and preserves a manual `SET ROLE` while executions omit them. A pooled socket is retired after either manual role statement.
- **Lease and cancellation** The pool leases a socket to one query owner at a time. It uses `net.Dialer.DialContext` and `tls.Client.HandshakeContext` under a finite budget and checks idle leases with `Ping` and `Pong` (`4` in both directions). Cancellation sends `ClientCancel` (`3`) through the serialized writer at a safe packet boundary under a short deadline. If blocked I/O prevents a safe write, the socket deadline interrupts it and the pool retires the connection. Early stream close follows the same ownership rules. A socket returns to the pool only at a synchronized packet and decompressor boundary with a known terminal state. Failover rotates endpoints for safe establishment failures and preserves the original error on retirement.

### HTTP(S)

- **Connection lifecycle** HTTP uses `net/http` and a reusable `http.Transport`, with `ProxyFromEnvironment` as its default proxy policy. The pool configuration exposes `MaxIdleConns`, `MaxIdleConnsPerHost`, `MaxConnsPerHost`, `IdleConnTimeout`, and `ResponseHeaderTimeout`. The request context bounds body streaming. Streamed inserts propagate cancellation and body close to a bounded producer. Reading to the format's terminal boundary or closing the body releases the response resources.
- **Formats** HTTP requests `client_protocol_version=54460` for `Native` output and decodes with that output revision. `Native` inserts use revision `0`, starting at column and row counts without TCP packet wrapping, `BlockInfo`, or a revision-gated custom-serialization byte. Other formats include `RowBinary` with a declared schema, `RowBinaryWithNamesAndTypes` with validated header metadata, `JSON` envelopes, `JSONEachRow` streaming, and caller-selected raw formats. Streamed inserts send `INSERT ... FORMAT ...` in the `query` parameter and format data in the body. The request builder rejects contradictory API and SQL format selections.
- **Binding and auth** A `{orm_paramN:Type}` placeholder maps to `param_orm_paramN`. HTTP binding applies `namedStringEscaper` and URL-encodes once with `url.Values`. Top-level and nested text have distinct escaping rules that preserve SQL NULL and literal `\N` as distinct values. HTTP forwards textual W3C `traceparent` and `tracestate`. Auth supports Basic or `X-ClickHouse-User` with `X-ClickHouse-Key`, TLS Bearer JWT from a caller provider, and mTLS with the configured certificate and auth selection. Credential and session affinity constrain endpoint selection and redirect handling.
- **Buffering and terminal errors** `wait_end_of_query=1` requests server-buffered completion. Streaming favors early rows and bounded client memory. Both paths verify the body because HTTP 200 can precede a server exception. The transport reads bounded error bodies for non-success status and removes HTTP content coding before format validation. For ClickHouse frame failures it also retains a bounded raw diagnostic tail. Parsed terminal failures preserve server code and query ID even after some good rows were delivered.

The 25.11+ tagged in-band body framing observed by the protocol audit is as follows.

```text
\r\n__exception__\r\n
<tag>\r\n
<error message with final newline>
<decimal message byte length> <tag>\r\n
__exception__\r\n
```

The HTTP reader verifies the header-announced `X-ClickHouse-Exception-Tag`, anchored marker, footer tag, and byte length. It recognizes the older untagged format at a valid legacy terminal boundary or after a format parse failure, using a 64 KiB tail look-behind. Ordinary strings and JSON properties can contain marker text. Successful EOF requires a complete block, row, or document boundary. Incomplete compression frames, bad gzip footers, and truncated rows surface as errors. The client checks a 200 insert body to completion and reports stream errors through the final read or `Err()` even after delivering a valid prefix.

### Compression and framing

The frame codec uses the pure-Go ClickHouse `CH128` variant of CityHash128 v1.0.2, with the offset-16 load and XOR updates in its long path. Test vectors verify low/high word order. LZ4 uses a portable raw block codec with compression bound `n + n/255 + 16`. The decoder handles overlapping matches, including offset one, and bounds lengths and offsets by the buffer and output limit. The reference audit measured about 243 physical lines for the CityHash extraction and 455–478 for the fast LZ4 slice.

| ClickHouse frame field | Encoding |
| --- | --- |
| Checksum | 16 bytes CH128, low and high words in little-endian order, over the following header and payload |
| Method | 1 byte, `0x02` for uncompressed, `0x82` for LZ4 (including LZ4HC payloads), `0x90` for ZSTD |
| Compressed size | 4 bytes `u32LE`, includes the 9-byte method and size header, excludes checksum |
| Uncompressed size | 4 bytes `u32LE` |
| Payload | `compressed_size - 9` bytes |

The reader rejects compressed sizes below 9, invalid hashes, and unexpected decoded lengths, including for method `0x02`. The default reader caps are 128 MiB each for compressed payload and uncompressed size, checked before allocation or conversion. The transports write independent frames containing at most `1048576` bytes (1 MiB) of **uncompressed input** each. A full wire frame may exceed 1 MiB. A frame boundary can cut through a column value, state prefix, or Native packet payload. TCP packet chunking is a distinct feature at revision `54470`. The reference audit recorded the reduction to a 256 MiB decompressed ceiling in the server change under discussion and the two Go clients' 1 MiB PRs. [ClickHouse issue #135099](https://github.com/ClickHouse/ClickHouse/issues/135099), [ch-go PR #1259](https://github.com/ClickHouse/ch-go/pull/1259), [clickhouse-go PR #2180](https://github.com/ClickHouse/clickhouse-go/pull/2180)

HTTP content coding uses stdlib gzip and deflate. The ClickHouse HTTP `compress=1` and `decompress=1` switches select checksummed framing independently of `Accept-Encoding` and `Content-Encoding`. Callers supply ZSTD codecs through `Config.ZSTDCompress` and `Config.ZSTDDecompress`. ZSTD requests without the required hook return an error. The audit measured 14,888 non-test Go lines and 26,541 total Go lines under the inspected upstream `zstd/` tree. The codec hook keeps that dependency outside the core.

### ClickHouse 24.x–26.x type codecs

| Family | Codec behavior and compatibility gate |
| --- | --- |
| Scalar and fixed-width | Fixed-width little-endian signed and unsigned integers, IEEE floats, `Bool`, varint-length `String`, and bounded `FixedString`. Enum handling validates labels and signed member widths. `BFloat16` carries its exact 16-bit representation. The upstream integration audit gated it at 24.11+. |
| Wide numbers and decimals | Two or four least-significant-first limbs for 128-/256-bit integers, with signed two's complement. Decimals use signed fixed-width coefficients at 32/64/128/256 bits and the scale from the descriptor. Tests cover extreme values, precision, and rescaling. |
| UUID and IP | UUID values use RFC byte order in memory and swap within each 64-bit lane on the wire. IPv4 uses the little-endian conventional 32-bit value and IPv6 uses 16 network-order bytes. IPv4-mapped IPv6 has separate test vectors. |
| Temporal | `Date` and `Date32` are day counts, `DateTime` is second ticks, and `DateTime64` uses signed 64-bit scaled ticks with descriptor timezone. `Time` and `Time64` require server support. Tests cover negative times, pre-epoch timestamps, and named zones. |
| `LowCardinality` and `Nullable` | Native `LowCardinality` uses dictionary/key metadata and fixed-width indexes. Native `Nullable` has a null map plus nested values, while RowBinary uses a flag and encodes a nested field only for present values. Nested prefixes are separate from payloads. |
| `Array`, `Tuple`, `Map` | Native Array and Map use cumulative offsets and flattened columns. Tuple uses ordered child columns. Decoding validates monotonic offsets and allocation bounds. Map retains ordered entries and duplicate keys. RowBinary uses counts and row-order fields. |
| Aggregate types | `SimpleAggregateFunction(F,T)` delegates to `T`. `AggregateFunction` uses signature-specific state codecs where registered. A query can finalize unsupported states in SQL and read the resulting value. |
| `Variant` | Native mode `0` uses a `u64LE` prefix, recursive member state, byte discriminators in canonical alternative order, and dense member columns. `0xff` means NULL. RowBinary interleaves the discriminator and selected value. Writes validate member order and schema. |
| `Dynamic` | Native supports legacy mode `1` with its max-types field and flattened mode `3` with size-dependent indexes and a dedicated NULL index. The decoder rejects unsupported legacy SharedVariant members. The server audit also recorded V2 mode `2`, which removes the max-types field at revision `54473`, and MergeTree disk mode `4`. |
| `JSON` | Native supports legacy object mode `0`, String mode `1`, and flattened mode `3`, which materializes dynamic and overflow paths. The codec rejects unsupported legacy overflow. The server audit also recorded V2 object mode `2` at revision `54473`. RowBinary uses path/value pairs or negotiated String payloads. Its `0x30` binary type descriptor is versioned independently of the Native column mode. Legacy `Object('json')` is a separate schema case. |
| `QBit` | Two-argument floating `QBit(T,N)` uses MSB-first Native bit planes with `ceil(N/8)` bytes per row per plane. Tests cover exact Float64 values and dimensions crossing byte boundaries. RowBinary emits length and scalar elements. Three-argument stride layouts and newer element families such as `Int8` are outside this codec baseline. |

The E2E suite probes server capabilities and exercises types with their actual output settings. Tagged binary formats retain alternatives, exact numeric values, and path distinctions that untyped JSON can lose. Decoders enforce bounds on malformed, truncated, and deeply nested data. [Compatibility and benchmarks](reference/20-compatibility-and-benchmarks.md)

## 3. `database/sql` evaluation

### Measured cost and source attribution

The published `clickhouse-go/v2` measurements compare the standard SQL API with the upstream ClickHouse API. They are elapsed-time results for specific programs and are independent of go-ckom performance. The write programs append one million rows to a ClickHouse `Null` table and include input construction in the timed window. The column-building comparator also includes construction of its growing input slices. [Pinned upstream benchmark](https://github.com/ClickHouse/clickhouse-go/blob/8d1e509ce57219472232d909ea16176470ea36b1/README.md)

| Workload | Standard SQL | ClickHouse API | Elapsed increase |
| --- | ---: | ---: | ---: |
| Write, row append | 604.953 ms | 368.245 ms | +64.3% |
| Read, row scan | 883.196 ms | 731.359 ms | +20.8% |
| Write, column-building comparator | 604.953 ms | 581.322 ms | +4.1% |

Source inspection explains the extra work without assigning a measured cost to individual operations. The SQL write path boxes inputs and checks `[]driver.NamedValue`, constructs `[]driver.Value`, then constructs `[]any` before calling the driver's row `Batch.Append`. The SQL read path calls `Column.Row` per cell, boxes it as a driver value, and `database/sql.Rows.Scan` performs a second conversion pass for caller destinations, including reflection on applicable paths. The ClickHouse API's row scanner also incurs per-cell work. Typed column buffers can decode or append in bulk before any opt-in row materialization.

### Feature and correctness boundaries

- A standard statement has no column-oriented equivalent to `PrepareBatch`, `Batch.Column`, `Flush`, and `Send`. The audited `Begin`/`Prepare`/`Commit` path buffers rows and calls `Batch.Send` at commit. This upstream behavior provides batch submission, with rollback limited to discarding staged work and retiring the connection.
- `WITH TOTALS` needs a separate result. The audited SQL wrapper can put totals in `NextResultSet`, but has no dedicated extremes channel. Standard SQL has no counterparts for ClickHouse `Progress`, `ProfileInfo`, `ProfileEvents`, and `Logs` callbacks. The reference driver exposes several via driver-specific context options.
- The seven standard `driver.Value` types are `nil`, `int64`, `float64`, `bool`, `[]byte`, `string`, and `time.Time`. Wide integers, precise decimals, ordered maps, typed tuples, nullable values, `Variant`, `Dynamic`, `JSON`, aggregate states, and QBit require ClickHouse-specific representations or explicit scalar projections. Even `UInt64` can exceed `MaxInt64`. A scalar conversion policy must either preserve the value exactly, such as via documented decimal text, or return an unsupported conversion error.
- `database/sql` can silently retry on `driver.ErrBadConn`. Returning that signal after query bytes may have reached ClickHouse can repeat a write whose outcome is unknown. Retire the socket while preserving the original error and execution state at that boundary.

### Decision

The primary API owns typed columns, batches, protocol metadata, cancellation, pooling, and sessions. The stdlib-only `sqlcompat` adapter uses that client for DDL, non-transactional migrations, and scalar queries. `sqlcompat.NewConnector` supplies a `driver.Connector` for `sql.OpenDB`. Existing clients are borrowed by default, and DSN connectors own the client they open. The adapter's pooled connections are logical and leave transport leases to the primary client.

The adapter implements `driver.ExecerContext`, `driver.QueryerContext`, `driver.Pinger`, `driver.Validator`, `driver.SessionResetter`, and `driver.NamedValueChecker` alongside the required connection and rows interfaces. Rows expose database type names, scan types, nullability, lengths, and Decimal precision and scale. The adapter accepts scalar `sql.Named` bindings and returns exact text for values such as wide integers and Decimals. `UInt64` uses `int64` when it fits and decimal text otherwise, with `sqlcompat.WithUInt64OverflowError` available for strict callers.

For `IN (...)` and `NOT IN (...)`, lists of at least two plain placeholders such as `?` or `$1` collapse into one bound `Array(T)` when all values are non-nil and share an inferred scalar type. Mixed types, nulls, and expressions keep their scalar bindings.

Native `BeginTx` with default options supports preparing a single insert shape, appending rows, and submitting the batch at commit. Transactions outside this insert batch contract return `sqlcompat.ErrTransactionsUnsupported`. The live suite exercises Goose-style DDL and version-table queries over both transports. Use Goose's ClickHouse dialect and mark SQL migrations with `-- +goose NO TRANSACTION`. The adapter exposes `driver.ErrBadConn` only at safe retry points. Once a request may have reached ClickHouse, it preserves the original failure and suppresses automatic replay. [Live benchmark results](#6-verification-and-zero-rot-documentation)

## 4. Go 1.27 type system and dual-path query and write architecture

### Language constraints and exact types

The compiler probes in the DSL report used `go1.27.4 darwin/arm64`. go-ckom uses concrete generic methods such as `Query[E].Select1[T]` and `(*RowBinder).Bind[T]`. Interfaces cannot declare generic methods, and a method receiver cannot narrow an existing type parameter. The package-level `Final[E FinalizableEngine]` and `Prewhere[E MergeTreeFamily]` helpers encode those narrower bounds. Nullable lifting uses package-level helpers to avoid recursive receiver instantiation with `Option[T]`. Already-nullable expressions use a pass-through helper to preserve one option layer.

| `cktype` value | Representation and validation |
| --- | --- |
| `Decimal` and `DecimalSpec` | Decimal holds an exact signed coefficient and scale. It uses an inline `int64` fast path, two inline limbs for signed 128-bit values, and an owned `*big.Int` for larger coefficients and intermediates. `DecimalSpec` owns declared precision `P` in `1..76`, scale `S` in `0..P`, and storage width. The storage boundary rescales and checks `abs(coefficient) < 10^P`. Inexact scale reduction requires explicit quantization. |
| `Int128`, `UInt128`, `Int256`, `UInt256`, `UUID` | Integers use fixed limbs, checked narrowing, and exact parsing and conversions. UUID uses a 16-byte value in RFC order and swaps lanes in the codec. |
| `Option[T]` | `Unset` is the zero state and denotes omission or `DEFAULT`. `NullState` explicitly encodes NULL for nullable schemas. `Present` carries a typed value, including zero, false, or an empty string. A missing projected field is a decode error. Insert and JSON boundaries preserve the three states. |
| `Date32`, `DateTime64`, `Time`, `Time64`, `BFloat16` | Civil day counts and exact scaled ticks have checked bounds and separate timezone interpretation. ClickHouse `Time` and `Time64` represent clock values or elapsed time and require server support. `BFloat16` preserves the exact 16-bit representation. |
| `JSONDoc`, `Variant`, `Dynamic`, `AggState[T]`, `QBit` | Bounded, owned JSON documents with explicit path and null semantics. Tagged Variant members and Dynamic payloads retain ClickHouse type identity. Aggregate state carries an immutable payload and function signature with `T` denoting its merge result. QBit preserves element width and schema dimension, with stride gated by codec and server capability. |

### Engine and column capabilities

`Table[E Engine]` and `Query[E Engine]` carry engine identity in their type parameters. `MergeTreeFamily` gates `PREWHERE` and `SAMPLE`, with a valid sampling key required where applicable. `FinalizableEngine` covers supported merge semantics for Replacing, Summing, Aggregating, Collapsing, and VersionedCollapsing families. Ordinary `MergeTree` rejected `FINAL` on both DSL probe releases. Graphite and Coalescing have distinct engine descriptors and depend on server support. `AlterableEngine` limits applicable schema operations. `Memory` and `Log` expose their own capabilities. `View` and `MaterializedView` are readable relation kinds with dedicated DDL nodes. The compiler checks capabilities known from the schema, while server-dependent support follows the ClickHouse release and configuration.

`WritableCol[T]` supports typed reads and writes. `ComputedCol[T]` exposes read-only `MATERIALIZED` and `ALIAS` expressions, and `EphemeralCol[T]` models write-only `EPHEMERAL` columns. Defaulted writable columns may be omitted. The compiler preserves logical source IDs through aliases and projections and validates ownership, computed status, and uniqueness when columns are combined dynamically.

### One SQL IR and parameter namespace

- `cksql` constructs immutable fragments from trusted SQL text, identifier nodes, typed parameter holes, and other fragments. Identifier segments and type grammar are validated separately. `cksql.Raw` marks trusted text. The complete SQL API rejects unterminated or multiple statements.
- One `{orm_paramN:Type}` collector carries parameter names, types, raw values, and forced settings across CTEs, subqueries, union branches, and insert-select. Placeholders refer to the shared type registry. The transports apply their own escaping after SQL lowering.
- Ordinary `IN` and `NOT IN` value lists use typed Array parameters. The compiler splits these at a 40,000 UTF-16 code-unit budget between elements, preserving order and keeping an oversized single element intact. Nonliteral operands use an expression list. `Contains`, `StartsWith`, and `EndsWith` escape literal backslashes, `%`, and `_` before adding wildcards. A caller-authored `LIKE` or `ILIKE` retains its pattern semantics.
- The compiler validates inner, outer, cross, and ASOF join shape and source identity. Nullable joins force `join_use_nulls = 1` and reject conflicting settings even when nested. A projected match marker such as `toUInt8(1)` becomes NULL on an unmatched side and stays present for a matched row with all-null or empty data. Scalar and whole-row nullability survive derived references.
- The compiler renders `WITH` CTEs, `SELECT`, `FROM` with per-source `FINAL` and `SAMPLE`, joins and `ARRAY JOIN`, `PREWHERE`, `WHERE`, `GROUP BY` with `WITH TOTALS`, `HAVING`, `ORDER BY`, `LIMIT BY`, ordinary limits and offsets, and settings in deterministic order. The transport adds the requested format. `UNION ALL` and `UNION DISTINCT` preserve branch-local scope and validate positional arity and type compatibility. Totals use a separate result channel.
- `fn` descriptors validate input types and infer the ClickHouse result used for decoding. `fn.SumDecimal` and `fn.SumIfDecimal` expose `Decimal(min(76, max(38, P)), S)` using a result cast, consistent with the parity audit. A cast on the input changes the accumulator type and becomes part of the stored signature for state functions. The result cast cannot recover an overflowed accumulator.

### Zero-codegen reads and writes

`Select1` yields the value directly. `Select2` through `Select5` produce typed `Row2` through `Row5` values. `SelectRow` with `(*RowBinder).Bind[T]` declares the projection and typed destination mapping. A prototype validates the binder shape, while execution binds to local destinations. `ScanStructs[R]` offers an opt-in reflection path with cached field mapping, explicit `db` tags, and errors for duplicate or missing aliases. Retained results own their variable-length values.

`QueryRows[T]` exposes `All` for materialization, `One` for a single result, and `Stream` returning `iter.Seq2[T, error]`. Immutable query plans share frozen AST nodes and allocate mutable state for each execution. Streams acquire lazily, stop on `yield == false`, and cancel or drain according to the transport. A terminal error is reported once after any good prefix rows. Row hydration consumes decoded values from the response format.

`TypedBatch`, `BatchWriter`, and `AppendColumn[T]` fill typed column buffers for bulk ingest. Batch code checks table ownership, schema, and equal lengths before sending a block and rolls back partial local appends on error. Native blocks have a fixed column layout. Omitted columns are handled at the plan boundary, and incompatible mixed-omission batches fail before transmission. `InsertBuilder.Values` emits SQL `DEFAULT` where needed and keeps omission, NULL, and a present zero value distinct. `InsertFromSelect` checks target insertable columns and aligns output by position. Streaming `JSONEachRow` uses a typed encoder with transport backpressure and defined temporal and omission rules.

### Optional generation

`cmd/ckgen` uses `go/parser`, `go/ast`, `go/types`, `go list -json -compiled -export -deps`, and `go/importer.ForCompiler` backed by the selected export files. The Go tool resolves build settings, and explicit schema declarations serve as generator inputs. The generator emits table-specific row types and batch inserters such as `OrdersSelectRow`, `OrdersInsertRow`, and `OrdersBatchInserter`. The generated code is formatted deterministically and uses the same public APIs and codecs as handwritten code. `ckgen -check` detects drift. [Generated typed batch example](../examples/codegen-typed-batch/README.md)

## 5. Security, sessions, errors, telemetry, and Atlas DDL export

### Session lifecycle and cancellation

`RunInSession` creates a child session with an explicit or generated `ckom_` ID, normalizes the effective identity once, and pins HTTP sessions to an endpoint and Native sessions to a physical lease. Children inherit applicable defaults. Nested calls use distinct sessions, reject reuse of ancestor IDs and nested `session_check=1`, and maintain their own temporary-object registry. A top-level `session_check=1` requires an explicit ID. Losing a pinned Native lease ends its session continuity.

Each root client shares a FIFO concurrency queue with its descendants, keyed by the effective nonempty session ID. Stateless requests bypass it. Doubly linked waiters allow O(1) removal on cancellation. The limiter clears closures, listeners, and idle keys (`PERF-002`). Admission and release are idempotent. Canceled waiters leave the queue without executing. A stream holds its slot until exhaustion. Early close schedules bounded recovery and returns promptly while the slot remains held.

For an abandoned named HTTP session stream, recovery attempts out-of-session `KILL QUERY WHERE query_id = {id:String} SYNC` with the bound original query ID, a fresh request ID, and applicable auth and replica routing. It polls `SELECT 1` in the affected session even if the kill fails. A parsed `SESSION_IS_LOCKED` is the only retryable probe error. The interval increases from 10 ms up to 250 ms, subject to the configured request timeout or a 30 s default. Each probe is bounded by the remaining budget. Success, a different probe failure, or budget exhaustion releases the local slot. Native cancellation follows the packet and lease boundary in §2. Cancellation can leave server execution unknown, and the client avoids automatic write replay in that state.

The session validates and registers temporary names before creation, deduplicates them, and cleans them in reverse order with `DROP TEMPORARY TABLE IF EXISTS` on the owning session and a separate cleanup deadline. It collects cleanup and lease-close failures, including failure to obtain a cleanup acknowledgement. `WithSessionOnCleanupError` reports these alongside the callback's outcome. Without a hook, a successful callback can return a cleanup error, and a failed callback retains its original error.

### Closed errors and telemetry

Error kinds are `client_validation`, `session`, `internal`, `decode`, `request_failed`, `timeout`, and `aborted`. Errors carry safe operation and transport metadata where applicable, including query ID, server code, and decoded field or row location. Errors preserve causes for `errors.Is` and `errors.As` where safe. `ExecutionState` records what the exchange established independently of error kind.

For server rejections, both HTTP and Native TCP keep `Error.Message` and `err.Error()` sanitized. The rendered error uses the server code and name or HTTP status where available. Callers can inspect bounded diagnostics explicitly in HTTP's `Error.ResponseText`, which is empty on authentication failures, or Native TCP's `Error.Exception`. Those fields can contain SQL and parameter values echoed by ClickHouse.

| State | Meaning |
| --- | --- |
| `not_sent` | The operation failed locally or the transport proved that it did not send the request. |
| `rejected` | A definitive server failure or known response/decoding failure was observed. An insert can have acknowledged earlier blocks or other side effects. |
| `unknown` | Transmission, timeout, cancellation, or an incomplete exchange left the server outcome uncertain. |

`QueryPlugin` uses per-execution scopes, starts hooks in registration order, and finishes them in reverse order. Each scope ends exactly once, including early consumer stop and terminal errors with partial rows. Hook failures leave the application outcome intact. `NewSlogPlugin` and the dependency-free `otel` tracer interface use the same lifecycle. `contrib/otel` supplies the OpenTelemetry bridge. Validated W3C trace fields propagate through the selected transport. With no logger or plugins configured, the direct path skips event creation, fingerprinting, dispatch, and observer-only stream accounting (`PERF-006`). Tests compare observed and unobserved requests on the wire.

The classifier uses the audited fixture of 647 ClickHouse error code/name pairs from v26.3.48.2 and 64 HTTP status codes. The fixture test verifies the SHA-256 of ordered compact JSON with `clickhouse` pairs and `http` codes against `2c7a3e4dd80f08f3ac552c32cf6698942a8fe3bfb8a7d979066ffa4c8a496925`. The numeric code and fixed lookup select a bounded category, with `_OTHER` for unknowns. Default instrumentation emits safe operation, outcome, duration, and available row and byte statistics. It omits raw SQL, parameters, response bodies, arbitrary exception names, messages, stacks, credentials, and headers. Diagnostic export is opt-in and applies redaction and size limits.

### Security and reliability invariants

| Audit item | Implemented behavior |
| --- | --- |
| `F1` | Schema and descriptor validation check `Enum8` and `Enum16` members against their signed widths and escape enum labels independently. |
| `SEC-002` | One parameter collector preserves names, types, raw values, and forced settings across nested and outer plans. |
| `SEC-003` | The session validates and registers temporary names, cleans up its own temporary objects, and preserves the callback error. |
| `SEC-004` | HTTP detects exceptions at protocol boundaries with tag and length checks when announced and anchored legacy fallback. Valid prefix rows survive errors, including corrupt or truncated bodies. |
| `SEC-005` | Default diagnostics use closed classification tables and safe, owned fields. Explicitly enabled diagnostics apply bounded redaction. The original error remains available to the caller. |
| `SEC-006` | Malformed DSNs return a fixed diagnostic without credentials. Valid DSNs strip URL userinfo after extracting auth. |
| `REL-001` | One normalized effective session ID drives the wire, limiter, routing, and events. Explicit disable is distinct from omission. |
| `REL-002` | Upload paths validate before acquiring sources, close each source once, and preserve the primary failure. A failed, stalled producer can finish shutdown after the session slot is released. A close error surfaces when it is the only failure. |
| `REL-003` | Logger and hook failures are contained on successful and failing query paths. |
| `REL-004` | The API validates synchronously. Streamed uploads report producer failures at the operation boundary. |
| `REL-005` | The HTTP request builder canonicalizes header names before merging and applies protected transport, session, and routing headers last. |

The single-statement lexer recognizes single and double quotes, backtick identifiers, `--` and `#` line comments, `/* ... */` block comments, and matching `$tag$...$tag$` heredocs. It handles escaped and doubled delimiters in their appropriate states, counts a semicolon only in SQL code, permits trailing terminators and comments, and rejects further code or unterminated syntax. Placeholder allocation is separate. The typed compiler validates arbitrary identifiers and types at the trust boundary and binds values.

### Deterministic DDL and Atlas

`ExportDDL(schema Schema, opts ExportOptions) ([]byte, error)` returns validated SQL. `ExportSchemaSQL(w io.Writer, schema Schema, opts ExportOptions) error` writes the validated output to a writer and propagates write errors. Both validate the entire schema before output. They emit UTF-8 with LF, stable indentation and terminators, quoted qualified identifiers, and typed literals. Persisted DDL has zero parameter slots.

The exporter orders relation dependencies topologically, breaking ties by qualified name, and rejects duplicate names, unresolvable dependencies, and cycles. It preserves semantic order for columns, keys, codecs, TTL actions, and projections, and sorts map-like settings by key. It emits engine, partition, primary/order/sample keys, TTL, settings, and table comments in consistent order. View dependencies include materialized view `TO` destinations. Session temporary objects use a separate export mode.

`IF NOT EXISTS` and `ON CLUSTER` are explicit deployment options. Plain canonical SQL serves as Atlas desired state. To verify a migration, run `atlas migrate diff initial --to file://schema.sql --dev-url ...` against a disposable, version-matched ClickHouse dev database, apply it to a clean dev database, and check that the next diff is empty. Compare schema semantics because the server can normalize equivalent expressions in `SHOW CREATE`. The DSL report executed its DDL fixture on 24.8.14.39 and 26.8.52.10. Its Atlas CLI probe reached the ClickHouse driver login requirement, with no Atlas diff or replay result recorded. [Atlas ClickHouse guide](https://atlasgo.io/guides/clickhouse)

## 6. Verification and zero-rot documentation

The recorded go-ckom live snapshot below used `clickhouse/clickhouse-server:26.3`, reporting version `26.3.76.2` and Native revision `54583`. The harness probes HTTP and Native independently, records server settings and capabilities, seeds shared fixtures, and exercises wire behavior, error completion, backpressure, session recovery, and failover. Its industry suites cover FinTech, AI/APM, metering, CDC, clickstream, social JSON, and IoT with deterministic data and independent result checks. The RealWorld and Adversarial suites also cover binary insert payloads, multiple Native dictionaries, compressed mid-stream HTTP exceptions, and writes with lost acknowledgments. [E2E guide](../e2e/README.md)

| Suite | Recorded result |
| --- | --- |
| Root unit and integration | 1,819 passing checks across 19 packages, 96.7% aggregate statement coverage |
| `contrib/otel` | 16 passing checks, 100.0% coverage |
| Live E2E · `CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 1,014 passing assertions (104 top-level, 910 subtests) |
| Proxy, HTTPS, Native TLS, and mTLS · `bash ./e2e/run-proxy.sh` | 23 passing assertions (4 top-level, 19 subtests) |
| `TestLoadStreamingMillion` | HTTP 3.94 s / 2.76 MB peak sampled heap growth. Native 6.68 s / 2.54 MB peak sampled heap growth. |

The earlier Docker reference audit used ClickHouse `26.3.76.2` on `linux/arm64`, with independent HTTP and Native probes. It counted 34 ck-orm E2E files and 14 runnable examples, with 278 passed, 3 skipped, and 0 failed across 48 files in the combined upstream run.

| Make target | Verification contract |
| --- | --- |
| `test` | Offline package tests and runnable examples via `go test ./...`. |
| `race` | `go test -race ./...` for shared builders, transport and session bookkeeping, hooks, and close paths. |
| `cover` | `go test -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...` for cross-package statement coverage. Track fault and ambiguity cases independently. |
| `vet` | `go vet ./...` for package analysis. |
| `check-zerodep` | Reject `require` directives or any output beyond the exact root module line with `GOWORK=off`. Build with `CGO_ENABLED=0`. |
| `e2e` | Run the Compose harness through `bash ./e2e/run.sh`. Execute the same behavioral contract against Native and HTTP. |
| `e2e-proxy` | Run `bash ./e2e/run-proxy.sh` for TLS, mTLS, proxy routing, RBAC, and failure paths. |
| `bench` | Run the isolated five-library suite, validate live row counts on ClickHouse 26.3, and capture raw metrics and environment metadata. |
| `docs-check` | Run `go run ./cmd/docgen --check`, `go run ./cmd/docgen --check-i18n`, and `go test ./docs/...`. |

### Live 100,000-row benchmarks

Five-library benchmarks ran on Apple M1 Max with Go `1.27.4` and Docker ClickHouse `26.3.77.6` (revision `54584`). Each operation processes 100,000 rows using the same `Memory` schema and fixture. The table reports the median-time sample from three runs of three iterations. Each write is independently counted and truncated outside the timing window. The timed reads distinguish full row materialization, row-by-row scan, and reusable column buffers. [Full benchmark results and raw samples](../e2e/bench/README.md)

| Path | Write rows/s | Read rows/s |
| --- | ---: | ---: |
| go-ckom Native TypedBatch / ScanStructs | 1,293,266 | 2,477,912 |
| go-ckom Native BatchWriter / RowBinder | 968,686 | 952,239 |
| go-ckom sqlcompat Native TxBatch / scan | 817,533 | 1,303,808 |
| ch-go Proto (uncompressed) | 1,179,543 | 4,414,153 |
| clickhouse-go/v2 Native Batch / Select | 1,100,826 | 1,980,446 |
| Uptrace Insert / Select | 1,153,230 | 2,711,562 |
| GORM CreateInBatches / Find | 701,343 | 1,146,667 |

### Documentation checks

`cmd/docgen` renders the English and Simplified Chinese references, English chapter pages, and LLM files from ordered Markdown sources. It rebases relative links and checks translation source hashes, Go fence IDs, and example markers. For all 18 runnable examples it captures statements, parameter values, settings, and formats from `-capture-json`. The example tests exercise capture offline, and the tagged live tests run the examples against ClickHouse. [English reference](reference.md) · [Examples catalog](examples/index.md) · [LLM index](llms.txt)

`docs/docs_test.go` compiles authored Go fences against the root module in a temporary module with `GOWORK=off`, checks relative link targets, and runs the generator's drift and i18n checks. `make docs-check` is the entry point for these checks. [Makefile](../Makefile) · [Documentation style guide](src/STYLE.md)

## 7. Relationship to ck-orm

go-ckom takes its query model and safety rules from ck-orm, its TypeScript counterpart. The reference point is ck-orm v0.0.34 at `d705b67791d3ca988db89ae01d5ad133e1cb5242`. The table lists the deliberate differences in behavior that both libraries have, so a reader can tell a decision from drift. It does not list features only go-ckom has, such as `database/sql` compatibility in `sqlcompat`.

| Topic | ck-orm | go-ckom | Reason |
| --- | --- | --- | --- |
| Where a statement runs | A builder comes from a client, and awaiting it sends it. | A builder is a value with no client. `ctx` and a `*Client` or `*Session` are arguments of the call that sends it. | Go passes cancellation explicitly, and one builder can run on any client or session. |
| Right side of a left join | The builder forces `join_use_nulls = 1` and infers the right side as nullable. | The builder forces the same setting. The caller lifts each right-side projection with `JoinedNullable`, and the compiler rejects a direct column projection that is not lifted. | A Go column has one static type. It cannot change with the join it is used in. |
| Repeated `where` | A later call replaces the predicates of an earlier call. | Calls accumulate and are joined with `AND`. | Replacing a predicate widens the query without an error. |
| Optional filters | `where`, `and`, and `or` skip an `undefined` predicate. A predicate whose value is `undefined` throws. | Go has no `undefined`. `EqOpt`, `InOpt`, and the other `Opt` helpers return an omitted predicate for a nil pointer or an empty slice, and `Where`, `And`, and `Or` skip it. The `ckadmin` compilers for `DELETE`, `UPDATE`, and `KILL` reject a predicate that omitted anything. | The skip exists to build SELECT filters from optional input. In a statement that changes or stops something, a skipped filter widens the effect. |
| Required insert columns | The insert row type requires every column without `DEFAULT`, so an omission fails type checking. | `Insert(...).Values` and `InsertFromSelect` return an error when the statement is built if a column without a declared default is missing. `DefaultValue(col, cktype.None[T]())` requests the default on purpose. | Go cannot derive a required field set per table for free-form assignments, so the check runs when the statement is built. |
| Management statements | Out of scope. `ALTER` and migrations stay in the application's migration tool. | Schema comparison and versioning are out of scope in the same way. The `ckadmin` package compiles `ALTER TABLE`, access control, backup, and similar statements without sending them. The root package does not contain them. | A Go service often issues these statements itself. A separate package holds the root package to ck-orm's scope. |

Two controls keep the root package at that scope. `TestExportedAPI` compares the names it exports with `testdata/exported_api.txt`, as ck-orm pins its public exports in `public_api.test.ts`. The [package DAG](#package-dag) shows `ckadmin` layered on the root package.
