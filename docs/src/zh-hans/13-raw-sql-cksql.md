# 用 `cksql` 编写原始 SQL

Layer 3b（`cksql`）是编译期安全的 ClickHouse 原始 SQL 逃生舱，用于表达超出 `query` 或 `expr` 范围的语法。每条模板都必须是编译期 Go 字符串常量（`cksql.SQL`）或编译器密封 `embed.FS` 中的静态文件（`cksql.Embed`）。`cksql` 通过类型化 AST 接口渲染、**零 `reflect`**，完整保留 `schema.Final(tbl)` 与 `schema.Sample(tbl, ...)`，并直接编译输出 `query.CompiledPlan`。

<!-- src:docs/src/en/13-raw-sql-cksql.md:1283eea7 -->

## 编译期常量模板（`cksql.SQL`）

`cksql.SQL(tmpl constantSQL, args ...any) cksql.Fragment` 接收未导出常量字符串类型（`constantSQL`）。传入运行期 `var s string` 或 `fmt.Sprintf(...)` 将在编译期直接失败。

- SQL 代码中的每个 `?` 消耗一个参数；字面量问号请写 `??`。
- 单引号/双引号、反引号标识符、注释与 `$tag$...$tag$` heredoc 内的问号原样保留。
- 表源（`schema.Table`、`schema.Final(tbl)`、`schema.Sample(tbl, ratio)`）、子查询、CTE 与 `expr.AnyExpr` 均通过 AST 接口直接渲染。
- 普通 Go 值绑定为 `{ckp_N:Type}` 参数，并生成预格式化的 `HTTPText` 与 `NativeText`。

## 编译器密封的 `.sql` 文件（`cksql.Embed`）

大段或需单独审阅的 SQL 模板可保存在 `.sql` 文件中并用 `//go:embed` 加载：

```text
func Embed(fsys embed.FS, path constantPath, args ...any) Fragment
```

由于 `Embed` 强制要求具体类型 `embed.FS` 与编译期常量 `path`，任意 `fs.FS` 实现（如 `os.DirFS`、`fstest.MapFS`）或运行期路径都会在编译期被拦截。安全审计团队只需在全仓搜索 `github.com/ecospec/go-ckom/cksql` 即可盘点全部原始 SQL 入口。

## 插值、类型提升与关键字辅助

| `cksql` 辅助函数 | 用途 |
| --- | --- |
| `cksql.SQL(tmpl, args...)` | 从编译期常量模板构造经校验的 `Fragment`。 |
| `cksql.Embed(embedFS, path, args...)` | 从静态 `//go:embed` 文件路径构造经校验的 `Fragment`。 |
| `cksql.Join(parts, sep)` | 使用编译期常量分隔符（如 `", "`、`" AND "`）拼接 `[]Fragment`。 |
| `cksql.Ident(name)` | 校验并以反引号安全转义内联 SQL 标识符。 |
| `cksql.IdentParam(name)` | 将 `name` 绑定为 ClickHouse `{ckp_N:Identifier}` 参数（HTTP 不加引号；Native TCP 使用 FieldDump 引号转义）。 |
| `cksql.Param[T](typ, val)` | 配合显式 `cktype.Type[T]` 描述符（来自 `schema`）绑定 `val`。 |
| `cksql.RawParam(typ, val)` | 配合显式 `cktype.AnyType` 描述符绑定无类型 `val`。 |
| `cksql.Keyword(kw)` / `IsKeyword(s)` / `AllKeywords()` | 依据 `system.keywords` 词典校验并嵌入规范 ClickHouse 关键字。 |
| `cksql.Expr[T](frag, typ)` | 将 `Fragment` 提升为类型化 `expr.Expr[T]`，供 `query.Select`、`Where`、`GroupBy` 等使用。 |
| `cksql.Bool(frag)` | 将 `Fragment` 提升为类型化 `expr.Bool` 谓词。 |
| `cksql.WindowExpr[T](frag, typ)` | 将 `Fragment` 提升为类型化 `expr.Window[T]`。 |

## 单语句边界校验与执行

`frag.ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error)` 会扫描引号、反引号、注释与配对 heredoc，验证渲染结果为唯一一条非空 SQL 语句（拒绝多语句或未闭合词法单元），并在统一 `{ckp_N:Type}` 命名空间下收集所有绑定参数。

将得到的 `query.CompiledPlan` 直接传给 Layer 4 任意执行入口：

- `ckexec.ScalarPlan[T](ctx, drv, plan, opts...)`
- `ckexec.ScanPlanStructs[R](ctx, drv, plan, opts...)`
- `ckexec.QueryPlanMapped(ctx, drv, plan, rowPlan, opts...)` / `ReadPlanInto` / `StreamPlanMapped`
- `ckexec.ReadPlanBlocks(ctx, drv, plan, fn, opts...)` / `QueryPlanDynamic`
- `ckexec.Run(ctx, drv, plan, opts...)`

```go id="ch13-cksql-embed" kind="package"
package rawsql

import (
	"context"
	"embed"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapFinalizable]
	ProbeID schema.Col[string]
	Status  schema.Col[int16]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Status = d.Col("status", schema.Int16())
	d.Engine(schema.ReplacingMergeTree())
	d.OrderBy(t.ProbeID)
})

func CountActive(ctx context.Context, drv ckexec.Executor, status int16) (uint64, error) {
	plan, err := cksql.SQL(
		"SELECT count() FROM ? WHERE ? = ?",
		schema.Final(probes), cksql.Ident("status"), cksql.Param(schema.Int16(), status),
	).ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return 0, err
	}
	return ckexec.ScalarPlan[uint64](ctx, drv, plan)
}

// CompileFromEmbed loads a static //go:embed file and preserves schema.Final(probes).
func CompileFromEmbed(sqlFS embed.FS, colName string, status int16) (query.CompiledPlan, error) {
	return cksql.Embed(
		sqlFS, "queries/active_probes.sql",
		cksql.IdentParam(colName), schema.Final(probes), cksql.Param(schema.Int16(), status),
	).ToSQL()
}
```
