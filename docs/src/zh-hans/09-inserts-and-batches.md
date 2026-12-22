# 插入与批量写入

少量带类型的行用 `Insert`，在 ClickHouse 内部复制或转换行用 `InsertFromSelect`，从迭代器读取记录用 `InsertJSONEachRowStream`。如果要用同一组列写入大量行，并按块发送，就用 Native 格式的批次。

<!-- src:docs/src/en/09-inserts-and-batches.md:3cb0283f -->

## 插入带类型的行

`Insert(table).Columns(...)` 固定语句的列列表。可以每行调用一次 `Values(assignments...)`，也可以将多个 `[]ckom.Assignment` 值一起传给 `ValuesRows(rows...)`。如果没有显式列出列，且第一行的赋值指定了列名，投影就由第一行的赋值决定。后续行要给第一行省略的列赋值时，用 `Columns` 显式列出。构建器按列名将赋值与列表匹配。给列表之外的列赋值或给同一列重复赋值，都无法通过验证。

| 赋值方法 | 输入 |
| --- | --- |
| `Value(col, v)` | 为 `WritableCol[T]` 提供带类型的值。列允许为 NULL 时，列的值类型已经是 `cktype.Option[T]`。 |
| `DefaultValue(col, opt)` | `Some(v)` 提供一个值，`None[T]()` 请求使用 `DEFAULT`，`Null[T]()` 请求显式写入 NULL。最后一种用法要求列允许为 NULL。 |
| `EphemeralValue(col, v)` | 为 `EphemeralCol[T]` 提供带类型的输入。 |
| `EphemeralDefaultValue(col, opt)` | 为 `EphemeralCol[T]` 提供相同的几种选项状态。 |

每一行都必须给未声明默认值的普通列赋值，否则 ClickHouse 会静默存入类型的默认值，例如空字符串或零。确实需要这个值时，传入 `DefaultValue(col, cktype.None[T]())`。有默认值的列、`Nested` 列和临时输入列可以省略：列在投影中但某行省略了它时，该行对应的单元格使用 `DEFAULT`；整个投影都省略了它时，由 ClickHouse 填值。在带类型的 Values 构建器中，`RequiredOnInsert()` 要求显式赋值，即使模式声明了默认值，也不能省略或使用 `DEFAULT`。`MATERIALIZED` 和 `ALIAS` 列由 ClickHouse 生成，不能用带类型的写入接口赋值。`EPHEMERAL` 列是插入时的输入，默认值表达式和物化表达式都可以引用。ClickHouse 不会将它们存为可查询的列。

`ToSQL()` 将语句头放在 `CompiledQuery.Statement`，将编码后的行文本放在 `CompiledQuery.Body`。构建器发送 `FORMAT Values`，并禁用表达式解释和模板推断。用 `Settings(ckom.SettingKV(...))` 指定标量插入设置。用 `Exec(ctx, runner, opts...)` 编译插入语句，再交给 `Client` 或 `Session` 发送。

```go id="ch09-values-defaults" kind="package"
package writes

import (
	"context"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func insertReadings(ctx context.Context, runner ckom.Runner) error {
	b := ckom.NewTableBuilder("readings", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()).RequiredOnInsert())
	units := ckom.AddColumn(b, ckom.Column("units", ckom.UInt32()).Default(1))
	return ckom.Insert(b.Build()).Columns(id, units).ValuesRows(
		[]ckom.Assignment{ckom.Value(id, 1)},
		[]ckom.Assignment{ckom.Value(id, 2), ckom.DefaultValue(units, cktype.Some(uint32(4)))},
	).Settings(ckom.SettingKV("async_insert", 0)).Exec(ctx, runner)
}
```

## 从 SELECT 插入

`InsertFromSelect(table, query, cols...)` 编译出一条 `INSERT INTO ... SELECT ...` 语句。ClickHouse 在服务器端处理并写入数据行。传入 `cols` 可按位置匹配 SELECT 的输出。省略时，构建器使用 SELECT 的投影键，并按投影顺序生成 INSERT 的列列表。`TargetMap(map[string]string{...})` 将 SELECT 的投影键映射到目标列的名称或键。无法识别的投影键会导致验证失败。如果同时提供映射和显式列列表，同一映射项在两者中必须一致。

投影必须包含所有标记了 `RequiredOnInsert()` 的列，以及所有未声明默认值的普通可写列，可选的 `Nested` 列除外。可选且有默认值的输入，以及可选的 EPHEMERAL 列输入，都可以省略。要给 `Nested` 写入数据，直接选择字段匹配的 `Nested` 列。编译器会将它展开成物理的 `column.field` 数组。选择与目标类型匹配的表达式，必要时显式转换。最终的类型转换由 ClickHouse 执行。

CDC 汇总示例用 `FINAL` 从带版本的表中选择当前行，再执行第二条 `INSERT ... SELECT` 汇总每日收入。[CDC 汇总示例](../../../examples/cdc-rollup/README.md)

<!-- docgen:example name="cdc-rollup" -->

## 发送 JSONEachRow 记录

这些辅助函数接收一个 `Runner`、一个带模式的表或 `TableRef`，以及提供 `map[string]any` 记录的数据源。

| 辅助函数 | 数据源 |
| --- | --- |
| `InsertJSONEachRow` | 已有的记录切片。 |
| `InsertJSONEachRowSeq` | `iter.Seq[map[string]any]`，适合逐条产出记录的数据源。 |
| `InsertJSONEachRowStream` | `iter.Seq2[map[string]any, error]`，适合可能返回错误的数据源。 |

数据源来自 `io.Reader` 时，把解码器适配成迭代器。每条记录产出 `(row, nil)`。读取或解码失败时产出 `(nil, err)`，然后返回。`yield` 一返回 false 就停止。如果读取器还实现了 `io.Closer`，传入 `WithSourceCloser(reader)`，让辅助函数在失败时释放读取器并解除读取阻塞。可能阻塞的工作要使用支持取消的数据源。辅助函数先编码第一条记录，再开始发送。之后每次向传输层输送一条编码好的记录。空数据源不会发送插入请求。内置 HTTP 传输会流式发送请求，并支持背压。Native TCP 目前会在发送前读完整个编码后的请求体。用 TCP 批量写入且需要控制内存用量时，使用 Native 格式的批次。

在映射记录中，未设置的 `cktype.Option[T]` 会省略对应的键，`cktype.Null[T]()` 写入 JSON `null`，`cktype.Some(v)` 写入 `v`，包括零值。自行编码结构体时，用 `json:"field,omitzero"` 保留同样的区分。编码未设置的选项时，如果保留了对应字段，编码器会返回错误。使用映射插入时，ClickHouse 负责处理省略的输入和无法识别的输入。需要调整输入设置时，用 `WithExecSettings` 传入 `input_format_defaults_for_omitted_fields` 或 `input_format_skip_unknown_fields` 等设置。应用要求的字段检查应在数据源产出记录时完成。

有模式时，可识别的字段按各自的 ClickHouse 列类型编码。`time.Time` 和 `cktype.DateTime64` 值写入 `DateTime` 和 `DateTime64` 列时，分别编码为自纪元起的秒数和按列精度计算的刻度数。直接传入的字符串和数字由 ClickHouse 解释。只使用 `TableRef` 时，`time.Time` 按它的 JSON 时间戳格式编码，请求默认设置 `date_time_input_format = best_effort`。带模式的插入还可以把逻辑上的 `Nested` 值展开成底层的物理数组。

## 填充并发送 Native 格式的批次

`Batch(ctx, runner, table, cols...)` 返回 `*BatchWriter`。打开批次时就固定了投影。省略 `cols` 会选中所有可写列，包括 EPHEMERAL 列输入。要省略某一列，显式指定投影，并保留所有标记了 `RequiredOnInsert()` 的列。ClickHouse 会为省略的列填入声明的默认值，没有声明时填入类型的默认值。在每个数据块中，投影内的各列都必须提供相同数量的值。Native 数据块会为每个选中的列编码一个列向量，因此不能按行省略不同的列。如果有默认值的列只在部分行中需要赋值，可以按投影拆成不同批次，也可以用 Values 构建器。

| 操作 | 效果 |
| --- | --- |
| `AppendRow(values...)` | 按投影顺序追加一行。 |
| `AppendColumn(batch, col, values)` | 向选中的 `WritableCol[T]` 追加带类型的切片。 |
| `AppendDefaultColumn(batch, col, values)` | 为可写列追加 `cktype.Option[T]` 切片。传入有值的元素，列允许为 NULL 时也可传入显式 NULL。选中的列无法编码未设置的元素。 |
| `AppendEphemeralColumn(batch, col, values)` | 向选中的 `EphemeralCol[T]` 追加带类型的切片。 |
| `Rows()` | 返回当前缓冲区中的完整行数，以最短的列为准。发送缓冲数据后会重置缓冲区。 |
| `Flush(ctx)` | 将缓冲区中各列对齐的数据块发给批次后端，批次仍保持打开。 |
| `Send(ctx)` | 发送剩余的行，完成插入，并返回完成时的错误。 |
| `Abort(ctx)` | 关闭批次并丢弃缓冲数据。中止前发出的块可能已经到达 ClickHouse。 |

`NewTypedBatch` 创建支持带类型列句柄的批次。`WrapBatch(writer)` 为已有的 `*BatchWriter` 提供相同的列句柄和检查点。可写列用 `BindBatchColumn`，EPHEMERAL 列用 `BindBatchEphemeralColumn`。绑定后的 `BatchColumn[T]` 支持 `Append(value)` 和 `AppendSlice(values)`。

用各列的独立句柄构造一行时，先用 `Checkpoint()` 取检查点再追加。`CommitRow(point)` 会检查检查点记录的各列缓冲长度是否相同，以及每个选中的列是否恰好追加了一个值。追加或提交出错时，用 `Rollback(point)` 恢复所有列的长度。多个 goroutine 共享批次时，要把取检查点、追加、提交或回滚的整套操作串行执行。提交成功后才能发送缓冲数据。发送后，之前的检查点会失效。回滚只影响缓冲区中的值。`TypedBatch` 也提供 `Flush`、`Send`、`Abort` 和 `Rows`。

```go id="ch09-typed-batch-row" kind="package"
package batches

import (
	"context"
	"errors"

	"github.com/MunMunMiao/go-ckom"
)

func insertReading(ctx context.Context, runner ckom.Runner) (err error) {
	b := ckom.NewTableBuilder("readings", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	units := ckom.AddColumn(b, ckom.Column("units", ckom.UInt32()))
	batch, err := ckom.NewTypedBatch(ctx, runner, b.Build(), id, units)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, batch.Abort(ctx)) }()
	ids, err := ckom.BindBatchColumn(batch, id)
	if err != nil {
		return err
	}
	counts, err := ckom.BindBatchColumn(batch, units)
	if err != nil {
		return err
	}
	point := batch.Checkpoint()
	if err := ids.Append(42); err != nil {
		return errors.Join(err, batch.Rollback(point))
	}
	if err := counts.Append(3); err != nil {
		return errors.Join(err, batch.Rollback(point))
	}
	if err := batch.CommitRow(point); err != nil {
		return errors.Join(err, batch.Rollback(point))
	}
	return batch.Send(ctx)
}
```

<!-- docgen:example name="native-tcp-batch" -->

## 等待异步插入完成

生效的设置启用 `async_insert = 1` 时，go-ckom 会强制使用 `wait_for_async_insert = 1`，并拒绝显式设置 `wait_for_async_insert = 0`。等待后，调用成功返回就表示服务器已完成刷写。缓冲插入发生的写入错误也能由 ClickHouse 返回。需要同步插入时，用 `async_insert = 0`。例如，集成测试先写入初始数据，随后立即读取物化视图。[DDL 与迁移](12-ddl-and-migrations.md)
