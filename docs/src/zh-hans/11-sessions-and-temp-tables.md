# 会话、临时表与事务

当多项操作必须落在同一个 ClickHouse 会话中——例如填充会话级临时表并与持久表连接，或通过 `s.RunInTx` 运行显式 ClickHouse 事务——使用 `ckexec.RunInSession`。所有后续操作都以 `*ckexec.Session`（或 `*ckexec.Tx`）作为 `ckexec.Executor` 和 `ckexec.BatchExecutor`，确保传输绑定与退出时的 LIFO 清理。

<!-- src:docs/src/en/11-sessions-and-temp-tables.md:cddf512a -->

## 运行作用域临时表工作流

`ckexec.RunInSession[T](ctx, drv, fn, opts...)` 在 `SessionExecutor`（`*native.Client` 或 `*ckhttp.Client`）上打开一个固定 `SessionHandle`，调用 `fn(ctx, session)` 并在退出时关闭会话。默认使用 `ckexec.CreateSessionID()` 生成唯一 ClickHouse 会话标识（通过 `session.ID()` 读取）。

```go id="ch11-session-stage" kind="package"
package staging

import (
	"context"
	"errors"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type stageIDsTable struct {
	schema.Table[stageIDsTable, schema.CapPlain]
	ID schema.Col[uint64]
}

var stageIDs = schema.DefineTemporary("stage_ids", func(t *stageIDsTable, d *schema.Def[schema.CapPlain]) {
	t.ID = d.Col("id", schema.UInt64())
	d.Engine(schema.Memory())
})

type stageRow struct {
	ID uint64 `db:"id"`
}

func StagedIDs(ctx context.Context, drv ckexec.Executor, ids []uint64) ([]stageRow, error) {
	return ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (rows []stageRow, err error) {
		if err := session.CreateTemporaryTable(ctx, stageIDs); err != nil {
			return nil, err
		}
		spec, err := query.InsertInto(stageIDs).Columns(stageIDs.ID).BatchSpec()
		if err != nil {
			return nil, err
		}
		ib, err := ckexec.NewInsertBlock(ctx, session, spec)
		if err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, ib.Close()) }()
		idW, err := ib.Col(stageIDs.ID)
		if err != nil {
			return nil, err
		}
		idW.AppendSlice(ids)
		if err := ib.Commit(ctx); err != nil {
			return nil, err
		}
		q := query.From(stageIDs).Select(stageIDs.ID).OrderBy(stageIDs.ID.Asc())
		res, err := ckexec.ScanStructs[stageRow](ctx, session, q)
		return res.Rows, err
	})
}
```

- `session.CreateTemporaryTable(ctx, tbl, opts...)`：从任意 `schema.Table` 编译 `CreateTemporaryDDL()`，在**发送 DDL 前**校验并登记表名，随后在固定会话上执行。
- `session.CreateTemporaryTableRaw(ctx, name, ddl, opts...)`：先登记 `name`，再在当前会话执行可信单语句临时表 DDL。
- `session.RegisterTempTable(name)`：为外部创建的临时表登记 LIFO 清理（重复登记自动去重）。

<!-- docgen:example name="session-temp-table" -->

## 配置会话

| `ckexec.SessionOption` | 作用 |
| --- | --- |
| `WithSessionID(id)` | 指定显式 ClickHouse `session_id`（为空时由 `CreateSessionID` 生成）。 |
| `WithSessionCheck(check)` | 启用 ClickHouse `session_check = 1`（要求在顶层会话上配合显式 `WithSessionID` 使用）。 |
| `WithSessionTimeout(seconds)` | 设置 ClickHouse `session_timeout` 秒数（零值沿用服务端默认）。 |
| `WithSessionSettings(kvs...)` | 为会话内全部语句附加默认 `query.SettingKV`。 |
| `WithSessionCleanupTimeout(d)` | 退出时 LIFO 临时表清理使用的独立超时截止时间。 |
| `WithSessionOnCleanupError(fn)` | 回调 `func(errs []error, sessionID string)`，接收清理与释放租约阶段的错误。 |

嵌套 `RunInSession` 会打开独立子会话（独立 ID、独立绑定与独立临时表注册表），禁止复用任何祖先会话 ID 或设置嵌套 `session_check = 1`。

## 传输绑定、FIFO 并发队列与清理

- **Native TCP（`ckexec/native`）**：在会话生命周期内独占一条物理 TCP 套接字租约。若物理连接断开或调用 `Retire()`，句柄拒绝静默重连到新的无状态连接，以免丢失临时表状态或进行中的事务。
- **HTTP(S)（`ckexec/ckhttp`）**：固定单个端点、携带 `session_id`，并通过 `ckexec.SessionQueue`（支持 O(1) 取消的双向链表 FIFO 队列）控制同一会话的并发（`SessionMaxConcurrentRequests` 默认为 `1`）。若命名会话中的流被提前关闭，后台恢复会发出会话外 `KILL QUERY WHERE query_id = {ckp_1:String} SYNC` 并以 10 ms → 250 ms 指数退避探测 `SELECT 1`（仅在 `SESSION_IS_LOCKED` 期间重试），待锁释放后再归还队列槽位。
- **LIFO 逆序清理**：回调退出后，`RunInSession` 关闭新请求入口，并使用受 `WithSessionCleanupTimeout` 约束的独立上下文，按**逆序（LIFO）**执行 `DROP TEMPORARY TABLE IF EXISTS`。回调主错误始终保留；若回调成功而清理失败且未配置 `OnCleanupError` 钩子，清理错误将包装为会话错误返回。

## ClickHouse 显式事务会话（`RunInTx` 与 `BeginTx`）

ClickHouse 的显式事务（`BEGIN TRANSACTION`、`COMMIT`、`ROLLBACK`、`SET TRANSACTION SNAPSHOT`）属于**服务端实验性特性、强绑定会话且受引擎限制**（仅限非复制 MergeTree 家族；不支持分布式表或跨引擎混写；需服务端开启事务配置）。go-ckom 诚实建模这一真实边界，而非伪装通用 OLTP ACID：

- 事务入口严格挂在 `*ckexec.Session` 下（`s.RunInTx` 与 `s.BeginTx`）——绝不暴露在无状态连接池客户端上，编译期杜绝 `BEGIN` 与 `COMMIT` 漂移到不同连接。
- `s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error, opts...)` 执行 `BEGIN TRANSACTION`（可选通过 `ckexec.WithTxSnapshot(csn)` 发送 `SET TRANSACTION SNAPSHOT` 及 `ckexec.WithTxSettings(...)` 附加设置），向回调传入同时实现 `Executor`、`BatchExecutor` 和 `CreateTemporaryTable` 的 `*ckexec.Tx`，回调返回错误或发生 panic 时自动 `Rollback`，返回 `nil` 时执行 `Commit`。
- 服务端错误（如未启用事务或引擎不支持）携原错误码原样透传。若提交中途断链或 `ctx` 取消，返回错误标记为 `ckexec.ExecutionStateUnknown` 且物理租约立即退役。

```go id="ch11-session-tx" kind="package"
package txworkflow

import (
	"context"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
)

func ApplyAtomicBatch(ctx context.Context, drv ckexec.Executor, insertPlan query.CompiledPlan) error {
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.Run(ctx, tx, insertPlan)
			return err
		})
	})
	return err
}
```
