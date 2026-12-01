# go-ckom Architecture and Engineering Decision Record

## Overview

**Status** Target architecture adopted for the scaffold. The module, build entry points, license inventory, and this record are present. The packages, CLI tools, E2E harness, and generated documentation described here are implementation targets.

go-ckom is a typed ClickHouse query, schema, and execution library. It will use a columnar core over Native TCP and HTTP(S), with a shared type registry, a parameterized SQL compiler, and a Go standard library-only root module. The first compatibility contract targets ClickHouse 24.x–26.x. Individual engine, type, and serialization features require release-specific evidence.

The design uses four research reports. `01-ck-orm-parity.md` records the TypeScript behavior of ck-orm v0.0.34 at `d705b67791d3ca988db89ae01d5ad133e1cb5242`. `02-protocol-and-zerodep.md` audits the pinned Go clients, codecs, server source, published benchmark, and licenses. `03-go-dsl-and-types.md` records compiler and SQL probes and proposes the Go API. `04-e2e-docker-industry.md` documents the Docker verification and proposes the test and documentation contracts. Observations below refer to those baselines. Specification language describes what go-ckom must implement and verify.

1. [Zero-external-dependency philosophy and package DAG](#1-zero-external-dependency-philosophy-and-package-dag)
2. [Dual-transport protocol architecture](#2-dual-transport-protocol-architecture)
3. [`database/sql` evaluation](#3-databasesql-evaluation)
4. [Go 1.27 type system and dual-path query and write architecture](#4-go-127-type-system-and-dual-path-query-and-write-architecture)
5. [Security, sessions, errors, telemetry, and Atlas DDL export](#5-security-sessions-errors-telemetry-and-atlas-ddl-export)
6. [Verification and zero-rot documentation](#6-verification-and-zero-rot-documentation)

## 1. Zero-external-dependency philosophy and package DAG

The root `go.mod` declares `go 1.27` and has zero `require` directives. With `GOWORK=off`, its complete selected module list must be precisely `github.com/MunMunMiao/go-ckom`. The root builds with `CGO_ENABLED=0`. Both transport stacks, the DSL, the optional scalar SQL adapter, and root-module tooling must fit that boundary.

| Audited root | Go directive | Direct requirements | Declared indirect requirements | Selected external modules | External modules in root package import closure |
| --- | --- | ---: | ---: | ---: | ---: |
| `go-ckom` scaffold | `1.27` | 0 | 0 | 0 | Pending the root package |
| `ClickHouse/ch-go` | `1.26.0` | 20 | 10 | 46 | 20 |
| `ClickHouse/clickhouse-go/v2` | `1.26.0` | 12 | 47 | 98 | 14 |

The audit's selected-module figures exclude the main module and include modules selected for tooling and tests. The import-closure figures measure the root package on Darwin/arm64, excluding the main module and standard library. The upstream clients share compression dependencies through `ch-go`, including LZ4, CityHash, and Zstandard. The proposed root graph uses in-tree portable implementations for the two compact algorithms and an explicit hook for optional Zstandard.

### Package DAG

The table is a topological order of permitted direct imports within the project. Each row may import the standard library. A dash denotes a leaf relative to project imports.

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
| `internal/ir/` | `cktype`, `internal/chtype`, `internal/sqllex` | Immutable expression, query, and schema nodes and common lowering primitives |
| `internal/chframe/` | `internal/wire`, `internal/cityhash`, `internal/lz4block` | Checksum-verified compression frames, chunking and optional codec dispatch |
| `internal/nativeblock/` | `internal/wire`, `internal/chtype` | Native block envelope, column metadata, state prefixes, and column buffers |
| `cksql/` | `internal/ir`, `internal/chtype` | Composable SQL fragments with typed holes and identifiers |
| `fn/` | `cktype`, `internal/ir`, `internal/chtype` | Typed ClickHouse functions, aggregate descriptors, and result inference |
| `internal/tcp/` | `internal/wire`, `internal/chtype`, `internal/chframe`, `internal/nativeblock`, `internal/pool`, `internal/sqllex`, `internal/errcodes` | Native handshake, packets, and exchange lifecycle |
| `internal/httpch/` | `internal/wire`, `internal/chtype`, `internal/chframe`, `internal/nativeblock`, `internal/sqllex`, `internal/errcodes` | HTTP(S) request envelopes, format readers, body ownership, and terminal errors |
| Root `ckom` | `cktype`, `cksql`, `fn`, `internal/ir`, `internal/chtype`, `internal/nativeblock`, `internal/tcp`, `internal/httpch`, `internal/sqllex`, `internal/errcodes` | Public client, schema, queries, binding, batches, sessions, and plugin contracts |
| `otel/` | Root `ckom`, `internal/errcodes` | Dependency-free tracer adapter and W3C trace propagation against the public plugin contract |
| `sqlcompat/` | Root `ckom` | Stdlib `database/sql` compatibility over the primary client |
| `cmd/ckgen` | — | Optional Go schema generator using standard tooling and the Go command. Generated files use public APIs. |
| `cmd/docgen` | — | Standard library documentation generation and validation. Snippet tests compile against the public API. |

`contrib/otel/go.mod` will contain the optional OpenTelemetry SDK bridge. `e2e/bench/go.mod` will contain the comparative benchmarks and the pinned upstream ClickHouse Go driver. Both can import the root through their own module graphs. The root dependency graph excludes both modules. Run their module checks with `GOWORK=off` and keep their external requirements out of root CI's module-closure check.

### In-tree source and provenance

The project license is Apache-2.0. Where the project incorporates upstream Apache-2.0, MIT, or BSD-3-Clause code or fixtures, preserve the applicable file-level terms and record the upstream revision, original path, local derivative path, and changes. Record a PR head SHA separately when using a patch from an upstream PR. Release artifacts carry the applicable license and attribution materials, including BSD-3-Clause binary notices and applicable Apache-2.0 §4 notices. The scaffold holds the byte-for-byte reference texts and records candidate origins in the notice inventory. [Third-party notices](../THIRD_PARTY_NOTICES.md)

## 2. Dual-transport protocol architecture

Resolve ClickHouse type descriptors once and use the same scalar and column codecs for Native TCP blocks and HTTP Native blocks. Use the same descriptors for HTTP RowBinary field codecs and typed JSON hydration. The transports own their envelopes, authentication, connection reuse, cancellation, and completion. Packet revision, server release, query format, and a type's serialization mode are separate inputs to compatibility checks.

### Native TCP

- **Negotiation** Advertise `54460`, the chosen contract floor for 24.x–26.x. Record the peer revision and negotiate `min(peer, client)`. Read invariant `ServerHello` fields before using gated fields and reject peers below the floor. `ClientHello` sends client name and version, revision, database, username, and password. `ServerHello` supplies server name and version, revision, timezone, display name, and patch at this baseline. The succeeding Client Addendum carries the quota-key string and is gated at `54458`. Higher revisions need dedicated fixtures before adoption.
- **Packet state** Decode packet IDs as unsigned varints. The audited server enum describes client codes `0..14` and server codes `0..18`. The ordinary exchange implements the baseline subset and treats an unexpected packet as a protocol failure. Start with Hello (`0` in each direction). Send client Query (`1`), optional external Data (`2`), and a zero-column, zero-row Data delimiter. For inserts, wait for the server's Data (`1`) sample schema and any `TableColumns` (`11`) metadata before sending typed input. A zero-row block with columns still conveys schema. End insert input with an empty Data delimiter. Read `EndOfStream` (`5`) or a terminal `Exception` (`2`) and surface any premature EOF.
- **Blocks and side channels** At the baseline, the TCP Data envelope carries a temporary/external table name outside compression. The Native block starts with `BlockInfo`, then the column count and row count. `BlockInfo` has overflow flag tag `1`, signed bucket tag `2`, and terminator `0`. Each column has name and type followed by `has_custom_serialization` at `>=54454`. Write a zero marker and reject unsupported custom layouts explicitly. Recursive type state prefixes, including dictionary and advanced-type state, are independent of that marker. Decode `Progress` (`3`) with elapsed nanoseconds at `54460`, `ProfileInfo` (`6`), `Totals` (`7`), `Extremes` (`8`), `Log` (`10`), and `ProfileEvents` (`14`) so packets stay aligned even without observers. Give totals and extremes separate result channels. Baseline Log and ProfileEvents blocks are uncompressed. `Exception` carries the code, name, message, stack, and nested flag. Preserve the code in a typed error.
- **ClientInfo and parameters** Send the revision-gated initial identity, timestamp, client metadata, quota key, distributed depth, trace information, and replica fields. Encode W3C tracing with a presence byte, 16 trace-ID bytes, 8 span-ID bytes, trace-state String, and a flags byte. Reverse the bytes within each 64-bit ID word while preserving word order. Use typed settings and revision `54459+` query parameters. Apply ClickHouse escaped-text encoding first, then the additional quoted Field dump escaping (`fieldDumpEscaper`) for the Native envelope.
- **Lease and cancellation** Lease the socket to one query owner at a time. Use `net.Dialer.DialContext` and `tls.Client.HandshakeContext` under a finite budget. Validate an idle leased socket with `Ping` (`4`) and `Pong` (`4`). Send `ClientCancel` (`3`) through the serialized writer only at a safe packet boundary and under a short deadline. If blocked I/O prevents a safe write, interrupt it with the socket deadline and retire the connection. Early stream close uses the same ownership rules. Return a socket to the pool only when packet and decompressor boundaries are synchronized and the terminal state is known. Rotate endpoints for safe establishment failures and preserve the original error on retirement.

### HTTP(S)

- **Connection lifecycle** Use `net/http` and a reusable `http.Transport`, with `ProxyFromEnvironment` as the default proxy policy. Expose `MaxIdleConns`, `MaxIdleConnsPerHost`, `MaxConnsPerHost`, `IdleConnTimeout`, and `ResponseHeaderTimeout`. The request context bounds body streaming. A streamed insert uses a bounded producer with cancellation and body close propagated to it. Consume each response through its format's terminal boundary or explicitly close the body to release resources.
- **Formats** Send `client_protocol_version=54460` for `Native` output and decode with that output revision. Encode `Native` inserts at revision `0`, starting at column and row counts without TCP packet wrapping, `BlockInfo`, or a revision-gated custom-serialization byte. Support `RowBinary` with a declared schema and `RowBinaryWithNamesAndTypes` with validated header metadata, `JSON` envelopes, `JSONEachRow` streaming, and caller-selected raw formats. For streamed inserts, put `INSERT ... FORMAT ...` in the `query` parameter and send format data in the body. Reject contradictory API and SQL format selections.
- **Binding and auth** A `{orm_paramN:Type}` placeholder maps to `param_orm_paramN`. Encode typed values, applying the `namedStringEscaper` layer for HTTP, and URL-encode once with `url.Values`. Escape top-level and nested text according to their own contexts. Preserve SQL NULL distinctly from a literal backslash followed by `N`. Forward textual W3C `traceparent` and `tracestate`. Provide Basic or `X-ClickHouse-User` with `X-ClickHouse-Key`, TLS Bearer JWT from a caller provider, and mTLS with the configured certificate/auth selection. Keep credential and session affinity explicit across endpoints and redirects.
- **Buffering and terminal errors** Use `wait_end_of_query=1` for server-buffered completion when required. Streaming favors early rows and bounded client memory. Either path verifies the response body because an HTTP 200 can precede a server exception. Read bounded error bodies for non-success status and remove HTTP content coding before format validation. For ClickHouse compression, also retain a bounded raw diagnostic tail at frame failure. Server code and query ID accompany parsed terminal failures even after some good rows were delivered.

The 25.11+ tagged in-band body framing observed by the protocol audit is as follows.

```text
\r\n__exception__\r\n
<tag>\r\n
<error message with final newline>
<decimal message byte length> <tag>\r\n
__exception__\r\n
```

Verify the header-announced `X-ClickHouse-Exception-Tag`, anchored marker, footer tag, and byte length. The older untagged format is recognized only at a valid legacy terminal boundary or after a format parse failure, using a 64 KiB tail look-behind as in the audited typed HTTP reader. Ordinary strings and JSON properties can contain marker text. Require EOF at a complete block, row, or document boundary, and distinguish an incomplete compression frame, bad gzip footer, or truncated row from successful completion. A 200 insert body is also checked to completion. For streams, report a terminal error through the final read or `Err()` even after delivering a valid prefix.

### Compression and framing

Use the pure-Go ClickHouse `CH128` implementation of CityHash128 v1.0.2, with the offset-16 load and XOR updates in its long path. The audited extraction measures about 243 physical lines including shared helpers. Verify low/high word order against ClickHouse vectors. Use a portable raw LZ4 block codec. The audited fast slice measures 455–478 physical lines depending on included error definitions. The compression bound is `n + n/255 + 16`. Decode overlapping matches correctly, including offset one, and check every length and offset against the buffer and output limit.

| ClickHouse frame field | Encoding |
| --- | --- |
| Checksum | 16 bytes CH128, low and high words in little-endian order, over the following header and payload |
| Method | 1 byte, `0x02` for uncompressed, `0x82` for LZ4 (including LZ4HC payloads), `0x90` for ZSTD |
| Compressed size | 4 bytes `u32LE`, includes the 9-byte method and size header, excludes checksum |
| Uncompressed size | 4 bytes `u32LE` |
| Payload | `compressed_size - 9` bytes |

Reject a compressed size below 9, invalid hashes, and unexpected decoded lengths, including for method `0x02`. Apply a 128 MiB reader cap separately to compressed payload and uncompressed size before allocation or conversion. Write independent frames with at most `1048576` bytes (1 MiB) of **uncompressed input** per frame. A full wire frame may exceed 1 MiB. A frame boundary can cut through a column value, state prefix, or Native packet payload. TCP packet chunking is a distinct feature at revision `54470`. The issue audit records the reduction to a 256 MiB decompressed ceiling in the server change under discussion and the two Go clients' 1 MiB PRs. [ClickHouse issue #135099](https://github.com/ClickHouse/ClickHouse/issues/135099), [ch-go PR #1259](https://github.com/ClickHouse/ch-go/pull/1259), [clickhouse-go PR #2180](https://github.com/ClickHouse/clickhouse-go/pull/2180)

Use stdlib `compress/gzip` for HTTP content coding. The HTTP `compress=1` and `decompress=1` switches select ClickHouse checksummed framing and are distinct from `Accept-Encoding` and `Content-Encoding`. Allow ZSTD through an explicit pluggable codec hook and return an unsupported-codec error when the hook is absent. The audit measured 14,888 non-test Go lines, about 14.9k, and 26,541 total Go lines under the inspected upstream `zstd/` tree. Keeping this codec behind a hook preserves the core size and module goals.

### ClickHouse 24.x–26.x type codecs

| Family | Codec design and compatibility gate |
| --- | --- |
| Scalar and fixed-width | Fixed-width little-endian signed and unsigned integers, IEEE floats, `Bool`, varint-length `String`, and bounded `FixedString`. Validate enum labels and signed member widths. `BFloat16` carries its exact 16-bit representation, with the audited integration tests gated at 24.11+. |
| Wide numbers and decimals | Two or four least-significant-first limbs for 128-/256-bit integers, with signed two's complement. Decimals use signed fixed-width coefficients at 32/64/128/256 bits and the scale from the descriptor. Verify extreme values, precision and rescaling independently. |
| UUID and IP | Store UUID in RFC byte order and swap within each 64-bit lane on the wire. Serialize IPv4 as the little-endian conventional 32-bit value and IPv6 as 16 network-order bytes. Test IPv4-mapped IPv6 separately. |
| Temporal | `Date` and `Date32` are day counts, `DateTime` is second ticks, and `DateTime64` uses signed 64-bit scaled ticks with descriptor timezone. Gate `Time` and `Time64` by server support and test negative, pre-epoch, and named-zone values. |
| `LowCardinality` and `Nullable` | Native dictionary/key metadata and fixed-width indexes for `LowCardinality`. Native `Nullable` has a null map plus nested values, while RowBinary uses a flag and only encodes a nested field for present values. Keep nested prefixes separate from payloads. |
| `Array`, `Tuple`, `Map` | Native Array and Map use cumulative offsets and flattened columns. Tuple uses ordered child columns. Validate monotonic offsets and allocation budgets. Keep ordered Map entries and duplicate keys. RowBinary uses counts and row-order fields. |
| Aggregate types | `SimpleAggregateFunction(F,T)` delegates to `T`. `AggregateFunction` uses version- and signature-specific state codecs where registered. Offer SQL finalization for states without a supported codec. |
| `Variant` | Native mode `0` uses a `u64LE` prefix, recursive member state, byte discriminators in canonical alternative order, and dense member columns. `0xff` means NULL. RowBinary interleaves the discriminator and selected value. Validate member order and schema before writes. |
| `Dynamic` | Network mode `1` is legacy with a max-types field and SharedVariant fallback. V2 mode `2` removes that field and is revision-gated at `54473`. Mode `3` is flattened with size-dependent indexes and a dedicated NULL index. MergeTree disk mode `4` is a separate format. Reject unsupported legacy shared members or select a compatible projection. |
| `JSON` | Native mode `0` is legacy object with separate shared overflow data, `1` is String, `2` is V2 object at `54473`, and `3` materializes dynamic and overflow paths in the flattened form. Reject unhandled overflow explicitly. RowBinary uses path/value pairs or negotiated String payloads. Its `0x30` binary type descriptor has its own version and is separate from Native column mode. Treat legacy `Object('json')` as a separate schema case. |
| `QBit` | Two-argument floating `QBit(T,N)` uses MSB-first Native bit planes with `ceil(N/8)` bytes per row per plane. Preserve exact Float64 values and test dimensions crossing byte boundaries. RowBinary emits length and scalar elements. New three-argument stride forms group bit planes and need separate fixtures and gates, as do newer element families such as `Int8`. The audited Go parsers support the two-argument floating forms. |

Test type features at supported server releases and with actual output settings. Prefer tagged binary representations where untyped JSON would lose alternatives, exact numeric values, or path distinctions. Keep the decoder bounded on malformed, truncated, and deeply nested data.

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

The primary API owns typed columns, batches, protocol metadata, cancellation, pooling, and sessions directly. Build the optional stdlib-only `sqlcompat` adapter on top of the primary client for `goose` migrations, DDL, and simple scalar queries. Give callers a `driver.Connector` for `sql.OpenDB`. Assign ownership of a logical connection explicitly so the adapter pool and transport leases do not reserve the same resource twice.

Implement `driver.ExecerContext`, `driver.QueryerContext`, `driver.Pinger`, `driver.Validator`, `driver.SessionResetter`, and `driver.NamedValueChecker` alongside the required connection and rows interfaces. Use `RowsColumnTypeDatabaseTypeName`, `RowsColumnTypeScanType`, and `RowsColumnTypeNullable`, plus `RowsColumnTypePrecisionScale` when scalar Decimal is exposed. Accept documented scalar `sql.Named` bindings for typed placeholders. Reject transaction requests and exercise `goose` with the ClickHouse dialect, version-table queries, and `-- +goose NO TRANSACTION` migrations. Return `ErrBadConn` only when a request is provably unsent and retry is safe. Once a request may have reached ClickHouse, preserve the original failure.

## 4. Go 1.27 type system and dual-path query and write architecture

### Language constraints and exact types

The compiler probes in the DSL report used `go1.27.4 darwin/arm64`. Concrete generic methods such as `Query[E].Select1[T]` and `(*RowBinder).Bind[T]` compiled. Interfaces cannot declare generic methods, and concrete generic methods cannot implement a monomorphic interface method. A method receiver also cannot narrow an existing type parameter. Use package-level `Final[E FinalizableEngine]` and `Prewhere[E MergeTreeFamily]` helpers or a facade whose receiver already has the right bound. Nullable lifting uses a package-level function or a distinct expression implementation. A generic receiver method that re-instantiates its own type with `Option[T]` can expand recursively and fail compilation. Already-nullable expressions use an explicit pass-through helper to preserve one option layer.

| `cktype` value | Representation and validation |
| --- | --- |
| `Decimal` and `DecimalSpec` | Hold an exact signed coefficient and scale. Use an inline `int64` fast path, two inline limbs for signed 128-bit values, and an owned `*big.Int` for larger coefficients and intermediates. `DecimalSpec` owns declared precision `P` in `1..76`, scale `S` in `0..P`, and storage width. Rescale and require `abs(coefficient) < 10^P` at the storage boundary. Reject inexact scale reduction unless explicitly quantized. |
| `Int128`, `UInt128`, `Int256`, `UInt256`, `UUID` | Fixed limbs and checked narrowing for the integers, with exact parsing and conversions. Use a 16-byte UUID value in RFC order and keep lane swapping in the codec. |
| `Option[T]` | `Unset` is zero state and denotes omission or `DEFAULT`. `NullState` explicitly encodes NULL for nullable schemas. `Present` carries a typed value, including zero, false, or an empty string. A missing projected field is a decode error. Preserve all three states at insert and JSON boundaries. |
| `Date32`, `DateTime64`, `Time`, `Time64`, `BFloat16` | Civil day count and exact scaled ticks with checked bounds and separate timezone interpretation. Distinguish a time-of-day value from an instant and gate Time variants by server support. Preserve the exact 16-bit float representation. |
| `JSONDoc`, `Variant`, `Dynamic`, `AggState[T]`, `QBit` | Bounded, owned JSON documents with explicit path and null semantics. Tagged Variant members and Dynamic payloads retain ClickHouse type identity. Aggregate state carries an immutable payload and function signature with `T` denoting its merge result. QBit preserves element width and schema dimension, with stride gated by codec and server capability. |

### Engine and column capabilities

`Table[E Engine]` and `Query[E Engine]` carry phantom engine identity. `MergeTreeFamily` gates `PREWHERE` and `SAMPLE`, with a valid sampling key required where applicable. `FinalizableEngine` covers supported merge semantics for Replacing, Summing, Aggregating, Collapsing, and VersionedCollapsing families. Ordinary `MergeTree` rejected `FINAL` on both DSL probe releases. Gate Graphite and Coalescing capability separately by version. `AlterableEngine` limits applicable schema operations. `Memory` and `Log` expose their own capabilities. `View` and `MaterializedView` are readable relation kinds with dedicated DDL nodes. Validate server-dependent and raw relation capabilities before sending a query.

Use `WritableCol[T]` for typed reads and writes, `ComputedCol[T]` for read-only `MATERIALIZED` and `ALIAS` expressions, and `EphemeralCol[T]` for explicitly writable, write-only `EPHEMERAL` columns. Defaulted writable columns may be omitted. Preserve logical source IDs through aliases and projections. Validate target table membership, computed status, and uniqueness when columns are combined dynamically.

### One SQL IR and parameter namespace

- `cksql` constructs immutable fragments from trusted SQL text, identifier nodes, typed parameter holes, and other fragments. Validate identifier segments and type grammar separately. Treat `cksql.Raw` as an explicit trusted boundary. Reject unterminated or multiple statements at the complete SQL API boundary.
- Lower the entire AST through one `{orm_paramN:Type}` collector that carries parameter name, type, raw value, and forced settings through CTEs, subqueries, union branches, and insert-select. Placeholders refer to the shared type registry. Keep transport escaping outside SQL lowering and perform each escaping layer exactly once.
- Lower ordinary `IN` and `NOT IN` value lists to typed Array parameters within the observed 40,000-code-unit budget per chunk. Preserve stable chunk order and SQL grouping. Test oversize individual elements and retain the expression-list path for nonliteral operands. For `Contains`, `StartsWith`, and `EndsWith`, escape literal backslashes, `%`, and `_` at the LIKE layer before adding wildcards. A caller-authored `LIKE` or `ILIKE` pattern keeps its pattern semantics.
- Validate inner, outer, cross, and ASOF join shape and source identity. Force `join_use_nulls = 1` for nullable joins and reject conflicting settings even when nested. Project a non-nullable match marker from the nullable side, such as `toUInt8(1)`, and use NULL on the joined marker to distinguish an unmatched relation from a matched row with all-null or empty data. Lift scalar and whole-row nullability explicitly and preserve it through derived references.
- Render deterministically from `WITH` CTEs through `SELECT`, `FROM` with per-source `FINAL` and `SAMPLE`, joins and `ARRAY JOIN`, `PREWHERE`, `WHERE`, `GROUP BY` with `WITH TOTALS`, `HAVING`, `ORDER BY`, `LIMIT BY`, ordinary limits and offsets, settings, and transport format. Keep scopes around branch-local clauses in `UNION ALL` and `UNION DISTINCT` and validate positional arity and compatible types. Totals remain a separate result channel.
- Use `fn` descriptors to validate input types, infer the ClickHouse result, and select a decoder. Decimal `sum` and `sumIf` expose `Decimal(min(76, max(38, P)), S)`. The parity audit observed a result cast. A cast on the input is a separate decision about accumulator width and is part of the stored signature for state functions. A result cast cannot recover an overflowed accumulator.

### Zero-codegen reads and writes

`Select1` yields the value directly. `Select2` through `Select5` produce typed named `Row2` through `Row5` values. `SelectRow` with `(*RowBinder).Bind[T]` declares the projection and typed destination mapping. Validate the binder's shape with a prototype and bind to execution-local destinations. `ScanStructs[R]` offers an opt-in reflection path with cached field mapping, explicit `db` tags, and errors for duplicate or missing aliases. Retained results own their variable-length values.

`Rows[T]` exposes `All` for materialization, `One` for a single result, and `Stream` returning `iter.Seq2[T, error]`. Immutable query plans share frozen AST nodes and allocate mutable state for each execution. Streams acquire lazily, stop on `yield == false`, and cancel or drain according to the transport. Preserve terminal errors and report them once after any good prefix rows. Keep row hydration a consumer of typed column buffers.

`BatchWriter` and `AppendColumn[T]` fill exact typed column buffers for high-throughput ingest. Verify table ownership, schema, and equal lengths before sending a block. Roll back partial local appends on error. Native blocks have a fixed column layout, so handle omitted columns at the plan boundary and reject incompatible mixed-omission batches before transmission. `Values` writes native per-cell `DEFAULT` where needed and keeps it distinct from NULL and a present zero value. `InsertFromSelect` checks target insertable columns and aligns output by position with an explicit mapping. `JSONEachRow` uses a typed encoder with transport backpressure and documented temporal and omission rules.

### Optional generation

`cmd/ckgen` uses `go/parser`, `go/ast`, `go/types`, `go list -json -compiled -export -deps`, and `go/importer.ForCompiler` backed by the selected export files. Resolve build settings through the Go tool and use explicit schema declarations as generator inputs. Generate `SelectRow`, `InsertRow`, and `BatchInserter[T]` helpers backed by the same public typed APIs and codecs, with stable formatted output. Check that generated and handwritten paths serialize identical data and produce equivalent validation errors. Keep generated caller code outside `internal` imports.

## 5. Security, sessions, errors, telemetry, and Atlas DDL export

### Session lifecycle and cancellation

`RunInSession` creates a child controller with an explicit or generated `ckom_` ID, reliably normalizes the effective identity once, and pins HTTP sessions to an endpoint and Native sessions to a physical lease. Children inherit applicable defaults. Nested calls use distinct controllers, reject reuse of ancestor IDs and nested `session_check=1`, and maintain their own temporary-object registry. A top-level `session_check=1` requires an explicit ID. Losing a pinned Native lease ends its session continuity.

Maintain a per-root-client `session-concurrency` FIFO queue keyed by the effective nonempty ID and shared by descendants. Stateless requests bypass it. Use doubly linked waiters for O(1) cancellation unlink, clear closures and listeners, and remove idle keys (`PERF-002`). Keep admission and release idempotent, with no execution of a canceled waiter. An ordinary stream holds its slot until exhaustion. Early close schedules bounded recovery and returns promptly while the slot remains held.

For an abandoned named-session stream, use best-effort out-of-session `KILL QUERY WHERE query_id = {id:String} SYNC` with the bound old query ID, a fresh request ID, and applicable auth and replica routing. Then poll `SELECT 1` in the affected session, retrying strictly on a parsed `SESSION_IS_LOCKED` exception. Back off exponentially from 10 ms up to 250 ms within `request_timeout ?? 30s`, with per-probe deadlines limited by the remaining budget. Kill failure falls through to polling. Release the local queue slot on success, another poll failure, or budget exhaustion. Native cancellation remains subject to the packet and lease boundary in §2. General request cancellation may leave server execution unknown and grants no automatic write retry.

Register validated temporary names before create, deduplicate them, and clean them in reverse order with `DROP TEMPORARY TABLE IF EXISTS` using the owning session and an independently bounded cleanup context. Aggregate cleanup failures. Preserve a failed callback's original error and surface cleanup errors through the designated hook or session error contract. A disconnected or retired lease can prevent a cleanup acknowledgement. Keep that outcome visible.

### Closed errors and telemetry

Expose typed error kinds `client_validation`, `session`, `internal`, `decode`, `request_failed`, `timeout`, and `aborted`. Carry safe operation and transport metadata where applicable, including query ID, server code, and decoded field or row location. A typed `ServerException` carries the server code and available exception detail. Preserve causes for `errors.Is` and `errors.As` where safe. `ExecutionState` records what the exchange established, separately from error kind.

| State | Meaning |
| --- | --- |
| `not_sent` | The operation failed locally or the transport proved that it did not send the request. |
| `rejected` | A definitive server failure or known response/decoding failure was observed. An insert can have acknowledged earlier blocks or other side effects. |
| `unknown` | Transmission, timeout, cancellation, or an incomplete exchange left the server outcome uncertain. |

Implement `QueryPlugin` with per-execution scopes, start hooks in registration order, and terminal hooks in reverse order. End each scope exactly once, including early consumer stop and terminal errors with partial rows. Contain hook failures and preserve the application outcome. Provide an `slog` adapter and the dependency-free `otel/` tracer interface. The SDK adapter belongs in `contrib/otel`. Propagate validated W3C trace fields through the selected transport. With zero configured plugins or logger, take the direct path with no observation event, fingerprinting, dispatch, or observer-only stream accounting (`PERF-006`). Verify wire equivalence with and without observation.

Use the audited fixture of 647 ClickHouse error code/name pairs from v26.3.48.2 and 64 HTTP status codes. Verify the SHA-256 of the ordered compact JSON fixture containing `clickhouse` pairs and `http` codes against `2c7a3e4dd80f08f3ac552c32cf6698942a8fe3bfb8a7d979066ffa4c8a496925`. Derive categories from the known numeric code and fixed lookup, and use `_OTHER` for unknown categories. Keep classifier fields bounded. Emit safe operation, outcome, duration, and available row and byte statistics by default. Exclude raw SQL, parameters, response bodies, arbitrary exception names, messages, stacks, credentials, and headers. A separate opt-in controls diagnostic export, with redaction and size limits even when enabled.

### Security and reliability invariants

| Audit item | Required Go behavior |
| --- | --- |
| `F1` | Validate `Enum8` and `Enum16` numeric members as integers within the signed width at schema and descriptor boundaries. Escape enum labels independently. |
| `SEC-002` | Lower nested and outer plans through one parameter collector. Verify that names, types, raw values, and forced settings survive CTEs and other composition. |
| `SEC-003` | Validate temporary names, register and clean them in the owning session, and limit cleanup to temporary objects. Preserve the callback error. |
| `SEC-004` | Recognize exceptions only at protocol boundaries, with tag and length checks when announced and anchored legacy fallback. Preserve valid prefix rows and detect corrupt or truncated bodies. |
| `SEC-005` | Use the closed classification tables and safe owned fields for default diagnostics. Protect raw diagnostic export with explicit opt-in and bounded redaction, and keep the original caller error available. |
| `SEC-006` | Return a safe fixed diagnostic for malformed DSNs. Prevent credentials from appearing in error strings, causes, or structured logging. Strip URL userinfo after extracting valid credentials. |
| `REL-001` | Normalize effective session ID once for the wire, limiter, routing, and events. Distinguish explicit disable from omission. |
| `REL-002` | Validate before acquiring upload sources, close exactly once on all paths, and preserve the primary failure. Release session capacity without waiting for a failed, stalled producer to finish shutdown. Surface a sole close failure after otherwise successful completion. |
| `REL-003` | Observe and isolate logger and hook failures on both successful and failing query paths. |
| `REL-004` | Keep validation synchronous at the API boundary. Any adapter that launches asynchronous work must observe its failure and return one boundary error. |
| `REL-005` | Canonicalize header names before merging and apply protected transport, session, and routing headers last. |

The single-statement lexer recognizes single and double quotes, backtick identifiers, `--` and `#` line comments, `/* ... */` block comments, and matching `$tag$...$tag$` heredocs. Handle escaped and doubled delimiters in their appropriate states. Count a semicolon only in SQL code, allow trailing terminators and comments, and reject further code or unterminated syntax. Keep placeholder allocation separate from the lexer. Validate arbitrary identifiers and types at the trust boundary, and bind values through the typed compiler.

### Deterministic DDL and Atlas

Expose `ExportDDL(schema Schema, opts ExportOptions)` for validated bytes and `ExportSchemaSQL(w io.Writer, schema Schema, opts ExportOptions)` for streaming the validated output to a writer. Validate the entire schema before writing. Emit UTF-8 with LF, stable indentation and terminators, quoted qualified identifiers, and typed literals. Persisted DDL must have zero parameter slots. Propagate write errors.

Topologically order relation dependencies, breaking ties by qualified name. Reject duplicate names, unresolvable dependencies, and cycles. Preserve semantic order for columns, keys, codecs, TTL actions, and projections, and sort map-like settings by key. Emit engine, partition, primary/order/sample keys, TTL, settings, and table comments in consistent order. Model views and materialized views, including `TO` destinations, as dependencies. Keep session temporary objects in a separate export mode.

`IF NOT EXISTS` and `ON CLUSTER` are explicit deployment options. Use plain canonical SQL for Atlas desired state. Run `atlas migrate diff initial --to file://schema.sql --dev-url ...` against a disposable, version-matched ClickHouse dev database. Apply the migration to clean dev, then require the next diff to be empty. Compare schema semantics since the server can normalize equivalent expressions in `SHOW CREATE`. The DSL report executed its DDL fixture on 24.8.14.39 and 26.8.52.10. Its Atlas CLI probe stopped at a ClickHouse driver login requirement, so Atlas diff and no-op replay remain acceptance checks. [Atlas ClickHouse guide](https://atlasgo.io/guides/clickhouse)

## 6. Verification and zero-rot documentation

The Docker report observed ClickHouse `26.3.76.2`, Native revision `54583`, on `linux/arm64` with independent HTTP and Native probes. It counted 34 upstream E2E files and 14 runnable examples. The combined upstream run returned 278 passed, 3 skipped, and 0 failed across 48 files. Those are ck-orm and official-client observations. The Go transport, codec, and API contracts need their own checks.

| Make target | Verification contract |
| --- | --- |
| `test` | Offline package tests and runnable examples via `go test ./...`. |
| `race` | `go test -race ./...` for shared builders, transport and session bookkeeping, hooks, and close paths. |
| `cover` | `go test -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...` for cross-package statement coverage. Track fault and ambiguity cases independently. |
| `vet` | `go vet ./...` for package analysis. |
| `check-zerodep` | Reject `require` directives or any output beyond the exact root module line with `GOWORK=off`. Build with `CGO_ENABLED=0`. |
| `e2e` | Run the Compose harness through `bash ./e2e/run.sh`. Execute the same behavioral contract against Native and HTTP. |
| `e2e-proxy` | Run the harness with `CKOM_E2E_PROXY=1` for TLS, proxy routing, RBAC, and relevant failure paths. |
| `docs-check` | Run `go run ./cmd/docgen --check`, `go run ./cmd/docgen --check-i18n`, and `go test ./docs/...`. |

At scaffold stage, `test` and `vet` report a skip if `go list ./...` finds no Go packages. `check-zerodep` checks the real module graph and runs the empty-package build. The remaining targets describe checks for the packages, harness, and docs tool as they land.

Pin the tested 26.3 OCI index in required CI. Probe fresh server defaults before applying test profiles. Version-gate additional 24.x–26.x features using direct server and official-client fixtures. Use the paired transports and proxy overlay to verify handshake and codec boundaries, tagged and legacy exception behavior, batching under backpressure, cancellation, connection reuse, and failover. Distinguish partial row delivery from a terminal success, and request acceptance from confirmed completion. Use deterministic fixtures and independent SQL or arithmetic oracles for the proposed FinTech, AI/APM, metering, CDC, clickstream, social JSON, and IoT suites. Keep benchmark dependencies in the separate module and compare equivalent workloads after fully consuming results.

Maintain an ordered index of canonical page and section IDs, with English and Simplified Chinese source and stable generated reference outputs. `cmd/docgen` checks relative links, anchors, locale section parity, and snippet IDs and regenerates byte-stable reference pages and `llms` files. Derive example SQL from runnable Go examples and assert its exact bytes, parameter values, and settings. Compile Go fences or classified fragments in temporary fixtures, and run executable SQL in the tagged E2E docs lane. Validate examples from the release revision and keep the compatibility table tied to the transport, version, and feature checks that actually ran.
