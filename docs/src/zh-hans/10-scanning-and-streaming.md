# 扫描与流式读取

Layer 4（`ckexec`）在任意 `ckexec.Executor`（`*native.Client`、`*ckhttp.Client`、`*ckexec.Session`、`*ckexec.Tx`、`*stdsql.Wrapper`、`contrib/clickhousev2` 或 `contrib/chgo`）之上提供 5 级读栈。每个读取入口都成对提供查询版本（接收 `query.AnyQuery`）与预编译计划版本（`*Plan*`，接收来自 `query`、`cksql` 或 `ckadmin` 的 `query.CompiledPlan`）。

<!-- src:docs/src/en/10-scanning-and-streaming.md:82113b51 -->

## 5 级读栈

| 层级 | `ckexec` 函数 | 适用场景 | 分配与安全特性 |
| --- | --- | --- | --- |
| Tier 1 — 标量 | `Scalar[T]`、`ScalarPlan[T]` | 单列单行结果（如 `count()`、`EXISTS`） | 空结果返回 `ckexec.ErrNoRows`。 |
| Tier 2 — 结构体扫描 | `ScanStructs[R]`、`ScanPlanStructs[R]` | 按 `ch` / `db` 标签或 snake_case 名称便捷映射结构体 | 按结构体类型缓存预编译 `*RowPlan[R]`；返回 `Result[R]`（`Rows`、`Totals`、`Extremes`、`Stats`）。 |
| Tier 3a — 映射结果 | `Bind[R]` + `QueryMapped`、`QueryPlanMapped` | 编译期校验列与字段类型，零逐行回调 | 基于 `reflect.TypeFor[R]()` 一次性校验字段偏移；拒绝内嵌指针结构体。 |
| Tier 3b — 复用缓冲 | `Bind[R]` + `ReadInto`、`ReadPlanInto` | 复用 `(*dst)[:0]` 容量的重复批量读取 | Native 列切片上实现每行零分配；`-tags=purego` 彻底移除 `unsafe`。 |
| Tier 3c — 拉式流 | `Bind[R]` + `StreamMapped`、`StreamPlanMapped` | 基于 Go 1.27 `iter.Seq2[R, error]` 的恒定内存流式扫描 | 惰性拉取；`for row, err := range ...` 提前 `break` 立即取消底层流。 |
| Tier 4 — 列块回调 | `ReadBlocks`、`ReadPlanBlocks` | 极致吞吐、分析计算、Arrow/Parquet 导出 | 零拷贝 `ColumnBlock` 回调（`ColSlice`、`ColTicks`、`ColBytes`）；100% 零 `unsafe`。 |
| Tier 5 — 动态游标 | `QueryDynamic`、`QueryPlanDynamic` | 运行时动态选择列与临时看板 | `*DynamicCursor` 提供 `Columns()`、`Next(ctx)`、`Get(name)`、`Row()`、`Totals()`、`Extremes()`、`Stats()`、`Err()`、`Close()`。 |

## 预编译 `RowPlan[R]` 与 Go 1.27 `Binder[R]`

使用 `ckexec.Bind[R]` 一次性编译 `*ckexec.RowPlan[R]`（通常在包初始化阶段完成）。回调中的 `*ckexec.Binder[R]` 提供三个 Go 1.27 具体类型泛型方法，在编译期校验 `T` 与 `*T` 一致：

- `func (b *Binder[R]) Bind[T any](col expr.TypedExpr[T], dst *T)`——按列或别名表达式句柄绑定。
- `func (b *Binder[R]) BindAt[T any](colIdx int, dst *T)`——按从 0 开始的投影位置绑定。
- `func (b *Binder[R]) BindName[T any](colName string, dst *T)`——按显式输出列名绑定。

`Bind` 基于 `reflect.TypeFor[R]()` 一次性计算并验证字段偏移，若 `R` 包含内嵌指针结构体，通过 `rp.Err()` 返回 `ckexec.ErrEmbeddedPointerField`。在 `-tags=purego` 构建下，绑定器自动切换为纯 Go 反射路径，零 `unsafe` 导入。

```go id="ch10-stream-mapped" kind="package"
package scans

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type readingsTable struct {
	schema.Table[readingsTable, schema.CapPlain]
	ID    schema.Col[uint64]
	Units schema.Col[uint32]
}

var readings = schema.Define("readings", func(t *readingsTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	t.Units = d.Col("units", schema.UInt32())
	d.Engine(schema.Memory())
})

type Reading struct {
	ID    uint64
	Units uint32
}

var readingPlan = ckexec.Bind(func(b *ckexec.Binder[Reading], r *Reading) {
	b.Bind(readings.ID, &r.ID)
	b.Bind(readings.Units, &r.Units)
})

func VisitReadings(ctx context.Context, drv ckexec.Executor, visit func(Reading) bool) error {
	q := query.From(readings).Select(readings.ID, readings.Units).OrderBy(readings.ID.Asc())
	for row, err := range ckexec.StreamMapped(ctx, drv, q, readingPlan) {
		if err != nil {
			return err
		}
		if !visit(row) {
			break
		}
	}
	return nil
}

func SumUnitsZeroCopy(ctx context.Context, drv ckexec.Executor) (uint64, error) {
	q := query.From(readings).Select(readings.Units)
	var sum uint64
	_, err := ckexec.ReadBlocks(ctx, drv, q, func(blk ckexec.ColumnBlock) error {
		units, ok := ckexec.ColSlice(blk, readings.Units)
		if !ok {
			return nil
		}
		for _, u := range units {
			sum += uint64(u)
		}
		return nil
	})
	return sum, err
}
```

## 列块生命周期、`Totals`、`Extremes` 与非查询命令

- **`ReadBlocks` 零拷贝切片生命周期**：`ckexec.ColSlice`、`ckexec.ColSliceAt`、`ckexec.ColTicks` 和 `ckexec.ColBytes`（以及 `ColumnData.RawSlice`/`RawTicks`/`RawBytes`）返回的切片**仅在当前回调执行期间有效**。若需跨块保留数据，必须显式拷贝。
- **`Result[R]` 旁路通道**：`ScanStructs` 和 `QueryMapped` 返回 `ckexec.Result[R]`，包含 `Rows []R`、`Totals []R`（开启 `WithTotals()` 时）、`Extremes []R` 以及 `Stats ckexec.QueryStats`（`Elapsed`、`Rows`、`ReadRows`、`ReadBytes`、`BlocksRead`、`RowsBeforeLimitAtLeast`、`HasRowsBeforeLimit`）。
- **非查询命令**：使用 `summary, err := ckexec.Run(ctx, drv, plan, opts...)` 执行 DDL、`INSERT`、`ckadmin` 变更或 `cksql` 命令，返回 `ckexec.ExecSummary`（`QueryID`、`WrittenRows`、`WrittenBytes`、`Stats`、`HTTPStatus`）。

## 有界内存、`ctx` 取消与终端错误

- `StreamMapped`、`ReadBlocks` 和 `QueryDynamic` 每次只拉取一个 ClickHouse `ColumnBlock`，堆占用与总结果行数无关。
- 在 `StreamMapped` 循环中提前 `break` 或调用 `cursor.Close()` 会立即取消底层流：Native TCP 发送 `ClientCancel`（若 I/O 阻塞则触发套接字截止时间并永久退役连接）；HTTP 关闭响应体并在命名会话中触发后台 `KILL QUERY SYNC` 恢复。
- 若在吐出有效前缀行之后收到服务端异常（Native `Exception` 包或 HTTP 25.11+ 带标签 `__exception__` 帧），`StreamMapped` 会以零值 `R` 精确 yield 一次终端错误，`DynamicCursor` 会停止 `Next(ctx)` 并将错误暴露在 `Err()`。务必检查终端错误。[错误与安全](18-errors-and-security.md)
