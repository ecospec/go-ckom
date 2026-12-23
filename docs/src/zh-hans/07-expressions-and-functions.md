# 表达式与函数

Layer 2a（`expr`）将表达式、谓词、种类约束标量函数、组合式聚合、窗口帧、JSON 路径与懒求值动态过滤整合为单一零传输包。`expr` 不导入 `schema`、`query`、`ckexec`、网络包、`database/sql` 或 `unsafe`。

<!-- src:docs/src/en/07-expressions-and-functions.md:17b9038d -->

## `Expr[T]` 通用方法与 Go 1.27 泛型转型

`expr.Expr[T]` 是携带静态 Go 类型 `T` 的不可变具体值（由 `schema.Col[T]`、`schema.ComputedCol[T]`、`expr.Agg[T]` 与 `expr.Window[T]` 内嵌）。只有通用 SQL 操作挂在 `Expr[T]` 方法上，避免领域函数污染无关类型的补全列表：

| 类别 | `Expr[T]` 方法 |
| --- | --- |
| 值比较 | `Eq(v)`、`Neq(v)`、`Lt(v)`、`Lte(v)`、`Gt(v)`、`Gte(v)`、`Between(lo, hi)` |
| 表达式比较 | `EqExpr(e)`、`NeqExpr(e)`、`LtExpr(e)`、`LteExpr(e)`、`GtExpr(e)`、`GteExpr(e)`、`BetweenExpr(lo, hi)` |
| 变参集合成员 | `In(vals...)`、`NotIn(vals...)`、`GlobalIn(vals...)`、`GlobalNotIn(vals...)`（绑定为单个类型化 `Array(T)` 参数） |
| 子查询成员 | `InSubquery(q)`、`NotInSubquery(q)`、`GlobalInSubquery(q)`、`GlobalNotInSubquery(q)` |
| 空值检查 | `IsNull()`、`IsNotNull()`（同时作为外连接空值屏障） |
| 别名与排序 | `As(alias)`（语境感知，零 `.Ref()`）、`Asc()`、`Desc()`、`ResultName()`、`AliasName()` |
| Go 1.27 泛型转型 | `Cast[U any](typ cktype.Type[U]) Expr[U]` · `TryCast[U any](typ cktype.Type[U]) Expr[cktype.Nullable[U]]`（`accurateCastOrNull`） |

使用 `expr.Lit(typ, val)` 构造内联常量，`expr.Param(typ, val)` 构造显式绑定参数，`expr.Call(name, retType, args...)` 调用任意标量函数，`expr.Tuple(items...)` 构造元组，`expr.Case[T]().When(cond, then).Else(fb).End()` 构造搜索型 `CASE` 表达式。

## 算术运算：`Number` vs 精确 `Decimal`

普通算术（`expr.Add`、`expr.Sub`、`expr.Mul`、`expr.Div`、`expr.SafeDiv`）仅限 `expr.Number`（Go 整数与浮点数——在编译期拒绝 `string`、`bool` 与 `cktype.Decimal`）。`expr.SafeDiv` 输出 `(a / nullIf(b, 0))`，返回 2 态 `Expr[cktype.Nullable[float64]]`。

精确 ClickHouse `Decimal` 算术使用专门的保精度函数：

| 函数 | 返回类型与行为 |
| --- | --- |
| `expr.AddDecimal(a, b, scale...)` | `Expr[cktype.Decimal]`（绝不转浮点数；支持可选输出小数位） |
| `expr.SubDecimal(a, b, scale...)` | `Expr[cktype.Decimal]` |
| `expr.MultiplyDecimal(a, b, scale)` | `Expr[cktype.Decimal]`（`multiplyDecimal(a, b, scale)`） |
| `expr.DivideDecimal(a, b, scale)` | `Expr[cktype.Decimal]`（`divideDecimal(a, b, scale)`） |
| `expr.DivideDecimalOpt(a, b, scale)` | 接收 `Decimal` 或 `Nullable[Decimal]`（`DecimalLike`），返回 `Expr[cktype.Nullable[cktype.Decimal]]` |
| `expr.SafeDivideDecimal(a, b, scale)` | 防范 ClickHouse 向量化除零异常（`Code 153`），分母为 0 或 `NULL` 时返回 SQL `NULL`（`Expr[cktype.Nullable[cktype.Decimal]]`） |

## 懒求值动态过滤、Keyset 分页与检索

`expr.Bool` 支持 `.And(others...)`、`.Or(others...)`、`.Not()` 和 `.As(alias)`，并提供包级 `expr.And`、`expr.Or`、`expr.Not`、`expr.True()`、`expr.False()` 与 `expr.Omitted()`。

| 过滤辅助函数 | 空输入 / false 行为 | 安全与容错契约 |
| --- | --- | --- |
| `expr.Opt(ptr, fn)` | `ptr == nil` 时返回 `Omitted()` | Fail-open 的可选 UI 过滤器；标记污染位以供 `ckadmin` 在 `DELETE`/`UPDATE` 时拦截。 |
| `expr.OptSlice(vals, fn)` | `len(vals) == 0` 时返回 `Omitted()` | 直接接收变参方法值（如 `expr.OptSlice(statuses, tbl.Status.In)`）。 |
| `expr.When(cond, func() expr.Bool)` | `!cond` 时返回 `Omitted()` | 懒求值闭包彻底杜绝急求值空指针解引用（`expr.When(p != nil, func() expr.Bool { ... })`）。 |
| `expr.RequiredSlice(vals, fn)` | `len(vals) == 0` 时返回 `expr.False()`（`0 = 1`） | 面向租户/RBAC 鉴权的 fail-closed 过滤器——绝不静默丢弃约束。 |

为保住 MergeTree 主键颗粒剪枝（元组比较可能破坏剪枝），使用 OR 展开的 Keyset 辅助函数：

- `expr.KeysetLt2(c1, v1, c2, v2)` 输出 `((c1 < v1) OR ((c1 = v1) AND (c2 < v2)))`。
- `expr.KeysetGt2(c1, v1, c2, v2)` 输出 `((c1 > v1) OR ((c1 = v1) AND (c2 > v2)))`。
- `expr.KeysetCursor(c1, c2, cursor, desc)` 接收 `*expr.Cursor2[A, B]`，`cursor == nil` 时返回 `Omitted()`。

字符串与 ClickHouse 26.x 全文检索谓词：`expr.Contains`（先转义 `\`、`%`、`_` 再加通配符）、`expr.Like`、`expr.ILike`、`expr.Regexp`、`expr.HasToken`、`expr.HasTokenCaseInsensitive`、`expr.HasAnyTokens`、`expr.HasAllTokens`、`expr.StartsWith`、`expr.EndsWith` 与 `expr.MultiSearchAnyCaseInsensitive`。

## 窗口表达式

`expr.Window[T]` 内嵌 `expr.Expr[T]`，提供 `.Over(spec)`、`.OverNamed(name)`、`.IgnoreNulls()` 与 `.RespectNulls()`。内置窗口函数包括 `expr.RowNumber()`、`expr.Rank()`、`expr.DenseRank()` 和 `expr.LagInFrame(ex, offset...)`；所有 `expr.Agg[T]` 同样支持 `.Over(spec)` 与 `.OverNamed(name)`。

使用 `expr.WindowDef().PartitionBy(...).OrderBy(...)` 构建窗口规格与帧边界：

- `RowsBetween(start, end)`、`RangeBetween(start, end)`、`GroupsBetween(start, end)`、`Ref(name)`
- 数值边界：`UnboundedPreceding()`、`Preceding(n)`、`CurrentRow()`、`Following(n)`、`UnboundedFollowing()`
- 时间间隔 `RANGE` 边界：`expr.PrecedingInterval(5, cktype.Minute)` 与 `expr.FollowingInterval(5, cktype.Minute)`

```go id="ch07-running-total" kind="program"
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type usageTable struct {
	schema.Table[usageTable, schema.CapPlain]
	Account    schema.Col[string]
	RecordedAt schema.Col[time.Time]
	Units      schema.Col[uint64]
}

var usage = schema.Define("usage_samples", func(t *usageTable, d *schema.Def[schema.CapPlain]) {
	t.Account = d.Col("account", schema.String())
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	t.Units = d.Col("units", schema.UInt64())
	d.Engine(schema.Memory())
})

func main() {
	w5m := expr.WindowDef().
		PartitionBy(usage.Account).
		OrderBy(usage.RecordedAt.Asc()).
		RangeBetween(expr.PrecedingInterval(5, cktype.Minute), expr.CurrentRow())

	rolling := expr.Sum(usage.Units).OverNamed("w5m").As("rolling_5m")
	plan, err := query.From(usage).
		Select(usage.Account, usage.RecordedAt, rolling).
		Window("w5m", w5m).
		OrderBy(usage.Account.Asc(), usage.RecordedAt.Asc()).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

## 组合式聚合与 Code 43 状态安全

`expr.Agg[T]` 内嵌 `expr.Expr[T]`，以组合器方法表达 ClickHouse 聚合变体，避免函数名指数爆炸：

- 构造器：`expr.Count()`、`expr.CountCol(ex)`、`expr.Sum(ex)`（统一支持 `Number` 与 `cktype.Decimal`）、`expr.SumArray(arr)`、`expr.Avg(ex)`、`expr.Min(ex)`、`expr.Max(ex)`、`expr.ArgMax(val, by)`、`expr.ArgMin(val, by)`、`expr.UniqExact(ex)`、`expr.UniqCombined(ex)`、`expr.QuantileTDigest(level, ex)`、`expr.QuantilesTDigest(levels, ex)`，以及 `expr.WindowFunnel(windowSec, ts, conds...).Modes(expr.FunnelStrictOrder, expr.FunnelStrictDeduplication, ...)`。
- `Agg[T]` 组合器：`.If(cond)`（如 `expr.Count().If(cond)` 生成 `countIf`）、`.Distinct()`、`.OrDefault()`、`.OrNull()`（返回 `Window[cktype.Nullable[T]]`）、`.Filter(cond)`（`FILTER (WHERE ...)`）、`.Over(spec)`、`.OverNamed(name)`。

### 聚合状态与合并（fail-fast 防护 Code 43）

- `.State()` 生成 `Expr[cktype.AggState[T]]`，完整保留前置聚合名（如 `sum`、`sumIf` 或 `quantileTDigest(0.99)`）。
- `.StateIf(cond)` 追加 `-StateIf`（`sumStateIf(x, cond)`），生成可用 `sumMerge` 合并的 `AggregateFunction(sum, T)`（与需要 `sumIfMerge` 的 `sumIfState` 清晰区分）。
- `expr.Merge(st)` 直接从 `st` 的 `AggregateFunction` 描述符自动派生 `<AggFunc>Merge`（包含 `quantileTDigestMerge(0.99)` 等参数化前缀）。显式 `expr.SumMerge`、`expr.SumIfMerge`、`expr.ArgMaxMerge` 与 `expr.QuantileTDigestMerge` 会在 `ToSQL()` 阶段 fail-fast 拦截签名错配，提前阻止 ClickHouse `Code 43`。

请求延迟示例使用 `expr.Merge` 合并计数、平均值与精确分位数状态。[请求延迟示例](../../../examples/request-latency/README.md)

<!-- docgen:example name="request-latency" -->

用量计量示例经由物化视图写入 `sumState` 和 `countState`，并用 `expr.SumMerge` 与 `expr.Merge` 读取汇总。[用量计量示例](../../../examples/usage-metering/README.md)

<!-- docgen:example name="usage-metering" -->

## 时间、集合、JSON、Dynamic 与向量函数

| 类别 | `expr` 函数 |
| --- | --- |
| 时间 | `Now(tz...)`、`Now64(prec, tz...)`、`ToDate(ts)`、`ToDateTime(ts, tz...)`、`ToDateTime64(ts, prec, tz...)`、`ToYYYYMM(ts)`、`ToStartOfInterval(ts, iv, opts...)`（`Origin`、`OriginTime`、`IntervalTZ`）、`Interval(n, unit)`、`AddInterval(ts, iv)`、`SubInterval(ts, iv)` |
| 字符串与空值 | `Lower`、`Upper`、`Nullable`（2 态抬升）、`IfNull`、`IfNullExpr`、`IfNullOpt`、`IfNullOptExpr`、`Coalesce`、`CoalesceOpt`、`NullIf`、`NullIfExpr` |
| 数组与 Lambda | `Has`、`ArrayConcat`、`ArraySort(fn, primary, parallel...)`、`ArrayFold(fn, init, arrs...)`、`LambdaParam`、`Lambda1`、`Lambda2` |
| Map、JSON 与 Dynamic | `MapAt`、`MapContains`、`JSONPath(doc, typ, segments...)`、`JSONSubobject(doc, segments...)`、`ExtractType(col, typ)` |
| 向量检索 | `CosineDistance(col, target)`、`CosineDistanceTransposed(col, target, bits)`（面向 `QBit`） |
| Decimal 转换 | `ToDecimal128(ex, scale)`、`ToDecimal256(ex, scale)` |
