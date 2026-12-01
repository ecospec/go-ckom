# 连接与 NULL 处理

用带类型的谓词连接表、子查询和 CTE。使用外连接时，可能没有匹配行的一侧如果要返回标量，就选能接收 NULL 的 Go 类型。要区分没有匹配行和匹配行的值为 NULL 或空值，加一个匹配标记。

<!-- src:docs/src/en/08-joins-and-nullability.md:2cc33d14 -->

## 选择连接方式

| 方法 | 返回作用域的变体 | 返回的行 |
| --- | --- | --- |
| `InnerJoin(rel, on, opts...)` | `InnerJoinScoped` | 两侧相匹配的行。 |
| `LeftJoin(rel, on, opts...)` | `LeftJoinScoped` | 左侧所有行，右侧有匹配时带上匹配行。 |
| `RightJoin(rel, on, opts...)` | `RightJoinScoped` | 右侧所有行，左侧有匹配时带上匹配行。 |
| `FullJoin(rel, on, opts...)` | `FullJoinScoped` | 两侧所有行，包括没有匹配的行。 |
| `CrossJoin(rel, opts...)` | `CrossJoinScoped` | 两侧的笛卡尔积。无需 `ON` 参数。 |
| `AsofJoin(rel, on, opts...)` | `AsofJoinScoped` | 右侧有最近匹配项的左侧行，带上该匹配行。 |
| `AsofLeftJoin(rel, on, opts...)` | `AsofLeftJoinScoped` | 左侧所有行，右侧有最近匹配项时带上该匹配行。 |

每个方法都有对应的包级辅助函数，第一个参数是查询。每种 `Scoped` 变体都接收与对应连接方法相同的参数，并返回 `(Query[E], JoinScope)`。返回的作用域指向刚连接进来的关系。用 `Scope(rel)` 引用已有关系，例如右连接中 `FROM` 一侧的关系。

| `JoinOption` | 效果 |
| --- | --- |
| `All()` | 保留所有匹配。左侧一行如果匹配右侧 3 行，就会产生 3 行结果。 |
| `Any()` | 使用 ClickHouse 的 `ANY` 严格度，避免多个匹配让结果行数成倍增加。如果必须按排序规则选行，用 ASOF 或提前选出具体的行。 |
| `Global()` | 生成 `GLOBAL JOIN`，让 ClickHouse 在发起查询的服务器上构建要连接的输入，再发给参与查询的服务器。 |
| `WithMatchMarker(name)` | 在要连接的输入外包一层查询，将 `toUInt8(1)` 投影为 `name`。名称必须是合法的标识符，并且不能与输入列重名。 |

普通连接如果省略严格度，由 ClickHouse 决定。严格度选项相互冲突、全连接使用 `ANY`，或交叉连接和 ASOF 连接显式指定 `ALL` 或 `ANY`，编译器都会拒绝。[ClickHouse JOIN 参考](https://clickhouse.com/docs/reference/statements/select/join)

## 保留缺失值

左连接、右连接、全连接和 ASOF 左连接都会强制使用 `join_use_nulls = 1`。即使只选择保留所有行的那一侧，这条规则也适用。查询用在子查询、CTE 或表达式中的子查询里时，仍会带上这个要求。如果查询、编译器或运行时的设置写了冲突的 `join_use_nulls = 0`，执行前的验证就会失败。嵌套查询中的冲突也会导致验证失败。如果要让 ClickHouse 用类型默认值填充未匹配的列，改用 [原始 SQL](13-raw-sql-cksql.md)，并在其中设置 `join_use_nulls = 0`。

左连接或 ASOF 左连接要把右侧的标量投影转为可接收 NULL 的类型。右连接要转换前面的左侧输入投影，全连接要转换两侧。编译器会检查直接选择的列，包括带别名的列。选择计算表达式时，结果类型要反映函数如何处理 NULL 输入。

| 辅助函数 | 用途 |
| --- | --- |
| `JoinedNullable(scope, x)` | 将 `Expr[T]` 转为 `NullableExpr[T]`，读取时得到 `cktype.Option[T]`。表达式必须引用作用域对应的来源。 |
| `JoinedNullablePass(scope, x)` | 保留已有的 `NullableExpr[T]`，并检查它的来源。 |
| `JoinedPtr(scope, x)` | 将标量转为 `Expr[*T]`。SQL NULL 会扫描为 nil 指针。 |
| `LiftNullable(x)` | 在连接作用域之外将标量转为可为 NULL 的类型，例如让表达式各分支使用兼容的 Go 类型。 |
| `PassNullable(x)` | 原样保留已有的 `NullableExpr[T]`。 |
| `NullLiteral[T]()` | 将 SQL `NULL` 表示为 `NullableExpr[T]`，SQL 类型元数据为 `Nullable(Nothing)`。 |

Go 区分 `Expr[T]` 和 `Expr[cktype.Option[T]]`。如果表达式已经允许为 NULL，用直接传递表达式的辅助函数就能只保留一层 `Option[T]`，避免再次转换产生 `Option[Option[T]]`。`JoinedNullable` 检查关系标识，`LiftNullable` 只需要表达式本身。两者都为绑定指定可为 NULL 的结果类型，并保留底层 SQL 表达式。

在带 `WithMatchMarker` 的连接所返回的作用域上，`MatchMarker()` 返回 `NullableExpr[uint8]`。有匹配行时值为 `1`，带标记的一侧没有匹配行时值为 NULL。`IsMatched()` 用 `IS NOT NULL` 检查标记，可作为谓词，也可以选为布尔结果。用连接返回的作用域访问标记。`Scope(rel)` 只携带关系标识。

```go id="ch08-left-join-scope" kind="package"
package joins

import "github.com/MunMunMiao/go-ckom"

func missionQuery() (ckom.CompiledQuery, error) {
	probes := ckom.NewTableBuilder("probes", ckom.NewMemory())
	probeID := ckom.AddColumn(probes, ckom.Column("id", ckom.UInt64()))
	missions := ckom.NewTableBuilder("missions", ckom.NewMemory())
	missionProbeID := ckom.AddColumn(missions, ckom.Column("probe_id", ckom.UInt64()))
	missionName := ckom.AddColumn(missions, ckom.Column("name", ckom.Nullable(ckom.String())))

	q, mission := ckom.From(probes.Build()).LeftJoinScoped(missions.Build(),
		ckom.EqExpr(probeID, missionProbeID), ckom.WithMatchMarker("mission_present"))
	return q.Select3(probeID, ckom.JoinedNullablePass(mission, missionName),
		ckom.As(mission.IsMatched(), "matched")).ToSQL()
}
```

用 `matched` 区分缺少任务行和任务行的名称为 NULL。空字符串仍是一个有值的 `cktype.Option[string]`。[扫描与流式读取](10-scanning-and-streaming.md)

<!-- docgen:example name="left-join" -->

## 区分同一关系的各次引用

用 `Alias(table, name)` 或 `table.As(name)` 创建拥有独立来源标识的 `AliasedTable[E]`。自连接时给每次引用指定不同的别名，再用 `ColFrom(alias, column)` 把原列绑定到那次引用。在 `ON` 子句、投影和接收作用域的 NULL 辅助函数中，使用重新绑定后的列。

对于子查询或 CTE，用 `DerivedCol(rel, expr)` 查找原表达式在投影中的别名或列键。已经知道输出名、又需要提供兜底类型元数据时，用 `DerivedColByName(rel, name, typ)`。如果构建器知道内层投影列表，就会检查名称，并使用已有的投影元数据。编译后的查询中，`Metadata.Joins` 是 `JoinInfo` 切片，每项包含 `SourceID`、`SourceAlias` 和 `MatchMarker` 字段。[查询构建器](06-query-builder.md)

## 用 ASOF 匹配最近的行

要给成交匹配成交时或之前的最新报价，在 `And(...)` 中先放交易品种相等的条件，最后放 `GteExpr(tradeTime, quoteTime)`。生成的谓词是 `trades.symbol = quotes.symbol AND trades.trade_time >= quotes.quote_time`。只接受严格早于成交时间的报价时，用 `GtExpr`。`LteExpr` 选择成交时或之后的最早报价，`LtExpr` 选择严格晚于成交时间的最早报价。左右两侧的列之间必须恰好有一个用于匹配最近行的不等式。ClickHouse 会检查谓词、键类型和连接算法是否受支持。构建器生成 `ON` 形式。[ClickHouse ASOF 语法](https://clickhouse.com/docs/reference/statements/select/join#asof-join-usage)

`AsofLeftJoin` 保留找不到合格报价的成交。外连接使用 `join_use_nulls = 1` 时，未匹配行中可转为可为 NULL 类型的标量（如 Decimal 价格）会返回 NULL。未匹配的 `Array(T)` 返回 `[]`，因为 ClickHouse 不允许用 `Nullable` 包裹数组。需要区分没有匹配行和匹配行带空数组时，直接投影数组，同时选择 `IsMatched()`。

<!-- docgen:example name="asof-price" -->
