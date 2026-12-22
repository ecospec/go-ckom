# 用 cksql 编写原始 SQL

ClickHouse 语句或表达式用 SQL 写更清楚，或者需要带类型的构建器不支持的语法时，用 `cksql`。`ckom.Fragment` 将可信的 SQL 文本、经过验证的标识符和参数值分开存放，编译器可以把它们与带类型的表达式和 SELECT 计划组合起来。

<!-- src:docs/src/en/13-raw-sql-cksql.md:680886f6 -->

## 从常量模板开始

编写原始 SQL 时，默认用 `cksql.SQL(template, args...)`。模板必须是无类型的字符串常量。字符串变量、与变量拼接的结果或 `fmt.Sprintf` 的结果都无法通过编译，因此运行时的文本不会意外混入模板。每个 `?` 消耗一个实参，普通字符串实参会绑定为参数值。将得到的片段传给 `ExecFragment` 或 `RawQueryFragment`。

## 用 `Build` 和 `Format` 组合 SQL

需要在运行时拼装可信的 SQL 时，用下面的函数。`cksql.Build(parts...)` 直接拼接各部分，不插入空格。普通 `string` 会作为可信的 SQL 文本处理。用 `Param(ckom.String(), value)` 把字符串作为数据传给 `Build`。`cksql.Format(template, args...)` 的模板可以是任意可信的字符串。它与 `SQL` 一样，把 SQL 代码中的 `?` 当作插值占位符，把 `??` 当作一个字面问号。传给占位符的普通字符串会绑定为 ClickHouse 的 `String` 值。要在占位符处插入可信的 SQL 语法，用 `Raw`。

引号内、反引号内、heredoc 字符串和注释中的问号会原样保留。SQL 代码中的每个 `?` 消耗一个实参。实参过少、过多，或有语法单元未闭合时，编译或执行片段会返回验证错误。

`SQL` 和 `Format` 可以把片段、带类型的表达式、子查询和表引用作为结构化 SQL 插入。其他受支持的 Go 值会绑定为参数，参数类型由库推断。需要指定 ClickHouse 类型时，用带类型的 `Param`，例如 NULL 的类型不明确，或需要指定复合值的元素类型时。

```go id="ch13-bound-fragment" kind="package"
package rawsql

import (
	"context"

	"github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/cksql"
)

func countReadings(ctx context.Context, runner ckom.Runner, database, site string) (count uint64, err error) {
	query := cksql.SQL("SELECT count() AS n FROM ? WHERE ? = ?",
		cksql.QualifiedIdentifier(database, "readings"), cksql.Identifier("site"), site)
	rows, err := runner.RawQueryFragment(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, ckom.ErrNoRows
	}
	if err := rows.ScanRow(&count); err != nil {
		return 0, err
	}
	if rows.Next() {
		return 0, ckom.ErrMultipleRows
	}
	return count, rows.Err()
}
```

## 选择插值辅助函数

| `cksql` 辅助函数 | 用途 |
| --- | --- |
| `SQL(template, args...)` | 将实参绑定到常量模板。 |
| `Raw(sql)` | 原样嵌入可信的 SQL。外部传入的值用参数绑定。 |
| `Identifier(name)` | 验证单个标识符，并加上引用符。 |
| `QualifiedIdentifier(parts...)` | 逐段验证路径并添加引用符，例如 `database`、`table`。 |
| `Param(typ, value)` | 按 `ckom.DataType[T]` 指定的类型绑定值。 |
| `Decimal(value, precision, scale)` | 将 `cktype.Decimal` 绑定为指定的 `Decimal(P, S)` 类型。精度和小数位数都是 `uint8`。 |
| `Join(sep, items...)` | 用空白字符、逗号或括号组成的分隔符拼接片段。需要插入关键字时，用 `Raw`。 |
| `Expr(fragment, typ)` | 为用作 SELECT 投影或表达式的片段指定结果类型。 |
| `Bool(fragment)` | 将片段的结果指定为布尔值，用作 `Where` 等谓词。 |
| `ValidateSingleStatement(stmt)` | 检查语句边界，返回规范化的 SQL 或错误。 |

根包提供相同的基础操作，对应的函数是 `RawFragment`、`IdentifierFragment`、`QualifiedIdentifierFragment`、`TypedParamFragment` 和 `JoinFragments`。`ParamFragment` 推断 Go 值的类型。`ExprFragment` 嵌入结构化的 `AnyExpr`。`SubqueryFragment` 将 `AnyQuery` 作为带括号的 SELECT 嵌入。`RawExpr[T](fragment, typ...)` 为片段指定 Go 结果类型，并且最多接收一个 `DataType[T]` 作为 SQL 类型元数据。`RawExprWithTypeInfo[T](fragment, info)` 使用 `TypeInfo` 提供元数据，例如用 `ParseTypeInfo` 得到的元数据。声明类型有助于绑定和解码。如果 ClickHouse 需要转换类型，用显式的 SQL 类型转换。[表达式与函数](07-expressions-and-functions.md)

组合完成后再编译整个查询。片段、嵌套 SELECT 和 CTE 共用一个参数收集器，由它为自动参数分配 `{orm_paramN:Type}` 形式的占位符。收集到的值和类型可在 `CompiledQuery.Params`、`ParamTypes` 和 `HTTPParams` 中查看。把 `orm_param` 前缀留给编译器使用。绑定参数值或给标识符加引用符，可以让它们与可信的 SQL 文本分开。[错误与安全](18-errors-and-security.md)

## 检查语句边界

单语句词法分析器会扫描 SQL 代码，查找用作终止符的分号。它会跳过单引号、双引号、反引号、`--` 和 `#` 行注释、嵌套的 `/* ... */` 块注释，以及 `$tag$...$tag$` 或 `$$...$$` 形式的 heredoc 字符串中的分号。引号内可以用反斜杠转义，也可以用连续两个引用符表示一个字面引用符。heredoc 字符串的结束分隔符必须与起始分隔符完全一致。

分析器会移除末尾的分号，并去掉首尾的空白字符。SQL 代码中的第一个分号之后，只允许空白字符、注释和更多终止符。输入为空、只有注释或包含多条语句时，分析器会返回错误。引号、块注释或 heredoc 字符串未闭合时也会报错。SQL 语法和权限由 ClickHouse 检查。

## 指定格式和参数后执行 SQL

`Client` 和 `Session` 都提供 `ExecFragment` 来执行命令，也提供 `RawQueryFragment` 来查询结果行。接收字符串的方法有 `Exec`、`ExecRaw`、`QueryRaw` 和 `QueryColumnMetadata`，它们会把字符串作为可信的 SQL 发送，绝不要用请求数据拼出这个字符串。把 SQL 字符串传给 `ExecRaw` 可以拿到 `ExecResult`，使用 HTTP 时还可从中读取原始响应体。`QueryRaw` 接收字符串，并返回 `*RawRows`，用于结构化解码。`Command`、`CommandFragment` 和 `RawQuery` 分别是 `Exec`、`ExecFragment` 和 `QueryRaw` 的别名，已弃用。

| API | 格式规则 |
| --- | --- |
| 通过 HTTP 调用 `QueryRaw` 或 `RawQueryFragment` | 支持 `JSON`、`JSONEachRow` 和 `Native`，用 `WithExecFormat` 指定格式。客户端的初始默认格式是 `JSON`。另外两种格式分别以流式传输记录和数据块。 |
| 通过 Native TCP 查询 | 使用 `Native`。显式指定不兼容的格式会导致验证失败。 |
| 通过 HTTP 调用 `ExecRaw` | 以字节形式返回 `ExecResult.Body`。需要按原始字节读取查询结果时，可以指定 ClickHouse 输出格式，例如用 `CSV` 格式时传入 `WithExecFormat("CSV")`。 |

用 `WithExecParams(map[string]any{...})` 为手写的占位符传入参数。例如，给 `{site:String}` 传值时，键用不带前缀的 `site`。客户端会推断参数类型并编码。要按指定类型编码，用 `WithTypedExecParam(name, typeInfo, value)`，并让类型与占位符的声明一致。把 `time.Time` 绑定到手写的 `DateTime` 或 `DateTime64` 占位符时，用 UTC 类型保留原本表示的时间点。[扫描与流式读取](10-scanning-and-streaming.md)

```go id="ch13-export-csv" kind="package"
package exports

import (
	"context"

	"github.com/ecospec/go-ckom"
)

func exportSite(ctx context.Context, httpClient *ckom.Client, site string, minID uint64) ([]byte, error) {
	result, err := httpClient.ExecRaw(ctx,
		"SELECT id, site FROM readings WHERE site = {site:String} AND id >= {min_id:UInt64} ORDER BY id",
		ckom.WithExecFormat("CSV"),
		ckom.WithExecParams(map[string]any{"site": site}),
		ckom.WithTypedExecParam("min_id", ckom.UInt64().TypeInfo(), minID),
	)
	if err != nil {
		return nil, err
	}
	return result.Body, nil
}
```
