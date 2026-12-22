# DDL 与迁移

可以根据表或物化视图的定义编译或执行一条 DDL 语句。把相关对象注册到 `Schema`，就能为迁移工具导出内容和顺序都固定的目标状态 SQL。对现有表的改动和迁移历史由迁移工具跟踪。

<!-- src:docs/src/en/12-ddl-and-migrations.md:28a6929e -->

## 编译或执行单条语句

每个编译函数都返回 `(CompiledDDL, error)`。`CompiledDDL.Statement` 包含 SQL，`CompiledDDL.TableName` 包含对象名。编译无需连接。`Client` 和 `Session` 的运行时方法接收上下文，并把语句发给 ClickHouse。

| 编译函数 | 运行时方法 |
| --- | --- |
| `CompileCreateTable(table, opts...)` | `CreateTable(ctx, table, opts...)` |
| `CompileCreateTemporaryTable(table, opts...)` | `Session.CreateTemporaryTable(ctx, table, opts...)` 会登记表名以便清理。 |
| `CompileCreateMaterializedView(view, opts...)` | `CreateMaterializedView(ctx, view, opts...)` |
| `CompileDropTable(table, opts...)` | `DropTable(ctx, table, opts...)` |
| `CompileDropTableName(database, name, opts...)` | `DropTableRef(ctx, ckom.TableRef{Database: database, Name: name}, opts...)` |

创建方法使用 `ExportOptions`。需要指定部署选项时，传入一个选项值。`IfNotExists` 允许对象已存在，并保留原有定义。`OnCluster` 为持久对象提供备用集群，优先使用对象自身指定的集群。`CompileCreateTable` 遵循 `TableOptions.Temporary`，`CompileCreateTemporaryTable` 则会显式启用这个选项。表名要省略数据库名，并使用支持临时表的引擎，例如 `Memory`。需要由会话清理临时表时，用会话专用方法。[模式与表引擎](04-schemas-and-engines.md) · [会话与临时表](11-sessions-and-temp-tables.md)

删除方法使用 `DropOptions`。

| 字段 | SQL 与行为 |
| --- | --- |
| `IfExists` | 生成 `IF EXISTS`，允许对象不存在。 |
| `Sync` | 生成 `SYNC`，要求 ClickHouse 同步完成删除。 |
| `Temporary` | 生成 `DROP TEMPORARY TABLE`，删除会话内的临时表。 |
| `OnCluster` | 生成 `ON CLUSTER`，在整个集群上执行删除。不能与 `Temporary` 同时使用。 |

按表定义删除时，如果省略选项，API 会沿用表定义中的 `Temporary`。如果为临时表传入选项，就要在选项中设置 `Temporary: true`。按名称或引用删除时，API 直接使用传入的选项。删除物化视图时，把视图的 `Ref()` 传给 `DropTableRef`。删除带 `TO` 目标的视图时，目标表和表中的数据都会保留。

## 创建由插入触发的物化视图

`NewMaterializedView(name, opts)` 使用不带数据库名的视图名。`NewMaterializedViewIn(database, name, opts)` 会加上数据库名。两个函数都接收 `MaterializedViewOptions`。

| 字段 | 用途 |
| --- | --- |
| `To` | 写入由模式定义或 `TableRef` 指定的现有表。先创建目标表。 |
| `Engine` | 为视图指定自己的存储引擎。没有 `To` 目标时使用。选用 MergeTree 系列引擎时，会生成 `ORDER BY tuple()`。 |
| `Select` | 提供 SELECT，用来转换新插入源表的行。 |
| `Populate` | 为自带存储引擎的视图生成 `POPULATE`，让视图在 CREATE 时读取已有数据。与 `To` 同时使用会导致编译失败。 |
| `IfNotExists` | 添加 `IF NOT EXISTS`。 |
| `OnCluster` | 指定视图部署到哪个集群。 |
| `Settings` | 把 `[]Setting` 中的 SELECT 设置写入视图语句。查询构建器强制启用的设置也会写入 DDL，例如 `join_use_nulls`。 |
| `Comment` | 添加视图注释。 |

ClickHouse 按列名将视图的 SELECT 输出与 `TO` 目标表匹配。`To` 是模式中定义的表时，编译采用与 `InsertFromSelect` 相同的规则：每个投影都要用键或实际列名对应到一个目标列，出现未知的列，或缺少没有默认值的列，都会报错。投影名称与实际列名不同时，外层 SELECT 会将其重命名。含有 `Star()`、`ColumnsMatch` 或未命名原始 SQL 投影的 SELECT 无法检查，列不匹配时由服务器报错。`To` 是 `TableRef` 时没有模式可供检查，需要自行给每个表达式加上与目标表实际列名一致的别名。输出类型要与目标列兼容，也要考虑目标表的默认值。视图指定了 `To` 时，用 `InsertFromSelect` 显式回填已有行。如果要写入源表后马上读回结果，在插入时传入 `WithExecSettings(ckom.Settings{"async_insert": 0})`，让插入同步执行。[插入与批处理](09-inserts-and-batches.md)

## 按依赖顺序导出模式

用 `RegisterTable` 和 `RegisterMaterializedView` 注册表和视图。`MustRegisterTable` 和 `MustRegisterMaterializedView` 遇到错误会触发 panic。每组数据库名和对象名只能注册一次。`ExportDDL(schema, opts)` 以 `[]byte` 返回 SQL。`ExportSchemaSQL(w, schema, opts)` 把同样的字节写入 `io.Writer`。

```go id="ch12-export-view-schema" kind="package"
package migrations

import (
	"io"

	"github.com/MunMunMiao/go-ckom"
)

func exportSchema(out io.Writer) error {
	raw := ckom.NewTableBuilder("raw_usage", ckom.NewMergeTree())
	units := ckom.AddColumn(raw, ckom.Column("units", ckom.UInt64()))
	source := raw.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{units}})

	usage := ckom.NewTableBuilder("usage", ckom.NewMergeTree())
	usedUnits := ckom.AddColumn(usage, ckom.Column("used_units", ckom.UInt64()))
	target := usage.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{usedUnits}})
	view := ckom.NewMaterializedView("usage_mv", ckom.MaterializedViewOptions{
		To:     target,
		Select: ckom.From(source).Select(ckom.As(units, "used_units")),
	})

	schema := ckom.NewSchema()
	if err := schema.RegisterMaterializedView(view); err != nil {
		return err
	}
	if err := schema.RegisterTable(target); err != nil {
		return err
	}
	if err := schema.RegisterTable(source); err != nil {
		return err
	}
	return ckom.ExportSchemaSQL(out, schema, ckom.ExportOptions{Plain: true})
}
```

导出器会对对象做拓扑排序。多个对象同时满足依赖条件时，按带数据库名的对象名排序。排序会考虑视图 SELECT 的源对象和 `TO` 目标、Distributed 和 Buffer 的目标，以及 `TableOptions.DependsOn` 中显式列出的依赖。导出器会拒绝重复注册、循环依赖和依赖临时对象的持久对象，默认也会拒绝无法解析的依赖。每个对象输出一条以分号结尾的语句，不含参数占位符。DDL 表达式中的带类型值会输出为 SQL 字面量。

| `ExportOptions` 字段 | 作用 |
| --- | --- |
| `IfNotExists` | 添加让创建操作幂等的子句。 |
| `OnCluster` | 为持久对象指定备用集群。 |
| `IncludeTemporary` | 导出已注册的临时对象。默认会省略这些对象的语句。 |
| `AllowExternalDependencies` | 允许引用在注册表之外管理的对象。 |
| `Plain` | 省略 `IF NOT EXISTS` 和 `ON CLUSTER`，对象上单独设置的选项也会省略。适合生成统一格式的目标状态 SQL。 |

## 生成并应用迁移

### 为 Atlas 准备目标状态

使用 `Plain: true` 将已注册的对象导出到 `schema.sql`。给 Atlas 准备一个用完即可丢弃的 ClickHouse 开发数据库，版本要与部署目标相同。把 `CKOM_ATLAS_DEV_URL` 设为这个数据库的 Atlas URL，再到 `schema.sql` 所在目录运行差异比较命令。[Atlas 的 ClickHouse 指南](https://www.atlasgo.io/guides/clickhouse)

```sh
atlas migrate diff initial --to file://schema.sql --dev-url "$CKOM_ATLAS_DEV_URL"
```

检查迁移内容，在干净的开发数据库上应用迁移，再与同一目标状态比较，确认没有差异。ClickHouse 可能在 `SHOW CREATE` 中改写等价的表达式和引擎子句，所以检查重放结果时，要比较模式的语义。[架构文档中的 DDL 验证记录](../../architecture.md#deterministic-ddl-and-atlas)

### 用 `database/sql` 运行 Goose

用 `sqlcompat.OpenDB(client)` 获取 `*sql.DB`，传给使用 ClickHouse 方言的 Goose。在 SQL 迁移文件中加上 `-- +goose NO TRANSACTION`，让 Goose 在事务外执行语句。用 `-- +goose Up` 和按需添加的 `-- +goose Down` 标出正向和回滚迁移的边界。适配器每次调用只执行一条语句，在 Native INSERT 批次内执行 DDL 时会返回 `sqlcompat.ErrTransactionsUnsupported`。后续语句执行失败时，之前的迁移语句可能已经生效。[SQL 兼容性](17-sqlcompat-database-sql.md) · [Goose 的 SQL 注解](https://pressly.github.io/goose/documentation/annotations/)
