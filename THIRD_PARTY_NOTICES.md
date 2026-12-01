# Third-party notices

This inventory identifies adapted source code, imported test data, and compatibility references. Source ranges are one-based and inclusive at the revisions shown. Each modified Apache-2.0 source file carries a change notice in its header.

## ClickHouse ch-go

- **Upstream** [ClickHouse/ch-go](https://github.com/ClickHouse/ch-go/tree/d9ee203084e4e630b10e8fc2af1a6203e7be69ab)
- **Revision** `d9ee203084e4e630b10e8fc2af1a6203e7be69ab`
- **Copyright** Copyright 2016-2023 ClickHouse, Inc.
- **Upstream authors** ClickHouse, LLC. and The Go Faster Authors. [AUTHORS](https://github.com/ClickHouse/ch-go/blob/d9ee203084e4e630b10e8fc2af1a6203e7be69ab/AUTHORS)
- **License** Apache-2.0
- **License text** [LICENSES/ch-go-Apache-2.0.txt](LICENSES/ch-go-Apache-2.0.txt)

### Modified source

| Local file | Upstream source | Changes |
| --- | --- | --- |
| `internal/chframe/chframe.go` | `compress/compress.go:24-31,43-72` | Exposed the wire method bytes and frame sizes, split size and checksum errors, and added optional per-direction codec hooks. |
| `internal/chframe/reader.go` | `compress/reader.go:14-22,32-135` | Checked unsigned sizes before allocation, validated checksums and output lengths, and added exact frame and byte reads. Uses the local LZ4 decoder and an optional Zstandard hook. |
| `internal/chframe/writer.go` | `compress/writer.go:19-72` | Adapted the single-frame encoder to use the local LZ4 compressor, optional codecs, reusable buffers, size checks, and streaming output. |
| `internal/nativeblock/block.go` | `proto/block.go:11-15,21-65,129-216,244-318` | Adapted block metadata and column ordering for bounded type inference, preflight validation, revision checks, and streaming frames. |
| `internal/nativeblock/lowcardinality.go` | `proto/col_low_cardinality.go:21-55,94-196,202-231,322-372` | Adapted the state prefix, local dictionary and index streams to check counts and index widths and reserve nullable index zero. Also uses clickhouse-go material described below. |
| `internal/nativeblock/qbit.go` | `proto/col_qbit.go:12-47,56-95,129-252` | Adapted the bit-plane layout to retain Float64 and BFloat16 bits and enforce dimension, row, and buffer limits. |
| `internal/tcp/protocol.go` | `proto/client_hello.go:5-33`, `proto/server_hello.go:10-19,57-103` | Reworked Hello for bounded wire I/O, minimum and effective revisions, and revision-gated fields and addendum. See also the clickhouse-go JWT material below. |
| `internal/tcp/query.go` | `proto/client_info.go:11-18,22-30,32-125`, `proto/query.go:7-29,43-75,184-213` | Adapted query and client-info encoding to use local wire I/O, trace fields without the OpenTelemetry dependency, validated setting flags, and typed, ordered parameters. |
| `internal/tcp/packets.go` | `proto/progress.go:7-16,31-78`, `proto/profile.go:5-59`, `proto/table_columns.go:5-26`, `proto/exception.go:5-48` | Adapted packet field decoders to bounded wire reads, revision checks, capped nested exceptions, and lease-owned dispatch. Also uses clickhouse-go material described below. |

The TCP wire values and handshake sequence were checked against `proto/feature.go:13-34`, `proto/client_code.go:10-14`, `proto/server_code.go:10-24`, `proto/stage.go:11-16`, and `handshake.go:20-26,111-141,169-175`.

The 1 MiB default in `internal/chframe/chframe.go` uses `compress/compress.go:55-58` from ch-go PR #1259 at head `48d67fac213676e22336274759429711d51c6a9e`. The chunk loop in `internal/chframe/writer.go` adapts that head's `compress/writer.go:34-46` to use a configurable limit and emit each frame to a buffer or a streaming writer. [ch-go PR #1259](https://github.com/ClickHouse/ch-go/pull/1259)

### Test data

The following files were copied byte for byte from `compress/_golden/` at the pinned ch-go revision. The local test `internal/chframe/chframe_test.go` carries their attribution.

| Upstream file | Local file |
| --- | --- |
| `compress/_golden/data_raw.raw` | `internal/chframe/testdata/data_raw.raw` |
| `compress/_golden/data_compressed_none.raw` | `internal/chframe/testdata/data_compressed_none.raw` |
| `compress/_golden/data_compressed_lz4.raw` | `internal/chframe/testdata/data_compressed_lz4.raw` |
| `compress/_golden/data_compressed_lz4hc.raw` | `internal/chframe/testdata/data_compressed_lz4hc.raw` |
| `compress/_golden/data_compressed_zstd.raw` | `internal/chframe/testdata/data_compressed_zstd.raw` |

`TestGoldenAndCompressorReuse` in `internal/lz4block/lz4block_test.go` reproduces the 29-byte payload of `compress/_golden/data_compressed_lz4.raw` as hex, at zero-based offsets 25 through 53 inclusive. Its generated input reproduces `compress/_golden/data_raw.raw` by repeating `Hello!\n` 25 times.

## ClickHouse clickhouse-go

- **Upstream** [ClickHouse/clickhouse-go](https://github.com/ClickHouse/clickhouse-go/tree/8d1e509ce57219472232d909ea16176470ea36b1)
- **Revision** `8d1e509ce57219472232d909ea16176470ea36b1`
- **Copyright** Copyright 2016-2023 ClickHouse, Inc.
- **License** Apache-2.0
- **License text** [LICENSES/clickhouse-go-Apache-2.0.txt](LICENSES/clickhouse-go-Apache-2.0.txt)

### Modified source

| Local file | Upstream source | Changes |
| --- | --- | --- |
| `internal/nativeblock/lowcardinality.go` | `lib/column/lowcardinality.go:15-33,71-81,128-270` | Combined nullable dictionary handling with bounded local dictionaries, explicit index-width checks, and local state codecs. |
| `internal/nativeblock/tagged.go` | `lib/column/variant.go:13-14,232-316`, `lib/column/dynamic.go:16-19,292-480`, `lib/column/dynamic_deprecated.go:15-183` | Unified Variant and flattened and legacy Dynamic around bounded dense member streams and explicit typed tags. Remapped legacy discriminators and rejected unsupported shared values before decoding member data. |
| `internal/nativeblock/json.go` | `lib/column/json.go:19-23,830-915,953-1081`, `lib/column/json_deprecated.go:10-148` | Adapted string, flattened object, and legacy object layouts to bounded paths and JSONDoc rows, explicit writer modes, and checked legacy shared-data offsets. |
| `internal/tcp/protocol.go` | `jwt.go:7-16`, `conn.go:88-97` | Adapted JWT credentials for the local Hello path, accepting a token or a callback and checking for an empty token before sending. |
| `internal/tcp/packets.go` | `lib/proto/exception.go:10-68` | Adapted nested exception handling to a bounded chain of at most 64 entries with local wire reads and error names. |

### Compatibility references

- The 1 MiB chunking behavior was also compared with clickhouse-go PR #2180 at head `c790cd751c93cf4841c9d9dd2b9c89ce4d4018d0`, including `conn.go:287-317`, `conn_http.go:481-488`, and `conn_compress_test.go:27-93`. The reused chunk loop is attributed above to ch-go PR #1259. [clickhouse-go PR #2180](https://github.com/ClickHouse/clickhouse-go/pull/2180)
- The MIT-labeled `lib/cityhash102/cityhash.go:298-383` exposes the independent Go implementation used to generate and verify 32 seeded and 32 unseeded boundary hashes in `TestBinaryBoundaryVectors` in `internal/cityhash/city128_test.go`. Only the calculated hash values are carried into that test. [Pinned CityHash reference](https://github.com/ClickHouse/clickhouse-go/blob/8d1e509ce57219472232d909ea16176470ea36b1/lib/cityhash102/cityhash.go#L298-L383)

## go-faster/city

- **Upstream** [go-faster/city](https://github.com/go-faster/city/tree/558942b0ebab5336bf2c81345d08de71d0d1a656)
- **Revision** `558942b0ebab5336bf2c81345d08de71d0d1a656`
- **Copyright** Copyright (c) 2018 tenfy
- **License** MIT
- **License text** [LICENSES/go-faster-city-MIT.txt](LICENSES/go-faster-city-MIT.txt)

- **Modified source** `internal/cityhash/city128.go` uses `ch_128.go:5-158`, `ch_64.go:8-12,53-72`, `64.go:16-37,99-122`, `32.go:5-10,25-27`, and `128.go:7-11,35-47`. The port extracts ClickHouse's seeded and unseeded 128-bit path, consolidates the Murmur loop, uses `math/bits` for rotation, and adds little-endian checksum formatting.
- **Adapted test data** `internal/cityhash/testdata/city128.json` retains all 57 input, ClickHouse128, and ClickHouse128Seed records from `_testdata/data.json:1-1262` with renamed hash fields. It also retains the original seed and Moscow generic CityHash128 comparison value. It converts 27 length-selected rows from `_testdata/ch128.csv` to JSON, representing the original hexadecimal low and high words as integers. The selected source rows, in local order, are 921, 427, 531, 989, 255, 578, 260, 981, 328, 106, 451, 264, 821, 405, 846, 475, 421, 833, 112, 970, 882, 309, 588, 694, 614, 857, and 975.
- **Test attribution** `internal/cityhash/city128_test.go` records the fixture provenance. `TestUpstreamVectors` reads the combined fixture and `TestLittleEndian` embeds the unseeded Moscow ClickHouse128 value from `_testdata/data.json:20-23` and its little-endian hex representation.

## Google CityHash 1.0.2

- **Upstream** [Google CityHash 1.0.2 as distributed in ClickHouse `contrib/cityhash102`](https://github.com/ClickHouse/ClickHouse/tree/73303f6ec5c3d10cea4b4b758a7309f65b5e2a77/contrib/cityhash102)
- **Revision** `73303f6ec5c3d10cea4b4b758a7309f65b5e2a77` in the audited ClickHouse server tree
- **Copyright** Copyright (c) 2011 Google, Inc.
- **License** MIT
- **License text** [LICENSES/google-cityhash102-MIT.txt](LICENSES/google-cityhash102-MIT.txt)

The Google attribution in `internal/cityhash/city128.go` covers its CityHash 1.0.2 lineage through go-faster/city. The corresponding Google implementation by Geoff Pike and Jyrki Alakuijala is in `contrib/cityhash102/src/city.cc:73-144,157-179,260-364` and `contrib/cityhash102/include/city.h:108-119` in the pinned server tree. The Go port's direct source files and test vectors are listed under go-faster/city above. The Google license text comes from `contrib/cityhash102/COPYING`.

## pierrec/lz4

- **Upstream** [pierrec/lz4](https://github.com/pierrec/lz4/tree/b6487568afcf0614ab00488499ab2a3af1e32c89)
- **Revision** `b6487568afcf0614ab00488499ab2a3af1e32c89`
- **Copyright** Copyright (c) 2015, Pierre Curto
- **License** BSD-3-Clause
- **License text** [LICENSES/pierrec-lz4-BSD-3-Clause.txt](LICENSES/pierrec-lz4-BSD-3-Clause.txt)

| Local file | Upstream source | Changes |
| --- | --- | --- |
| `internal/lz4block/encode.go` | `internal/lz4block/block.go:1-305`, `internal/lz4block/load_other.go:5-15`, `internal/lz4errors/errors.go:3-8` | Extracted the fast independent-block compressor, kept portable little-endian loads and the short-buffer error, and added explicit size and destination checks. |
| `internal/lz4block/decode.go` | `internal/lz4block/block.go:45-53`, `internal/lz4block/decode_go.go:10-130`, `internal/lz4block/decode_other.go:5` | Extracted the portable independent-block decoder, replaced panic recovery with explicit bounds checks, and bounded overlapping match copies to the decoded region. |

The port covers the portable Go raw-block paths. Upstream's separate `LICENSE-lz4` covers the C-compatible code paths in `ccompat.go` and `ccompat_hc.go`, which were outside this port. The golden payload in the local LZ4 test comes from ch-go as identified above.

## Redistribution

For Apache-2.0 material, distribute the full applicable license with source and binary copies under §4(a). Keep the prominent modification headers under §4(b) and retain pertinent copyright, patent, trademark, and attribution notices in distributed derivative source under §4(c). Under §4(d), carry applicable attribution from an upstream `NOTICE` when present. Neither pinned Apache-2.0 repository nor the reviewed pull request diffs contained an applicable `NOTICE`. Keep this inventory with the license texts so the attributions for embedded and standalone test data travel with those files. [Apache License 2.0 §4](https://www.apache.org/licenses/LICENSE-2.0)

For MIT material, include the applicable copyright and permission notices in copies or substantial portions. For BSD-3-Clause material, retain the original copyright, conditions, and disclaimer in source distributions and reproduce them in the documentation or other materials accompanying binary distributions. The upstream non-endorsement condition applies. Include this inventory and the applicable license texts with release artifacts.
