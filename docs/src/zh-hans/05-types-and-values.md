# 类型与值

ClickHouse 列与参数的类型描述符（`cktype.Type[T]`）统一由 `schema` 构造（`schema.String()`、`schema.Decimal(20, 5)`、`schema.DateTime64(3, "UTC")`），彻底消除 `*Type` 后缀口吃。精确 Go 值表示位于 Layer 1（`cktype`），独立于 SQL AST、网络传输与 `database/sql`。所有 `cktype` 值类型均通过鸭子类型实现 `Scan(any) error` 与 `SQLValue() (any, error)`。

<!-- src:docs/src/en/05-types-and-values.md:cbf72abe -->

## 标量类型

| `schema` 描述符 | Go 值类型 `T` |
| --- | --- |
| `Int8()`、`Int16()`、`Int32()`、`Int64()` | `int8`、`int16`、`int32`、`int64` |
| `UInt8()`、`UInt16()`、`UInt32()`、`UInt64()` | `uint8`、`uint16`、`uint32`、`uint64` |
| `Int128()`、`Int256()`、`UInt128()`、`UInt256()` | `cktype.Int128`、`cktype.Int256`、`cktype.UInt128`、`cktype.UInt256` |
| `Float32()`、`Float64()` | `float32`、`float64` |
| `BFloat16()` | `cktype.BFloat16`（`BFloat16FromBits`、`BFloat16FromFloat32`、`.Bits()`、`.Float32()`） |
| `Bool()` | `bool` |
| `String()`、`FixedString(n int)` | `string`（固定宽度按字节计；二进制写入时不足补零、超长报错） |
| `UUID()` | `cktype.UUID`（`NewUUID`、`NewUUIDv7`、`ParseUUID`、`MustParseUUID`；Go 内存中为 RFC 字节序，ClickHouse 线协议中按 64 位字翻转） |
| `IPv4()`、`IPv6()` | `netip.Addr` |

宽整数以最低有效位在前的 2 个或 4 个 `uint64` limb 存储（有符号值采用补码），提供带边界检查的 `*FromBigInt`、`*FromInt64`/`*FromUint64` 与 `Parse*` 构造器。

## 精确十进制（Decimal）

`schema.Decimal(p, s)`、`Decimal32(s)`、`Decimal64(s)`、`Decimal128(s)` 与 `Decimal256(s)` 均绑定到 `cktype.Decimal`。精度须在 `1..76` 之间，小数位须在 `0..p` 之间。

`cktype.Decimal` 内部采用三档表示——内联 `int64`、内联双 limb `Int128` 与自有 `*big.Int`——使 `Decimal(20, 5)` 和 `Decimal128` 在列切片中保持零堆分配。常用构造方式：

- `cktype.ParseDecimal(s)` / `MustParseDecimal(s)`
- `cktype.ParseDecimalStrict(text, prec, scale)` / `MustDecimalStrict(text, prec, scale)`（按声明精度与小数位严格校验）
- `cktype.DecimalFromUnscaledInt64(unscaled, prec, scale)`、`DecimalFromUnscaledInt128`、`DecimalFromUnscaledBigInt`（显式无缩放整数命名，避免量级歧义并严格检查溢出）
- `cktype.NewDecimal(coef, scale)` / `DecimalFromBigInt(coef, scale)`

`cktype.NewDecimalSpec(precision, scale)` 负责二进制存储边界校验，默认要求无损缩放；需要舍入时显式调用 `Quantize` 或 `Quo` 并指定 `cktype.RoundingMode`（`RoundHalfAwayFromZero`、`RoundHalfEven`、`RoundTowardZero`、`RoundFloor`、`RoundCeil`、`RoundExact`）。

## 日期、时间戳与时钟值

| `schema` 描述符 | Go 值类型 `T` | 说明 |
| --- | --- | --- |
| `Date()` | `cktype.Date` | 自 `1970-01-01` 起的无符号 16 位天数（`NewDate`、`ParseDate`、`DateFromTime`）。 |
| `Date32()` | `cktype.Date32` | 有符号 32 位天数（默认可移植范围 `1900–2299`；传 `cktype.WithWideDateRange()` 启用宽范围）。 |
| `DateTime(tz ...string)` | `time.Time` | 秒级精度，支持可选 IANA 时区。 |
| `DateTime64(p uint8, tz ...string)` | `time.Time` | 亚秒级精度 `0..9`。线协议参数格式化（`cktype.FormatTime64Param`）禁用 `time.Time.UnixNano()` 防止溢出，并校验 `[1900-01-01, 2299-12-31]`。 |
| `DateTime64Ticks(p uint8, tz ...string)` | `cktype.Ticks64` | 零 GC 原始 int64 tick 值（`cktype.Ticks64FromTime`），适合零拷贝 `ColTicks` / `AppendTicks`。 |

`cktype` 同样保留独立的 `cktype.DateTime64`、`cktype.Time` 与 `cktype.Time64` 值类型及其二进制规格（`DateTime64Spec`、`Time64Spec`），供底层编解码使用。

## 2 态 `Nullable` vs 3 态 `Optional` 与枚举

go-ckom v2 明确区分 SQL 可空值与写入端 3 态省略语义：

| 类型 | 状态 | 构造器 | 适用场景 |
| --- | --- | --- | --- |
| `cktype.Nullable[T]`（2 态） | `Valid == false`（NULL） · `Valid == true`（`Val`） | `cktype.SomeNullable(v)`、`cktype.NullValue[T]()`、`cktype.NullableFromPtr(p)` | 用于 `schema.Nullable(inner)`、`expr.Nullable(col)`、`expr.JSONPath`、`expr.NullIf`、`expr.SafeDivideDecimal`、`expr.TryCast[U]`。彻底消除未设置与 NULL 的混淆。 |
| `cktype.Optional[T]` / `cktype.Option[T]`（3 态） | `Unset` · `NullState` · `Present` | `cktype.None[T]()`、`cktype.Null[T]()`、`cktype.Some(v)`、`cktype.OptFromPtr(p)` | 配合 `col.SetOptional(opt)` 以及 JSON/生成的写入结构体（`json:"qty,omitzero"`），明确区分省略列（`DEFAULT`）、显式 SQL `NULL` 与零值。 |

`schema.LowCardinality(inner)` 保持内部 Go 类型 `T` 不变。`schema.Enum8(members...)` 与 `schema.Enum16(members...)` 绑定到 `string`，成员用 `schema.EnumMember{Name: "open", Value: 2}` 声明，自动校验有符号位宽（`-128..127` / `-32768..32767`）并独立转义标签。

工单队列示例展示了 `Enum8` 列与类型化 `JSONPath` 提取。[工单示例](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

## JSON 列与路径

`schema.JSON(opts...)` 将 ClickHouse 原生 `JSON` 类型映射为 `cktype.JSONDoc`。使用 `cktype.ParseJSONDoc(raw, opts...)`（`WithMaxJSONBytes`、`WithMaxJSONDepth`；默认上限 16 MiB 与 128 层）构造文档，使用 `cktype.JSONAs[T](doc)` 本地解码。

SQL 投影使用变参 `expr.JSONPath[U](doc, targetType, segments...)`，返回 `Expr[cktype.Nullable[U]]`。变参段可清晰区分嵌套对象与带点键（如 OpenTelemetry 属性）：

```text
expr.JSONPath(payload, schema.Int64(), "attributes", "http.response.status_code")
  => `payload`.`attributes`.`http.response.status_code`.:Int64
```

使用 `expr.JSONSubobject(doc, segments...)` 提取嵌套子对象（``doc.^`seg` ``）为 `Expr[cktype.JSONDoc]`。

Bluesky 示例展示了提示路径、`expr.JSONPath` 动态字符串子类型以及 `expr.JSONSubobject` 完整子对象提取。[Bluesky 事件示例](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## 数组与映射

| `schema` 描述符 | Go 值类型 `T` | 辅助函数 |
| --- | --- | --- |
| `schema.Array(elem)` | `[]T` | `expr.Has`、`expr.ArrayConcat`、`expr.ArraySort`、`expr.ArrayFold`、`query.ArrayElem` |
| `schema.Map(k, v)` | `map[K]V` | `expr.MapAt`、`expr.MapContains`；需保留线协议顺序或重复键时使用 `cktype.MapEntry[K, V]`、`EntriesToMap`、`MapToEntries` |

动态信号示例将 `expr.MapContains` 与 `expr.MapAt` 配合使用，区分缺失键与显式 0 分。[动态信号示例](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

## 标签联合、聚合状态、空间与向量类型

| `schema` 描述符 | Go 值类型 `T` | 说明 |
| --- | --- | --- |
| `schema.Variant(types...)` | `cktype.Variant` | 标签联合体（`NewVariant`、`NullVariant`、`VariantAs[T]`）；SQL 中用 `expr.ExtractType(col, typ)` 提取。 |
| `schema.Dynamic(maxTypes...)` | `cktype.Dynamic` | 动态标签列（`NewDynamic`、`NullDynamic`、`DynamicAs[T]`）；SQL 中用 `expr.ExtractType(col, typ)` 提取。 |
| `schema.SimpleAggregateFunction(fn, arg)` | `T` | 直接存储最终 Go 类型 `T`。 |
| `schema.AggregateFunction[T](fn, params, argTypes...)` | `cktype.AggState[T]` | 存储带签名的不透明聚合状态。`expr.Merge(col)` 自动派生 `<fn>Merge` 并在 `ToSQL()` 阶段 fail-fast 拦截 ClickHouse Code 43 错配。 |
| `schema.QBit[E](elem, dim, stride...)` | `cktype.QBit[E]` | 量化向量列（`int8`、`cktype.BFloat16`、`float32`、`float64`）；配合 `expr.CosineDistanceTransposed` 查询。 |
| 自定义 / 几何类型 | `cktype.NewType[T](sql)` | `cktype.Point`、`Ring`、`LineString`、`MultiLineString`、`Polygon`、`MultiPolygon`、`Geometry`、`GeometryAs[T]`。 |

## 检查类型描述符

每个 `cktype.Type[T]` 都实现 `cktype.AnyType`，暴露 `.SQL() string` 与 `.Valid() bool`。需要 `schema` 尚未提供专用构造器的 ClickHouse 类型时，可直接调用 `cktype.NewType[T](canonicalSQL)`。

```go id="ch05-typed-json" kind="program"
package main

import (
	"fmt"
	"log"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type eventsTable struct {
	schema.Table[eventsTable, schema.CapPlain]
	Payload schema.Col[cktype.JSONDoc]
}

var events = schema.Define("events", func(t *eventsTable, d *schema.Def[schema.CapPlain]) {
	t.Payload = d.Col("payload", schema.JSON("max_dynamic_paths=64"))
	d.Engine(schema.Memory())
})

func main() {
	statusCode := expr.JSONPath(events.Payload, schema.Int64(), "attributes", "http.response.status_code").As("http_status")
	plan, err := query.From(events).Select(statusCode).ToSQL()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(plan.Statement)
}
```
