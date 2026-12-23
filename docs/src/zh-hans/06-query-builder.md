# 查询构建器

Layer 3a（`query`）提供不可变、无状态的 ClickHouse `SELECT` 与 `INSERT` 查询构建器。每个构建方法都返回新的 `Query[C]` 值，因此同一基础查询可以安全派生出分页查询、计数查询或聚合查询而不影响共享过滤条件。`query` 不导入 `ckexec`、网络包、`database/sql`、`log/slog` 或 `unsafe`。

<!-- src:docs/src/en/06-query-builder.md:9bf8861a -->

## 数据源与投影

从表（`query.From(tbl)`）、CTE（`query.FromCTE(cte)`）或带别名子查询（`query.FromSubquery(sub)`）起手构建查询。

- `Select(cols ...expr.SelectItem)` 追加投影项（列、别名表达式、聚合、窗口函数）。
- `ReplaceSelect(cols ...expr.SelectItem)` 替换既有投影列表（常用于从过滤后的基础查询派生 `expr.Count()`）。
- `ClearPagination()` 一次性清除 `ORDER BY`、`LIMIT BY`、`LIMIT` 与 `OFFSET`。
- `Distinct()` 与 `DistinctOn(exprs...)` 输出 `SELECT DISTINCT` / `SELECT DISTINCT ON (...)`。

### 语境感知别名与投影元数据

在任意 `expr.Expr[T]`、`expr.Agg[T]`、`expr.Window[T]` 或 `expr.Bool` 上调用 `.As("alias")`。语境感知渲染会在 `GROUP BY`、`HAVING`、`QUALIFY`、`ORDER BY`、`LIMIT BY` 与 `INTERPOLATE` 中自动解析已声明的 `SELECT` 别名——彻底消除 `.Ref()`。

编译后的投影名、别名、规范 `TypeSQL`、可空性与 `SourceID` 保存在 `CompiledPlan.Projections []query.ProjectionMeta` 中。

## 能力门控修饰符（`Pipe`、`PipeWhen` 与 `Apply`）

`Query[C]` 携带表的 3 档能力标记（`CapPlain`、`CapMergeTree`、`CapFinalizable`）。使用 Go 1.27 具体类型泛型方法 `Query[C].Pipe[A any]` 按从左到右顺序施加能力检查修饰符：

```text
func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C]
```

| 修饰符 | 能力约束 | SQL 效果 |
| --- | --- | --- |
| `q.Pipe(query.Final)` | `schema.FinalizableCap` | 为 `FROM` 源添加 `FINAL`。在普通 `MergeTree` 与 `Memory` 上编译期报错。 |
| `q.Pipe(query.Prewhere, p1, p2)` | `schema.MergeTreeCap` | 输出 `PREWHERE p1 AND p2`。在 `CapPlain` 表上编译期报错。 |
| `q.Pipe(query.Sample, ratio, offset...)` | `schema.MergeTreeCap` | 输出 `SAMPLE ratio [OFFSET offset]`。 |
| `q.PipeWhen(cond, fn)` | 同 `C` | 仅当 `cond` 为 true 时懒求值调用 `fn(q)`，杜绝实参急求值空指针解引用。 |
| `q.Apply(mods ...query.Mod)` | 任意 `C`（非泛型） | 跨任意表引擎复用非泛型 `query.Mod`（`query.Where`、`query.OrderBy`、`query.Limit`、`query.Offset`、`query.Settings` 或接收 `query.Builder` 的自定义租户/分页函数）。 |

## 分组、过滤、排序与分页

| 方法 | SQL 子句与行为 |
| --- | --- |
| `Where(preds ...expr.Bool)` | 以 `AND` 累积谓词。被省略的可选过滤条件（`expr.Opt`、`expr.OptSlice`、`expr.When`）会被安全跳过。 |
| `GroupBy(cols ...expr.GroupItem)` / `GroupByAll()` | 分组；支持部分 `query.Rollup(...)`、`query.Cube(...)`、`query.GroupingSets(...)` 与 `expr.Grouping(...)`。 |
| `Having(preds ...expr.Bool)` | 聚合后过滤。 |
| `Window(name, spec)` | 声明命名 `WINDOW name AS (...)` 子句，供 `.OverNamed(name)` 引用。 |
| `Qualify(preds ...expr.Bool)` | 窗口求值后输出 ClickHouse `QUALIFY` 过滤。 |
| `WithTotals()` | 输出 `WITH TOTALS`（设置 `CompiledPlan.WithTotals = true` 并要求 `CapTotals`）。 |
| `OrderBy(orders ...expr.Order)` / `OrderByAll()` | 使用 `col.Asc()` / `col.Desc()`，支持 `.NullsFirst()`、`.NullsLast()`、`.Collate(c)` 与 `.WithFill(opts...)`。 |
| `Interpolate(items ...query.InterpolateItem)` | 输出 `INTERPOLATE (...)`，支持裸 LOCF `query.Carry(col)` 与 `query.InterpolateAs(col, ex)`。 |
| `Limit(n)`、`Offset(n)`、`LimitBy(n, cols...)`、`LimitByOffset(n, off, cols...)` | 标准分页与 ClickHouse 分组 `LIMIT BY`。 |
| `Settings(kvs ...query.SettingKV)` | 通过 `query.Setting(key, val)` 附加查询级设置。 |
| `Format(name)` | 编译独立 SQL 时显式附加 `FORMAT` 后缀。 |

追踪列表示例展示了 `expr.Opt`、`expr.Has`、稳定排序以及从同一不可变基础查询派生 `ckexec.Scalar[uint64]` 计数查询。[追踪列表示例](../../../examples/trace-list/README.md)

<!-- docgen:example name="trace-list" -->

网站分析示例在半开 UTC 时间窗内按路径统计 `expr.Count()` 与 `expr.UniqExact(...)`。[网站分析示例](../../../examples/website-analytics/README.md)

<!-- docgen:example name="website-analytics" -->

## 子查询、CTE 与集合运算

| 特性 | API |
| --- | --- |
| 命名表 CTE | `query.CTE(name, q)`、`query.MaterializedCTE(name, q)`、`query.NotMaterializedCTE(name, q)`。只要被 `FromCTE` 或任意 `JOIN` 引用即自动提升进 `WITH`。通过 Go 1.27 泛型方法 `cte.Col[T any](col)` 或 `cte.ColByName[T any](name, typ)` 派生类型化列句柄。 |
| 标量 CTE | `query.ScalarCTE[T](name, ex)` 返回内嵌 `expr.Expr[T]` 的 `ScalarRef[T]`，在任意表达式中引用时自动提升 `WITH ex AS name`。 |
| 递归 CTE | `query.RecursiveCTE[Self](name, defineCols, buildBody)` 内嵌 `query.RecursiveTable`，通过指针提升与 `(*RecursiveDef).Col[T any]` 自动绑定前向列（零 `self.Handle()`）。 |
| 显式 `WITH` | `q.With(defs ...query.CTEDef)` 在需要时显式声明 CTE。 |
| 别名子查询 | `sub := query.Subquery("alias", innerQ)`；用 `query.FromSubquery(sub)` 或 `JOIN` 读取，并用 Go 1.27 泛型 `sub.Col[T any](col)` 派生列。 |
| 集合运算 | `q.UnionAll(other)` 与 `q.UnionDistinct(other)` 组合分支，保留分支局部作用域并校验列数。 |

## 数组展开与外部表

- **`ArrayJoin` / `LeftArrayJoin`**：搭配 `item, elem := query.ArrayElem(tbl.Tags, "tag")` 使用。将 `item` 传入 `q.ArrayJoin(item)` 或 `q.LeftArrayJoin(item)`，在 `Select`、`Where` 或 `GroupBy` 中直接使用强类型 `elem`（`expr.Expr[T]`）。编译器保证 `ARRAY JOIN` 始终渲染在 `JOIN` 之前以符合 ClickHouse 语法顺序。
- **`ExternalTables`**：通过 `query.NewExternalTable(name, format, []query.ExternalTableColumn{query.ExternalCol(name, typ)}, data)` 与 `q.ExternalTables(ext)` 附加外部表。

```go id="ch06-cte-pipe" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type spansTable struct {
	schema.Table[spansTable, schema.CapFinalizable]
	Service    schema.Col[string]
	DurationMS schema.Col[uint64]
	Tags       schema.Col[[]string]
}

var spans = schema.Define("spans", func(t *spansTable, d *schema.Def[schema.CapFinalizable]) {
	t.Service = d.Col("service", schema.LowCardinality(schema.String()))
	t.DurationMS = d.Col("duration_ms", schema.UInt64())
	t.Tags = d.Col("tags", schema.Array(schema.String()))
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.Service)
})

func main() {
	tagItem, tag := query.ArrayElem(spans.Tags, "tag")
	slow := query.CTE("slow_spans",
		query.From(spans).
			Pipe(query.Final).
			Pipe(query.Prewhere, spans.DurationMS.Gte(100)).
			ArrayJoin(tagItem).
			Select(spans.Service, tag),
	)
	plan, err := query.FromCTE(slow).
		Select(slow.Col(spans.Service), slow.Col(tag), expr.Count().As("hits")).
		GroupBy(slow.Col(spans.Service), slow.Col(tag)).
		OrderBy(expr.Count().Desc()).
		Limit(20).
		ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```

## 编译为 `CompiledPlan`

`q.ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error)` 离线校验并编译查询，不耦合任何驱动：

- **`Statement`**：通过单语句校验的 ClickHouse SQL，默认使用 `{ckp_N:Type}` 占位符。
- **`OrderedParams []query.BoundParam`**：每个参数携带 `Name`、`Ordinal`、`TypeSQL`、原始 `Value`，以及预格式化的 `HTTPText`（TSV 转义）与 `NativeText`（FieldDump 引号转义）。
- **`ForcedSettings` / `UserSettings` / `EffectiveSettings()`**：由 `query.WithTarget(target)`（`query.DefaultTarget()`、`query.HTTPTarget()`、`query.StdSQLTarget(positional...)`）、`query.WithParamDialect(...)`、`query.WithParamPrefix(...)` 和 `query.WithSettingsMode(...)`（`SettingsWireOutOfBand`、`SettingsInlineForced`、`SettingsInlineAll`）控制。
- **`RequiredCaps`**：能力位掩码（`CapTotals`、`CapJSON`、`CapVariant`、`CapDynamic`、`CapQBit`、`CapStreaming`、`CapBatch`、`CapExternalTables`、`CapNativeParams`），Layer 4 驱动在发送前做 fail-fast 校验。

字面量搜索示例绑定包含 `%`、`_` 和 `\` 的子串，展示了独立的 SQL 占位符编译与转义参数传输。[字面量搜索示例](../../../examples/literal-search/README.md)

<!-- docgen:example name="literal-search" -->
