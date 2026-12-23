# DDL、迁移与 `ckadmin`

go-ckom v2 在 Layer 2b（`schema`）编译确定性建表/删表 DDL，在 Layer 3c（`ckadmin`）纯编译运维与变更语句，两者均不执行任何网络 I/O。运行时 AutoMigrate 与模式 Diff 引擎明确不在核心范围内：可导出目标状态 SQL 对接 Atlas，或通过 `ckexec/stdsql` 配合 Goose 执行显式 SQL 迁移。

<!-- src:docs/src/en/12-ddl-and-migrations.md:2397e876 -->

## 编译并执行表 DDL

每张内嵌 `schema.Table[Self, C]` 的表结构体都提供确定性 DDL 方法：

| `schema.Table` 方法 | 输出 |
| --- | --- |
| `tbl.CreateDDL(ifNotExists ...bool) (string, error)` | `CREATE [TEMPORARY] TABLE [IF NOT EXISTS] [db.]name (...) ENGINE = ...`，完整涵盖 `CODEC`、`DEFAULT`、`MATERIALIZED`、`ALIAS`、`EPHEMERAL`、`INDEX`（`SkipIndex`、`TextIndex`、`VectorIndex`）、`PROJECTION`、`PARTITION BY`、`PRIMARY KEY`、`ORDER BY`、`SAMPLE BY`、`TTL` 与 `SETTINGS`。 |
| `tbl.CreateTemporaryDDL(ifNotExists ...bool) (string, error)` | `CREATE TEMPORARY TABLE [IF NOT EXISTS] name (...)`（拒绝带数据库前缀的表）。 |
| `tbl.DropDDL(ifExists ...bool) (string, error)` | `DROP [TEMPORARY] TABLE [IF EXISTS] [db.]name`。 |

将编译得到的 DDL 字符串传给 `ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl})`，或将临时表直接传给 `session.CreateTemporaryTable(ctx, tbl)` 以自动享受 LIFO 清理。物化视图 DDL 可用 `cksql.SQL` 编译（参见 `usage-metering` 与 `request-latency` 示例）。

## 配合 Atlas 与 Goose 进行迁移

### Atlas 目标状态

将确定性 `CreateDDL()` 输出（不带 `IF NOT EXISTS`）写入 `schema.sql`，再针对与目标版本一致的一次性 ClickHouse 开发库生成差异迁移：

```sh
atlas migrate diff initial --to file://schema.sql --dev-url "$CKOM_ATLAS_DEV_URL"
```

审阅生成的迁移脚本，在干净开发库中执行回放，并确认再次执行 diff 为空。[Atlas ClickHouse 指南](https://atlasgo.io/guides/clickhouse)

### 通过 `ckexec/stdsql` 使用 Goose

调用 `stdsql.OpenDB(client)` 将任意 Layer 4 驱动（`*native.Client` 或 `*ckhttp.Client`）包装为标准 `*sql.DB` 供 Goose ClickHouse 方言使用。在 SQL 迁移文件顶部标注 `-- +goose NO TRANSACTION`，使每条 DDL 在事务外独立执行。[`ckexec/stdsql` 与外部驱动](17-stdsql-and-external-drivers.md)

## 用 `ckadmin` 纯编译运维与变更语句

Layer 3c（`ckadmin`）将变更、分区维护、`OPTIMIZE`、`KILL QUERY` 与显式事务语句编译为 `query.CompiledPlan`，不执行网络 I/O，也不导入 `ckexec` 或 `log/slog`：

| `ckadmin` 构建器 | 编译输出的 ClickHouse SQL 与修饰符 |
| --- | --- |
| `ckadmin.LightweightDelete(tbl, where)` | `DELETE FROM [db.]tbl [ON CLUSTER ...] [IN PARTITION ...] WHERE ...`——修饰符：`.InPartitionID(id)`、`.InPartitionExpr(ex)`、`.OnCluster(c)`、`.LightweightDeletesSync(0\|1\|2)`、`.MutationsSync(0\|1\|2)`、`.Settings(...)`。 |
| `ckadmin.AlterDelete(tbl, where)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] DELETE [IN PARTITION ...] WHERE ...`——支持同样的分区、集群与同步修饰符。 |
| `ckadmin.AlterUpdate(tbl, assigns, where)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] UPDATE col = ... [IN PARTITION ...] WHERE ...`——接收 `[]schema.Assignment`（`col.Set(...)`）。 |
| `ckadmin.Optimize(tbl, opts...)` | `OPTIMIZE TABLE [db.]tbl [ON CLUSTER ...] [PARTITION ...] [FINAL] [CLEANUP] [DEDUPLICATE [BY ...]]`，通过 `ckadmin.OptimizeOptions` 配置。 |
| `ckadmin.DropPartition(tbl, partID)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] DROP PARTITION ID 'partID'`——修饰符：`.OnCluster(c)`、`.Sync()`、`.Settings(...)`。 |
| `ckadmin.ReplacePartition(tbl, partID, fromTbl)` | `ALTER TABLE [db.]tbl [ON CLUSTER ...] REPLACE PARTITION ID 'partID' FROM [db.]fromTbl`——修饰符：`.OnCluster(c)`、`.Sync()`、`.Settings(...)`。 |
| `ckadmin.KillQuery(queryID)` | `KILL QUERY [ON CLUSTER ...] WHERE query_id = {ckp_1:String} [SYNC\|ASYNC\|TEST]`——修饰符：`.Sync()`、`.Async()`、`.Test()`、`.OnCluster(c)`、`.Settings(...)`。 |
| `ckadmin.BeginTransaction()`、`Commit()`、`Rollback()`、`SetTransactionSnapshot(csn)` | 纯编译 ClickHouse 显式事务语句（在 Layer 4 中优先通过 `session.RunInTx` / `session.BeginTx` 管理生命周期）。 |

### 强制非污染 `WHERE` 安全守卫

在 `SELECT` 查询中，`expr.Opt` 与 `expr.OptSlice` 产生的省略谓词会被 `Where` 安全跳过；但若放任省略谓词进入 `DELETE` 或 `UPDATE`，空切片会导致过滤范围静默扩大（例如删掉整个租户的所有行）。

因此 `ckadmin.LightweightDelete`、`AlterDelete` 和 `AlterUpdate` 会在 `ToSQL()` 时强制拒绝空谓词、省略谓词或**受可选过滤污染的 `WHERE` 谓词**（`expr.Bool.IsOmitted()` 或 `IsTainted()`）。构造变更前请显式处理空输入分支。

```go id="ch12-ddl-and-ckadmin" kind="package"
package migrations

import (
	"context"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type eventsTable struct {
	schema.Table[eventsTable, schema.CapMergeTree]
	Tenant schema.Col[uint32]
	Status schema.Col[string]
}

var events = schema.Define("events", func(t *eventsTable, d *schema.Def[schema.CapMergeTree]) {
	t.Tenant = d.Col("tenant_id", schema.UInt32())
	t.Status = d.Col("status", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.Tenant)
})

func RetireTenant(ctx context.Context, drv ckexec.Executor, tenantID uint32) error {
	ddl, err := events.CreateDDL(true)
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}

	delPlan, err := ckadmin.LightweightDelete(events, events.Tenant.Eq(tenantID)).
		InPartitionID("202601").
		LightweightDeletesSync(1).
		ToSQL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, delPlan); err != nil {
		return err
	}

	optPlan, err := ckadmin.Optimize(events, ckadmin.OptimizeOptions{
		Final:       true,
		Cleanup:     true,
		PartitionID: "202601",
	}).ToSQL()
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, drv, optPlan)
	return err
}
```
