# 连接与可空性

使用强类型谓词连接表、自连接别名、子查询与 CTE。外连接（`LeftJoin`、`RightJoin`、`FullJoin`、`AsofLeftJoin`）默认强制 `join_use_nulls = 1` 并对整棵投影 AST 执行空值审计，避免未匹配的可空列被静默解码进非空 Go 类型。

<!-- src:docs/src/en/08-joins-and-nullability.md:dcae8c64 -->

## 选择连接类型

| `Query[C]` 方法 | 语义 |
| --- | --- |
| `InnerJoin(rel, on, opts...)` | 两侧匹配的行。 |
| `LeftJoin(rel, on, opts...)` | 保留全部左表行与可选右表匹配。 |
| `RightJoin(rel, on, opts...)` | 保留全部右表行与可选左表匹配。 |
| `FullJoin(rel, on, opts...)` | 保留两侧全部行。 |
| `CrossJoin(rel, opts...)` | 笛卡尔积（无 `ON` 谓词）。 |
| `AsofJoin(rel, on, opts...)` | 内最近邻连接（等值键 + 一个不等式）。 |
| `AsofLeftJoin(rel, on, opts...)` | 外最近邻连接，保留未匹配的左表行。 |
| `LeftSemiJoin(rel, on, opts...)` / `LeftAntiJoin(rel, on, opts...)` | 半连接与反连接（从构造上杜绝非法的 `INNER SEMI`/`ANTI`）。 |
| `PasteJoin(rel)` | ClickHouse 按位置对齐的 `PASTE JOIN`。 |

使用 `query.JoinOption` 定制连接：`query.All()`、`query.Any()`、`query.Semi()`、`query.Anti()`、`query.Global()`、`query.Local()` 以及 `query.Using(cols...)`。通过 `schema.Final(tbl)` 与 `schema.Sample(tbl, ratio)` 可直接为被连接表附加表级 `FINAL` 或 `SAMPLE`。同时使用 `ArrayJoin`/`LeftArrayJoin` 与 `JOIN` 时，编译器始终按 ClickHouse 合法顺序将 `ARRAY JOIN` 渲染在 `JOIN` 之前。

## 外连接空值审计与一次调用屏障

执行 `LeftJoin`、`RightJoin`、`FullJoin` 或 `AsofLeftJoin` 时，编译器默认强制 `join_use_nulls = 1`（记录在 `CompiledPlan.ForcedSettings` 中，面向 `database/sql` 时通过 `SettingsInlineForced` 自动内联）。随后全树遍历投影 AST，若可空侧列未经空值处理直接投影，`ToSQL()` 会立即报错：

| 处理方式 | API | Go 结果类型 |
| --- | --- | --- |
| 保留 SQL NULL（2 态） | `expr.Nullable(rightTbl.Col)` | `cktype.Nullable[T]`（`Valid bool`、`Val T`） |
| 一次调用非空回退屏障 | `expr.IfNull(rightTbl.Col, fallback)` 或 `expr.IfNullExpr(col, fbExpr)` | 具体类型 `T`（消除多层空值抬升样板） |
| 多分支回退屏障 | `expr.Coalesce(first, more...)` | 具体类型 `T` |
| 行匹配标记谓词 | `rightTbl.KeyCol.IsNotNull()` / `.IsNull()` | `bool`（识别为空值屏障） |
| 显式切回 ClickHouse 默认值模式 | `q.JoinUseDefaults()` | 显式设置 `join_use_nulls = 0`，未匹配行返回 ClickHouse 类型零值且无需空值屏障 |

```go id="ch08-left-join-barrier" kind="package"
package joins

import (
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ID schema.Col[uint64]
}

type missionsTable struct {
	schema.Table[missionsTable, schema.CapPlain]
	ProbeID schema.Col[uint64]
	Name    schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	d.Engine(schema.Memory())
})

var missions = schema.Define("missions", func(t *missionsTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.UInt64())
	t.Name = d.Col("name", schema.String())
	d.Engine(schema.Memory())
})

func MissionQuery() (query.CompiledPlan, error) {
	return query.From(probes).
		LeftJoin(missions, probes.ID.EqExpr(missions.ProbeID)).
		Select(
			probes.ID,
			expr.Nullable(missions.Name).As("mission_name"),
			expr.Upper(expr.IfNull(missions.Name, "UNASSIGNED")).As("mission_label"),
			missions.ProbeID.IsNotNull().As("matched"),
		).
		ToSQL()
}
```

利用 `matched`（`missions.ProbeID.IsNotNull()`）可清晰区分缺失的 mission 行与名字为空字符串的已匹配行。[扫描与流式读取](10-scanning-and-streaming.md)

<!-- docgen:example name="left-join" -->

## 零反射自连接与别名

在任意 `schema.Table[Self, C]` 结构体上调用 `t.As("alias")`，即可零反射获得全新别名句柄，所有列字段自动重绑至 `"alias"` 并分配独立 `SourceID`：

```text
parent, child := Spans.As("parent"), Spans.As("child")
query.From(parent).
    LeftJoin(child, child.ParentID.EqExpr(parent.SpanID)).
    Select(parent.SpanID.As("parent_id"), expr.Nullable(child.SpanID).As("child_id"))
```

对于 CTE 与子查询，使用 Go 1.27 泛型方法 `cte.Col[T any](col)`、`cte.ColByName[T any](name, typ)` 或 `sub.Col[T any](col)` 派生绑定列句柄。[查询构建器](06-query-builder.md)

## 用 `ASOF` 匹配最近记录

在 `.And(...)` 中先写等值键、最后放单个最近邻不等式（例如 `Trades.Symbol.EqExpr(Quotes.Symbol).And(Trades.TradeTs.GteExpr(Quotes.QuoteTs))`）。`AsofLeftJoin` 在 `join_use_nulls = 1` 下保留未匹配成交，`expr.Nullable(Quotes.Price)` 返回 `cktype.Nullable[cktype.Decimal]`。

<!-- docgen:example name="asof-price" -->
