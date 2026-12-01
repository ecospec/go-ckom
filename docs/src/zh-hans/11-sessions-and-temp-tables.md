# 会话与临时表

多项操作需要共用一个 ClickHouse 会话时，用 `RunInSession`。例如，先把数据写入临时暂存表，再与持久表做连接。所有相互依赖的操作都用回调传入的 `*Session` 执行，这样它们会共用同一个绑定好的传输资源。退出回调时，会话会删除登记过的临时表。

<!-- src:docs/src/en/11-sessions-and-temp-tables.md:a5827b45 -->

## 在回调中执行会话操作

`RunInSession[T](ctx, runner, fn, opts...)` 接收一个 `Runner` 和一个类型为 `func(context.Context, *Session) (T, error)` 的回调。它返回回调结果以及本次调用中的相关错误。默认用 `CreateSessionID()` 生成 ID。它返回带 `ckom_` 前缀的 UUID，UUID 中的连字符会换成下划线。用 `ID()` 或 `SessionID()` 读取当前会话 ID。

`Session` 实现的 `Runner` 方法与 `Client` 相同，包括执行 SQL、查询结果行、对持久对象执行 DDL，以及调用 `Ping` 和 `HealthCheck`。使用带类型的查询和插入构建器时，把会话作为执行器传入。`session.WithSettings(settings)` 返回同一会话的另一个句柄，并附加默认设置。两个句柄共享生命周期、绑定的传输资源和临时表登记记录。回调一退出，会话句柄就会关闭。

```go id="ch11-session-stage" kind="package"
package staging

import (
	"context"

	"github.com/MunMunMiao/go-ckom"
)

func stagedIDs(ctx context.Context, runner ckom.Runner, ids []uint64) ([]uint64, error) {
	b := ckom.NewTableBuilder("stage_ids", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	table := b.Build(ckom.TableOptions{Temporary: true})
	return ckom.RunInSession(ctx, runner, func(ctx context.Context, session *ckom.Session) ([]uint64, error) {
		if err := session.CreateTemporaryTable(ctx, table); err != nil {
			return nil, err
		}
		batch, err := ckom.Batch(ctx, session, table, id)
		if err != nil {
			return nil, err
		}
		defer batch.Abort(ctx)
		if err := ckom.AppendColumn(batch, id, ids); err != nil {
			return nil, err
		}
		if err := batch.Send(ctx); err != nil {
			return nil, err
		}
		return ckom.From(table).OrderBy(ckom.Asc(id)).Select1(id).All(ctx, session)
	})
}
```

`CreateTemporaryTable(ctx, table, opts...)` 根据模式编译创建临时表的语句，并登记表名以便清理。临时表名不带数据库名。`Memory` 常用于会话内的暂存表。`CreateTemporaryTableRaw(ctx, name, sql, opts...)` 接收一个表名和一条完整、可信的语句，例如 `CREATE TEMPORARY TABLE stage_ids (id UInt64) ENGINE = Memory`。传入的表名必须与语句的目标表一致。这个方法会验证输入只含一条语句，并且必须在拥有临时表的会话中调用。两个方法都会先登记表名，再发送命令。即使命令的执行结果无法确认，清理时也会尝试删除这张表。如果自行执行命令创建了临时表，调用 `RegisterTempTable(name)` 把它纳入清理范围。重复登记同一个表名也可以。

<!-- docgen:example name="session-temp-table" -->

## 配置会话

| `SessionOption` | 作用 |
| --- | --- |
| `WithSession(id)`、`WithSessionName(id)`、`WithSessionIDOpt(id)` | 三种写法等效，都用于显式指定 ID。传入空 ID 时会自动生成。 |
| `WithSessionCheck(check)` | 用 `session_check = 1` 请求使用服务器上已有的 HTTP 会话。传入 `true` 时，必须显式指定 ID，并从顶层调用 `RunInSession`。 |
| `WithSessionTimeout(seconds)` | 设置 HTTP 服务器会话超时，单位为秒。传入零值时沿用服务器默认值。 |
| `WithSessionSettings(settings)` | 为会话添加 ClickHouse 设置。 |
| `WithSessionHeaders(headers)` | 用 `http.Header` 添加 HTTP 请求头。 |
| `WithSessionParams(params)` | 用 `map[string]any` 添加默认的具名查询参数。 |
| `WithSessionOnCleanupError(func([]error, string))` | 接收所有清理错误和会话 ID。 |
| `WithSessionCleanupTimeout(duration)` | 为清理单独设置时限。零值表示沿用已配置的请求超时。未配置请求超时时，使用 30 秒。 |

嵌套会话会继承设置、请求头和默认参数。子会话选项可以覆盖继承来的值。嵌套会话有自己的 ID、绑定的传输资源、临时表登记记录，以及按 ID 划分的队列项。它不能复用任何仍处于活动状态的祖先会话的 ID，也不能设置 `session_check = 1`。父会话的临时表仍归父会话所有。

## 传输绑定与并发

使用 Native TCP 时，会话会租用并绑定一条物理连接。连接一旦丢失，临时状态也随之丢失。使用 HTTP 时，会话会绑定到一个已配置的端点，发往该端点的请求会携带会话 ID。同一端点上的请求可以使用连接池中的不同连接。这样，会话内的操作始终发往保存会话状态的服务器。嵌套的 Native 会话需要单独的连接。[客户端与传输](03-clients-and-transports.md)

根客户端为每个实际使用的会话 ID 维护一个先进先出队列。派生出不同默认设置的客户端及其会话，都共享根客户端的队列。`Config.SessionMaxConcurrentRequests` 也可以用 `WithSessionMaxConcurrentRequests` 设置，默认值为 `1`。取消排队中的请求时，只需 O(1) 的时间就能移除对应的等待项。不同会话 ID 各用独立的队列项，没有 ID 的请求不经过队列。会话内的操作相互依赖时，保留默认并发限制。即使提高客户端的限制，请求重叠时 ClickHouse 仍可能返回 `SESSION_IS_LOCKED`。

流式查询会占用一个并发名额，直到读完或关闭结果流。提前关闭具名会话中的流时，运行时会尝试在会话外执行 `KILL QUERY WHERE query_id = {id:String} SYNC`。接着在原会话中用 `SELECT 1` 探测，遇到 `SESSION_IS_LOCKED` 就按指数退避重试，每次等待从 `10 ms` 起，最长 `250 ms`。运行时会在请求超时前尽力恢复会话。恢复期间仍占用并发名额，让队列中的下一个请求等待会话解锁。开始依赖前一步结果的操作前，先读完或关闭结果流。[扫描与流式读取](10-scanning-and-streaming.md)

## 清理与错误处理

回调退出时，`RunInSession` 会停止会话接收普通请求，再按登记顺序的逆序执行 `DROP TEMPORARY TABLE IF EXISTS`，删除登记过的临时表。清理使用新的上下文和独立的超时设置，所以即使回调的上下文已取消，清理也能继续。它会尝试删除每一张登记过的表，然后释放绑定的传输资源。这个生命周期只管理登记过的临时表。创建或删除持久对象时，用 [DDL 方法](12-ddl-and-migrations.md)。

如果配置了 `WithSessionOnCleanupError`，钩子会收到删除临时表和关闭绑定资源时收集到的错误。调用方可以记录日志，也可以保留这些错误，另行报告。没有配置钩子时，如果回调成功但清理失败，函数会返回会话错误，包装合并后的清理错误。如果回调已经返回错误，无论是否配置钩子，函数都返回回调的错误。
