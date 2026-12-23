# go-ckom v2 Architecture and Engineering Decision Record

## Overview

**Status** go-ckom v2 is implemented as a strict 4-layer, generics-first ClickHouse SQL builder and decoupled execution toolkit for Go 1.27+. The root module (`github.com/ecospec/go-ckom`) has zero external dependencies (`go 1.27`, zero `require` directives, `CGO_ENABLED=0` clean). Core SQL compilation layers (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`) import zero networking, transport, `database/sql`, `log/slog`, or `unsafe` packages. Execution and drivers live in Layer 4 (`ckexec`, `ckexec/native`, `ckexec/ckhttp`, `ckexec/stdsql`, `ckexec/ckotel`) and independent `contrib/` submodules (`contrib/otel`, `contrib/clickhousev2`, `contrib/chgo`).

The compatibility contract covers ClickHouse 24.x–26.x with Native client revision `54460`. Individual engine, type, transaction, and serialization features depend on the server release and settings. [Quickstart](../README.md) · [Public API Reference](api.md) · [Compatibility and benchmarks](reference/20-compatibility-and-benchmarks.md)

1. [Zero-external-dependency philosophy and strict 4-layer DAG](#1-zero-external-dependency-philosophy-and-strict-4-layer-dag)
2. [Decoupled Builder-to-Execution contract and multi-driver interop](#2-decoupled-builder-to-execution-contract-and-multi-driver-interop)
3. [Go 1.27 generics, concrete generic methods, and schema/query model](#3-go-127-generics-concrete-generic-methods-and-schemaquery-model)
4. [Dual-transport protocol architecture (Native TCP and HTTP)](#4-dual-transport-protocol-architecture-native-tcp-and-http)
5. [Streaming, cancellation, sessions, transactions, telemetry, and security](#5-streaming-cancellation-sessions-transactions-telemetry-and-security)
6. [Verification, CI gates, and zero-rot documentation](#6-verification-ci-gates-and-zero-rot-documentation)
7. [Relationship to ck-orm](#7-relationship-to-ck-orm)

## 1. Zero-external-dependency philosophy and strict 4-layer DAG

The root `go.mod` declares `go 1.27` and has zero `require` directives. With `GOWORK=off`, `go list -m all` emits only `github.com/ecospec/go-ckom`. All root packages and commands build with `CGO_ENABLED=0`. `make check-zerodep` and `TestRootZeroDependencyModule` enforce this contract.

In-tree pure-Go codecs cover ClickHouse CityHash128 (`CH128`) and raw LZ4 block compression, with caller-supplied codec hooks for ZSTD. Third-party driver and OpenTelemetry SDK adapters are isolated in independent Go modules under `contrib/`:

- `contrib/otel`: OpenTelemetry Go SDK (`go.opentelemetry.io/otel v1.47.0`) tracing and metrics plugins.
- `contrib/clickhousev2`: `github.com/ClickHouse/clickhouse-go/v2 v2.52.0` (`driver.Conn` wrapper and `BuildWireCall`).
- `contrib/chgo`: `github.com/ClickHouse/ch-go v0.76.0` (`*ch.Client` / `*chpool.Pool` wrapper and `BuildProtoQuery`).
- `e2e/bench`: Isolated five-library comparative benchmark module.

### Layered architecture and dependency boundaries

Every layer depends strictly downward. Lower layers have zero knowledge of upper layers. Three independent gates verify this invariant: `TestStrictUnidirectionalDAG` in `architecture_test.go`, `make check-dag`, and `depguard` rules in `.golangci.yml`.

```text
Layer 1:   cktype ──▶ internal/chtype, internal/ast (with internal/sqllex)
Layer 2a:  expr   (depends on cktype, internal/{ast,chtype,sqllex})
Layer 2b:  schema (depends on cktype, expr, internal/{ast,chtype,sqllex})
Layer 3a:  query  (depends on cktype, expr, schema, internal/{ast,chtype,sqllex})
Layer 3b:  cksql  (depends on cktype, expr, query, internal/{ast,chtype,sqllex}; zero reflect)
Layer 3c:  ckadmin (depends on expr, schema, query, internal/{ast,chtype,sqllex})
Layer 4:   ckexec (depends on Layers 1-3, internal/{ast,errcodes,sqllex}; zero net/http/sql; zero unsafe under -tags=purego)
           ├── ckexec/ckotel  (zero net/http/sql)
           ├── ckexec/native  (depends on ckexec, query, internal/{tcp,pool,nativeblock,chframe,...}; zero net/http)
           ├── ckexec/ckhttp  (depends on ckexec, query, ckadmin, internal/{httpch,nativeblock,chframe,...}; zero internal/tcp)
           └── ckexec/stdsql  (SOLE package in the repository importing database/sql and database/sql/driver)
Contrib:   contrib/otel · contrib/clickhousev2 · contrib/chgo (independent go.mod files)
```

### Package DAG

The table lists direct repository imports in topological order as verified by `TestStrictUnidirectionalDAG` and `go list -f '{{.ImportPath}}: {{.Imports}}' ./...`. A dash indicates only Go standard library imports.

| Layer / Role | Package | Direct repository imports | Responsibility |
| --- | --- | --- | --- |
| Root Anchor | `github.com/ecospec/go-ckom` (`ckom`) | — | Zero-import root module anchor exposing `Version` and module overview |
| Layer 1 | `cktype/` | — | Exact ClickHouse Go values (`Decimal`, `Int128/256`, `UInt128/256`, `Date`, `Date32`, `DateTime64`, `Ticks64`, `Time`, `Time64`, `UUID`, `BFloat16`, 2-state `Nullable[T]`, 3-state `Optional[T]`/`Option[T]`, `JSONDoc`, `Variant`, `Dynamic`, `QBit[T]`, `AggState[T]`, geometry) and parameter formatting |
| Internal | `internal/sqllex/` | — | Identifiers, single-statement SQL lexer, escapers, and structural fingerprints |
| Internal | `internal/wire/` | — | Bounded varints, length-prefixed strings, little-endian binary I/O |
| Internal | `internal/bufpool/` | `internal/wire` | Reusable byte/buffer pools for pure wire/block helpers |
| Internal | `internal/cityhash/` | — | Pure-Go ClickHouse `CH128` checksum |
| Internal | `internal/lz4block/` | — | Pure-Go portable raw LZ4 block codec |
| Internal | `internal/errcodes/` | — | Closed lookup tables for 647 ClickHouse error codes and 64 HTTP status codes |
| Internal | `internal/chtype/` | `cktype`, `internal/sqllex`, `internal/wire` | Canonical ClickHouse type grammar, `TypeDesc`, bounds, and parameter/column codecs |
| Internal | `internal/ast/` | `cktype`, `internal/chtype`, `internal/sqllex` | Immutable query, expression, and DDL AST with context-aware alias rendering |
| Layer 2a | `expr/` | `cktype`, `internal/ast`, `internal/chtype`, `internal/sqllex` | Immutable typed `Expr[T]`, `Bool`, `Agg[T]`, `Window[T]`, kind-constrained functions, composable aggregates, `JSONPath`, keyset cursors, lazy filters |
| Layer 2b | `schema/` | `cktype`, `expr`, `internal/ast`, `internal/chtype`, `internal/sqllex` | Pointer-promoted `Define`, `Table[Self, C]`, 3-tier open `Engine[C]`, `Col`/`ComputedCol`/`EphemeralCol`, ClickHouse type descriptors, DDL compilers |
| Layer 3a | `query/` | `cktype`, `expr`, `schema`, `internal/ast`, `internal/chtype`, `internal/sqllex` | Immutable `Query[C]`, `Pipe[A]`/`PipeWhen`/`Apply`, CTEs (table, scalar, recursive), `InsertInto`/`BatchSpec`, driver-agnostic `CompiledPlan` |
| Layer 3b | `cksql/` | `cktype`, `expr`, `query`, `internal/ast`, `internal/chtype`, `internal/sqllex` | Constant `SQL` and compiler-sealed `Embed(embed.FS, ...)` templates producing `query.CompiledPlan` (zero `reflect`) |
| Layer 3c | `ckadmin/` | `expr`, `schema`, `query`, `internal/ast`, `internal/chtype`, `internal/sqllex` | Pure-compile `LightweightDelete`, `AlterDelete`, `AlterUpdate`, `Optimize`, `DropPartition`, `ReplacePartition`, `KillQuery`, explicit transaction statements |
| Internal | `internal/chframe/` | `internal/wire`, `internal/cityhash`, `internal/lz4block` | Checksum-verified ClickHouse compression frames and optional ZSTD hook dispatch |
| Internal | `internal/nativeblock/` | `cktype`, `internal/bufpool`, `internal/chframe`, `internal/chtype`, `internal/sqllex`, `internal/wire` | Native block envelope, column metadata, state prefixes, and column buffers |
| Internal | `internal/pool/` | `internal/bufpool`, `internal/chframe`, `internal/wire` | Context-aware Native socket leases, open/idle limits, health and retirement |
| Internal | `internal/tcp/` | `internal/chframe`, `internal/chtype`, `internal/errcodes`, `internal/nativeblock`, `internal/pool`, `internal/sqllex`, `internal/wire` | Native TCP handshake, packet exchange, `ClientCancel`, and block framing |
| Internal | `internal/httpch/` | `internal/chframe`, `internal/chtype`, `internal/errcodes`, `internal/nativeblock`, `internal/pool`, `internal/sqllex`, `internal/wire` | HTTP(S) envelopes, streaming format readers, tagged `__exception__` detection |
| Layer 4 | `ckexec/` | `cktype`, `expr`, `schema`, `query`, `ckadmin`, `internal/ast`, `internal/errcodes`, `internal/sqllex` | Open `Executor`/`BatchExecutor`/`SessionExecutor`, 5-tier read stack, `InsertBlock`, `InsertStructs`, pinned `Session` + `Tx`, `QueryPlugin`, `NewSlogPlugin` |
| Layer 4 | `ckexec/ckotel/` | `ckexec` | Zero-dependency W3C Trace Context and OpenTelemetry Database Semantic Conventions contracts |
| Layer 4 | `ckexec/native/` | `query`, `ckexec`, `ckexec/internal/{nbconv,tlsutil}`, `internal/{chframe,chtype,errcodes,nativeblock,pool,sqllex,tcp}` | Built-in zero-dependency Native TCP driver and physical-lease sessions |
| Layer 4 | `ckexec/ckhttp/` | `query`, `ckadmin`, `ckexec`, `ckexec/internal/{nbconv,tlsutil}`, `internal/{chframe,httpch,nativeblock,sqllex}` | Built-in zero-dependency HTTP(S) driver and FIFO-queued named sessions |
| Layer 4 | `ckexec/stdsql/` | `cktype`, `query`, `ckadmin`, `ckexec`, `internal/chtype`, `internal/sqllex` | Sole `database/sql` importer: `Compile`, `Wrap`, `OpenDB`/`NewConnector` |
| Tools | `cmd/ckgen`, `cmd/docgen`, `e2e/proxy` | stdlib only | Optional schema codegen, documentation/API generation, and TLS/proxy E2E harness |

### In-tree source and provenance

The project license is Apache-2.0. Attributed ports and fixtures retain their Apache-2.0, MIT, or BSD-3-Clause terms. `LICENSES/` contains the upstream license texts, and `THIRD_PARTY_NOTICES.md` records upstream revisions, paths, and modifications. [License](../LICENSE) · [Third-party notices](../THIRD_PARTY_NOTICES.md)

## 2. Decoupled Builder-to-Execution contract and multi-driver interop

Layer 3 builders produce immutable compilation artifacts with zero driver or connection coupling:

- **`query.CompiledPlan`**:
  - `Statement string`: single-statement-verified parameterized ClickHouse SQL using `{ckp_N:Type}` placeholders by default.
  - `OrderedParams []query.BoundParam`: each bound parameter carries `Name`, `Ordinal`, `Type` (`chtype.TypeDesc`), canonical `TypeSQL`, raw `Value`, and **pre-formatted `HTTPText` (TSV-escaped) and `NativeText` (FieldDump-quoted)** representations.
  - `Projections []query.ProjectionMeta`: compiled projection names, aliases, canonical `TypeSQL`, nullability, and `SourceID`.
  - `ForcedSettings map[string]any` and `UserSettings []query.SettingKV`: controlled by `query.SettingsMode` (`SettingsWireOutOfBand`, `SettingsInlineForced`, `SettingsInlineAll`) via `query.CompileTarget`.
  - `RequiredCaps query.DriverCapabilities`, `WithTotals bool`, and `ExternalTables []query.ExternalTableSpec`: checked fail-fast against a driver's `Capabilities()` before wire execution (`ckexec.ErrMissingCapability`).
- **`query.InsertSpec`**: immutable columnar batch target metadata (`Database`, `Table`, `Statement`, `Columns []InsertColSpec`, `Settings`, `RequiredCaps`) decoupled completely from table definitions.

Layer 4 (`ckexec`) defines open, unsealed contracts that any built-in, contrib, or custom driver can implement:

- `ckexec.Executor`: `Capabilities()`, `CompileTarget()`, `QueryBlocks(ctx, plan, opts...)`, `ExecPlan(ctx, plan, opts...)`.
- `ckexec.BatchExecutor`: `Capabilities()`, `OpenInsert(ctx, spec, opts...) (ColumnSliceSink, error)`.
- `ckexec.SessionExecutor`: extends `Executor` with `OpenSession(ctx, cfg) (SessionHandle, error)`.

### Multi-driver interoperability

| Driver / Bridge | Package | Capabilities & Design |
| --- | --- | --- |
| Built-in Native TCP | `ckexec/native` | Pooled Native TCP client, LZ4/ZSTD frames, physical-lease sessions, streaming `InsertBlock` and bounded-chunk `InsertJSONEachRowStream` |
| Built-in HTTP(S) | `ckexec/ckhttp` | Pooled `http.Transport`, `Native` / `JSON` / `JSONEachRow` / `RowBinaryWithNamesAndTypes`, tagged `__exception__` framing, named FIFO sessions |
| `database/sql` bridge | `ckexec/stdsql` | Sole `database/sql` importer: zero-wrapper `Compile(plan)`, `Wrap(*sql.DB|*sql.Conn|*sql.Tx)` preserving `WITH TOTALS` via `NextResultSet()`, and `OpenDB`/`NewConnector` with default Native insert-batch `BeginTx` + opt-in `WithSessionTransactions()` |
| `clickhouse-go/v2` | `contrib/clickhousev2` | `Wrap(driver.Conn)` implementing `Executor`+`BatchExecutor`, plus `BuildWireCall(plan)` injecting pre-formatted `NativeText` via `clickhouse.WithParameters` |
| `ch-go` | `contrib/chgo` | `Wrap(Doer)` (`*ch.Client` / `*chpool.Pool`) implementing `Executor`+`BatchExecutor`, plus `BuildProtoQuery(plan)` emitting FieldDump-safe `proto.Parameter` values |

## 3. Go 1.27 generics, concrete generic methods, and schema/query model

go-ckom v2 requires Go 1.27+ and uses Go 1.27 concrete generic methods (`golang/go#49085`) directly on core types. Every generic method is statically type-checked at compile time with zero `any` boxing:

| Package | Concrete Go 1.27 generic method | Purpose |
| --- | --- | --- |
| `expr` | `func (e Expr[T]) Cast[U any](typ cktype.Type[U]) Expr[U]` | Cast an expression into `Expr[U]` |
| `expr` | `func (e Expr[T]) TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]]` | Emit `accurateCastOrNull` returning 2-state `Nullable[U]` |
| `schema` | `func (d *Def[C]) Col[T any](name string, typ cktype.Type[T], opts ...ColOption) Col[T]` | Declare writable column inferring `T` from descriptor |
| `schema` | `func (d *Def[C]) Materialized[T any](...) ComputedCol[T]` / `Alias[T any](...)` / `Ephemeral[T any](...)` | Declare read-only computed and write-only ephemeral columns |
| `query` | `func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C]` | Left-to-right capability-checked modifiers (`query.Final`, `query.Prewhere`, `query.Sample`) |
| `query` | `func (c TableCTE) Col[T any](col expr.TypedExpr[T]) expr.Expr[T]` / `ColByName[T any](...)` | Derive typed column handles on a CTE |
| `query` | `func (d *RecursiveDef) Col[T any](name string, typ cktype.Type[T]) expr.Expr[T]` | Declare forward columns inside `RecursiveCTE` |
| `query` | `func (s SubqueryRef) Col[T any](col expr.TypedExpr[T]) expr.Expr[T]` | Derive typed column handles on an aliased subquery |
| `ckexec` | `func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error)` | Bind a statically typed `*ColWriter[T]` for a writable or ephemeral column |
| `ckexec` | `func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T)` / `BindAt[T any]` / `BindName[T any]` | Compile a reusable zero-alloc `*RowPlan[R]` validated against `reflect.TypeFor[R]()` |

### Schema, capabilities, and type values

- **Zero-reflection pointer-promoted table definitions**: Embed `schema.Table[Self, C]` in a Go struct and construct it with `schema.Define`, `schema.DefineIn`, or `schema.DefineTemporary`. Calling `t.As("alias")` rebinds all column fields and generates a distinct `SourceID` with zero reflection.
- **3-tier open engine capability model**: Engines carry `schema.CapPlain`, `schema.CapMergeTree`, or `schema.CapFinalizable`. `schema.Distributed[C](local Engine[C], cfg)` preserves `C` so local `ReplacingMergeTree` and production `Distributed(SharedReplacingMergeTree, ...)` share the exact Go type `schema.Table[T, schema.CapFinalizable]`. `schema.CustomEngine[C]` opens the model to any specialized or future engine.
- **Compile-time column roles**: `schema.Col[T]` is readable and writable; `schema.ComputedCol[T]` (`MATERIALIZED` / `ALIAS`) embeds `expr.Expr[T]` but omits `schema.InsertColumn` and `.Set`; `schema.EphemeralCol[T]` implements `schema.InsertCol[T]` and omits `expr.AnyExpr`.
- **2-state `cktype.Nullable[T]` vs 3-state `cktype.Optional[T]`**:
  - `cktype.Nullable[T]` (`Valid bool`, `Val T`) represents SQL `Nullable(T)` expressions, outer-join lifts (`expr.Nullable`), `NullIf`, `SafeDivideDecimal`, and `JSONPath`.
  - `cktype.Optional[T]` (alias of `cktype.Option[T]`: `Unset`, `NullState`, `Present`) represents explicit write omission (`DEFAULT`) vs SQL `NULL` vs present values via `col.SetOptional(opt)`.
- **Exact numeric and temporal representation**:
  - `cktype.Decimal` uses a 3-tier internal representation (inline `int64`, inline 2-limb `Int128`, and owned `*big.Int`) with strict checked unscaled constructors (`DecimalFromUnscaledInt64`, `DecimalFromUnscaledInt128`, `DecimalFromUnscaledBigInt`) and exact SQL arithmetic (`expr.AddDecimal`, `SubDecimal`, `MultiplyDecimal`, `DivideDecimal`, `DivideDecimalOpt`, `SafeDivideDecimal`).
  - `schema.DateTime64(p, tz...)` maps directly to Go `time.Time` with wire formatting that avoids `UnixNano()` overflow across `1900..2299`; `schema.DateTime64Ticks(p, tz...)` binds to GC-free `cktype.Ticks64`.
- **Context-aware alias rendering and ClickHouse-sound aggregates**: `e.As("alias")` automatically resolves declared aliases in `GROUP BY`, `HAVING`, `QUALIFY`, `ORDER BY`, `LIMIT BY`, and `INTERPOLATE`. `expr.Agg[T]` supports `.If`, `.Distinct`, `.OrDefault`, `.OrNull`, `.Filter`, `.Over`, `.OverNamed`, `.State`, and `.StateIf`; `expr.Merge(st)` derives `<AggFunc>Merge` and fails fast in `ToSQL()` on ClickHouse Code 43 mismatches.
- **Outer joins and null barriers**: `LeftJoin`, `RightJoin`, `FullJoin`, and `AsofLeftJoin` force `join_use_nulls = 1` by default and audit projections across the full AST for unhandled nullable references; wrap right-side columns with `expr.Nullable(col)` or a null barrier (`expr.IfNull`, `expr.Coalesce`, `IsNull`/`IsNotNull`), or opt into ClickHouse default values explicitly with `.JoinUseDefaults()`.

### 5-tier read stack and columnar write stack

| Tier | API (`ckexec`) | Allocation & safety profile |
| --- | --- | --- |
| Tier 1 | `Scalar[T]` / `ScalarPlan[T]` | Single-value read (`ErrNoRows` on empty result) |
| Tier 2 | `ScanStructs[R]` / `ScanPlanStructs[R]` | Cached `ch`/`db` tag or snake_case struct hydration returning `Result[R]` (`Rows`, `Totals`, `Extremes`, `Stats`) |
| Tier 3a/3b/3c | `Bind[R]` + `QueryMapped` / `ReadInto` / `StreamMapped` | Pre-compiled `*RowPlan[R]` validated once against `reflect.TypeFor[R]()` (rejecting embedded pointer fields); `ReadInto` reuses `(*dst)[:0]`; `StreamMapped` returns Go 1.27 `iter.Seq2[R, error]`. `-tags=purego` drops `unsafe` completely |
| Tier 4 | `ReadBlocks` / `ReadPlanBlocks` | Zero-copy `ColumnBlock` callback using `ColSlice`, `ColTicks`, `ColBytes` (100% `unsafe`-free; slices valid only within the callback) |
| Tier 5 | `QueryDynamic` / `QueryPlanDynamic` | Runtime-indexed `*DynamicCursor` for dynamic projections |

Write paths cover `query.InsertInto(...).Row(...).ToSQL()` + `ckexec.Run`, `query.InsertInto(...).FromSelect(...)`, ergonomic `ckexec.InsertStructs[R]`, reusable streaming columnar `ckexec.NewInsertBlock` (`ib.Col(col)`, `Append`/`AppendSlice`, `AppendBytes`, `AppendTicks`, `Flush`, `Reset`, `Commit`, idempotent `Close`), and bounded-chunk `InsertJSONEachRowStream` on both HTTP (`io.Pipe`) and Native TCP.

## 4. Dual-transport protocol architecture (Native TCP and HTTP)

Native TCP (`ckexec/native`) and HTTP(S) (`ckexec/ckhttp`) share the same canonical type descriptors (`internal/chtype`), compression frame codec (`internal/chframe`), and Native block codec (`internal/nativeblock`), while each transport owns its connection pool, authentication, cancellation, and session pinning.

### Native TCP (`ckexec/native`)

- **Negotiation and packets**: Advertises revision `54460` (24.x–26.x contract floor), negotiates `min(peer, client)`, sends Client Addendum quota key (`54458+`), typed `query_parameters` (`54459+`, FieldDump-quoted `NativeText`), and W3C `TraceContext` inside `ClientInfo` (reversing bytes within each 64-bit ID word). Consumes `Progress`, `ProfileInfo`, `Totals`, `Extremes`, `Log`, and `ProfileEvents` side channels.
- **Socket leasing and roles**: Each exchange leases one handshaken socket exclusively. Idle leases are checked with `Ping`/`Pong`. Client-managed RBAC roles (`WithRoles`) are tracked per socket; omitting roles runs `SET ROLE DEFAULT`, empty `WithRoles()` runs `SET ROLE NONE`, and manual `SET ROLE` retires pooled sockets.
- **Compression**: Checksummed ClickHouse frames (`CH128`, 1 MiB max uncompressed chunk, 128 MiB default read cap) supporting `CompressionNone`, `CompressionLZ4`, and caller-hooked `CompressionZSTD`.

### HTTP(S) (`ckexec/ckhttp`)

- **Formats and parameters**: Defaults to `Native` (with `client_protocol_version=54460` for reads and revision `0` for `FORMAT Native` inserts), and also supports `JSON`, `JSONEachRow`, and `RowBinaryWithNamesAndTypes`. Parameters map `{ckp_N:Type}` to `param_ckp_N` using TSV-escaped `HTTPText`.
- **In-band exception detection**: Verifies ClickHouse 25.11+ tagged `\r\n__exception__\r\n<tag>\r\n...` frames against `X-ClickHouse-Exception-Tag` and byte length, with a 64 KiB anchored legacy look-behind fallback so HTTP 200 mid-stream errors never silently truncate results.
- **Compression and proxies**: Supports HTTP gzip/deflate content coding and ClickHouse LZ4/ZSTD framing (`compress=1` / `decompress=1`), `ProxyFromEnvironment` by default, explicit `ProxyURL`, `DisableProxy`, and custom `RoundTripper` / `DialContext`.

## 5. Streaming, cancellation, sessions, transactions, telemetry, and security

### First-class `ctx` cancellation and query termination

- **Native TCP**: When `ctx` cancels or a consumer breaks out of `StreamMapped` / closes a `BlockStream` early, the driver sends `ClientCancel` (packet `3`) at a safe packet boundary under a short deadline. If blocked I/O prevents a safe write, `SetDeadline(time.Now())` interrupts the socket and permanently retires the connection from the pool.
- **HTTP(S)**: Cancels the HTTP request context and closes the response body. For an abandoned named-session stream, background recovery issues an out-of-session `KILL QUERY WHERE query_id = {ckp_1:String} SYNC` and probes `SELECT 1` with 10 ms → 250 ms exponential backoff while `SESSION_IS_LOCKED` persists before releasing the session's FIFO concurrency slot.
- **Explicit termination and retry safety**: Bind a custom ID with `ckexec.WithQueryID(id)` and compile `ckadmin.KillQuery(id).Sync()` to terminate queries explicitly. Once bytes may have reached ClickHouse, errors carry `ckexec.ExecutionStateUnknown` and the client never replays writes automatically.

### Pinned sessions, LIFO temporary tables, and explicit transactions

- **`ckexec.RunInSession`**: Pins a physical socket lease on Native TCP or an endpoint + `session_id` + O(1)-cancellable FIFO `SessionQueue` on HTTP. `s.CreateTemporaryTable(ctx, tbl)` registers the table name before execution and drops all registered temporary tables in **LIFO order** on exit under an independent cleanup deadline (`WithSessionCleanupTimeout`), preserving the callback's primary error and reporting cleanup errors via `WithSessionOnCleanupError`.
- **Explicit ClickHouse transactions**: ClickHouse's explicit transactions (`BEGIN TRANSACTION` / `COMMIT` / `ROLLBACK` / `SET TRANSACTION SNAPSHOT`) are experimental, session-scoped, and engine-constrained (non-replicated MergeTree family; not general OLTP ACID). Layer 3c `ckadmin` provides pure-compile transaction statements, and Layer 4 scopes `s.RunInTx(ctx, fn, opts...)` and `s.BeginTx(ctx, opts...)` strictly to `*ckexec.Session` so `BEGIN` and `COMMIT` cannot drift across pooled connections. `RunInTx` automatically rolls back on error or panic, propagates ClickHouse server errors verbatim, and marks mid-commit disconnects as `ExecutionStateUnknown` while retiring the lease.

### Closed errors, `slog`, and layered OpenTelemetry

- **Closed error model**: `*ckexec.Error` carries a closed `ErrorKind` (`client_validation`, `session`, `internal`, `decode`, `request_failed`, `timeout`, `aborted`) and 3-state `ExecutionState` (`not_sent`, `rejected`, `unknown`). `ckexec.ClassifyError(err)` maps errors onto the closed 647 ClickHouse code + 64 HTTP status vocabulary for low-cardinality telemetry.
- **Zero-overhead `QueryPlugin` fast path**: Plugins start in registration order and finish in reverse order exactly once, with panic isolation. When no plugins or logger are configured, `ckexec.Observe` skips event construction, fingerprinting, and hook dispatch completely.
- **`log/slog` and OTel**: `ckexec.NewSlogPlugin(logger, opts...)` emits safe low-cardinality attributes (`op`, `transport`, `query_id`, `duration_ms`, `rows`, `bytes`, `execution_state`, `error_kind`, `ch_code`, plus `trace_id`/`span_id` when trace context is present) with zero raw SQL or credentials by default. `ckexec/ckotel` provides zero-dependency W3C propagation and OpenTelemetry Database Semantic Conventions contracts (`db.system.name=clickhouse`, `db.operation.name`, `db.namespace`, `db.query.summary`, `error.type`); `contrib/otel` bridges them to the OpenTelemetry Go SDK for both Tracing and Metrics.

### Security and reliability invariants

| ID | Invariant |
| --- | --- |
| `F1` | `Enum8` and `Enum16` descriptors validate signed widths and escape labels independently. |
| `SEC-001` | `cksql.SQL` requires compile-time string constants and `cksql.Embed` requires compiler-sealed `embed.FS` plus a constant path; `ckadmin` rejects empty, omitted, or optional-filter-tainted `WHERE` predicates on `DELETE` and `UPDATE`. |
| `SEC-002` | A single parameter collector assigns `{ckp_N:Type}` placeholders and carries pre-formatted `HTTPText`/`NativeText` and forced settings across CTEs, subqueries, unions, and `INSERT ... SELECT`. |
| `SEC-003` | Pinned sessions validate and register temporary table names before creation, drop them in LIFO order under an independent deadline, and preserve the callback's primary error. |
| `SEC-004` | HTTP detects in-band exceptions via tagged framing when announced and bounded 64 KiB legacy fallback, preserving valid prefix rows before surfacing the terminal error. |
| `SEC-005` | Default `slog` and `ckotel` telemetry emits only closed classifications and low-cardinality fields; diagnostic SQL/error export is opt-in and passes through `RedactDiagnostic` with byte caps. |
| `SEC-006` | Valid DSNs extract credentials and strip userinfo from endpoints; malformed DSNs return a fixed diagnostic without echoing credentials. |
| `REL-001` | One normalized effective session ID drives wire parameters, FIFO queueing, endpoint affinity, and telemetry. |
| `REL-002` | Streaming uploads validate inputs before opening sinks, close resources idempotently, and preserve primary failures. |
| `REL-003` | Logger and plugin panics are isolated so query results and remaining finish hooks complete. |

## 6. Verification, CI gates, and zero-rot documentation

| Make target | Verification contract |
| --- | --- |
| `make test:unit` (`test-unit`) | `GOWORK=off go test -race ./...` and `GOWORK=off CGO_ENABLED=0 go test -tags=purego ./...` (100% offline, zero containers) — covers Layer 1–4 unit tests, compile-time negative tests, `TestRootZeroDependencyModule`, `TestStrictUnidirectionalDAG`, `TestExportedAPISnapshotAndBudgets`, and offline tests for all 18 examples. |
| `make test:e2e` (`test-e2e`, `e2e`) | Runs `bash ./e2e/run.sh` with `//go:build e2e` against live ClickHouse over both Native TCP and HTTP(S). |
| `make e2e-proxy` | Runs `bash ./e2e/run-proxy.sh` for HTTPS, Native TLS, mTLS, forward CONNECT, and reverse proxy routing. |
| `make lint` | `GOWORK=off golangci-lint run ./...` enforcing `.golangci.yml` v2 linters and `depguard` layer rules. |
| `make check-dag` | Verifies via `go list -deps` that Layers 1–3 (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`) and pure compiler internals import zero forbidden transport/SQL/logging packages. |
| `make check-zerodep` | Verifies zero `require` directives in `go.mod`, single-module `go list -m all` with `GOWORK=off`, and `CGO_ENABLED=0 go build ./...`. |
| `make docs-check` | Runs `cmd/docgen --check`, `cmd/docgen --check-i18n`, and `go test ./docs/...` (compiling every Go code fence in authored Markdown and verifying every relative link). |
| `make bench` | Runs the isolated five-library benchmark suite in `e2e/bench`. [Benchmark guide](../e2e/bench/README.md) |

### Documentation checks

`cmd/docgen` renders `docs/api.md` (extracting exported types, functions, and Go 1.27 concrete generic methods across all layers and `contrib/` submodules), `docs/reference.md`, `docs/reference/*.md`, `docs/zh-hans/reference.md`, `docs/examples/index.md` (from `-capture-json` across all 18 runnable examples), `docs/llms.txt`, and `docs/llms-full.txt`. `docs/docs_test.go` compiles every authored Go code fence against the local root module with `GOWORK=off`, validates every relative Markdown link, and verifies zero docgen/i18n drift. [Makefile](../Makefile) · [Documentation style guide](src/STYLE.md)

## 7. Relationship to ck-orm

go-ckom draws its ClickHouse query safety principles from ck-orm (TypeScript) while adopting a Go-native layered architecture, Go 1.27 generics, and first-class Native TCP columnar execution.

| Topic | ck-orm (TypeScript) | go-ckom v2 (Go 1.27+) | Reason |
| --- | --- | --- | --- |
| Builder vs execution | Builders hang off a client and awaiting executes them. | Layer 3 `Query[C]` and `InsertBuilder[C]` are pure immutable values with zero transport imports; `ctx` and an open `ckexec.Executor` / `*ckexec.Session` are passed at execution time in Layer 4. | Keeps the SQL builder zero-dependency, testable offline, and interoperable across Native TCP, HTTP, `database/sql`, `clickhouse-go/v2`, and `ch-go`. |
| Outer-join nullability | Infers nullable right-side types in TypeScript and forces `join_use_nulls = 1`. | Forces `join_use_nulls = 1` by default and audits the AST for unguarded outer-join columns. Callers project `expr.Nullable(col)` (2-state `cktype.Nullable[T]`) or apply a 1-call null barrier (`expr.IfNull`), or opt into ClickHouse defaults via `.JoinUseDefaults()`. | Go columns have a single static type; explicit 2-state lifting and AST auditing prevent silent type mismatches without losing ClickHouse's zero-overhead default option. |
| Repeated `Where` | Later call replaces earlier predicates. | `Where` accumulates predicates with `AND`. | Replacing a filter silently widens a query. |
| Optional filters and mutations | Skips `undefined` predicates. | `expr.Opt`, `expr.OptSlice`, and lazy `expr.When` produce omitted tainted predicates skipped by `SELECT WHERE`; `expr.RequiredSlice` fails closed (`0 = 1`) for tenant/RBAC filters. `ckadmin` rejects omitted or tainted `WHERE` predicates on `DELETE` and `UPDATE`. | Prevents optional UI filters from silently turning a tenant-scoped `DELETE`/`UPDATE` into a broader mutation. |
| Omitted vs NULL insert inputs | Uses `undefined` vs `null`. | Separates 2-state `cktype.Nullable[T]` (for SQL `Nullable(T)`) from 3-state `cktype.Optional[T]` (`None` = `DEFAULT`, `Null` = SQL `NULL`, `Some` = value) via `col.SetOptional`. | Eliminates ambiguity between SQL NULL, Go zero values, and omitted `DEFAULT` columns. |
| Management & transactions | Out of scope. | Pure-compile `ckadmin` package compiles mutations, partition/optimize operations, `KILL QUERY`, and explicit transaction statements without performing network I/O; `ckexec.Session` exposes `RunInTx`/`BeginTx` strictly on pinned sessions. | Gives Go services safe, auditable operational statements while keeping schema diffing/AutoMigrate out of core scope. |

`TestExportedAPISnapshotAndBudgets` pins the exact public symbol inventory across all 12 root-module packages in `testdata/exported_api.txt` (1,648 symbols total; root package exports only `Version`).
