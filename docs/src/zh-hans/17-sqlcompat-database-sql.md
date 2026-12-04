# sqlcompat 与 database/sql

用 `sqlcompat` 接入需要标准 `*sql.DB` 的迁移工具或应用接口。这个适配器封装 go-ckom 客户端，支持 DDL、非事务迁移、命令、标量查询和 Native INSERT 批次。需要带类型的 ClickHouse 列、增量发送批次、会话或协议元数据时，用主客户端。

<!-- src:docs/src/en/17-sqlcompat-database-sql.md:1b4be286 -->

## go-ckom 为什么提供列式 API

主客户端负责 Native TCP 和 HTTP 的列式执行。它能发送多列数据块、分次发送同一批数据，还能读取数据流及其 ClickHouse 元数据。标准 SQL 驱动接口每次接收或返回一行数据，支持 `nil`、`int64`、`float64`、`bool`、`[]byte`、`string` 和 `time.Time` 这 7 种标准值类型。

经过驱动接口时，每个单元格的值都要装箱，`Rows.Scan` 还要再转换一次。具体取决于值和目标类型，这一步可能复制数据或使用反射。带类型的批处理可以批量填充整列。数组、有序映射、元组、嵌套值及聚合状态需要用能保留 ClickHouse 类型语义的形式表示，或显式转成文本。适配器用 `sql.Rows` 提供普通的结果行流。主客户端的独立结果可用 `RawRows.Totals()` 和 `RawRows.Extremes()` 读取。标准 SQL 接口也没有用于接收 ClickHouse Progress 和 ProfileInfo 数据包的回调。

标准库收到 `driver.ErrBadConn` 后可以重试驱动调用。如果写入请求已经发出，返回这个信号可能导致重复执行结果未知的操作。适配器只在请求尚未发出、失败符合重试条件且上下文仍然可用时，或在执行前发现逻辑连接已失效时，才发出重试信号。适配器保留结果未知的错误，也不会把流式读取失败报告为 `ErrBadConn`。[错误与安全](18-errors-and-security.md#decide-whether-to-retry)

基准测试记录了各 API 在特定负载下的开销。适配器在写入测试中执行多条语句，在读取测试中只读取一次流式查询的结果。[兼容性与基准测试](20-compatibility-and-benchmarks.md)

## 打开数据库句柄

| 入口 | 行为 |
| --- | --- |
| `sqlcompat.OpenDB(client, opts...)` | 封装现有客户端并返回 `*sql.DB`。 |
| `sqlcompat.NewConnector(client, opts...)` | 返回 `driver.Connector`，可传给 `sql.OpenDB`。连接器也实现 `io.Closer`。 |
| `sqlcompat.OpenConnectorDSN(dsn, opts...)` | 用 DSN 打开客户端并返回对应的连接器。把连接器传给 `sql.OpenDB`。 |
| `sqlcompat.Driver{Options: opts}` | 提供接受 DSN 的驱动入口。要用 `sql.Open`，在应用中调用一次 `sql.Register("ckom", sqlcompat.Driver{})`，也可以注册带选项的驱动实例。 |

用完后关闭 `*sql.DB`。连接器默认只借用现有的 `*ckom.Client`，并负责关闭自己用 DSN 创建的客户端。用 `WithCloseClient(bool)` 可以覆盖这条规则。如果连接器负责关闭客户端，关闭连接器时会让活跃连接用完，最后一个连接关闭时再关闭客户端。`database/sql` 的连接池管理逻辑连接。底层的 HTTP 连接和 Native 连接租用由客户端管理。[连接池与故障转移](16-pooling-and-failover.md)

| 选项 | 作用 |
| --- | --- |
| `WithClientOptions(opts ...ckom.Option)` | 配置用 DSN 打开的客户端。与接受 DSN 的构造函数一起使用。 |
| `WithExecOptions(opts ...ckom.ExecOption)` | 为查询和命令设置默认执行选项。 |
| `WithSettings(settings ckom.Settings)` | 设置对整个连接器生效的 ClickHouse 设置。 |
| `WithUInt64OverflowError(true)` | `UInt64` 大于 `math.MaxInt64` 时返回转换错误。 |

## 绑定参数与扫描结果

用 `sql.Named("id", value)` 搭配 `{id:UInt64}`，绑定参数时显式指定 ClickHouse 类型。适配器也接受 `@name`、`?` 和 `$1` 占位符，并从输入值推断类型。一条语句只能使用命名参数或位置参数中的一种。参数带着类型经底层传输发送。如果值为 nil，要显式使用 `Nullable(T)` 占位符，例如传入 `cktype.Null[T]()`。`cktype.Option[T]` 有值时绑定内部值，未设置时返回错误。

对于 `IN (...)` 和 `NOT IN (...)`，如果列表由至少两个独立占位符组成，例如 `IN (?, ?)` 或 `NOT IN ($1, $2)`，且绑定值均非 nil、推断出的标量类型相同，适配器会将列表合并为一个绑定的 `Array(T)` 参数。包含混合类型、空值或表达式的列表仍使用逐个标量绑定。

```go id="ch17-named-parameter" kind="program"
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func main() {
	connector, err := sqlcompat.OpenConnectorDSN(os.Getenv("CKOM_DSN"))
	if err != nil {
		log.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var id uint64
	err = db.QueryRowContext(ctx, "SELECT {id:UInt64}", sql.Named("id", uint64(42))).Scan(&id)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(id)
}
```

把 `CKOM_DSN` 设置为服务器的 HTTP 或 Native DSN。查询会打印 `42`。[客户端与传输](03-clients-and-transports.md)

| ClickHouse 结果 | 返回给 `database/sql` 的值 |
| --- | --- |
| 最大为 `Int64` 的有符号整数，以及 `UInt8`、`UInt16`、`UInt32` | `int64` |
| `UInt64` | 返回 `int64`，上限为 `math.MaxInt64`。更大的值会返回精确的十进制文本，启用严格溢出检查时则会报错。 |
| `Float32`、`Float64`、`BFloat16`、`Bool` | 浮点值转成 `float64`，Bool 转成 `bool`。 |
| `String`、`FixedString`、枚举 | 返回文本。传输层提供字节时，返回字节。 |
| `Int128`、`UInt128`、`Int256`、`UInt256`、十进制数、`UUID`、`IPv4`、`IPv6`、`Time`、`Time64` | 返回精确的字符串。十进制结果保留小数位数。 |
| `Date`、`Date32`、`DateTime`、`DateTime64` | `time.Time`。日期表示 UTC 零点。 |
| 数组、映射、元组和其他复合类型 | 返回 JSON 文本。Native 映射保留有序的条目列表。Native `Variant` 和 `Dynamic` 保留类型和值的标签。已序列化的 JSON，以及不透明聚合状态的文本或字节，都可以直接作为字符串返回。 |
| SQL NULL | `nil`。扫描时用 `sql.NullString` 之类允许 NULL 的目标类型。 |

有元数据时，`Rows.ColumnTypes()` 提供 ClickHouse 类型名、Go 扫描类型和是否允许 NULL，还会报告 `FixedString` 的长度，以及十进制数的精度和小数位数。`ScanType()` 为 `UInt64` 给出扫描目标类型，驱动仍会返回上表所列值类型中的一种。

HTTP 响应提供写入摘要时，`RowsAffected()` 使用 `written_rows`，字段来自 `X-ClickHouse-Summary` 响应头。否则，使用客户端结果统计中的正数行数。Native 没有 HTTP 摘要，而且往往没有可用的受影响行数。这时 `RowsAffected()` 返回与 `errors.ErrUnsupported` 匹配的错误。适配器不支持 `LastInsertId()`。

## 使用 Native TCP 批量执行预编译 INSERT

通过 `db.BeginTx(ctx, nil)` 开启批次，再预编译 `INSERT INTO events (id, label) VALUES (?, ?)` 这类单行占位符语句。每次执行语句时缓冲一行。适配器使用 ClickHouse 返回的列定义，省略列名时同样适用。提交会发送批次，回滚或关闭驱动连接会丢弃已缓冲的行。关闭预编译语句后，已缓冲的行仍可提交。

批次仅支持 Native TCP、默认事务选项和一种预编译 INSERT 语句。批次内的查询、直接执行 SQL 或不同的 INSERT 语句会返回 `ErrTransactionsUnsupported`。批次到达服务端后遵循 ClickHouse 的 INSERT 写入保证。提交失败时，结果可能未知，重试前请检查错误中的执行状态。

## 运行非事务迁移

在 goose 中选择 ClickHouse 方言，并使用适配器提供的 `*sql.DB`。在每个 SQL 迁移文件开头加上 `-- +goose NO TRANSACTION`，这样正向和反向迁移都无需调用 `Begin`。把要执行的语句逐条交给 goose，并考虑后续语句失败时已经生效的改动。[Goose SQL 迁移](https://github.com/pressly/goose#sql-migrations)

```sql
-- +goose NO TRANSACTION
-- +goose Up
CREATE TABLE report_ids (id UInt64) ENGINE = MergeTree ORDER BY id;

-- +goose Down
DROP TABLE report_ids;
```

| 哨兵错误 | 含义 |
| --- | --- |
| `ErrTransactionsUnsupported` | 操作超出 Native INSERT 批次支持的范围。 |
| `ErrUnsupportedValue` | 值无法绑定或表示。 |
| `ErrNilClient` | 用于封装现有客户端的构造函数收到了 nil。 |
| `ErrClosed` | 连接器已关闭。已关闭的预处理语句也会返回这个错误。 |

用 `errors.Is` 检查包装后的哨兵错误。[DDL 与迁移](12-ddl-and-migrations.md)
