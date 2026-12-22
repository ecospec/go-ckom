# 扫描与流式读取

已知结果结构时，用带类型的投影。需要在运行时查看结果结构时，读取原始行。结果集大小有上限时，用 `All` 或 `One`。结果集较大时，用 `Stream` 或支持流式读取的原始格式，处理完当前行再读下一行。

<!-- src:docs/src/en/10-scanning-and-streaming.md:ad5441c6 -->

## 执行带类型的投影查询

`QueryRows[T]` 将 SELECT 与 Go 中接收结果的目标绑定在一起。执行方法接收上下文、一个 `Runner`（例如 `*Client` 或 `*Session`）以及可选的 `ExecOption` 值。

| 方法 | 返回结果 |
| --- | --- |
| `All(ctx, runner, opts...)` | 由解码后的 `T` 值组成的切片。即使切片中已有结果行，也要检查错误。 |
| `One(ctx, runner, opts...)` | 单个 `T` 值。`ErrNoRows` 表示没有结果行，`ErrMultipleRows` 表示读到了第 2 行。用 `errors.Is` 判断是否为这两种哨兵错误。 |
| `Stream(ctx, runner, opts...)` | 一个惰性迭代器 `iter.Seq2[T, error]`。开始迭代时才执行查询，之后逐行返回解码结果。 |
| `AllWithTotals(ctx, runner, opts...)` | 一个 `TotalsResult[T]`，包含 `Rows`、`Totals`、`HasTotals` 和 `Statistics`。读取 `Totals` 前，先确认 `HasTotals` 为真。 |
| `ToSQL(opts...)` | 返回 `CompiledQuery`，无需连接 ClickHouse。接受 `ToSQLOption` 值。 |

分组查询需要合计行时，用 `WithTotals()`，并选择能传回合计行的格式，例如 HTTP 的 `JSON` 或 Native TCP 的结果流。`QueryStatistics` 可以包含耗时、结果行数、读取的行数和字节数，以及应用 LIMIT 前的估算行数。`HasRowsBeforeLimit` 表示这个估算值是否可用。

## 无需生成代码的结果绑定

`Select1(expr)` 用来读取标量 `T`。`Select2`、`Select3`、`Select4` 和 `Select5` 分别返回 `Row2` 到 `Row5`，按表达式顺序填入 `V1` 到 `V5` 这些带类型的字段。5 列结果的完整类型是 `Row5[A, B, C, D, F]`。

需要给字段命名并显式指定表达式与字段的对应关系时，用 `SelectRow[R](func(*RowBinder, *R))`。`RowBinder.Bind(expr, &row.Field)` 要求表达式和目标字段的 Go 类型相同。构建器用两个样例行调用回调，确认两次的投影一致，并且各表达式绑定到传入行的不同字段。每解码一行，构建器会再次调用回调，绑定这一行的字段地址。保持绑定顺序和表达式不变，只绑定传入行的字段。

```go id="ch10-stream-bound-rows" kind="package"
package scans

import (
	"context"

	"github.com/ecospec/go-ckom"
)

type reading struct {
	ID    uint64
	Units uint32
}

func visitReadings(ctx context.Context, runner ckom.Runner, visit func(reading) bool) error {
	b := ckom.NewTableBuilder("readings", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	units := ckom.AddColumn(b, ckom.Column("units", ckom.UInt32()))
	query := ckom.From(b.Build()).OrderBy(ckom.Asc(id)).SelectRow(func(bind *ckom.RowBinder, row *reading) {
		bind.Bind(id, &row.ID)
		bind.Bind(units, &row.Units)
	})
	for row, err := range query.Stream(ctx, runner) {
		if err != nil {
			return err
		}
		if !visit(row) {
			break
		}
	}
	return nil
}
```

如果按名称把投影映射到现有结构体更简单，用 `ScanStructs[R](cols...)`。`R` 必须是结构体。扫描器用反射获取字段布局，并按类型缓存。匹配时依次使用 `db` 标签、`ch` 标签和 Go 的导出字段名。用 `db:"-"` 跳过字段。每个投影项都必须有唯一的别名或键，且能匹配到一个字段。投影名称缺失或重复、别名无法匹配、结构体字段名称有歧义，都会导致验证失败。未选中的字段保留零值。带 join 的查询如果没有显式指定列，只会投影根表的列。结构体包含根表以外的字段时会导致验证失败，需要列出要从两侧读取的列。用 `As(expr, "name")` 为计算表达式命名，或区分同名列。`ScanStructs` 可以少写绑定声明。`SelectRow` 显式写出每项映射，并在编译时检查表达式与字段的类型。

将整数列或 `Decimal` 列读入 `float32` 或 `float64` 时，如果值会被舍入，就返回解码错误。指针、`cktype.Option`、切片和 Map 的值也适用这条规则。`12.34` 可以读入 `float64`，而 `UInt64` 值 `9007199254740993` 不行。请读入精确的类型，可以接受舍入时在 SQL 中转换为 `Float64`。这项检查需要知道列的类型，因此不覆盖 `Dynamic` 和 `Variant` 的值、通过 `json` 标签填充的结构体，以及 `sql.NullFloat64` 等实现了 `sql.Scanner` 的目标。

## 读取原始结果行或执行命令

`Client` 和 `Session` 都实现了 `Runner`。`QueryRaw(ctx, sql, opts...)` 接收可信的 SQL 文本。`RawQueryFragment(ctx, fragment, opts...)` 接收可组合的 `Fragment`。两个方法都返回 `*RawRows`。`RawQuery` 是 `QueryRaw` 的别名，已弃用。[用 cksql 编写原始 SQL](13-raw-sql-cksql.md)

| `RawRows` 方法 | 用途 |
| --- | --- |
| `Columns()` | 读取 `[]ColumnMeta`。每个元素包含 `Name` 和 `Type`（类型为 `TypeInfo`）。为获取元数据，这个方法可能提前读取响应。`JSONEachRow` 提供列名，但不携带服务器返回的类型元数据。 |
| `Next()` | 移到下一行。返回假值时，检查 `Err()`。 |
| `Row()` | 按结果列的顺序读取当前行，返回 `[]any`。 |
| `ScanRow(dst...)` | 按结果列的顺序解码到目标指针。每列传一个指针，并检查返回的错误。 |
| `Totals()` | 响应携带合计数据时，返回合计行和存在标志。 |
| `Extremes()` | 响应携带极值数据时，返回极值行和存在标志。 |
| `Statistics()` | 读取已有的查询统计信息。读完结果流再调用，可以拿到完整的服务器元数据。 |
| `Err()` | 查看迭代或关闭流时遇到的最终错误。 |
| `Close()` | 释放结果流，提前停止读取时也要调用。成功打开结果流后，用 defer 安排关闭。 |

`QueryColumnMetadata(ctx, sql, opts...)` 返回 `[]ColumnMeta`。它会执行查询并读完结果。如果只需要结果结构，用只取元数据的查询，例如带 `LIMIT 0` 的 SELECT，再选一种会发送列元数据的格式。

`Exec` 执行语句并返回错误。`Command` 是 `Exec` 的别名，已弃用。`ExecRaw` 返回 `ExecResult`，其中可包含 `QueryID`、`Body`、`HTTPStatus`、`Headers` 和 `Statistics`。需要扫描结果集时，用查询方法。带类型的 DDL 和命令见 [DDL 与迁移](12-ddl-and-migrations.md)。

## 控制内存用量并处理流结束时的错误

使用 HTTP 时，如果客户端没有另设默认格式，`QueryRaw` 默认用 `JSON`，一次读完结果。要流式读取原始结果，传入 `WithExecFormat("JSONEachRow")` 逐条读记录，或传入 `WithExecFormat("Native")` 逐块读二进制数据。使用标准 HTTP 默认设置时，带类型的 `Stream` 会选 `JSONEachRow`。Native TCP 使用 Native 块。流式读取会保留处理单条记录或单个块所需的缓冲区。应用如果收集了所有返回的行，内存用量仍会随结果集变大。行很宽或单元格值很大时，选合适的块大小。

记录显示，`TestLoadStreamingMillion` 在 ClickHouse `26.3.76.2` 上运行时，HTTP 耗时 `3.94 s`，采样得到的堆内存峰值增量为 `2.76 MB`。Native TCP 耗时 `6.68 s`，峰值增量为 `2.54 MB`。测试分批写入 100 万个 `UInt64` 值，用 Native 格式和 `max_block_size = 4096` 扫描，验证完整读取和提前关闭两种路径。耗时覆盖整个测试，堆内存数据来自这组测试数据下的 Go 堆采样。[架构验证记录](../../architecture.md#6-verification-and-zero-rot-documentation) · [负载测试源码](../../../e2e/load_e2e_test.go)

退出 range 循环会让 `yield` 返回假值，关闭带类型的结果流。查询返回有效行后，仍可能因上下文取消或后续的 ClickHouse 错误而终止。`Stream` 会同时返回最终错误和 `T` 的零值。原始行迭代器会停止，错误可从 `RawRows.Err()` 读取。对具名会话来说，关闭尚未读完的流可能触发恢复流程，下一个请求需等恢复结束才能占用会话的并发名额。[会话与临时表](11-sessions-and-temp-tables.md)
