# `ckexec/stdsql` 与外部驱动

由于 Layer 3（`query`、`cksql`、`ckadmin`）纯编译产出驱动无关的 `query.CompiledPlan` 和 `query.InsertSpec`，且 Layer 4（`ckexec`）暴露开放的 `Executor`/`BatchExecutor` 接口，go-ckom 可以无缝对接 Go 标准库 `database/sql`、`clickhouse-go/v2` 与 `ch-go`——同时确保核心 SQL 构建层零外部驱动与零 `database/sql` 依赖。

<!-- src:docs/src/en/17-stdsql-and-external-drivers.md:059f1426 -->

## `ckexec/stdsql`（全仓唯一 `database/sql` 导入点）

`github.com/ecospec/go-ckom/ckexec/stdsql` 是整个仓库**唯一**允许导入 `database/sql` 和 `database/sql/driver` 的包（由 `TestStrictUnidirectionalDAG` 与 `.golangci.yml` 强制门禁）。它支持三种互补用法：

| 用法 | `ckexec/stdsql` API | 说明 |
| --- | --- | --- |
| 1. 零包装下沉编译 | `stdsql.Target(positional...)` + `stdsql.Compile(plan, positional...)` | 将任意 Layer 3 `query.CompiledPlan` 下沉为 `stdsql.Call{SQL, Args}`：自动启用 `SettingsInlineForced`（内联 `SETTINGS join_use_nulls = 1` 等）、使用 `ckp_` 参数前缀，并将 `cktype` 值急切校验包装为 `driver.Valuer`，直接传入 `*sql.DB.QueryContext` / `ExecContext`。 |
| 2. 包装既有 `*sql.DB` / `*sql.Conn` / `*sql.Tx` | `stdsql.Wrap(db, opts...)`（`WithBlockSize`、`WithCapabilities`、`WithPositional`） | 将任意 `stdsql.DBTX` 适配为 Layer 4 `ckexec.Executor`（支持 `BeginTx` 时亦实现 `ckexec.BatchExecutor`），并通过 `rows.NextResultSet()` 保留 ClickHouse `WITH TOTALS`。 |
| 3. 在 `ckexec.Executor` 之上暴露 `*sql.DB` | `stdsql.OpenDB(drv, opts...)` · `stdsql.NewConnector(drv, opts...)` | 将 `*native.Client`、`*ckhttp.Client` 或任意 `ckexec.Executor` 适配为标准 `*sql.DB` / `driver.Connector`，并实现 `RowsNextResultSet`（`WITH TOTALS`）。 |

### `OpenDB` / `NewConnector` 选项与事务模式

| `stdsql.DriverOption` | 作用 |
| --- | --- |
| `WithCloseExecutor(bool)` | 控制 `Connector.Close` 是否同步关闭底层 `ckexec.Executor`（默认 `false`，即借用）。 |
| `WithExecOptions(opts...)` | 为查询和命令设置默认 `ckexec.ExecOption`。 |
| `WithUInt64OverflowError(bool)` | 当 `UInt64 > math.MaxInt64` 时返回转换错误，而非转为十进制字符串。 |
| `WithSessionTransactions()` | 显式 opt-in，使 `db.BeginTx` 启用固定 `SessionHandle` 上的 ClickHouse 显式会话事务（`BEGIN TRANSACTION` / `COMMIT` / `ROLLBACK`），替代默认的 ClickHouse Native 批量插入事务契约（`Begin -> Prepare INSERT -> Exec -> Commit`）。 |

```go id="ch17-stdsql-bridge" kind="package"
package stdsqlbridge

import (
	"context"
	"database/sql"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ProbeID schema.Col[string]
}

var probes = schema.Define("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	d.Engine(schema.Memory())
})

type probeRow struct {
	ProbeID string `db:"probe_id"`
}

// Lower a Layer 3 plan directly into *sql.DB arguments with zero wrapper overhead.
func QueryDirect(ctx context.Context, db *sql.DB, id string) (*sql.Rows, error) {
	plan, err := query.From(probes).
		Select(probes.ProbeID).
		Where(probes.ProbeID.Eq(id)).
		ToSQL(query.WithTarget(stdsql.Target()))
	if err != nil {
		return nil, err
	}
	call, err := stdsql.Compile(plan)
	if err != nil {
		return nil, err
	}
	return db.QueryContext(ctx, call.SQL, call.Args...)
}

// Or wrap an existing *sql.DB as a ckexec.Executor to use ScanStructs / QueryMapped.
func QueryWrapped(ctx context.Context, db *sql.DB, id string) ([]probeRow, error) {
	drv := stdsql.Wrap(db)
	q := query.From(probes).Select(probes.ProbeID).Where(probes.ProbeID.Eq(id))
	res, err := ckexec.ScanStructs[probeRow](ctx, drv, q)
	return res.Rows, err
}
```

### 配合 Goose 执行非事务迁移

将 `stdsql.OpenDB(client)` 交给 Goose 的 ClickHouse 方言，并在每份 SQL 迁移文件顶部标注 `-- +goose NO TRANSACTION`，使每条 DDL 在事务外顺序执行：

```sql
-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE report_ids (id UInt64) ENGINE = MergeTree ORDER BY id;

-- +goose Down
DROP TABLE report_ids;
```

## 外部 ClickHouse 驱动独立子模块（`contrib/`）

两个第三方驱动桥接均放在 `contrib/` 独立 Go 模块中，保持根模块零外部依赖。两者都直接带外注入 Layer 3 预格式化的 `NativeText` 参数，绕开第三方驱动的占位符词法解析与转义缺陷。

### `contrib/clickhousev2`（`clickhouse-go/v2`）

```sh
go get github.com/ecospec/go-ckom/contrib/clickhousev2
```

- `clickhousev2.Wrap(conn driver.Conn, opts...) *Driver`：实现 `ckexec.Executor` 与 `ckexec.BatchExecutor`（无缝支持 `ScanStructs`、`ReadInto`、`StreamMapped`、`ReadBlocks`、`InsertBlock`、`InsertStructs`、`QueryPlugin` 与 `slog`）。选项：`WithBlockSize`、`WithDatabase`、`WithServerAddress`、`WithSettings`、`WithTimeout`、`WithLogger`、`WithPlugins`。
- `clickhousev2.BuildWireCall(plan query.CompiledPlan) (WireCall, error)`：纯编译桥接，将 `plan.OrderedParams`（`NativeText`）与 `EffectiveSettings()` 转为 `clickhouse.Parameters` 与 `clickhouse.Settings`；调用 `call.Context(ctx)` 通过 `clickhouse.Context` 带外传递参数，避免占位符词法及 `clickhouse.Named`/`big.Int` 问题。

### `contrib/chgo`（`ch-go`）

```sh
go get github.com/ecospec/go-ckom/contrib/chgo
```

- `chgo.Wrap(runner chgo.Doer, opts...) *Driver`：将 `*ch.Client` 或 `*chpool.Pool` 包装为 Layer 4 `ckexec.Executor` 与 `ckexec.BatchExecutor`（流式输出列式 `MemBlock` 并基于 `proto.Input` 批量写入）。选项：`WithDatabase`、`WithServerAddress`、`WithSettings`、`WithTimeout`、`WithLogger`、`WithPlugins`。
- `chgo.BuildProtoQuery(plan query.CompiledPlan) (ProtoQuery, error)`：将 `plan` 转换为经校验的 SQL 主体搭配 FieldDump 安全的 `[]proto.Parameter` 与 `[]ch.Setting`（`pq.Query()` 返回可直接执行的 `ch.Query`），防范未转义参数注入（`ch-go#1198`）。
