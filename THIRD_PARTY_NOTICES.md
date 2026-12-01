# Third-party notices

This scaffold records audited upstream sources and includes their license texts. The source code port has yet to begin. As each adapted package or fixture lands, record its exact upstream revision and origin files, derivative paths in this repository, and the changes made. Add prominent change notices to modified Apache-2.0 files and retain pertinent upstream notices. Record the head SHA and file paths for material taken from a pull request.

## ClickHouse ch-go

- **Upstream** [ClickHouse/ch-go](https://github.com/ClickHouse/ch-go)
- **Revision** `d9ee203084e4e630b10e8fc2af1a6203e7be69ab`
- **Copyright** Copyright 2016-2023 ClickHouse, Inc.
- **License** Apache-2.0
- **License text** [LICENSES/ch-go-Apache-2.0.txt](LICENSES/ch-go-Apache-2.0.txt)

The audit identified `compress/reader.go`, `compress/writer.go`, and `proto/block.go` as possible origin files. Record the actual source paths, local paths, and modifications when material is incorporated.

## ClickHouse clickhouse-go

- **Upstream** [ClickHouse/clickhouse-go](https://github.com/ClickHouse/clickhouse-go)
- **Revision** `8d1e509ce57219472232d909ea16176470ea36b1`
- **Copyright** Copyright 2016-2023 ClickHouse, Inc.
- **License** Apache-2.0
- **License text** [LICENSES/clickhouse-go-Apache-2.0.txt](LICENSES/clickhouse-go-Apache-2.0.txt)

Record the actual source paths, local paths, and modifications when material is incorporated. Check file-level terms for any reuse, including the separate MIT provenance inside `lib/cityhash102`.

## go-faster/city

- **Upstream** [go-faster/city](https://github.com/go-faster/city)
- **Revision** `558942b0ebab5336bf2c81345d08de71d0d1a656`
- **Copyright** Copyright (c) 2018 tenfy
- **License** MIT
- **License text** [LICENSES/go-faster-city-MIT.txt](LICENSES/go-faster-city-MIT.txt)

The proposed `internal/cityhash/` port uses `ch_128.go` and selected helpers from `ch_64.go`, `64.go`, `32.go`, and `128.go`. Record the specific ranges, changes to the ClickHouse variant and helpers, and any copied test vectors separately.

## Google CityHash 1.0.2

- **Upstream** [Google CityHash 1.0.2 as distributed in ClickHouse `contrib/cityhash102`](https://github.com/ClickHouse/ClickHouse/tree/73303f6ec5c3d10cea4b4b758a7309f65b5e2a77/contrib/cityhash102)
- **Revision** `73303f6ec5c3d10cea4b4b758a7309f65b5e2a77` in the audited ClickHouse server tree
- **Copyright** Copyright (c) 2011 Google, Inc.
- **License** MIT
- **License text** [LICENSES/google-cityhash102-MIT.txt](LICENSES/google-cityhash102-MIT.txt)

The license text comes from `contrib/cityhash102/COPYING`. Record any Google-derived code or vectors incorporated and their exact derivative file or fixture paths.

## pierrec/lz4

- **Upstream** [pierrec/lz4](https://github.com/pierrec/lz4)
- **Revision** `b6487568afcf0614ab00488499ab2a3af1e32c89`
- **Copyright** Copyright (c) 2015, Pierre Curto
- **License** BSD-3-Clause
- **License text** [LICENSES/pierrec-lz4-BSD-3-Clause.txt](LICENSES/pierrec-lz4-BSD-3-Clause.txt)

The proposed `internal/lz4block/` port is the independent raw-block subset. Record the copied or adapted portions of `internal/lz4block/block.go`, `decode_go.go`, `decode_other.go`, and `load_other.go`, any supporting error or fixture sources, and all changes in the local derivatives.

## Redistribution

Apache-2.0 §4 requires distributing the full license with the work or derivatives, marking modified files prominently, retaining pertinent copyright, patent, trademark, and attribution notices in distributed source, and reproducing applicable attribution from any upstream `NOTICE` in an allowed location. The two pinned Apache-2.0 repositories had no root `NOTICE` in the audit. Check the exact files and revisions used when adding code.

For MIT material, retain the applicable copyright and permission notices in copies or substantial portions. For BSD-3-Clause material, keep the original copyright, conditions, and disclaimer in source distributions. Reproduce them in the documentation or other materials accompanying binary distributions and retain the upstream non-endorsement condition. Include the applicable license texts and attribution with the release artifacts.
