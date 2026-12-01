# 兼容性与基准测试

go-ckom 面向 ClickHouse 24.x–26.x，Native TCP 客户端的协议修订版基线为 `54460`。根模块要求 Go 1.27，没有外部模块依赖。要确认某项特性是否可用，查看服务器版本、传输方式和序列化模式。第 4 阶段在 ClickHouse `26.3.76.2` 上做了实机验证。服务器协议修订版为 `54583`，镜像为 `clickhouse/clickhouse-server:26.3`。

<!-- src:docs/src/en/20-compatibility-and-benchmarks.md:27da6f29 -->

## 协议兼容性

| 特性 | 协议修订版或模式 | 行为 |
| --- | --- | --- |
| `ClientHello` 和 `ServerHello` | 客户端声明 `54460` | 协商后采用客户端和服务器修订版中较低的一个，要求对端达到基线。Hello 交互发送客户端版本、数据库和认证信息。按基线协议，服务器返回版本、时区、显示名称和补丁版本。 |
| 客户端附加信息 | `54458+` | Hello 之后发送连接配额键字符串。 |
| Native 数据块 | 基线使用 `BlockInfo`，每列的 `has_custom_serialization` 适用于 `54454+` | `BlockInfo` 位于列数和行数之前。编解码器写入默认序列化标记，并拒绝不支持的自定义布局。 |
| `Progress` | `54460+` | 包含以纳秒计的已用时间。 |
| `query_parameters` | `54459+` | 在 Native Query 交互中发送带类型的查询参数。 |
| TCP 数据包分块 | `54470` | 所需修订版高于客户端声明的修订版。Native 数据包交互按基线格式分帧。 |
| HTTP Native 格式 | 读取用修订版 `54460`，写入用修订版 `0` | 读取请求指定 `client_protocol_version=54460`。插入的数据块省略 TCP 数据包封装、`BlockInfo` 和按协议修订版决定是否写入的序列化标记。 |
| HTTP 带内异常 | 25.11+ 支持带标签格式 | 验证响应声明的标签和帧边界。旧版响应走范围受限的兼容检测。 |

### 压缩帧

ClickHouse 压缩帧由 16 字节的 CityHash128 校验和（`CH128`，低位字在前、高位字在后，均用小端序）、一个压缩方法字节、压缩后与未压缩的大小，以及载荷组成。LZ4 使用独立的裸数据块。写入器把每个压缩帧的未压缩输入限制在 1 MiB，以解决 ClickHouse #135099 记录的大块数据互操作问题。传输时帧本身也占字节，帧边界可能落在 Native 值或数据包载荷的中间。读取器默认将压缩载荷和解压后的大小分别限制在 128 MiB，并验证校验和与解码长度。[ClickHouse 问题 #135099](https://github.com/ClickHouse/ClickHouse/issues/135099)

用 `Config.ZSTDCompress` 和 `Config.ZSTDDecompress` 配置可选的 ZSTD 支持。HTTP 内容编码 gzip 和 deflate 使用标准库，独立于 ClickHouse 的线协议压缩。改编的编解码器和测试数据的署名及许可证详见第三方声明清单。[第三方声明（THIRD_PARTY_NOTICES.md）](../../../THIRD_PARTY_NOTICES.md)

## 类型与引擎兼容性

除了服务器版本，还要检查特性设置。Native 输出的列序列化模式可能取决于客户端的协议修订版和输出设置。兼容性承诺涵盖下表列出的编解码模式。[架构](../../architecture.md)

| 类型或引擎 | 服务器端启用条件 | go-ckom 支持范围 |
| --- | --- | --- |
| `BFloat16` | 测试最低版本为 24.11 | 在二进制格式中保留 16 位表示。 |
| `Variant` | 24.1 引入，25.3 起可用于生产环境 | 支持 Native 模式 `0`，包括带类型的候选值、标识候选类型的标签和 NULL。[ClickHouse 24.1](https://clickhouse.com/blog/clickhouse-release-24-01)、[ClickHouse 25.3](https://clickhouse.com/blog/clickhouse-release-25-03) |
| `Dynamic` | 24.5 引入，25.3 起可用于生产环境，25.6 起提供扁平化 Native 模式 | 支持旧版模式 `1` 和扁平化模式 `3`。旧版模式不支持共享成员中的值。V2 模式 `2` 要求服务器使用协议修订版 `54473`，超出客户端基线。服务器支持时，用 `output_format_native_use_flattened_dynamic_and_json_serialization=1` 读取扁平化输出。[ClickHouse 24.5](https://clickhouse.com/blog/clickhouse-release-24-05) |
| `JSON` | 24.8 引入，25.3 起可用于生产环境，25.6 起提供扁平化 Native 模式 | 支持旧版对象模式 `0`、String 模式 `1` 和扁平化模式 `3`。旧版模式不支持溢出路径。V2 对象模式 `2` 要求协议修订版 `54473`，超出客户端基线。服务器支持时，用 `output_format_native_write_json_as_string=1` 选择 String 模式。RowBinary 有独立的 JSON 设置。[ClickHouse 24.8](https://clickhouse.com/blog/clickhouse-release-24-08)、[ClickHouse 25.3](https://clickhouse.com/blog/clickhouse-release-25-03) |
| `QBit` | 25.10 为实验性特性，26.2 起可用于生产环境，已在 26.3 上验证 | 支持双参数 `QBit(T,N)`，元素类型可以是 `BFloat16`、`Float32` 或 `Float64`。较旧的实验版本可能需要 `allow_experimental_qbit_type`。较新服务器提供的三参数步长布局和 `Int8` 超出编解码器的支持基线。[ClickHouse 25.10](https://presentations.clickhouse.com/2025-release-25.10/)、[ClickHouse 26.2](https://clickhouse.com/blog/clickhouse-release-26-02)、[ClickHouse 26.7](https://clickhouse.com/blog/clickhouse-release-26-07) |
| `Time` 和 `Time64` | 25.6 引入，使用 `enable_time_time64_type` 设置 | 要求服务器支持该类型和所用格式。编解码器支持时刻值，包括负值和按指定小数位数表示的 `Time64` 小数部分。[ClickHouse 25.6](https://clickhouse.com/blog/clickhouse-release-25-06) |
| `FinalizableEngine` | 表引擎决定构建器能使用哪些功能 | `ReplacingMergeTree` 和 `AggregatingMergeTree` 等引擎支持 `FINAL`。普通 `MergeTree` 支持 `PREWHERE` 等 MergeTree 系列的查询特性，但构建器会拒绝对它使用 `FINAL`。 |

## 已验证的测试与覆盖率

下表记录第 4 阶段的测试结果。实机测试脚本先探测测试服务器的 HTTP 和 Native 能力，再填充初始数据。测试覆盖两种协议、取消与恢复、行业场景的测试数据和示例。[端到端测试指南](../../../e2e/README.md)

| 测试套件 | 记录结果 |
| --- | --- |
| 根模块的单元测试与集成测试 | 19 个包共通过 1,819 项检查，语句总覆盖率为 96.7% |
| `contrib/otel` | 通过 16 项检查，覆盖率为 100.0% |
| 实机端到端测试，`CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 77.75 秒内通过 1,014 项断言（104 项顶层测试，910 项子测试） |
| `TestLoadStreamingMillion`，HTTP | 耗时 3.94 秒，采样到的堆内存增长峰值为 2.76 MB，总分配量为 122.77 MB |
| `TestLoadStreamingMillion`，Native | 耗时 6.68 秒，采样到的堆内存增长峰值为 2.54 MB，总分配量为 158.03 MB |
| 代理、HTTPS、Native TLS 和 mTLS，`bash ./e2e/run-proxy.sh` | 通过 23 项断言（4 项顶层测试，19 项子测试） |

## 100,000 行基准对比

本次测试在 Apple M1 Max（`darwin/arm64`）上运行，使用 `ckom-bench-26-3` 容器中的 `clickhouse/clickhouse-server:26.3`，用 `-benchtime=2x -benchmem` 运行 `e2e/bench/` 下的测试。每次操作读或写 100,000 行。表中列出每次操作的毫秒数和 Go 基准测试的内存分配指标。[基准测试指南](../../../e2e/bench/README.md)

### 写入 100,000 行

| 测试项 | 行/秒 | 毫秒/次 | 字节/次 | 每次操作的分配次数 |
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

写入使用会话内的 `ENGINE = Null` 表。表会丢弃插入的行，因此测试负载不包含存储和合并。`sqlcompat` 写入路径执行 100 条预先构建的语句，每条写入 1,000 行。对照驱动的 `OpenDB` 写入路径以类似事务的方式提交批次，所以两个 SQL 适配器执行的工作不同。在 go-ckom 中，`TypedBatch` 批量追加带类型的列。本次测试中的 `BatchWriter` 路径为每行调用 `AppendRow`，并把参数装箱后传入。[插入与批量写入](09-inserts-and-batches.md)

### 读取 100,000 行

| 测试项 | 行/秒 | 毫秒/次 | 字节/次 | 每次操作的分配次数 |
| --- | ---: | ---: | ---: | ---: |
| `go-ckom/Native-ScanStructs` | 578,469 | 172.9 | 211,977,272 | 3,600,434 |
| `go-ckom/sqlcompat/Native` | 680,284 | 147.0 | 110,485,264 | 3,799,995 |
| `go-ckom/Native-RowBinder` | 268,448 | 372.5 | 330,377,328 | 5,400,437 |
| `go-ckom/sqlcompat/HTTP` | 256,732 | 389.5 | 169,641,532 | 5,901,621 |
| `go-ckom/HTTP-JSON` | 160,863 | 621.6 | 387,198,632 | 8,002,177 |
| `clickhouse-go-v2/Native-Query` | 2,101,320 | 47.6 | 24,787,260 | 2,100,221 |
| `clickhouse-go-v2/database-sql-OpenDB` | 1,149,260 | 87.0 | 45,587,576 | 3,399,976 |

每次读取都执行一次流式查询，从 `numbers(100000)` 读取同样的投影列。RowBinder 和 `ScanStructs` 将结果读入切片。SQL 适配器和对照驱动逐行扫描，`sqlcompat` 把数组和十进制数扫描为文本。准备测试数据、初始化和清理都在计时循环之外。根模块使用仓库内的协议与编解码实现，保持零依赖。基准测试模块单独引入对照驱动。每项测量都包含所选客户端路径的传输、转换和结果物化开销，因此无法单独衡量依赖选择带来的成本。

## 复现基准测试

从仓库根目录进入独立的基准测试模块。离线测试无需 ClickHouse 服务器。解码测试数据包含 1,024 行，离线 TypedBatch 测试构建并序列化 10,000 行。

```sh
cd e2e/bench
GOWORK=off go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -benchmem ./...
```

要运行实机测试，留在 `e2e/bench/`，连接到现有的 ClickHouse 服务器。配置两种传输才能跑完整对比。未设置某项测试所需的端点时，会跳过该项。按需设置 `CKOM_BENCH_DATABASE`、`CKOM_BENCH_USER` 和 `CKOM_BENCH_PASSWORD`。运行基准测试的账号需要创建临时表并向表中插入数据的权限。[基准测试指南](../../../e2e/bench/README.md)

```sh
export CKOM_BENCH_NATIVE_ADDR=127.0.0.1:9000
export CKOM_BENCH_HTTP_URL=http://127.0.0.1:8123
GOWORK=off go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchtime=2x -benchmem ./...
```
