# Types and values

Choose a `ckom.DataType[T]` for each column or typed parameter. It describes the ClickHouse declaration and gives Go the value type `T` for writes and typed reads. The `cktype` package supplies representations for values that need exact precision, explicit nullability, or ClickHouse-specific structure.

## Scalar types

| Constructors in `ckom` | Go value |
| --- | --- |
| `Int8()`, `Int16()`, `Int32()`, `Int64()` | `int8`, `int16`, `int32`, `int64` |
| `UInt8()`, `UInt16()`, `UInt32()`, `UInt64()` | `uint8`, `uint16`, `uint32`, `uint64` |
| `Int128()`, `Int256()`, `UInt128()`, `UInt256()` | `cktype.Int128`, `cktype.Int256`, `cktype.UInt128`, `cktype.UInt256` |
| `Float32()`, `Float64()` | `float32`, `float64` |
| `BFloat16()` | `cktype.BFloat16` stores the 16-bit representation. Construct it with `BFloat16FromBits` or `BFloat16FromFloat32` and read it with `.Bits()` or `.Float32()`. |
| `Bool()` | `bool` |
| `String()`, `FixedString(length int)` | `string`. The fixed width counts bytes. The binary encoder pads shorter values with zero bytes and rejects values that exceed the width. |
| `UUID()` | `cktype.UUID` |
| `IPv4()`, `IPv6()` | `netip.Addr`. Match the address to the column family. |

Wide integers hold two or four `uint64` limbs in least-significant-first order. Signed values use two's complement. The binary forms encode each limb little-endian. Convert with `BigInt()` or use the checked `*FromBigInt` constructors and `ParseInt128`, `ParseInt256`, `ParseUInt128`, or `ParseUInt256`. JSON marshaling emits the exact integer as a string. Unmarshaling accepts a quoted integer or a bare JSON integer, with range checks.

`cktype.NewUUID()` generates a v4 UUID, `NewUUIDv7()` generates v7, and `ParseUUID` parses text. `Bytes()` and `UUIDFromBytes` use RFC byte order. `AppendClickHouseBinary` and `ReadUUIDClickHouseBinary` use ClickHouse wire order, which reverses the bytes within each 64-bit lane.

## Exact decimals

`Decimal(precision, scale uint8)` and `Decimal32(scale uint8)`, `Decimal64(scale uint8)`, `Decimal128(scale uint8)`, and `Decimal256(scale uint8)` all use `cktype.Decimal`. Precision must be from 1 to 76, and scale must be between zero and precision. The width-specific constructors have precision 9, 18, 38, and 76 respectively. Build a value from text with `cktype.ParseDecimal`, from a coefficient with `NewDecimal` or `DecimalFromBigInt`, or through exact arithmetic on Decimal values. JSON encodes the value as decimal text in a string and accepts either a string or a JSON number on input.

`cktype.NewDecimalSpec(precision, scale uint8)` validates a binary decimal declaration. `DecimalSpec` exposes `Validate`, `ByteWidth`, `AppendBinary`, and `ReadBinary`. Its encoder requires exact conversion to the column scale and rejects coefficients outside the declared precision. Apply `Quantize` or `Quo` with an explicit `RoundingMode` when the application needs rounding.

| `cktype.RoundingMode` | Rule |
| --- | --- |
| `RoundHalfAwayFromZero` | Round to nearest, with ties away from zero. |
| `RoundHalfEven` | Round to nearest, with ties to an even coefficient. |
| `RoundTowardZero` | Truncate toward zero. |
| `RoundFloor` | Round toward negative infinity. |
| `RoundCeil` | Round toward positive infinity. |
| `RoundExact` | Return an error if reducing the scale would discard a nonzero digit. |

`fn.SumDecimal` uses the input's Decimal metadata and casts the SQL result to a Decimal with the original scale and precision widened to at least 38, up to 76. For example, summing `Decimal(20, 5)` produces `Decimal(38, 5)` and decodes as `cktype.Decimal`. Provide type metadata when the input is a custom expression. [Quickstart](02-quickstart.md)

## Dates, instants, and clock values

| Constructor in `ckom` | Go value and interpretation |
| --- | --- |
| `Date()` | `cktype.Date` counts unsigned 16-bit days since 1970-01-01. Use `NewDate`, `ParseDate`, or `DateFromTime`. |
| `Date32()` | `cktype.Date32` counts signed 32-bit days. The default constructors and readers use the portable 1900–2299 range. Pass `WithWideDateRange()` to the value constructors or `ReadDate32Binary` for the full signed day count. Check server support separately. |
| `DateTime(tz ...string)` | `time.Time` with second precision. Supply up to one timezone name in the column declaration. |
| `DateTime64(precision uint8, tz ...string)` | `cktype.DateTime64` stores signed epoch ticks, precision from 0 to 9, and a display location. Supply up to one timezone name in the column declaration. |
| `Time()` | `cktype.Time` stores a signed clock value or duration in seconds up to ±999:59:59. Use `NewTime` or `ParseTime`. |
| `Time64(precision uint8)` | `cktype.Time64` stores signed ticks at precision 0 to 9. Use `NewTime64` or `ParseTime64`. `Time64Spec{Precision: p}` reads and writes binary values with exact rescaling. |

Use `cktype.NewDateTime64` with a `time.Time`, `ParseDateTime64` with text, or `DateTime64FromTicks` with ticks. `WithLocation(loc)` sets the display location and interprets input without an offset in that location. The default is UTC. Sub-tick precision is normally dropped toward the earlier instant. `WithExactSubseconds()` rejects a value that needs that truncation. `WithWideRange()` allows the full signed tick range at the given precision. `DateTime64Spec` carries `Precision`, `Location`, and `WideRange` for binary reads and writes. Its encoder requires exact rescaling.

The `Time` and `Time64` values carry no timezone. Confirm server support and settings before using their ClickHouse column types. [Compatibility and benchmarks](20-compatibility-and-benchmarks.md)

## Nullable values and enums

`Nullable(inner)` returns `DataType[cktype.Option[T]]`. Use `State()` to distinguish omission from an explicit SQL NULL. `Get()` returns the value and whether it is present. The type parser rejects `Nullable` around Array, Map, Tuple, Nested, Variant, Dynamic, or another Nullable. To store an array of nullable elements, apply `Nullable` to the element type.

| State | Constructor | Meaning |
| --- | --- | --- |
| `Unset` | `cktype.None[T]()` or the zero Go value | Omitted input. An insert path that supports defaults can use it to request the column's default. |
| `NullState` | `cktype.Null[T]()` | Explicit NULL. |
| `Present` | `cktype.Some(v)` | A value, including a zero value such as `0` or `""`. |

`OptFromPtr(p)` maps a nil pointer to explicit null and copies the value of a non-nil pointer. For JSON struct fields, use a tag such as `json:"assignee,omitzero"`. It omits unset options and keeps explicit null and present values. Marshaling an unset option directly returns an error. [Inserts and batches](09-inserts-and-batches.md)

`LowCardinality(inner)` keeps the Go value type of the inner declaration. Use `Enum8` or `Enum16` for string labels, and `Enum8As[S]` or `Enum16As[S]` for a named string type. Declare members with `EnumMember{Label: "open", Value: 2}`. Labels must be nonempty and unique, and values must be unique and fit the signed width, from −128 to 127 for `Enum8` or −32768 to 32767 for `Enum16`. Pass the label as the Go value and use one of the declared labels when writing it.

The support queue example models status and priority as `Enum8`, validates the email at its input boundary, and projects a typed JSON plan field. [Support tickets example](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

## JSON columns and paths

`JSON(opts ...JSONOption)` maps ClickHouse's JSON type to `cktype.JSONDoc`. Construct a document with `cktype.ParseJSONDoc(raw)`. It validates and copies one top-level object, rejects duplicate keys and invalid UTF-8, and retains the original bytes and number spellings. The zero value represents `{}`. The default limits are 16 MiB and 128 levels, configurable with `WithMaxJSONBytes` and `WithMaxJSONDepth`. Use `doc.Path("commit", "collection")` for local access to raw JSON values, or `cktype.JSONAs[T](doc)` to decode to a Go type with the standard JSON v2 decoder.

| Declaration option | Use |
| --- | --- |
| `JSONHintPath(path, typ)` | Declare a typed path such as `JSONHintPath("commit.collection", LowCardinality(String()))`. |
| `MaxDynamicPaths(n int)`, `MaxDynamicTypes(n int)` | Set the ClickHouse dynamic path and per-path type limits. |
| `SkipPath(path string)`, `SkipRegexp(pattern string)` | Declare a path or pattern to skip. |

Use the following expression builders for static paths. Path segments are checked as identifiers. Alias the resulting expression if you use it as a named output field.

| Expression | SQL operation |
| --- | --- |
| `JSONPathExpr[T](col, path, typ ...DataType[T])` | Select a native path. An exact hint on the column supplies type metadata when no explicit type is passed. |
| `JSONDynamicCastExpr(col, path, target)` | Select a Dynamic subtype with ClickHouse's `.:Type` syntax. Use a result type appropriate for missing or mismatched values. |
| `JSONHintCastExpr(col, path, target)` | Apply SQL `CAST` to a native path. |
| `JSONSubobjectExpr(col, path)` | Select a JSON subobject with the `^` prefix. The result is `Expr[cktype.JSONDoc]`. |
| `JSONMergedExpr[T](col, path, typ ...DataType[T])` | Select a merged path with the `@` prefix. |
| `JSONArrayExpr[T](col, path, elemTyp ...DataType[T])` | Add the `[]` array traversal suffix and return `Expr[[]T]`. |

The Bluesky example uses typed hints for event metadata, selects a Dynamic string subtype from a post record, and reads the complete commit subobject alongside the scalar fields. [Bluesky events example](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## Arrays, maps, tuples, and nested rows

| Constructor in `ckom` | Go value |
| --- | --- |
| `Array(elem)` | `[]T`. For nullable elements, use `Array(Nullable(elem))`. |
| `Map(key, value)` | `[]cktype.MapEntry[K, V]`. Entries have `Key` and `Value` fields. `K` must be comparable in Go and supported as a map key by ClickHouse. |
| `Tuple2(a, b)`, `Tuple3(a, b, c)`, `Tuple4(a, b, c, d)`, `Tuple5(a, b, c, d, e)` | `ckom.Pair`, `ckom.Triple`, `ckom.Quad`, and `ckom.Quint`, with fields `V1` through the final position. |
| `Nested(fields ...NestedField)` | `[]map[string]any`. Declare each named field with `Field(name, typ)` and supply values of the corresponding types. The insert builder can expand the nested rows to physical field arrays. A read returns each field as the Go type of its constructor, such as `uint64` or `[]string`. NULL is `nil`, a tuple is `[]any`, a map is `[]cktype.MapEntry[any, any]`, and an array whose elements are nullable, tuples, or maps is `[]any`. Over HTTP JSON, `Dynamic` and `Variant` fields return the plain value because the response has no type tag, and `NaN` or `Inf` arrives as null unless the query sets `output_format_json_quote_denormals = 1`. With `flatten_nested = 1`, the server reports a geometry field as its tuple form, so it returns `[]any`. |

Keep the entry slice when you need wire order or duplicate keys. `cktype.EntriesToMap(entries, policy)` converts to a Go map with a `MapCollisionPolicy` of `MapCollisionError`, `MapCollisionKeepFirst`, or `MapCollisionKeepLast`. `cktype.MapToEntries(m)` takes ordered key types and emits entries sorted by key.

The dynamic-signals example uses `Map(String(), Float64())`. It checks `fn.MapContains` before comparing the score, because ClickHouse's map lookup returns the value type's default for an absent key. [Dynamic signals example](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

## Tagged, aggregate, spatial, and vector values

| Constructor in `ckom` | Go representation and use |
| --- | --- |
| `Variant(members ...AnyDataType)` | `cktype.Variant` stores a tagged value from the declared alternatives or NULL. Construct it with `cktype.NewVariant(typeName, value)` or `NullVariant()`. Use `cktype.VariantAs[T](v, typeName)` to test the tag and extract the value. |
| `Dynamic(maxTypes ...int)` | `cktype.Dynamic` stores a tagged value or NULL and takes up to one `max_types` declaration argument. Use `cktype.NewDynamic`, `NullDynamic`, and `cktype.DynamicAs[T](v, typeName)`. |
| `SimpleAggregateFunction(fnName, val)` | Stores the Go type of `val`. Use it for a compatible aggregate that stores a value of the underlying type. |
| `AggregateFunction[T](signature, args ...AnyDataType)` | Stores `cktype.AggState[T]`. The state contains a function signature and an opaque payload. `T` denotes the result type after merging or finalizing. Match the function, parameters, and input types across creation and merge. If the wire codec cannot read the state, finalize it in SQL and select the resulting value. |
| `Point()`, `Ring()`, `LineString()`, `MultiLineString()`, `Polygon()`, `MultiPolygon()` | Use the corresponding `cktype` type. A point is a pair of finite `float64` coordinates. Rings and lines are slices of points, polygons are slices of rings, and multi-geometries are slices of their component geometry. |
| `QBit[T](elem DataType[T], dim int)` | The result uses `cktype.QBit[T]`. `QBitElement` allows `cktype.BFloat16`, `float32`, and `float64`. Use `cktype.NewQBit(values)` and match the vector length to the column dimension. |

For `Variant` and `Dynamic`, the tagged value exposes `Type()`, `Value()`, and `IsNull()`. The type tag matters when the same JSON shape could represent several alternatives. Native serialization support depends on the server release and format. [Compatibility and benchmarks](20-compatibility-and-benchmarks.md) · [Expressions and functions](07-expressions-and-functions.md)

## Inspect a type declaration

`DataType[T].String()` returns the ClickHouse spelling, and `.TypeInfo()` returns public metadata. Use `ParseTypeInfo(decl string) (TypeInfo, error)` to inspect a declaration from server metadata. `DataTypeFromInfo[T](info)` associates it with the Go type you choose. The caller must select a Go type that the decoder can populate. Constructor errors surface when an invalid type is used to build a query or DDL statement.

| Inspection | Methods |
| --- | --- |
| Identity and classification | `String`, `Valid`, `Kind`, `Equal`, `IsNullable`, `IsNumeric` |
| Scalar attributes | `Precision`, `Scale`, `Timezone`, `FixedLen`, `QBitDim` |
| Child types | `Elem`, `Key`, `Value`, `TupleFields`, `Variants`, `AggFunc`, `AggArgs` |
| Wrapper handling | `UnwrapStorage` removes storage wrappers. `UnwrapValue` also unwraps nullability. |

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
