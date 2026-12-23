# 示例指南

`examples/` 中的 18 个可运行示例均基于 v2 分层公共包编写（`cktype`、`expr`、`schema`、`query`、`cksql`、`ckexec`、`ckexec/native`、`ckexec/ckhttp`、`ckexec/ckotel`）。每个示例都支持 `-capture-json` 离线 SQL 捕获、带竞态检测的离线单元测试，以及带构建标签的实机 ClickHouse 端到端测试。

<!-- src:docs/src/en/19-examples-guide.md:950a23d6 -->

## 运行示例

在仓库根目录运行全部离线示例测试（无需容器或服务器）：

```sh
GOWORK=off go test -count=1 -race ./examples/...
```

使用 `-capture-json` 输出任意示例的确定性 SQL 捕获：

```sh
GOWORK=off go run ./examples/decimal-sum -capture-json
```

运行针对真实 ClickHouse 的端到端测试：

```sh
make test:e2e
# 或指向既有一次性 ClickHouse 实例：
CKOM_E2E=1 go test -tags=e2e -v ./examples/...
```

环境变量与凭据说明见[端到端测试指南](../../../e2e/README.md)。

## 离线捕获 SQL

由于 Layer 4 `ckexec.Executor` 是开放接口，只需几行代码即可在不连接网络的情况下记录每个 `query.CompiledPlan`：

```go id="ch19-capture-pattern" kind="program"
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probeTable struct {
	schema.Table[probeTable, schema.CapPlain]
	ID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probeTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.String())
	d.Engine(schema.Memory())
})

type recorder struct{ plans []query.CompiledPlan }

func (r *recorder) Capabilities() ckexec.DriverCap   { return ckexec.CapNativeParams }
func (r *recorder) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (r *recorder) QueryBlocks(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return nil, ckexec.ErrNoRows
}
func (r *recorder) ExecPlan(_ context.Context, p query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	r.plans = append(r.plans, p)
	return ckexec.ExecSummary{}, nil
}

func main() {
	plan, err := query.InsertInto(probes).Row(probes.ID.Set("alpha")).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	rec := &recorder{}
	if _, err := ckexec.Run(context.Background(), rec, plan); err != nil {
		log.Fatal(err)
	}
	for _, p := range rec.plans {
		fmt.Println(p.Statement)
	}
}
```

## 核心 SQL 与类型

### 精确十进制合计

使用 `expr.Sum` + `.Cast(schema.Decimal(38, 5))` 统计活跃探针读数，并通过 `ckexec.Bind` + `QueryMapped` 解码精确 `cktype.Decimal`。[decimal-sum](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

### 字面量搜索

用 `expr.Contains` 匹配包含 `%`、`_` 和 `\` 的区分大小写子串，并绑定 `DateTime64(3, 'UTC')` `time.Time` 参数。[literal-search](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->

### 追踪列表

结合 `expr.Opt`、`expr.Has` 与稳定排序分页浏览追踪记录，并从同一不可变基础查询派生 `ckexec.Scalar[uint64]` 总数查询。[trace-list](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

### 网站分析

在半开 UTC 时间窗内使用 `expr.Count()`、`expr.UniqExact(...)` 与 `ckexec.ScanStructs` 按路径统计浏览量与精确独立访客。[website-analytics](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## 连接与半结构化数据

### 左连接

在 `join_use_nulls = 1` 下保留未匹配探针，用 `expr.Nullable` 将右表列抬升为 2 态 `cktype.Nullable[string]`，并用 `missions.ProbeID.IsNotNull()` 投影匹配标记。[left-join](../../../examples/left-join/README.md)

<!-- docgen:example name="left-join" -->

### ASOF 报价匹配

通过 `AsofLeftJoin` 将每笔成交匹配到成交时刻及之前的最新报价，并保留精确 `cktype.Nullable[cktype.Decimal]` 价格。[asof-price](../../../examples/asof-price/README.md)

<!-- docgen:example name="asof-price" -->

### 工单队列

构建基于 `Enum8` 优先级与状态、规范化邮箱以及类型化 `expr.JSONPath` 提取的待处理工单队列。[support-tickets](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

### 动态信号

组合 `expr.MapContains` 与 `expr.MapAt` 过滤 `Map(String, Float64)` 分数，清晰区分缺失键与显式 0 分。[dynamic-signals](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

### Bluesky 事件

按集合分组创建提交，结合提示路径、`expr.JSONPath` 动态字符串子类型与 `expr.JSONSubobject` 完整子对象投影。[bluesky-events](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## 批量写入与汇总

### Native TCP 批写

经由 `ckexec/native` 使用 `ckexec.NewInsertBlock`、Go 1.27 泛型 `ib.Col(col)`、`AppendSlice`、`Flush` 写入两个列块，演示对齐校验与 `Reset`，并用 `ckexec.StreamMapped` / `QueryMapped` 读回。[native-tcp-batch](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

### 生成的类型化批写绑定

在 HTTP Native 批次上演示类型化 `InsertBlock` 封装与 `RowPlan` 绑定，对比省略走服务端 `DEFAULT` 与显式传入 `cktype.Some(...)`。[codegen-typed-batch](../../../examples/codegen-typed-batch/README.md)

<!-- docgen:example name="codegen-typed-batch" -->

### CDC 汇总

通过 `query.From(ordersCDC).Pipe(query.Final)` 解析版本化订单与删除墓碑，再通过 `InsertInto(...).FromSelect(...)` 生成每日营收汇总。[cdc-rollup](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

### 用量计量

同步写入触发物化视图，并使用 `expr.SumMerge` 与 `expr.Merge` 合并 `AggregatingMergeTree` 分钟级状态。[usage-metering](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

### 请求延迟

在物化视图中过滤 HTTP 2xx 请求，并用 `expr.Merge` 合并计数、平均值与精确分位数状态。[request-latency](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

## 可观测性与高可用

### 查询插件

在 HTTP 临时表会话中组合自定义 `ckexec.QueryPlugin`、`ckexec.NewSlogPlugin` 与 `ckotel.NewMetricsPlugin`。[query-plugins](../../../examples/query-plugins/README.md)

<!-- docgen:example name="query-plugins" -->

### OpenTelemetry 追踪

通过 `ckexec/ckotel` 创建子 Span、沿 HTTP 透传 W3C `traceparent` 请求头，并在 `log/slog` 中关联 `trace_id`/`span_id`。[otel-tracing](../../../examples/otel-tracing/README.md)

<!-- docgen:example name="otel-tracing" -->

### 会话临时表

在 `ckexec.RunInSession` 中建立两张临时表、通过 `query.CTE` 与持久查找表连接，并验证隔离性与 LIFO 清理。[session-temp-table](../../../examples/session-temp-table/README.md)

<!-- docgen:example name="session-temp-table" -->

### 连接池故障转移

利用 `ckhttp.FailoverInOrder` 自动绕过关闭端口，并演示应用层借助 `client.Ping` 绕过返回 HTTP 503 的节点。[pool-failover](../../../examples/pool-failover/README.md)

<!-- docgen:example name="pool-failover" -->
