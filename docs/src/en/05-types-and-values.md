# Types and values

ClickHouse column and parameter type descriptors (`cktype.Type[T]`) are constructed in `schema` (`schema.String()`, `schema.Decimal(20, 5)`, `schema.DateTime64(3, "UTC")`) so there is zero `Type` suffix stuttering. Exact Go value representations live in Layer 1 (`cktype`), independent of SQL ASTs, transports, and `database/sql`. Every `cktype` value implements `Scan(any) error` and `SQLValue() (any, error)` via duck typing.

## Scalar types

| Descriptor in `schema` | Go value type `T` |
| --- | --- |
| `Int8()`, `Int16()`, `Int32()`, `Int64()` | `int8`, `int16`, `int32`, `int64` |
| `UInt8()`, `UInt16()`, `UInt32()`, `UInt64()` | `uint8`, `uint16`, `uint32`, `uint64` |
| `Int128()`, `Int256()`, `UInt128()`, `UInt256()` | `cktype.Int128`, `cktype.Int256`, `cktype.UInt128`, `cktype.UInt256` |
| `Float32()`, `Float64()` | `float32`, `float64` |
| `BFloat16()` | `cktype.BFloat16` (`BFloat16FromBits`, `BFloat16FromFloat32`, `.Bits()`, `.Float32()`) |
| `Bool()` | `bool` |
| `String()`, `FixedString(n int)` | `string` (fixed width counts bytes; shorter binary inputs are zero-padded and wider inputs fail) |
| `UUID()` | `cktype.UUID` (`NewUUID`, `NewUUIDv7`, `ParseUUID`, `MustParseUUID`; RFC byte order in Go, 64-bit lane-swapped on ClickHouse wire) |
| `IPv4()`, `IPv6()` | `netip.Addr` |

Wide integers store two or four `uint64` limbs in least-significant-first order (two's complement for signed values) with checked `*FromBigInt`, `*FromInt64`/`*FromUint64`, and `Parse*` constructors.

## Exact decimals

`schema.Decimal(p, s)`, `Decimal32(s)`, `Decimal64(s)`, `Decimal128(s)`, and `Decimal256(s)` all bind to `cktype.Decimal`. Precision must be in `1..76` and scale in `0..p`.

Internally, `cktype.Decimal` uses a 3-tier representation — inline `int64`, inline 2-limb `Int128`, and owned `*big.Int` — keeping `Decimal(20, 5)` and `Decimal128` heap-allocation-free in columnar slices. Construct values cleanly with:

- `cktype.ParseDecimal(s)` / `MustParseDecimal(s)`
- `cktype.ParseDecimalStrict(text, prec, scale)` / `MustDecimalStrict(text, prec, scale)` (checks declared precision and scale)
- `cktype.DecimalFromUnscaledInt64(unscaled, prec, scale)`, `DecimalFromUnscaledInt128`, `DecimalFromUnscaledBigInt` (explicit unscaled integer naming prevents scale-magnitude ambiguity and checks overflow strictly)
- `cktype.NewDecimal(coef, scale)` / `DecimalFromBigInt(coef, scale)`

`cktype.NewDecimalSpec(precision, scale)` validates binary storage bounds and requires exact rescaling unless you explicitly call `Quantize` or `Quo` with a `cktype.RoundingMode` (`RoundHalfAwayFromZero`, `RoundHalfEven`, `RoundTowardZero`, `RoundFloor`, `RoundCeil`, `RoundExact`).

## Dates, instants, and clock values

| Descriptor in `schema` | Go value type `T` | Notes |
| --- | --- | --- |
| `Date()` | `cktype.Date` | Unsigned 16-bit days since `1970-01-01` (`NewDate`, `ParseDate`, `DateFromTime`). |
| `Date32()` | `cktype.Date32` | Signed 32-bit days (`1900–2299` portable default; pass `cktype.WithWideDateRange()` for full range). |
| `DateTime(tz ...string)` | `time.Time` | Second precision with optional IANA timezone. |
| `DateTime64(p uint8, tz ...string)` | `time.Time` | Sub-second precision `0..9`. Wire formatting (`cktype.FormatTime64Param`) avoids `time.Time.UnixNano()` overflow and validates `[1900-01-01, 2299-12-31]`. |
| `DateTime64Ticks(p uint8, tz ...string)` | `cktype.Ticks64` | GC-free raw int64 ticks (`cktype.Ticks64FromTime`), ideal for zero-copy `ColTicks` / `AppendTicks`. |

`cktype` also provides standalone `cktype.DateTime64` (ticks + precision + location), `cktype.Time`, and `cktype.Time64` value types with binary codecs and specs (`DateTime64Spec`, `Time64Spec`) for low-level wire processing.

## Nullable vs Optional and enums

go-ckom v2 separates SQL nullability from 3-state insert omission:

| Type | States | Constructors | Use |
| --- | --- | --- | --- |
| `cktype.Nullable[T]` (2-state) | `Valid == false` (NULL) · `Valid == true` (`Val`) | `cktype.SomeNullable(v)`, `cktype.NullValue[T]()`, `cktype.NullableFromPtr(p)` | Returned by `schema.Nullable(inner)`, `expr.Nullable(col)`, `expr.JSONPath`, `expr.NullIf`, `expr.SafeDivideDecimal`, `expr.TryCast[U]`. Zero ambiguity between unset and NULL. |
| `cktype.Optional[T]` / `cktype.Option[T]` (3-state) | `Unset` · `NullState` · `Present` | `cktype.None[T]()`, `cktype.Null[T]()`, `cktype.Some(v)`, `cktype.OptFromPtr(p)` | Used with `col.SetOptional(opt)` and JSON/generated insert rows (`json:"qty,omitzero"`) to distinguish omitting a column (`DEFAULT`) from explicit SQL `NULL` or a zero value. |

`schema.LowCardinality(inner)` preserves the inner Go type `T`. `schema.Enum8(members...)` and `schema.Enum16(members...)` bind to `string` using `schema.EnumMember{Name: "open", Value: 2}`, validating signed width (`-128..127` / `-32768..32767`) and escaping labels independently.

The support-tickets example uses `Enum8` columns and typed `JSONPath` extraction. [Support tickets example](../../../examples/support-tickets/README.md)

<!-- docgen:example name="support-tickets" -->

## JSON columns and paths

`schema.JSON(opts...)` maps ClickHouse's native `JSON` type to `cktype.JSONDoc`. Construct values with `cktype.ParseJSONDoc(raw, opts...)` (`WithMaxJSONBytes`, `WithMaxJSONDepth`; defaults 16 MiB and 128 levels) and decode locally with `cktype.JSONAs[T](doc)`.

For SQL projections, `expr.JSONPath[U](doc, targetType, segments...)` takes variadic path segments and returns `Expr[cktype.Nullable[U]]`. Variadic segments cleanly disambiguate nested objects from flat dotted keys (such as OpenTelemetry attributes):

```text
expr.JSONPath(payload, schema.Int64(), "attributes", "http.response.status_code")
  => `payload`.`attributes`.`http.response.status_code`.:Int64
```

Use `expr.JSONSubobject(doc, segments...)` to extract a nested subobject (`doc.^`seg``) as `Expr[cktype.JSONDoc]`.

The Bluesky example projects hinted paths, dynamic string subtypes via `expr.JSONPath`, and full commit subobjects via `expr.JSONSubobject`. [Bluesky events example](../../../examples/bluesky-events/README.md)

<!-- docgen:example name="bluesky-events" -->

## Arrays and maps

| Descriptor in `schema` | Go value type `T` | Helpers |
| --- | --- | --- |
| `schema.Array(elem)` | `[]T` | `expr.Has`, `expr.ArrayConcat`, `expr.ArraySort`, `expr.ArrayFold`, `query.ArrayElem` |
| `schema.Map(k, v)` | `map[K]V` | `expr.MapAt`, `expr.MapContains`; `cktype.MapEntry[K, V]`, `EntriesToMap`, `MapToEntries` when preserving wire entry order or duplicates |

The dynamic-signals example pairs `expr.MapContains` with `expr.MapAt` to distinguish absent map keys from explicit zero scores. [Dynamic signals example](../../../examples/dynamic-signals/README.md)

<!-- docgen:example name="dynamic-signals" -->

## Tagged, aggregate, spatial, and vector values

| Descriptor in `schema` | Go value type `T` | Notes |
| --- | --- | --- |
| `schema.Variant(types...)` | `cktype.Variant` | Tagged union (`NewVariant`, `NullVariant`, `VariantAs[T]`); extract in SQL with `expr.ExtractType(col, typ)`. |
| `schema.Dynamic(maxTypes...)` | `cktype.Dynamic` | Dynamic tagged column (`NewDynamic`, `NullDynamic`, `DynamicAs[T]`); extract in SQL with `expr.ExtractType(col, typ)`. |
| `schema.SimpleAggregateFunction(fn, arg)` | `T` | Stores the finalized Go type `T`. |
| `schema.AggregateFunction[T](fn, params, argTypes...)` | `cktype.AggState[T]` | Stores an opaque aggregate state tied to its signature. `expr.Merge(col)` derives `<fn>Merge` and fails fast in `ToSQL()` on ClickHouse Code 43 mismatches. |
| `schema.QBit[E](elem, dim, stride...)` | `cktype.QBit[E]` | Quantized vector column (`int8`, `cktype.BFloat16`, `float32`, `float64`); query with `expr.CosineDistanceTransposed`. |
| Custom / Geometry | `cktype.NewType[T](sql)` | `cktype.Point`, `Ring`, `LineString`, `MultiLineString`, `Polygon`, `MultiPolygon`, `Geometry`, `GeometryAs[T]`. |

## Inspect a type descriptor

Every `cktype.Type[T]` implements `cktype.AnyType` exposing `.SQL() string` and `.Valid() bool`. Use `cktype.NewType[T](canonicalSQL)` when targeting a specialized ClickHouse type not covered by a dedicated constructor in `schema`.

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
