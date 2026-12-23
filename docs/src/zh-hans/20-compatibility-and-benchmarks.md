# 兼容性与基准测试

go-ckom v2 要求 Go 1.27+（根 `go.mod` 零外部模块依赖），面向 ClickHouse 24.x–26.x，Native TCP 客户端协议修订号为 `54460`。具体引擎、类型、序列化模式与显式事务的可用性取决于服务端版本与配置。

<!-- src:docs/src/en/20-compatibility-and-benchmarks.md:e553636a -->

## 协议兼容性

| 特性 | 修订号或模式 | 行为 |
| --- | --- | --- |
| `ClientHello` 与 `ServerHello` | 客户端声明 `54460` | 协商 `min(peer, client)` 并拒绝低于基线的服务端。 |
| Client Addendum | `54458+` | 握手后发送连接配额键。 |
| Native 数据块 | 基线 `BlockInfo`，`54454+` 支持 `has_custom_serialization` | 写入默认序列化标记并拒绝不支持的自定义布局。 |
| `Progress` | `54460+` | 包含纳秒级耗时并驱动 `ckexec.WithProgress`。 |
| `query_parameters` | `54459+` | 以 `{ckp_N:Type}` 带外发送预格式化 FieldDump `NativeText` 参数。 |
| HTTP Native 格式 | 读修订号 `54460`，写修订号 `0` | 读请求携带 `client_protocol_version=54460`；`FORMAT Native` 写入体省略 TCP 包封与 `BlockInfo`。 |
| HTTP 流内异常 | 25.11+ 带标签格式 | 校验 `X-ClickHouse-Exception-Tag`、尾标签与字节长度，旧版使用 64 KiB 锚点尾部检测。 |

### 压缩帧

ClickHouse 压缩帧包含 16 字节纯 Go CityHash128 校验和（`CH128`，低 64 位在前、高 64 位在后，小端序）、1 字节方法（`0x02` 无压缩、`0x82` LZ4、`0x90` ZSTD）、压缩长度、未压缩长度与载荷。写入端每帧上限 1 MiB 未压缩输入（[ClickHouse #135099](https://github.com/ClickHouse/ClickHouse/issues/135099)），读取端单帧默认上限 128 MiB。在 `ckexec/native` 或 `ckexec/ckhttp` 上通过 `WithZSTDCodecs` 传入可选 ZSTD 钩子。[THIRD_PARTY_NOTICES.md](../../../THIRD_PARTY_NOTICES.md)

## 类型、引擎与事务兼容性

| 特性 | 服务端门控 | go-ckom v2 边界 |
| --- | --- | --- |
| `BFloat16` | 24.11+ | 二进制格式保留精确 16 位位型。 |
| `Variant` | 24.1 引入（25.3 GA） | 支持 Native 模式 `0` 规范判别子与 NULL。 |
| `Dynamic` | 24.5 引入（25.3 GA，25.6+ 扁平模式） | 支持旧模式 `1` 与扁平模式 `3`（`output_format_native_use_flattened_dynamic_and_json_serialization=1`）。 |
| `JSON` | 24.8 引入（25.3 GA，25.6+ 扁平模式） | 支持旧对象模式 `0`、String 模式 `1` 与扁平模式 `3`；`expr.JSONPath` 变参支持 OTel 路径段。 |
| `QBit` | 25.10 实验性，26.2+ GA | `schema.QBit[E](elem, dim, stride...)`；Native 位平面编解码覆盖双参浮点 `QBit(T, N)`。 |
| `Time` / `Time64` | 25.6+（`enable_time_time64_type`） | `cktype` 提供精确有符号时钟与亚秒刻度表示。 |
| 3 档 `schema.Cap` | 编译期引擎能力 | `CapPlain`、`CapMergeTree`（`PREWHERE`/`SAMPLE`）、`CapFinalizable`（`FINAL`，含 `CoalescingMergeTree`、`Shared*MergeTree` 与能力透传 `Distributed[C]`）。 |
| 显式事务 | ClickHouse 实验性服务端特性 | 严格挂在固定 `*ckexec.Session`（`RunInTx`/`BeginTx`）下；需服务端启用事务且限定非复制 MergeTree 表。 |

## v2 工程验证门禁

| 检查项 | 命令 | 强制不变量 |
| --- | --- | --- |
| 零外部依赖 | `make check-zerodep` | 根 `go.mod` 零 `require`、`GOWORK=off go list -m all` 仅含根模块、`CGO_ENABLED=0 go build ./...`。 |
| 严格 4 层 DAG | `make check-dag` | Layers 1–3（`cktype`、`expr`、`schema`、`query`、`cksql`、`ckadmin`）零 `net`、`net/http`、`crypto/tls`、`database/sql`、`log/slog`、`ckexec` 或 `internal/pool` 依赖。 |
| 静态分析与 `depguard` | `make lint` | `golangci-lint` v2 规则全仓 0 issue。 |
| 离线单测与 purego | `make test:unit` | `go test -race ./...` 与 `CGO_ENABLED=0 go test -tags=purego ./...`（验证 `purego` 下 `ckexec` 零 `unsafe` 及 `testdata/exported_api.txt` 锁定的 12 个根模块公共包共 1,648 个符号）。 |
| 文档与 Go 代码块 | `make docs-check` | `cmd/docgen --check`、`cmd/docgen --check-i18n` 与 `go test ./docs/...`（编译所有文档 Go 代码块并验证全部相对链接）。 |
| 实机 ClickHouse E2E | `make test:e2e` / `make e2e-proxy` | Native TCP 与 HTTP(S) 双传输实机套件、TLS/mTLS/代理路由与百万行流式内存校验。 |

## 100,000 行五库对比基准

五库基准测试位于独立的 `e2e/bench` 模块，在同一套 100,000 行 `Memory` 负载下对比 go-ckom、`ch-go`、`clickhouse-go/v2`、`uptrace/go-clickhouse` 与 `gorm.io/driver/clickhouse`。

下表保留 `e2e/bench/README.md` 记录的 v1 基线快照（Apple M1 Max、Go `1.27.4`、ClickHouse `26.3.77.6` 修订号 `54584`，三组每组三轮取中位数）。v2 已用预编译 `ckexec.Bind` + `ReadInto` / 零拷贝 `ReadBlocks` 取代 v1 每行回调的 `RowBinder`（原 504,813 allocs/op），并用可复用 `ckexec.InsertBlock` 取代 `TypedBatch`。运行 `make bench` 可在目标硬件上采集最新 v2 实测数据。[完整基准指南与 v1 原始记录](../../../e2e/bench/README.md)

| 基线路径（v1 记录快照） | 写入行数/秒 | 读取行数/秒 |
| --- | ---: | ---: |
| go-ckom Native 列式批写 / ScanStructs | 1,293,266 | 2,477,912 |
| ch-go Proto（无压缩） | 1,179,543 | 4,414,153 |
| clickhouse-go/v2 Native Batch / Select | 1,100,826 | 1,980,446 |
| Uptrace Insert / Select | 1,153,230 | 2,711,562 |
| GORM CreateInBatches / Find | 701,343 | 1,146,667 |

## 复现基准测试

在仓库根目录执行：

```sh
make bench
# 或直接执行：
bash ./e2e/bench/run.sh
```

脚本会拉起一次性 ClickHouse 容器，在 `GOWORK=off` 下带 `-benchmem` 运行离线与实机基准，校验实际写入行数并在退出时清理资源。[基准测试指南](../../../e2e/bench/README.md)
