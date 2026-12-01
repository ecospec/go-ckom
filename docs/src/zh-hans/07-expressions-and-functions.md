# 表达式与函数

用带类型的列、绑定值、谓词和函数组合 ClickHouse 表达式。Go 结果类型决定带类型的投影和扫描用什么类型。SQL 类型元数据记录 ClickHouse 专有信息，例如 Decimal 的小数位数或聚合状态的输入签名。

<!-- src:docs/src/en/07-expressions-and-functions.md:5e818596 -->

## 构建带类型的表达式

`Expr[T]` 表示 Go 结果类型为 `T` 的表达式。`BoolExpr` 就是 `Expr[bool]`，`NullableExpr[T]` 就是 `Expr[cktype.Option[T]]`。要把结果类型不同的表达式放进同一个集合，用 `AnyExpr`。

| 构建函数 | 用途 |
| --- | --- |
| `Param(typ DataType[T], value T)` | 将值绑定为带类型的 ClickHouse 参数。运行时输入用这个方法。 |
| `Literal(typ DataType[T], value T)` | 生成带类型的内联字面量。适用于常量，包括持久化 DDL 中不能用绑定参数的值。 |
| `As(expr Expr[T], alias string)` | 指定投影别名，并保留 `T`。 |
| `Cast(expr AnyExpr, target DataType[T])`、`CastToTypeInfo[T](expr, target TypeInfo)` | 用带类型的声明或解析后的类型描述生成 SQL `CAST`。 |
| `BinaryExpr[T](op string, left, right AnyExpr)` | 构建比较、算术或拼接表达式。运算符有 `=`、`!=`、`<`、`<=`、`>`、`>=`、`<=>`、`+`、`-`、`*`、`/`、`%` 和 `\|\|`。Go 结果类型要与 ClickHouse 返回的类型一致。 |
| `UnaryExpr[T](op string, expr AnyExpr)` | 应用一元运算符 `-`、`+` 或 `~`。 |
| `FuncExpr[T](name string, args ...AnyExpr)` | 生成带 Go 结果类型的函数调用。 |
| `TypedFuncExpr[T](name string, typ TypeInfo, args ...AnyExpr)` | 生成带显式 ClickHouse 结果类型元数据的调用。 |
| `ParametricFuncExpr[T](name string, params []AnyExpr, args ...AnyExpr)` | 生成 `name(params)(args)`，将参数列表和实参列表分开。 |
| `DistinctFuncExpr[T](name string, args ...AnyExpr)` | 生成实参列表以 `DISTINCT` 开头的调用。 |
| `WithExprType(expr Expr[T], typ TypeInfo)` | 附加结果类型元数据，SQL 表达式保持原样。用 `ExprTypeInfo(expr)` 读取已有的元数据。 |

函数构建器会检查函数名是否为合法的标识符。服务器匹配重载，并决定实际的 SQL 结果类型。其他构建器需要根据类型决定行为时，例如 `SumDecimal`，要提供结果类型元数据。[类型和值](05-types-and-values.md)

## 谓词

比较一个带类型的表达式和一个 Go 值时，用 `Eq`、`Neq`、`Gt`、`Gte`、`Lt` 或 `Lte`。这些函数会把值绑定为参数。比较 Go 类型相同的两个表达式时，用对应的 `EqExpr`、`NeqExpr`、`GtExpr`、`GteExpr`、`LtExpr` 或 `LteExpr`。`EqOpt`、`NeqOpt`、`GtOpt`、`GteOpt`、`LtOpt` 和 `LteOpt` 接收 `*T`，指针为 nil 时省略谓词。

| 谓词 | 行为 |
| --- | --- |
| `IsNull(x)`、`IsNotNull(x)` | 判断是否为 SQL NULL。普通比较辅助函数会拒绝显式为 NULL 的操作数。 |
| `NullSafeEq(left, value)`、`NullSafeEqExpr(left, right)` | 生成 `<=>`，做支持 NULL 的相等比较。允许显式传入 NULL。 |
| `Between(x, low, high)`、`BetweenExpr(x, low, high)` | 判断是否落在包含端点的区间内。可用值或表达式指定上下界，两端都不能为 NULL。 |
| `And(predicates...)`、`Or(predicates...)`、`Not(predicate)` | 组合布尔表达式，跳过已省略的谓词。空的谓词组会省略，对已省略谓词取反也会省略。 |
| `Exists(q)`、`NotExists(q)` | 判断子查询是否返回行。 |

### 成员判断与列表绑定

- `In(x, values)` 和 `NotIn(x, values)` 接收 `[]T`。切片为空时，`In` 为假，`NotIn` 为真。切片为空或 nil 时，`InOpt` 和 `NotInOpt` 会省略谓词。
- `InExprs(x, exprs...)` 和 `NotInExprs(x, exprs...)` 接收与左操作数 Go 类型相同的表达式。
- `InSubquery(x, q)` 和 `NotInSubquery(x, q)` 与单列查询的结果比较。选择兼容的列类型。

值列表通常绑定为带类型的数组。编译器按 UTF-16 码元数计算转义后的 HTTP 参数文本长度，增补字符按 2 个码元计。每块的目标上限为 40,000 个码元，数组定界符和分隔符也算在内。编译器保留完整的元素，因此单个超长元素可以独占一块并超过上限。SQL 使用 `arrayConcat` 拼接多块，保留原有顺序。类型未知且从各值推断出的类型不同时，编译器为各值分别绑定参数。编译器的参数总量限制仍然适用。[查询构建器](06-query-builder.md)

### 按字面搜索、模式匹配与数组判断

搜索普通文本时，用按字面匹配的辅助函数。它们先转义反斜杠、百分号和下划线，再按匹配位置加上通配符。忽略大小写的辅助函数使用 `ILIKE`，转义规则相同。

| 匹配位置 | 区分大小写 | 忽略大小写 |
| --- | --- | --- |
| 任意位置 | `Contains`、`ContainsOpt` | `ContainsIgnoreCase`、`ContainsIgnoreCaseOpt` |
| 开头 | `StartsWith`、`StartsWithOpt` | `StartsWithIgnoreCase`、`StartsWithIgnoreCaseOpt` |
| 结尾 | `EndsWith`、`EndsWithOpt` | `EndsWithIgnoreCase`、`EndsWithIgnoreCaseOpt` |

`Opt` 形式接收 `*string`。nil 指针会省略过滤条件，指向空字符串的指针会传入空搜索词。

输入是 ClickHouse 匹配模式时，用 `Like`、`ILike`、`NotLike` 或 `NotILike`。这些函数绑定整个模式，保留通配和转义语义。`Expr` 形式接收模式表达式，`Opt` 形式在模式指针为 nil 时省略谓词。[按字面搜索示例](06-query-builder.md#inspect-sql-and-parameters)

对数组表达式，`Has` 检查是否包含单个元素，`HasAny` 和 `HasAll` 分别检查是否包含切片中的任意元素或全部元素，`HasSubstr` 检查是否包含顺序相同的连续子序列。右操作数是表达式时，用 `HasExpr`、`HasAnyExpr`、`HasAllExpr` 或 `HasSubstrExpr`。

## 窗口表达式

`WindowExpr[T]` 可以用作 `Expr[T]`，也可以加上 `OVER` 子句。用 `OVER` 指定 `RowNumber` 等窗口函数的窗口，也可以用它让聚合函数按窗口帧计算。`WindowOver(w, spec WindowSpec)` 直接附加窗口定义。`fn.Over(w, spec ...ckom.WindowSpec)` 最多接收 1 个窗口定义，省略时生成 `OVER ()`。用 `fn.Window(fn.PartitionBy(...), fn.OrderBy(...), fn.Frame(...))` 构建窗口定义。窗口内的排序独立于外层查询的结果排序。

用 `Rows(start)` 或 `Range(start)` 只指定起始边界，窗口帧默认在当前行结束。用 `RowsBetween(start, end)` 或 `RangeBetween(start, end)` 指定两个边界。`ROWS` 按行的位置计数，`RANGE` 按排序值划定范围，排序值相同的行视为同组。可用的边界构造函数有 `UnboundedPreceding()`、`Preceding(n uint64)`、`CurrentRow()`、`Following(n uint64)` 和 `UnboundedFollowing()`。编译器会拒绝顺序无效的边界。ClickHouse 会检查窗口帧与排序表达式是否兼容。

`CastWindow(w, target TypeInfo)` 保留函数调用使用窗口的能力，并在带 `OVER` 的调用外层转换结果类型。`WithWindowType(w, typ)` 只附加元数据，SQL 保持原样。对于没有专用封装的 SQL 函数，用 `FuncWindowExpr[T]`、`DistinctWindowExpr[T]` 或 `ParametricWindowExpr[T]` 构建调用后，即可添加 `OVER`。

```go id="ch07-running-total" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	builder := ckom.NewTableBuilder("usage_samples", ckom.NewMemory())
	account := ckom.AddColumn(builder, ckom.Column("account", ckom.String()))
	sequence := ckom.AddColumn(builder, ckom.Column("sequence", ckom.UInt64()))
	units := ckom.AddColumn(builder, ckom.Column("units", ckom.UInt32()))
	samples := builder.Build()

	window := fn.Window(
		fn.PartitionBy(account),
		fn.OrderBy(ckom.Asc(sequence)),
		fn.Frame(ckom.RowsBetween(ckom.UnboundedPreceding(), ckom.CurrentRow())),
	)
	running := ckom.As(fn.Over(fn.Sum[uint64](units), window), "running_units")
	query, err := ckom.From(samples).OrderBy(ckom.Asc(account), ckom.Asc(sequence)).
		Select3(account, sequence, running).ToSQL(ckom.PrettySQL())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(query.Statement)
}
```

| `fn` 中的函数 | 结果 |
| --- | --- |
| `RowNumber()`、`Rank()`、`DenseRank()` | `uint64`。分别表示从 1 开始的行号、有并列且并列后跳号的排名，以及并列后不跳号的排名。 |
| `LagInFrame(x, offsetAndDefault ...any)`、`LeadInFrame(x, offsetAndDefault ...any)` | 读取窗口帧中较早或较晚的一行。可选偏移量为非负整数或表达式。可选默认值跟在偏移量之后，可以是表达式，也可以是与 `x` 的 Go 类型完全一致的值。 |
| `FirstValue(x)`、`LastValue(x)` | 读取窗口帧内的第一个或最后一个值。要取分区的最后一个值，窗口帧必须覆盖分区末尾。 |

## fn 中的聚合函数

下表的聚合辅助函数都返回 `WindowExpr`。可以直接与 `GroupBy` 一起使用。如果服务器支持把对应的聚合函数用作窗口函数，也可以将它传给 `fn.Over`。

| 函数 | 结果与行为 |
| --- | --- |
| `Count()`、`CountOf(x)`、`CountIf(pred)` | 返回 `uint64` 计数，分别统计所有行、`x` 不为 NULL 的行和满足谓词的行。 |
| `Sum[R](x)`、`SumIf[R](x, pred)` | 求和并扩宽结果类型。普通有符号整数用 `int64`，普通无符号整数用 `uint64`，普通浮点数和 BFloat16 用 `float64`。宽整数保留原有位宽。带条件的形式只对匹配行求和。 |
| `SumDecimal(x)`、`SumIfDecimal(x, pred)` | 返回 `cktype.Decimal`。用 SQL 类型转换扩展精度，同时保留输入的小数位数。 |
| `Avg(x)` | 返回 `float64` 算术平均值。 |
| `Min(x)`、`Max(x)` | 返回最小值或最大值，Go 类型与 `x` 相同。 |
| `ArgMax(value, key)`、`ArgMin(value, key)` | 返回最大键或最小键对应的值。需要结果确定时，选一个能区分并列项的键。 |
| `GroupArray(x)`、`GroupArrayLimit(limit uint64, x)` | 收集非 NULL 值。第二种形式要求上限为正数。不要依赖聚合输入的顺序。 |
| `Quantile[R](level float64, x)`、`Quantiles[R](levels []float64, x)` | 估算单个分位数，或按传入的分位点顺序返回分位数切片。分位点必须在 `[0, 1]` 范围内，多分位数形式至少接收 1 个分位点。`R` 要与服务器返回的类型匹配，数值输入通常用 `float64`。 |
| `Uniq(args...)`、`UniqExact(args...)`、`UniqCombined64(args...)` | 统计不同实参组合的数量，分别采用近似计数、精确计数或使用 64 位哈希的混合算法，结果为 `uint64`。每种形式都至少接收 1 个表达式。 |
| `WindowFunnel(window uint64, timestamp AnyExpr, conds ...BoolExpr)` | 返回窗口内依次满足条件的最长序列长度，类型为 `uint8`。至少传入 1 个条件。 |
| `Retention(conds ...BoolExpr)` | 返回 `[]uint8` 标志，分别表示第一个条件是否满足，以及第一个条件与组内后续每个条件是否同时满足。传入 1–32 个条件。 |

### 聚合状态与合并

用 `State` 生成 `Expr[cktype.AggState[T]]`，保存部分聚合结果。将状态存入匹配的 `AggregateFunction` 列，再用 `Merge` 得到类型为 `T` 的最终值。后续聚合阶段还需要状态时，用 `MergeState`。各阶段的函数签名、输入类型和参数都要一致。

| 函数类别 | 生成状态 | 合并并返回最终值 | 合并并保留状态 |
| --- | --- | --- | --- |
| 计数 | `CountState()`、`CountOfState(x)` | `CountMerge(x)` | `CountMergeState(x)` |
| 求和 | `SumState[R](x)` | `SumMerge(x)` | `SumMergeState(x)` |
| 平均值 | `AvgState(x)` | `AvgMerge(x)` | `AvgMergeState(x)` |
| 最小值 | `MinState(x)` | `MinMerge(x)` | `MinMergeState(x)` |
| 最大值 | `MaxState(x)` | `MaxMerge(x)` | `MaxMergeState(x)` |
| 最大键对应的值 | `ArgMaxState(value, key)` | `ArgMaxMerge(x)` | 用 `fn.Call[cktype.AggState[T]]("argMaxMergeState", x)`。 |
| 分位数 | `QuantileState[R](level, x)` | `QuantileMerge(level, x)` | 用 `fn.ParametricCall[cktype.AggState[R]]("quantileMergeState", params, x)`，并传入匹配的分位点。 |
| 近似去重计数 | `UniqState(args...)` | `UniqMerge(x)` | `UniqMergeState(x)` |

请求延迟示例存储计数、平均值和精确分位数的聚合状态。它用参数化表达式调用精确分位数的聚合组合器，合并后分别投影 p95 和 p99 两个元素。[请求延迟示例](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

用量计量示例用物化视图写入计数和求和状态，读取汇总数据时按租户、用户和分钟合并这些状态。[用量计量示例](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

## 日期与时间间隔函数

`fn.DateUnit` 定义了 `UnitNanosecond`、`UnitMicrosecond`、`UnitMillisecond`、`UnitSecond`、`UnitMinute`、`UnitHour`、`UnitDay`、`UnitWeek`、`UnitMonth`、`UnitQuarter` 和 `UnitYear`。`fn.Interval{Value, Unit}` 由一个 `uint64` 数量和一个 `DateUnit` 单位组成。用 `fn.NewInterval(5, fn.UnitMinute)` 表示按 5 分钟划分时间桶。接收这个间隔的辅助函数会验证单位，并要求数量为正数。

| `fn` 中的函数 | 结果与行为 |
| --- | --- |
| `Now(tz ...string)`、`ToDateTime(x, tz ...string)` | 返回 `time.Time`，分别表示当前查询的分析时间和转换后的 DateTime 值。 |
| `ToDate(x, tz ...string)` | 返回 `cktype.Date`。 |
| `ToUnixTimestamp(x, tz ...string)` | 返回自 Unix 纪元起经过的秒数，类型为 `uint32`。 |
| `ToYYYYMM(x, tz ...string)`、`ToYYYYMMDD(x, tz ...string)` | 返回指定数字格式的日历值，类型为 `uint32`。 |
| `ToStartOfMinute`、`ToStartOfFiveMinutes`、`ToStartOfFifteenMinutes`、`ToStartOfHour`、`ToStartOfDay` | 将时间点向下取整到所在时间分桶的起点，返回类型为 `time.Time` 的表达式。这些辅助函数接收可选时区。 |
| `ToStartOfWeek(x, opts ...any)`、`ToStartOfMonth(x)` | 返回类型为 `cktype.Date` 的表达式。按周取整时可传入 0 到 9 的 `int` 模式或时区字符串，也可按这个顺序同时传入两者。 |
| `ToStartOfInterval(x, interval, tz ...string)`、`ToStartOfIntervalAs[R](x, interval, tz ...string)` | 按时间间隔向下取整。第一种形式返回 `Expr[time.Time]`。第二种形式允许根据服务器使用的重载和设置选择 `Instant` 结果类型。 |
| `DateDiff(unit, start, end, tz ...string)` | 返回从起点到终点跨过的时间单位边界数，类型为 `int64`。 |

签名接收 `tz ...string` 时，最多传入 1 个时区。`ckom.Instant` 包含 `time.Time`、`cktype.DateTime64`、`cktype.Date` 和 `cktype.Date32`。日期取整函数的重载和服务器设置可能影响 SQL 结果类型。下游列要求特定类型时，用 `ckom.Cast` 固定类型。延迟和用量计量示例都这样指定 `DateTime64`。

## 标量与集合函数

| `fn` 中的函数 | 用途 |
| --- | --- |
| `If(cond, thenVal, elseVal)`、`MultiIf[T](args...)` | 选择分支。`If` 接收 2 个 Go 类型相同的结果。`MultiIf` 接收若干条件和值的组合，最后传入兜底值。确保 ClickHouse 能为这些结果找到共同的 SQL 类型。 |
| `Coalesce[T](args...)`、`NullIf(left, right)` | 分别返回第一个非 NULL 值，或在两个实参相等时返回 NULL。`NullIf` 的结果可为 NULL。 |
| `Length(x)`、`Empty(x)`、`NotEmpty(x)` | 获取字符串的字节数或集合的元素数，也可判断长度为 0 或不为 0。 |
| `Lower(x)`、`Upper(x)`、`Trim(x)` | 转换 ASCII 字母大小写，或去掉首尾的 ASCII 空白字符。 |
| `Substring(x, offset, length ...any)`、`Concat(args...)` | 用从 1 开始的偏移量和可选长度截取字节，或拼接各实参。偏移量和长度可以是整数或表达式。 |
| `ReplaceAll(x, pattern, replacement)`、`Match(x, pattern)`、`Extract(x, pattern)` | 替换字面文本、判断正则表达式是否匹配，或提取匹配内容。模式和替换值都可以是字符串或表达式。字符串会绑定为参数。 |
| `ArrayJoin(arr)`、`ArrayMap[R](lambda, arr, more...)`、`ArrayFilter(lambda, arr, more...)` | 将数组元素展开成行，用 lambda 表达式转换元素，或保留匹配的元素。用 `ckom.Fragment` 传入 lambda 表达式，SQL 中的 lambda 语法由开发者编写。 |
| `ArrayDistinct(arr)`、`ArraySort(arr, lambda ...ckom.Fragment)` | 对元素去重或按升序排序，可用 lambda 表达式指定排序键。 |
| `ArraySlice(arr, offset, length ...any)`、`ArrayElement(arr, index)` | 按从 1 开始的位置截取数组或选择元素。负的元素索引从末尾数起。位置可以是整数或表达式。 |
| `ArrayFlatten(arr)`、`ArrayConcat(first, rest...)`、`ArrayExcept(source, except)`、`ArrayRemove(arr, elem)` | 展平嵌套数组，拼接数组，移除也出现在另一个数组中的元素，或移除指定元素的所有实例。 |
| `MapContains(m, key)`、`MapKeys(m)`、`MapValues(m)` | 检查键是否存在，或读取键数组或值数组。映射表达式使用有序的 `cktype.MapEntry` 值，`MapContains` 接收带类型的键表达式。 |
| `JSONExtract(x, typ, path...)`、`JSONPath[T](col, path, typ ...ckom.DataType[T])`、`JSONAllPaths(col)` | 用键、索引或路径表达式提取带类型的值，投影原生 JSON 路径，或以 `[]string` 列出原生 JSON 路径。 |
| `DynamicType(x)`、`VariantType(x)` | 读取当前值的类型名，结果为字符串。 |
| `Tuple2(a, b)`、`Tuple3(a, b, c)`、`TupleElement[R](tuple, indexOrName, defaultVal...)` | 构建带类型的二元组或三元组，或按名称或从 1 开始的索引读取字段。读取字段时可以提供兜底表达式。 |
| `CityHash64(args...)` | 用 ClickHouse 的 CityHash 函数计算一个或多个实参的哈希值，返回 `uint64`。 |
| `Numbers(args ...any)` | 为 `FromTableFn` 构建表函数。[查询构建器](06-query-builder.md#expand-arrays-and-read-table-functions) |
| `Call[T](name, args...)`、`ParametricCall[T](name, params, args...)` | 函数没有专用辅助函数时，构建普通调用或参数化调用。调用方需要提供正确的结果类型和实参。 |
