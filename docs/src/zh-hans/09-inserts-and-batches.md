# 插入与批量写入

Layer 3（`query.InsertInto`）负责编译类型化 `VALUES` 插入、`INSERT SELECT` 计划与解耦的 `query.InsertSpec` 批写元数据，并在编译期拒绝写入 `schema.ComputedCol[T]`（`MATERIALIZED` / `ALIAS`）。Layer 4（`ckexec`）提供小批量 `ckexec.Run`、结构体切片 `ckexec.InsertStructs`、高吞吐可复用列式 `ckexec.InsertBlock` 以及流式 `InsertJSONEachRowStream`。

<!-- src:docs/src/en/09-inserts-and-batches.md:2f69c133 -->

## 插入类型化行（`VALUES`）

通过 `query.InsertInto(tbl).Columns(...).Row(...)` 和列赋值方法构建 `VALUES` 计划：

| `Col[T]` / `EphemeralCol[T]` 方法 | 行为 |
| --- | --- |
| `col.Set(v T)` | 赋值类型化 Go 值 `v`。 |
| `col.SetDefault()` | 输出 SQL `DEFAULT`。 |
| `col.SetOptional(opt cktype.Optional[T])` | 映射 3 态 `Optional[T]`：`None` -> `DEFAULT`，`Null` -> SQL `NULL`，`Some(v)` -> `v`。 |

`schema.ComputedCol[T]` 不实现 `schema.InsertColumn` 且没有 `.Set` 方法，可在编译期阻止写入 `MATERIALIZED` 或 `ALIAS` 列。使用 `ToSQL(opts...)` 编译（发送内联 `VALUES` 字面量时可传入 `query.WithParamDialect(query.ParamInlineLiteral)`），再交给 `ckexec.Run` 执行。

```go id="ch09-values-defaults" kind="package"
package writes

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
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
	t.Units = d.Col("units", schema.UInt32(), schema.Default(expr.Lit(schema.UInt32(), uint32(1))))
	d.Engine(schema.Memory())
})

func InsertReadings(ctx context.Context, drv ckexec.Executor) error {
	plan, err := query.InsertInto(readings).
		Columns(readings.ID, readings.Units).
		Row(readings.ID.Set(1), readings.Units.SetDefault()).
		Row(readings.ID.Set(2), readings.Units.SetOptional(cktype.Some(uint32(4)))).
		Settings(query.Setting("async_insert", 0)).
		ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, drv, plan)
	return err
}
```

## 从 `SELECT` 插入

`query.InsertInto(target).Columns(...).FromSelect(sel).ToSQL()` 编译 `INSERT INTO target (cols...) SELECT ...`。若目标列包含 `schema.AggregateFunction[T]`，`ToSQL()` 会校验 `SELECT` 表达式的聚合状态签名（`sumState` / `sumStateIf` vs `sumIfState`）是否一致，提前拦截 ClickHouse `Code 43`。

CDC 汇总示例结合 `Pipe(query.Final)` 与 `FromSelect` 处理版本墓碑并汇总每日营收。[cdc-rollup](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

## 便捷结构体切片写入（`InsertStructs`）

对于偏重简洁性的中等批量，用 `.BatchSpec()` 编译 `query.InsertSpec` 后直接调用：

```text
err := ckexec.InsertStructs(ctx, batchExec, spec, rows, opts...)
```

`InsertStructs` 按 `ch:"col"`、`db:"col"` 或 snake_case 字段名匹配 `spec.Columns`，通过 `BatchExecutor.OpenInsert` 推送列切片并提交。

## 高吞吐可复用列式 `InsertBlock`

在需要零逐行装箱、跨刷新周期零切片重分配的高吞吐写入场景：

1. 通过 `query.InsertInto(tbl).Columns(...).BatchSpec()` 一次性生成不可变 `query.InsertSpec`。
2. 在任意 `ckexec.BatchExecutor`（`*native.Client`、`*ckhttp.Client`、`*ckexec.Session`、`*ckexec.Tx`、`*stdsql.Wrapper` 或 `contrib/{clickhousev2,chgo}`）上调用 `ckexec.NewInsertBlock(ctx, bx, spec, opts...)`。
3. 立即 `defer ib.Close()`（对未提交流幂等执行中止并释放资源）。
4. 使用 Go 1.27 具体类型泛型方法 `func (b *InsertBlock) Col[T any](col schema.InsertCol[T]) (*ColWriter[T], error)` 绑定静态类型 `*ckexec.ColWriter[T]`。传入 `ComputedCol[T]` 将在编译期报错。
5. 用 `w.Append(v)` / `w.AppendSlice(vs)` 追加数据，或使用零拷贝打包辅助 `ckexec.AppendBytes(strW, [][]byte)` 与 `ckexec.AppendTicks(tsW, []int64)`。
6. 按 `ib.Rows()` 与 `ib.Bytes()` 控制阈值：调用 `ib.Flush(ctx)` 发送数据块并保留底层切片容量重置缓冲区；调用 `ib.Reset()` 丢弃暂存行但不关闭流；最终调用 `ib.Commit(ctx)` 刷新剩余行并等待服务端确认。

```go id="ch09-insert-block" kind="package"
package batches

import (
	"context"
	"errors"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type metricsTable struct {
	schema.Table[metricsTable, schema.CapMergeTree]
	ID    schema.Col[uint64]
	Label schema.Col[string]
	Units schema.Col[uint32]
}

var metrics = schema.Define("metrics", func(t *metricsTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID = d.Col("id", schema.UInt64())
	t.Label = d.Col("label", schema.String())
	t.Units = d.Col("units", schema.UInt32())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func StreamChunks(ctx context.Context, bx ckexec.BatchExecutor, ids []uint64, labels [][]byte, units []uint32) (err error) {
	spec, err := query.InsertInto(metrics).Columns(metrics.ID, metrics.Label, metrics.Units).BatchSpec()
	if err != nil {
		return err
	}
	ib, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, ib.Close()) }()

	idW, err := ib.Col(metrics.ID)
	if err != nil {
		return err
	}
	labelW, err := ib.Col(metrics.Label)
	if err != nil {
		return err
	}
	unitsW, err := ib.Col(metrics.Units)
	if err != nil {
		return err
	}

	idW.AppendSlice(ids)
	if err := ckexec.AppendBytes(labelW, labels); err != nil {
		return err
	}
	unitsW.AppendSlice(units)
	if err := ib.Flush(ctx); err != nil {
		return err
	}
	return ib.Commit(ctx)
}
```

Native TCP 批写示例演示了通过 `InsertBlock` 连续发送两个列块、行对齐校验与 `Reset()`，随后用 `StreamMapped` 流式读回。[native-tcp-batch](../../../examples/native-tcp-batch/README.md)

<!-- docgen:example name="native-tcp-batch" -->

## 流式 `JSONEachRow` 写入

两个内置驱动都提供有界内存的 `JSONEachRow` 流式写入：

- `(*ckhttp.Client).InsertJSONEachRowStream(ctx, spec, producer, opts...)`：基于 `io.Pipe` 背压在 HTTP 上流式发送换行分隔的 JSON 对象。
- `(*native.Client).InsertJSONEachRowStream(ctx, spec, r io.Reader, chunkRows int, opts...)`：从 `r` 按有界行分块通过 Native TCP 流式发送（不再使用 `io.ReadAll` 全量缓存进内存）。

## 等待异步插入完成

当有效设置开启 `async_insert = 1` 时，驱动会强制要求 `wait_for_async_insert = 1` 并拒绝显式置为 `0`，确保成功返回代表服务端已完成刷新且写入错误可见。集成测试若需写入后立即可见，可设置 `query.Setting("async_insert", 0)`。
