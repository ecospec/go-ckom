# 快速上手

创建一张 ClickHouse 临时表，插入两条测量记录，再读取精确的十进制合计值。程序会先打印编译出的 SQL，再发送查询。建表、插入和查询都在同一个会话里完成。

<!-- src:docs/src/en/02-quickstart.md:6ac4418f -->

## 运行示例

把程序保存为[安装](01-installation.md)时创建的模块中的 `main.go`，再运行 `go run .`。默认 URL 是 `http://127.0.0.1:8123`。如果要换 ClickHouse 连接地址或凭据，设置 `CKOM_DSN`。所用账号需要有创建和删除临时表、读写表中数据的权限。

1. 定义一张 `Memory` 表，用 `NewTableBuilder` 创建构建器，再用 `AddColumn` 添加列。用绑定到表的列句柄构建插入语句和查询。表中的测量值用 `Decimal(20, 5)` 存储，时间戳用 `DateTime64(3, 'UTC')` 存储。
2. 用 `OpenDSN` 创建客户端。如果想用结构化字段配置本地连接，等价的写法是 `ckom.Open(ckom.Config{Host: "http://127.0.0.1:8123"})`。两种写法都返回客户端和错误。[客户端与传输](03-clients-and-transports.md)
3. 用 `RunInSession` 创建临时表，在同一会话中执行 `Insert(...).Values(...).Exec(...)`。`Value` 把可写列与类型匹配的 Go 值配对。
4. 筛选行并分组，用 `fn.SumDecimal` 求和，再用 `Select2` 选出一对带类型的值。先离线查看 `ToSQL` 的输出，再在表所属的会话里执行 `All`。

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

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	builder := ckom.NewTableBuilder("quickstart_measurements", ckom.NewMemory())
	probe := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(builder, ckom.Column("signal", ckom.Decimal(20, 5)))
	recordedAt := ckom.AddColumn(builder, ckom.Column("recorded_at", ckom.DateTime64(3, "UTC")))
	measurements := builder.Build(ckom.TableOptions{Temporary: true})

	client, err := ckom.OpenDSN(cmp.Or(os.Getenv("CKOM_DSN"), "http://127.0.0.1:8123"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	start := cktype.MustParseDateTime64("2026-01-01T00:00:00.000Z", 3)
	total := ckom.As(fn.SumDecimal(signal), "total")
	query := ckom.From(measurements).
		Where(ckom.Gte(recordedAt, start)).
		GroupBy(probe).
		OrderBy(ckom.Asc(probe)).
		Select2(probe, total)
	compiled, err := query.ToSQL()
	if err != nil {
		return err
	}
	fmt.Println(compiled.Statement)

	type result = ckom.Row2[string, cktype.Decimal]
	var cleanupErr error
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]result, error) {
		if err := session.CreateTemporaryTable(ctx, measurements); err != nil {
			return nil, err
		}
		insert := ckom.Insert(measurements).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("1.10001")), ckom.Value(recordedAt, start)).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, cktype.MustParseDecimal("2.20002")), ckom.Value(recordedAt, start))
		if err := insert.Exec(ctx, session); err != nil {
			return nil, err
		}
		return query.All(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) {
		cleanupErr = errors.Join(errs...)
	}))
	if err := errors.Join(err, cleanupErr); err != nil {
		return err
	}
	for _, row := range rows {
		fmt.Println(row.V1, row.V2.String())
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
```

程序先打印 SQL，绑定的时间戳在语句中用占位符表示。接着，程序打印下面的结果。

```text
alpha 3.30003
```

仓库中的示例还会查询聚合结果的 ClickHouse 类型。示例的捕获记录列出了建表、插入、查询和清理请求。[Decimal 求和示例](../../../examples/decimal-sum/README.md)

<!-- docgen:example name="decimal-sum" -->

## 心智模型

- 模式定义描述表和列，独立于客户端。表名没有数据库前缀时，使用当前数据库。查询需要访问指定数据库时，在定义中带上数据库名。
- 用构建器构建类型化投影、条件和插入语句。需要构建器未覆盖的语法时，用 `cksql` 组合 SQL 片段并绑定值。[用 cksql 编写原始 SQL](13-raw-sql-cksql.md)
- `RunInSession` 让操作都在同一个 ClickHouse 会话里执行，并跟踪临时表以便清理。SQL 事务的回滚等语义不适用于回调。[会话与临时表](11-sessions-and-temp-tables.md)
- 左连接的右侧可能没有匹配值。类型化连接辅助函数默认使用 SQL 风格的 NULL 语义。用 `JoinedNullable` 将右侧的值投影为 `cktype.Option[T]`，也可以用 `JoinedPtr` 扫描到指针中。[连接与 NULL 处理](08-joins-and-nullability.md)
- 有些值转成浮点数会丢失精度，解码时会保留这些值的精度。Decimal 结果用 `cktype.Decimal` 表示，宽位整数有专用值类型，类型化扫描遇到不兼容的转换会报错。[类型与值](05-types-and-values.md)
