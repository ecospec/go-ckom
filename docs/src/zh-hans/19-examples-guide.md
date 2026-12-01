# 示例指南

运行示例，看看如何用公共 API 构建、发送 ClickHouse 查询并扫描结果。18 个示例命令都支持离线捕获 SQL。带构建标签的测试会在真实服务器上运行这些流程。各示例的 README 分别说明所需输入和配置步骤。

<!-- src:docs/src/en/19-examples-guide.md:f312ba71 -->

## 运行示例

在仓库根目录运行离线测试并启用竞态检测器。这些测试无需 ClickHouse 服务器。

```sh
go test -count=1 -race ./examples/...
```

用 `go run ./examples/<dir> -capture-json` 捕获任意示例的 JSON 输出。同一命令每次输出相同的结果。下面的命令会打印 Decimal 报表发出的请求。

```sh
go run ./examples/decimal-sum -capture-json
```

用 Docker 测试环境运行端到端测试，也可以让带构建标签的测试连接到已有的临时 ClickHouse 实例。为实例设置 `CKOM_E2E_HTTP_URL`、`CKOM_E2E_NATIVE_ADDR`、`CKOM_E2E_USER` 和 `CKOM_E2E_PASSWORD`。Native TCP 批处理示例需要 Native 地址。有多项测试会创建并删除临时使用的数据库。[端到端测试指南](../../../e2e/README.md)

```sh
make e2e
# With live endpoints and credentials already configured:
CKOM_E2E=1 go test -tags=e2e -v ./examples/...
```

<a name="capture-sql-offline"></a>

## 离线捕获 SQL

用 `ckom.NewRecordingTransport` 包装传输，就能检查客户端发送的内容。下面的程序把内部传输设为 nil，离线返回命令成功的结果，并打印对应的 SQL。需要扫描结果行的示例可以包装按脚本响应的传输，或用本地 HTTP 测试服务提供响应。

```go id="ch19-capture-pattern" kind="program"
package main

import (
	"context"
	"fmt"
	"log"

	ckom "github.com/MunMunMiao/go-ckom"
)

func main() {
	recorder := ckom.NewRecordingTransport(nil)
	client, err := ckom.Open(ckom.Config{
		Protocol:  ckom.ProtocolHTTP,
		Transport: recorder,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	if err := client.Exec(context.Background(), "SELECT 1"); err != nil {
		log.Fatal(err)
	}
	for _, request := range recorder.Requests() {
		fmt.Println(request.SQL)
	}
}
```

## 常用 SQL 与类型

### 精确的十进制合计

用 `fn.SumDecimal` 对活跃探针的读数求和，再扫描精确的 `Decimal(38, 5)` 结果。[十进制求和](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

### 按字面量搜索

搜索包含通配符和反斜杠的子串，匹配时区分大小写。UTC 时间戳单独作为参数传入。[字面量搜索](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->

### 追踪列表

按页读取项目中的追踪记录。支持可选的过滤条件和稳定排序，再单独统计所有符合条件的行数。[追踪列表](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

### 网站分析

在 UTC 半开时间区间内按路径分组，统计页面浏览次数和精确的去重访客数。[网站分析](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## 连接与半结构化数据

### 左连接

保留没有匹配项的探针。用允许 NULL 的值和匹配标记，区分没有匹配到任务和匹配到名称为空的任务。[左连接](../../../examples/left-join/README.md)

<!-- docgen:example name="left-join" -->

### 用 ASOF 匹配价格

为每笔成交匹配时间不晚于成交时刻的最新报价，保留精确的十进制价格。[ASOF 价格匹配](../../../examples/asof-price/README.md)

<!-- docgen:example name="asof-price" -->

### 支持工单

用枚举表示优先级和状态，结合规范化后的邮件地址和带类型的 JSON 套餐路径，构建待处理工单队列。[支持工单](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

### 动态信号

按键和阈值筛选 Map 中的模型分数。查询分数时也检查键是否存在，区分没有分数和分数为 0。[动态信号](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

### Bluesky 事件

按集合对创建操作对应的提交分组，投影带类型提示的 JSON 路径、动态类型的帖子文本和提交的子对象。[Bluesky 事件](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## 批处理与汇总

### Native TCP 批处理

在一次 Native 插入中分次发送两个列式数据块，用批处理检查点回滚尚未写完整的一行，然后流式读回已插入的行。[Native TCP 批处理](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

### 生成带类型的批处理代码

生成批量插入器和行结构体，再经 HTTP 写入 Native 格式的批次。数量字段可以省略，也可以显式赋值。[生成带类型的批处理代码](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

### CDC 汇总

用 `FINAL` 处理带版本的订单和删除标记，再用 `INSERT SELECT` 汇总剩余记录。[CDC 汇总](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

### 用量计量

同步插入事件，为物化视图提供数据，再合并每分钟的计数和求和状态。[用量计量](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

### 请求延迟

在物化视图中筛选成功的请求，合并平均值和精确分位数的聚合状态，生成延迟报表。[请求延迟](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

## 可观测性与容错

### 查询插件

记录查询生命周期事件，关联 HTTP 会话报表流程中的结构化日志。[查询插件](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

### OpenTelemetry 追踪

用根模块的遥测适配器创建子 span，传播已采样的 W3C 追踪上下文，并采集延迟样本。[OpenTelemetry 追踪](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

### 会话临时表

把会话内暂存的数据行与永久查找表连接，并检查临时表的可见性和清理结果。[会话临时表](../../../examples/session-temp-table/README.md)

<!-- docgen:example name="session-temp-table" -->

### 连接池故障转移

发送请求前拨号失败时，改用备用 HTTP 端点。收到 503 后，由应用选择健康端点。[连接池故障转移](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
