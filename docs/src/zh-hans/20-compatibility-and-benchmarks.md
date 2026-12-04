# 兼容性与基准测试

go-ckom 面向 ClickHouse 24.x–26.x，Native TCP 客户端的协议修订版基线为 `54460`。根模块要求 Go 1.27，没有外部模块依赖。要确认某项特性是否可用，查看服务器版本、传输方式和序列化模式。此前的端到端测试使用 ClickHouse `26.3.76.2`。服务器协议修订版为 `54583`，镜像为 `clickhouse/clickhouse-server:26.3`。

<!-- src:docs/src/en/20-compatibility-and-benchmarks.md:1cb16520 -->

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

下表记录此前的端到端测试结果。实机测试脚本先探测测试服务器的 HTTP 和 Native 能力，再填充初始数据。测试覆盖两种协议、取消与恢复、行业场景的测试数据和示例。[端到端测试指南](../../../e2e/README.md)

| 测试套件 | 记录结果 |
| --- | --- |
| 根模块的单元测试与集成测试 | 19 个包共通过 1,819 项检查，语句总覆盖率为 96.7% |
| `contrib/otel` | 通过 16 项检查，覆盖率为 100.0% |
| 实机端到端测试，`CKOM_E2E_LOAD=1 bash ./e2e/run.sh` | 77.75 秒内通过 1,014 项断言（104 项顶层测试，910 项子测试） |
| `TestLoadStreamingMillion`，HTTP | 耗时 3.94 秒，采样到的堆内存增长峰值为 2.76 MB，总分配量为 122.77 MB |
| `TestLoadStreamingMillion`，Native | 耗时 6.68 秒，采样到的堆内存增长峰值为 2.54 MB，总分配量为 158.03 MB |
| 代理、HTTPS、Native TLS 和 mTLS，`bash ./e2e/run-proxy.sh` | 通过 23 项断言（4 项顶层测试，19 项子测试） |

## 100,000 行基准对比

五库实机基准测试在 Apple M1 Max 上对比了五个 Go 库，使用 Go `1.27.4` 和 Docker ClickHouse `26.3.77.6`（修订版 `54584`）。各个用例使用同一套 `Memory` 表结构和测试数据，每次操作处理 100,000 行。每组运行三次，每次运行迭代三轮，表中取耗时居中的样本。 [基准测试指南和原始数据](../../../e2e/bench/README.md)

### 写入 100,000 行

| 测试项 | 行/秒 | 纳秒/次 | 字节/次 | 分配次数/次 |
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

每个用例先完整预热一轮。每轮写入后在计时之外通过 `count()` 核对行数，再清空测试表。`sqlcompat-Values` 的计时包含构造和执行 100 条语句，每条写入 1,000 行。两个 `database/sql` 批量写入用例都通过事务提交批次。 [插入与批量写入](09-inserts-and-batches.md)

### 读取 100,000 行

| 测试项 | 行/秒 | 纳秒/次 | 字节/次 | 分配次数/次 |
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

各个用例读取同一个已填充的表，完整消费结果并校验行数。ch-go 将结果解码到可复用的列缓冲区。Native Query 和 `database/sql` 逐行扫描，复用目标变量。RowBinder、ScanStructs、Native Select、Uptrace Select、GORM Find 和 HTTP JSON 将结果读入结构体切片。

## 复现基准测试

从仓库根目录运行 `make bench` 或 `bash ./e2e/bench/run.sh`。脚本启动独立的 Docker Compose 项目，检查 HTTP 和 Native 端点，记录完整输出与环境信息，并在退出时清理该项目。离线基准无需 ClickHouse，运行五次。实机基准使用 `-benchtime=3x -count=3`。独立模块 `e2e/bench` 固定了对照库版本。 [指定服务器、镜像摘要与离线基线的复现步骤](../../../e2e/bench/README.md)
