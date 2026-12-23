# 快速上手

用 Go 结构体定义一张 ClickHouse 临时表，在同一个固定会话中写入两条十进制测量记录并查询精确 `Decimal` 合计值。程序会在访问 ClickHouse 前打印参数化 SQL，并在会话退出时自动按逆序清理临时表。

<!-- src:docs/src/en/02-quickstart.md:11199b9a -->

## 运行示例

将程序保存为[安装](01-installation.md)一节所建模块中的 `main.go` 并执行 `go run .`。默认地址为 `http://127.0.0.1:8123`，可设置 `CKOM_DSN` 切换 ClickHouse HTTP(S) 端点或凭据。所用账号需具备创建和删除临时表的权限。

1. 声明内嵌 `schema.Table[measurementsTable, schema.CapPlain]` 的结构体并通过 `schema.DefineTemporary` 完成绑定。列类型描述符（`schema.String()`、`schema.Decimal(20, 5)`、`schema.DateTime64(3, "UTC")`）统一收归 `schema`；`DateTime64` 直接绑定 Go `time.Time`。
2. 用 `ckhttp.OpenDSN` 打开内置 HTTP(S) 客户端（结构化配置可用 `ckhttp.Open(ckhttp.Config{...})`，Native TCP 可用 `native.OpenDSN`）。[客户端与传输](03-clients-and-transports.md)
3. 使用 `query.From(measurements)` 和 `expr.Sum(measurements.Signal).As("total")` 构建不可变查询。语境感知别名渲染会自动在 `ORDER BY` 中输出 `` `total` ``，无需 `.Ref()` 样板。调用 `ToSQL()` 可离线检查 `plan.Statement`。
4. 在 `ckexec.RunInSession` 内执行临时表流程：用 `session.CreateTemporaryTable` 建表，用 `ckexec.Run` 执行 `query.InsertInto(...).Row(...).ToSQL(...)`，再用 `ckexec.ScanStructs` 解码结果。

```go id="ch02-temporary-decimal-sum" kind="program"
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type measurementsTable struct {
	schema.Table[measurementsTable, schema.CapPlain]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
}

var measurements = schema.DefineTemporary("quickstart_measurements", func(t *measurementsTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
	d.Engine(schema.Memory())
})

type probeTotal struct {
	ProbeID string         `db:"probe_id"`
	Total   cktype.Decimal `db:"total"`
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	client, err := ckhttp.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	total := expr.Sum(measurements.Signal).As("total")
	q := query.From(measurements).
		Select(measurements.ProbeID, total).
		Where(measurements.RecordedAt.Gte(start)).
		GroupBy(measurements.ProbeID).
		OrderBy(total.Desc(), measurements.ProbeID.Asc())

	plan, err := q.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(plan.Statement)

	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, session *ckexec.Session) ([]probeTotal, error) {
		if err := session.CreateTemporaryTable(ctx, measurements); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(measurements).
			Row(measurements.ProbeID.Set("alpha"), measurements.Signal.Set(cktype.MustParseDecimal("1.10001")), measurements.RecordedAt.Set(start)).
			Row(measurements.ProbeID.Set("alpha"), measurements.Signal.Set(cktype.MustParseDecimal("2.20002")), measurements.RecordedAt.Set(start)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, insPlan); err != nil {
			return nil, err
		}
		res, err := ckexec.ScanStructs[probeTotal](ctx, session, q)
		return res.Rows, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) {
		cleanupErr = errors.Join(errs...)
	}))
	if err := errors.Join(err, cleanupErr); err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.ProbeID, row.Total.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

打印出携带 `{ckp_1:DateTime64(3, 'UTC')}` 占位符的参数化语句后，程序会输出：

```text
alpha 3.30003
```

仓库示例还会额外投影 `toTypeName(total)`，下面捕获记录了建表、插入、查询和清理四条语句。[Decimal 合计示例](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

## 核心心智模型

- **构建层与执行层严格分离**：`schema`、`expr` 和 `query` 不持有任何客户端、连接池或上下文。离线编译为 `query.CompiledPlan`，执行时再传入 `ctx` 与任意 Layer 4 `ckexec.Executor`（`*native.Client`、`*ckhttp.Client`、`*ckexec.Session`、`*ckexec.Tx`、`*stdsql.Wrapper` 或 `contrib/` 驱动）。
- **零代码生成的编译期安全**：表结构体内嵌 `schema.Table[Self, C]`，能力标记 `C`（`CapPlain`、`CapMergeTree`、`CapFinalizable`）在编译期门控 `Pipe(query.Final)`、`Pipe(query.Prewhere, ...)` 与 `Pipe(query.Sample, ...)`；列角色（`Col`、`ComputedCol`、`EphemeralCol`）在编译期阻止写入计算列或读取临时写入列。
- **原始 SQL 仍受静态约束**：超出构建器范围的 ClickHouse 语法使用 `cksql.SQL`（编译期字符串常量）或 `cksql.Embed(embed.FS, ...)`（编译器密封嵌入文件）。[用 `cksql` 编写原始 SQL](13-raw-sql-cksql.md)
- **会话与事务边界显式可控**：`ckexec.RunInSession` 固定传输亲和性并按 LIFO 逆序清理临时表；ClickHouse 显式事务（`s.RunInTx` / `s.BeginTx`）严格挂在 `*ckexec.Session` 之下，忠实遵循 ClickHouse 实验性事务约束而非伪装通用 OLTP ACID。[会话、临时表与事务](11-sessions-and-temp-tables.md)
- **外连接可空性显式审计**：`LeftJoin`、`RightJoin`、`FullJoin` 和 `AsofLeftJoin` 默认强制 `join_use_nulls = 1` 并全树审计未处理的可空投影。使用 `expr.Nullable(col)`（2 态 `cktype.Nullable[T]`）或一次调用屏障 `expr.IfNull(col, fallback)` 处理，也可调用 `.JoinUseDefaults()` 显式切回 ClickHouse 默认值模式。[连接与可空性](08-joins-and-nullability.md)
- **默认保留精确精度**：`cktype.Decimal`、`Int128/256`、`UInt128/256`、`Date`/`Date32`、`Ticks64` 与 `UUID` 避免浮点精度丢失。[类型与值](05-types-and-values.md)
