# 查询构建器

用带类型的列和表达式构建 ClickHouse SELECT 查询，再选择如何解码结果行。查询方法每次都返回新的构建器，所以可以从同一个基础查询派生分页查询、计数查询或聚合查询，原有的过滤条件会保留下来。

<!-- src:docs/src/en/06-query-builder.md:a18762c3 -->

## 来源与投影

对表或带别名的表使用 `From(table)`。它返回带具体引擎类型的 `Query[E]`。要构建没有来源的 SELECT，调用包级函数 `Select(exprs ...AnyExpr)`。在查询上调用 `Select(exprs ...AnyExpr)` 会替换当前投影。如果省略投影，带模式的表会展开为所有可读列。派生来源没有显式投影时，可以回退到 `SELECT *`。

| 选择方法 | 结果 |
| --- | --- |
| `Select1(a)` | 返回 `QueryRows[T]`，其中 T 是 `a` 的值类型。 |
| `Select2(a, b)`、`Select3(a, b, c)`、`Select4(a, b, c, d)`、`Select5(a, b, c, d, e)` | 返回 `QueryRows`，行类型分别为 `Row2` 至 `Row5`。字段从 `V1` 排到最后一项，各有对应的类型。 |
| `SelectRow[R](func(*RowBinder, *R))` | 将每个表达式绑定到给定行结构的一个字段。每次调用回调时都必须使用相同的投影和字段绑定。 |
| `ScanStructs[R](cols ...AnyExpr)` | 将有名称的投影对应到结构体的导出字段。按 `db` 标签、`ch` 标签、Go 字段名的顺序匹配。省略 `cols` 时使用当前投影。 |

`QueryRows[T]` 提供 `All`、`One` 和 `Stream`。预期恰好返回一行时，用 `One`。找不到行时返回 `ErrNoRows`，多于一行时返回 `ErrMultipleRows`。[扫描与流式读取](10-scanning-and-streaming.md)

### 投影名称与冲突

直接选择列时，使用列的物理名称或 `.Key` 指定的逻辑名称。`As(expr, name)` 显式指定输出名，并保留表达式的 Go 类型。用 `AsAny(expr, name)` 为已经是 `AnyExpr` 的表达式指定别名，例如包含不同类型的投影切片中的某一项。需要按名称扫描计算表达式的结果，或从外层查询引用它时，先给表达式取个别名。

各投影要用不同的名称，尤其是从连接两侧选择物理名称相同的列时。即使列来自不同的表，编译器也会拒绝重复的输出键或别名。`ScanStructs` 还要求每个输出名称都能匹配一个结构体字段。`CompiledQuery.Metadata.Projections` 包含 `ProjectionInfo{Key, Alias, Type, Column}` 条目。对于直接选择的列，`Column` 是一个 `*ColumnInfo`，包含来源标识、物理名称、逻辑键、类型元数据和角色标记。[连接与 NULL 处理](08-joins-and-nullability.md)

## 过滤条件与来源修饰符

`Where(predicates ...BoolExpr)` 用 AND 组合谓词，并把它们追加到已有的过滤条件中。输入缺失时，可选谓词的辅助函数会省略相应条件。用 `Or` 组合满足任一项即可的条件。`Distinct()` 对投影使用 `SELECT DISTINCT`。[表达式与函数](07-expressions-and-functions.md)

| 修饰符 | 用途 |
| --- | --- |
| `Prewhere(q, predicates...)` | 添加 `PREWHERE` 过滤条件。这个包级函数接收 `Query[E]`，其中 `E` 必须满足 `MergeTreeFamily` 约束。 |
| `Final(q)` | 对来源表应用 `FINAL`。这个包级函数要求引擎满足 `FinalizableEngine` 约束。读取需要遵循引擎的合并语义时使用它。 |
| `Sample(q, ratio float64, offset ...float64)` | 对 MergeTree 系列的来源采样。比例必须为有限正数，偏移量最多指定 1 个，且必须为有限非负数。 |
| `SampleExpr(q, ratio AnyExpr, offset ...AnyExpr)` | 提供采样表达式，例如用 UInt64 字面量表示目标行数。来源仍需有兼容的采样键。 |

## 分组、排序与分页

| 方法 | 用途 |
| --- | --- |
| `GroupBy(exprs ...AnyExpr)` | 按一个或多个表达式对行分组。 |
| `Having(predicates ...BoolExpr)` | 聚合后过滤。要过滤输入行，用 `Where`。 |
| `WithTotals()` | 给分组查询加上 `WITH TOTALS`。选定带类型的投影后，调用 `AllWithTotals(ctx, runner, opts...)`。 |
| `OrderBy(orders ...Order)` | 追加由 `Asc(expr)` 或 `Desc(expr)` 创建的排序键。要让分页顺序稳定，加一个能唯一确定行顺序的排序键。 |
| `Limit(n uint64)`、`Offset(n uint64)` | 设置每页行数和行偏移量。 |
| `LimitExpr(expr AnyExpr)`、`OffsetExpr(expr AnyExpr)` | 用表达式设置行数上限或偏移量。字面量必须是非负整数。 |
| `LimitBy(limit uint64, by ...AnyExpr)`、`LimitByOffset(limit, offset uint64, by ...AnyExpr)` | 按分组键限制行数，保留各组的原始行。偏移量也按键分别计算。 |
| `Settings(settings ...Setting)` | 添加 SQL `SETTINGS` 子句。用 `SettingKV(key, value)` 传入值，或用 `SettingExpr(key, expr)` 传入表达式。键必须互不重复。 |

`TotalsResult[T]` 包含 `Rows []T`、`HasTotals bool`、`Totals T` 和 `Statistics QueryStatistics`。先检查 `HasTotals`，确认有合计行后再读 `Totals`。需要单独的合计行时，用 HTTP `JSON` 或 Native TCP。将 `WITH TOTALS` 和 `HAVING` 一起使用时，检查 ClickHouse 的合计设置。

### 统计过滤后的行数或完整结果的行数

`CountRows() QueryRows[uint64]` 统计未分组、未去重的查询在分页前的行数。它保留来源和过滤条件，移除排序以及 `LIMIT BY`、`LIMIT` 和 `OFFSET`，并选择 `count()`。它拒绝分组、`HAVING`、`WITH TOTALS`、`DISTINCT` 和 UNION 查询。返回已排序的一页数据时，可以用它一并提供总行数。

`CountQuery() QueryRows[uint64]` 在完整的 SELECT 外再套一层计数查询。它统计内层查询实际会返回的行数，分组、去重、集合运算和行数限制都算在内。这两种计数都用 `.One(ctx, runner)` 执行。

追踪列表示例构建可选的过滤条件，按时间戳和追踪 ID 排序，并用 `CountRows` 统计分页前的总行数。[追踪列表示例](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

网站分析示例先按半开时间区间过滤，再按路径分组。它为 `Count` 和 `UniqExact` 显式指定投影别名，让每个聚合结果都能对应到结构体字段。[网站分析示例](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## 子查询、CTE 与集合运算

| 操作 | API |
| --- | --- |
| 将 SELECT 用作关系 | 用 `AsSubquery(q, alias ...string)` 创建来源，再用 `FromSubquery(source)` 读取。`FromSubquery(q, alias)` 也能直接接收查询。两种方式都最多接收 1 个别名。 |
| 在表达式中使用标量子查询 | 用 `SubqueryExpr[T](q, typ ...TypeInfo)`，最多传入 1 个结果类型描述。只选择一列，并确保返回的行数满足标量表达式的要求。 |
| 定义 CTE | 用 `NewCTE(name, q)` 指定 CTE 名称，或用 `NewAnonymousCTE(q)` 让编译器生成名称。用 `CTE.As(alias)` 为这次来源引用指定别名。 |
| 把 CTE 加入查询 | 用 `Query.With(ctes ...CTE)` 在查询作用域内声明 CTE。`FromCTE(cte, alias ...string)` 将 CTE 用作来源，并自动纳入它的定义。 |
| 合并多个 SELECT | 用 `UnionAll(branches ...AnyQuery)` 保留所有行，或用 `UnionDistinct(branches ...AnyQuery)` 去重。各分支的投影数量和位置必须对应，同一位置的类型必须能在服务器上兼容。 |

用 `DerivedCol(source, projectedExpr)` 按列键或别名引用内层投影。如果已经知道输出名和类型，用 `DerivedColByName(source, name, typ)`。要绑定到带别名的关系，构建引用时使用的关系实例必须和传入查询作为来源的是同一个。要对 UNION 的合并结果排序或限制行数，先用 `FromSubquery` 包一层，再把这些子句加到外层查询上。

<a name="expand-arrays-and-read-table-functions"></a>

## 展开数组与读取表函数

`ArrayJoin(items ...AnyExpr)` 将数组元素展开成行。`LeftArrayJoin(items ...AnyExpr)` 为带空数组的行提供一个默认元素，让这一行保留下来。用 `ArrayJoinElem(array, "item")` 取得带别名的连接表达式和带类型的 `Col[T]`。把第一个返回值传给连接子句，第二个可用于同一查询的过滤条件或投影。

`NewTableFn(name, args ...AnyExpr)` 构建表函数。将它传给 `FromTableFn`，再用 `DerivedColByName` 引用具名输出列。`fn.Numbers(args ...any)` 接收 1 到 3 个参数，每个参数都是非负整数或查询表达式。它提供一列 UInt64，名称为 `number`。

```go id="ch06-table-function" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

func main() {
	source := fn.Numbers(10)
	number := ckom.DerivedColByName(source, "number", ckom.UInt64())
	query := ckom.FromTableFn(source).
		Where(ckom.Gte(number, 5)).
		OrderBy(ckom.Asc(number)).
		Limit(3).
		Select1(number)
	compiled, err := query.ToSQL(ckom.PrettySQL())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(compiled.Statement)
}
```

<a name="inspect-sql-and-parameters"></a>

## 查看 SQL 和参数

`ToSQL(opts ...ToSQLOption) (CompiledQuery, error)` 离线验证并编译查询。`Statement` 保存带类型占位符的 SQL。`Params` 保存 Go 值，`ParamTypes` 按占位符名称保存 ClickHouse 类型，`HTTPParams` 保存按 ClickHouse 规则转义的文本，参数名不带前缀。`DefaultSettings`、`ForcedSettings` 和 `Metadata` 描述运行时要求和投影。插入等带有独立载荷的语句可以使用 `Body`。

| 编译选项 | 用途 |
| --- | --- |
| `PrettySQL()` | 格式化语句，方便查看。 |
| `WithCompilerSettings(settings ...Setting)` | 将调用方的设置交给编译器，检查它们是否符合查询要求。 |
| `WithMaxASTDepth(n int)` | 限制表达式和查询的嵌套深度。默认为 128。 |
| `WithMaxParams(n int)` | 限制参数数量。默认为 10,000。 |
| `WithMaxParamBytes(n int)` | 限制参数序列化后的总字节数。默认为 16 MiB。 |

按字面搜索的示例绑定了一个含通配符和反斜杠的搜索词。记录中可以看到 SQL 里的占位符，以及单独转义后经 HTTP 发送的值。[按字面搜索示例](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->
