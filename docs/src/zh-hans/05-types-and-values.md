# 类型和值

为每一列或每个带类型的参数选一个 `ckom.DataType[T]`。它描述 ClickHouse 的类型声明，并指定写入和带类型读取时用的 Go 值类型 `T`。需要保留精度、显式区分 NULL 或表示 ClickHouse 专有结构时，可以用 `cktype` 包提供的值类型。

<!-- src:docs/src/en/05-types-and-values.md:05d0e8a9 -->

## 标量类型

| `ckom` 中的构造函数 | Go 值 |
| --- | --- |
| `Int8()`、`Int16()`、`Int32()`、`Int64()` | `int8`、`int16`、`int32`、`int64` |
| `UInt8()`、`UInt16()`、`UInt32()`、`UInt64()` | `uint8`、`uint16`、`uint32`、`uint64` |
| `Int128()`、`Int256()`、`UInt128()`、`UInt256()` | `cktype.Int128`、`cktype.Int256`、`cktype.UInt128`、`cktype.UInt256` |
| `Float32()`、`Float64()` | `float32`、`float64` |
| `BFloat16()` | `cktype.BFloat16` 存储 16 位表示。用 `BFloat16FromBits` 或 `BFloat16FromFloat32` 构造，用 `.Bits()` 或 `.Float32()` 读取。 |
| `Bool()` | `bool` |
| `String()`、`FixedString(length int)` | `string`。固定宽度按字节计。二进制编码器用零字节补齐不足的值，并拒绝超出宽度的值。 |
| `UUID()` | `cktype.UUID` |
| `IPv4()`、`IPv6()` | `netip.Addr`。地址族要和列类型一致。 |

宽整数由 2 个或 4 个 `uint64` 字组成，最低有效字排在最前面。有符号值采用二进制补码。二进制格式按小端字节序编码每个字。用 `BigInt()` 转换为大整数，也可以用带范围检查的 `*FromBigInt` 系列构造函数，或用 `ParseInt128`、`ParseInt256`、`ParseUInt128` 和 `ParseUInt256` 解析。JSON 编码将精确的整数值写成字符串。解码接受带引号的整数或直接写出的 JSON 整数，两种输入都会检查范围。

`cktype.NewUUID()` 生成 v4 UUID，`NewUUIDv7()` 生成 v7 UUID，`ParseUUID` 解析文本。`Bytes()` 和 `UUIDFromBytes` 使用 RFC 规定的字节序。`AppendClickHouseBinary` 和 `ReadUUIDClickHouseBinary` 使用 ClickHouse 协议的字节序，将每个 64 位分组内的字节反向排列。

## 精确小数

`Decimal(precision, scale uint8)`、`Decimal32(scale uint8)`、`Decimal64(scale uint8)`、`Decimal128(scale uint8)` 和 `Decimal256(scale uint8)` 都使用 `cktype.Decimal`。精度必须在 1 到 76 之间，小数位数可以是 0 到精度值之间的任意整数。按位宽区分的 4 个构造函数的精度依次为 9、18、38 和 76。可以用 `cktype.ParseDecimal` 从文本构造，用 `NewDecimal` 或 `DecimalFromBigInt` 从系数构造，也可以对 Decimal 值做精确运算来得到结果。JSON 编码将十进制值写成字符串，解码接受字符串或 JSON 数字。

`cktype.NewDecimalSpec(precision, scale uint8)` 验证二进制小数的类型声明。`DecimalSpec` 提供 `Validate`、`ByteWidth`、`AppendBinary` 和 `ReadBinary`。编码时，值必须能无损转换到列的小数位数。系数超出声明的精度时，编码器会拒绝写入。应用需要舍入时，调用 `Quantize` 或 `Quo`，并显式指定 `RoundingMode`。

| `cktype.RoundingMode` | 规则 |
| --- | --- |
| `RoundHalfAwayFromZero` | 舍入到最近的值，等距时取离 0 较远的值。 |
| `RoundHalfEven` | 舍入到最近的值，等距时取系数为偶数的值。 |
| `RoundTowardZero` | 向 0 截断。 |
| `RoundFloor` | 向负无穷舍入。 |
| `RoundCeil` | 向正无穷舍入。 |
| `RoundExact` | 减少小数位数会丢掉非零数字时，返回错误。 |

`fn.SumDecimal` 读取输入的 Decimal 元数据，将 SQL 结果转换为小数位数相同的 Decimal，并将精度扩到至少 38，最高为 76。例如，对 `Decimal(20, 5)` 求和得到 `Decimal(38, 5)`，并解码为 `cktype.Decimal`。输入是自定义表达式时，需要提供类型元数据。[快速上手](02-quickstart.md)

## 日期、时间点和时钟值

| `ckom` 中的构造函数 | Go 值及其含义 |
| --- | --- |
| `Date()` | `cktype.Date` 用 16 位无符号整数记录从 1970-01-01 起经过的天数。用 `NewDate`、`ParseDate` 或 `DateFromTime` 创建。 |
| `Date32()` | `cktype.Date32` 用 32 位有符号整数记录天数。为了兼容不同环境，构造和读取默认将日期限制在 1900–2299 年。要使用完整的有符号天数范围，把 `WithWideDateRange()` 传给值构造函数或 `ReadDate32Binary`。另行确认服务器是否支持。 |
| `DateTime(tz ...string)` | 精确到秒的 `time.Time`。列声明最多接收 1 个时区名称。 |
| `DateTime64(precision uint8, tz ...string)` | `cktype.DateTime64` 存储相对于纪元的有符号刻度数、0 到 9 的精度和用于显示的时区。列声明最多接收 1 个时区名称。 |
| `Time()` | `cktype.Time` 按秒存储带符号的时钟值或时长，范围为 ±999:59:59。用 `NewTime` 或 `ParseTime` 创建。 |
| `Time64(precision uint8)` | `cktype.Time64` 按 0 到 9 的精度存储有符号的刻度数。用 `NewTime64` 或 `ParseTime64` 创建。`Time64Spec{Precision: p}` 在读写二进制值时无损转换刻度精度。 |

给 `cktype.NewDateTime64` 传入 `time.Time`，给 `ParseDateTime64` 传入文本，或给 `DateTime64FromTicks` 传入刻度数。`WithLocation(loc)` 指定显示时区，也用这个时区解释未带时区偏移量的输入。默认时区是 UTC。默认会丢弃不到一个刻度的精度，向较早的时间点截断。`WithExactSubseconds()` 会拒绝需要截断的值。`WithWideRange()` 允许使用指定精度下的完整有符号刻度范围。`DateTime64Spec` 为二进制读写提供 `Precision`、`Location` 和 `WideRange`。编码器要求刻度精度转换无损。

`Time` 和 `Time64` 的值不带时区。使用对应的 ClickHouse 列类型前，先确认服务器支持情况和设置。[兼容性与基准测试](20-compatibility-and-benchmarks.md)

## 可为 NULL 的值和枚举

`Nullable(inner)` 返回 `DataType[cktype.Option[T]]`。用 `State()` 区分省略输入和显式 SQL NULL。`Get()` 返回值，并指明是否有值。类型解析器不允许用 `Nullable` 包裹 Array、Map、Tuple、Nested、Variant、Dynamic 或另一层 Nullable。要让数组元素可为 NULL，把 `Nullable` 用在元素类型上。

| 状态 | 构造方式 | 含义 |
| --- | --- | --- |
| `Unset` | `cktype.None[T]()` 或 Go 零值 | 省略输入。支持默认值的插入方式可以据此请求列的默认值。 |
| `NullState` | `cktype.Null[T]()` | 显式 NULL。 |
| `Present` | `cktype.Some(v)` | 有值，也可以是 `0` 或 `""` 等零值。 |

`OptFromPtr(p)` 将 nil 指针映射为显式 NULL，并从非 nil 指针复制它指向的值。给要编码为 JSON 的结构体字段加上 `json:"assignee,omitzero"` 这样的标签。这样会省略未设置的选项，保留显式空值和已设置的值。直接编码未设置的选项会返回错误。[插入与批量写入](09-inserts-and-batches.md)

`LowCardinality(inner)` 保留内部类型声明对应的 Go 值类型。字符串标签用 `Enum8` 或 `Enum16`。带名称的字符串类型用 `Enum8As[S]` 或 `Enum16As[S]`。用 `EnumMember{Label: "open", Value: 2}` 声明成员。标签必须非空且唯一，数值也必须唯一，并且要落在对应位宽的有符号范围内。`Enum8` 的范围是 −128 到 127，`Enum16` 的范围是 −32768 到 32767。Go 值用标签表示，写入时要使用已声明的标签。

工单队列示例用 `Enum8` 表示状态和优先级，在接收输入时验证电子邮件地址，并投影 JSON 中带类型的套餐字段。[支持工单示例](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

## JSON 列和路径

`JSON(opts ...JSONOption)` 将 ClickHouse 的 JSON 类型映射为 `cktype.JSONDoc`。用 `cktype.ParseJSONDoc(raw)` 构造文档。它验证并复制单个顶层对象，拒绝重复的键和无效的 UTF-8，并保留原始字节和数字的原始写法。零值表示 `{}`。默认限制为 16 MiB 和 128 层，可以用 `WithMaxJSONBytes` 和 `WithMaxJSONDepth` 调整。用 `doc.Path("commit", "collection")` 在本地读取原始 JSON 值，或用 `cktype.JSONAs[T](doc)` 调用标准 JSON v2 解码器，将文档解码为 Go 类型。

| 声明选项 | 用途 |
| --- | --- |
| `JSONHintPath(path, typ)` | 声明带类型的路径，例如 `JSONHintPath("commit.collection", LowCardinality(String()))`。 |
| `MaxDynamicPaths(n int)`、`MaxDynamicTypes(n int)` | 分别设置 ClickHouse 的动态路径数量上限和每条路径的类型数量上限。 |
| `SkipPath(path string)`、`SkipRegexp(pattern string)` | 声明要跳过的路径或匹配模式。 |

用下面的构建器为静态路径创建表达式。构建器会检查每段路径是否为合法的标识符。要将表达式用作具名输出字段，给它加上别名。

| 表达式 | SQL 操作 |
| --- | --- |
| `JSONPathExpr[T](col, path, typ ...DataType[T])` | 选择原生 JSON 路径。未显式传入类型时，如果列上有与路径完全匹配的类型提示，就用它提供类型元数据。 |
| `JSONDynamicCastExpr(col, path, target)` | 用 ClickHouse 的 `.:Type` 语法选择 Dynamic 的子类型。选择能适当处理值缺失或类型不匹配的结果类型。 |
| `JSONHintCastExpr(col, path, target)` | 对原生 JSON 路径应用 SQL `CAST`。 |
| `JSONSubobjectExpr(col, path)` | 用 `^` 前缀选择 JSON 子对象。结果为 `Expr[cktype.JSONDoc]`。 |
| `JSONMergedExpr[T](col, path, typ ...DataType[T])` | 用 `@` 前缀选择合并路径。 |
| `JSONArrayExpr[T](col, path, elemTyp ...DataType[T])` | 加上遍历数组的 `[]` 后缀，返回 `Expr[[]T]`。 |

Bluesky 示例用类型提示声明事件元数据，从帖子记录中选择 Dynamic 的字符串子类型，并在读取标量字段的同时读取完整的提交子对象。[Bluesky 事件示例](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## 数组、映射、元组和嵌套行

| `ckom` 中的构造函数 | Go 值 |
| --- | --- |
| `Array(elem)` | `[]T`。元素可为 NULL 时，用 `Array(Nullable(elem))`。 |
| `Map(key, value)` | `[]cktype.MapEntry[K, V]`。每一项都有 `Key` 和 `Value` 字段。`K` 必须在 Go 中可比较，也必须是 ClickHouse 支持的映射键类型。 |
| `Tuple2(a, b)`、`Tuple3(a, b, c)`、`Tuple4(a, b, c, d)`、`Tuple5(a, b, c, d, e)` | 分别对应 `ckom.Pair`、`ckom.Triple`、`ckom.Quad` 和 `ckom.Quint`，字段从 `V1` 排到最后一项。 |
| `Nested(fields ...NestedField)` | `[]map[string]any`。用 `Field(name, typ)` 声明每个具名字段，并传入对应类型的值。插入构建器可以将嵌套行展开为各字段的物理数组。读取时，每个字段按其类型的构造函数返回对应的 Go 类型，例如 `uint64` 或 `[]string`。NULL 返回 `nil`，元组返回 `[]any`，Map 返回 `[]cktype.MapEntry[any, any]`。数组元素可为 NULL，或是元组、Map 时，数组返回 `[]any`。使用 HTTP JSON 时，响应不带类型标签，因此 `Dynamic` 和 `Variant` 字段返回原始值。`NaN` 和 `Inf` 会以 null 返回，除非查询设置了 `output_format_json_quote_denormals = 1`。`flatten_nested = 1` 时，服务器会将几何类型的字段报告为元组形式，因此返回 `[]any`。 |

需要保留协议中的顺序或重复键时，继续用键值项切片。`cktype.EntriesToMap(entries, policy)` 将切片转为 Go 映射。`MapCollisionPolicy` 可选 `MapCollisionError`、`MapCollisionKeepFirst` 或 `MapCollisionKeepLast`。`cktype.MapToEntries(m)` 接收键类型可排序的映射，按键的顺序输出键值项。

动态信号示例使用 `Map(String(), Float64())`。比较分数前先用 `fn.MapContains` 检查键是否存在，因为 ClickHouse 查不到键时会返回值类型的默认值。[动态信号示例](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

## 带类型标签的值、聚合值、空间值和向量

| `ckom` 中的构造函数 | Go 表示与用法 |
| --- | --- |
| `Variant(members ...AnyDataType)` | `cktype.Variant` 存储声明的备选类型之一的值，并附上类型标签，也可以存储 NULL。用 `cktype.NewVariant(typeName, value)` 或 `NullVariant()` 创建。用 `cktype.VariantAs[T](v, typeName)` 检查标签并取出值。 |
| `Dynamic(maxTypes ...int)` | `cktype.Dynamic` 存储带类型标签的值或 NULL。类型声明最多接收 1 个 `max_types` 参数。用 `cktype.NewDynamic`、`NullDynamic` 和 `cktype.DynamicAs[T](v, typeName)` 创建或读取。 |
| `SimpleAggregateFunction(fnName, val)` | 按 `val` 对应的 Go 类型存储。适用于用底层类型的值保存结果的兼容聚合函数。 |
| `AggregateFunction[T](signature, args ...AnyDataType)` | 存储 `cktype.AggState[T]`。聚合状态含有函数签名和不透明的数据。`T` 表示合并或最终求值后的结果类型。创建和合并状态时，函数、参数和输入类型必须一致。如果协议编解码器无法读取状态，就在 SQL 中求出最终值，再查询这个值。 |
| `Point()`、`Ring()`、`LineString()`、`MultiLineString()`、`Polygon()`、`MultiPolygon()` | 使用对应的 `cktype` 类型。点由一对有限的 `float64` 坐标组成。环和线由点的切片表示，多边形由环的切片表示，多重几何对象由各组成几何对象的切片表示。 |
| `QBit[T](elem DataType[T], dim int)` | 结果使用 `cktype.QBit[T]`。`QBitElement` 允许 `cktype.BFloat16`、`float32` 和 `float64`。用 `cktype.NewQBit(values)` 创建，向量长度必须与列声明的维数一致。 |

`Variant` 和 `Dynamic` 的带标签值都提供 `Type()`、`Value()` 和 `IsNull()`。同一种 JSON 结构可能对应多种类型，这时用标签才能区分。Native 序列化支持取决于服务器版本和格式。[兼容性与基准测试](20-compatibility-and-benchmarks.md) · [表达式与函数](07-expressions-and-functions.md)

## 查看类型声明

`DataType[T].String()` 返回 ClickHouse 的类型写法，`.TypeInfo()` 返回公开的类型元数据。用 `ParseTypeInfo(decl string) (TypeInfo, error)` 查看服务器元数据中的类型声明，再用 `DataTypeFromInfo[T](info)` 把声明和选定的 Go 类型关联起来。调用时必须选一个解码器能填充的 Go 类型。用无效类型构建查询或 DDL 语句时，会报告构造函数返回的错误。

| 查看内容 | 方法 |
| --- | --- |
| 类型标识和分类 | `String`、`Valid`、`Kind`、`Equal`、`IsNullable`、`IsNumeric` |
| 标量属性 | `Precision`、`Scale`、`Timezone`、`FixedLen`、`QBitDim` |
| 子类型 | `Elem`、`Key`、`Value`、`TupleFields`、`Variants`、`AggFunc`、`AggArgs` |
| 类型包装 | `UnwrapStorage` 去掉存储类型的包装。`UnwrapValue` 还会去掉允许 NULL 的包装。 |

```go id="ch05-typed-json" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/MunMunMiao/go-ckom"
)

func main() {
	builder := ckom.NewTableBuilder("events", ckom.NewMemory())
	payload := ckom.AddColumn(builder, ckom.Column("data",
		ckom.JSON(ckom.JSONHintPath("commit.collection", ckom.String()))))
	events := builder.Build()

	collection := ckom.As(ckom.JSONPathExpr[string](payload, "commit.collection"), "collection")
	query, err := ckom.From(events).Select1(collection).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(query.Statement)
}
```
