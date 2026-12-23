package schema

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// Clean, zero-stutter ClickHouse column and parameter type descriptor constructors.
// Every constructor returns cktype.Type[T] carrying the canonical ClickHouse SQL type name.

func String() cktype.Type[string] { return cktype.NewType[string]("String") }

func FixedString(n int) cktype.Type[string] {
	return cktype.NewType[string](fmt.Sprintf("FixedString(%d)", n))
}

func Bool() cktype.Type[bool] { return cktype.NewType[bool]("Bool") }

func Int8() cktype.Type[int8]            { return cktype.NewType[int8]("Int8") }
func Int16() cktype.Type[int16]          { return cktype.NewType[int16]("Int16") }
func Int32() cktype.Type[int32]          { return cktype.NewType[int32]("Int32") }
func Int64() cktype.Type[int64]          { return cktype.NewType[int64]("Int64") }
func Int128() cktype.Type[cktype.Int128] { return cktype.NewType[cktype.Int128]("Int128") }
func Int256() cktype.Type[cktype.Int256] { return cktype.NewType[cktype.Int256]("Int256") }

func UInt8() cktype.Type[uint8]            { return cktype.NewType[uint8]("UInt8") }
func UInt16() cktype.Type[uint16]          { return cktype.NewType[uint16]("UInt16") }
func UInt32() cktype.Type[uint32]          { return cktype.NewType[uint32]("UInt32") }
func UInt64() cktype.Type[uint64]          { return cktype.NewType[uint64]("UInt64") }
func UInt128() cktype.Type[cktype.UInt128] { return cktype.NewType[cktype.UInt128]("UInt128") }
func UInt256() cktype.Type[cktype.UInt256] { return cktype.NewType[cktype.UInt256]("UInt256") }

func Float32() cktype.Type[float32]          { return cktype.NewType[float32]("Float32") }
func Float64() cktype.Type[float64]          { return cktype.NewType[float64]("Float64") }
func BFloat16() cktype.Type[cktype.BFloat16] { return cktype.NewType[cktype.BFloat16]("BFloat16") }

func Decimal(p, s uint8) cktype.Type[cktype.Decimal] {
	return cktype.NewType[cktype.Decimal](fmt.Sprintf("Decimal(%d, %d)", p, s))
}

func Decimal32(s uint8) cktype.Type[cktype.Decimal] {
	return cktype.NewType[cktype.Decimal](fmt.Sprintf("Decimal32(%d)", s))
}

func Decimal64(s uint8) cktype.Type[cktype.Decimal] {
	return cktype.NewType[cktype.Decimal](fmt.Sprintf("Decimal64(%d)", s))
}

func Decimal128(s uint8) cktype.Type[cktype.Decimal] {
	return cktype.NewType[cktype.Decimal](fmt.Sprintf("Decimal128(%d)", s))
}

func Decimal256(s uint8) cktype.Type[cktype.Decimal] {
	return cktype.NewType[cktype.Decimal](fmt.Sprintf("Decimal256(%d)", s))
}

func Date() cktype.Type[cktype.Date]     { return cktype.NewType[cktype.Date]("Date") }
func Date32() cktype.Type[cktype.Date32] { return cktype.NewType[cktype.Date32]("Date32") }

func DateTime(tz ...string) cktype.Type[time.Time] {
	if len(tz) == 0 {
		return cktype.NewType[time.Time]("DateTime")
	}
	if len(tz) > 1 {
		return cktype.NewType[time.Time]("DateTime(invalid_multiple_timezones)")
	}
	return cktype.NewType[time.Time](fmt.Sprintf("DateTime(%s)", chtype.QuoteTypeLiteral(tz[0])))
}

func formatDateTime64SQL(p uint8, tz []string) string {
	if len(tz) == 0 {
		return fmt.Sprintf("DateTime64(%d)", p)
	}
	if len(tz) > 1 {
		return fmt.Sprintf("DateTime64(%d, invalid_multiple_timezones)", p)
	}
	return fmt.Sprintf("DateTime64(%d, %s)", p, chtype.QuoteTypeLiteral(tz[0]))
}

// DateTime64 binds ClickHouse DateTime64(p[, tz]) to Go time.Time (validating 1900..2299
// without UnixNano overflow).
func DateTime64(p uint8, tz ...string) cktype.Type[time.Time] {
	return cktype.NewType[time.Time](formatDateTime64SQL(p, tz))
}

// DateTime64Ticks binds ClickHouse DateTime64(p[, tz]) to GC-free cktype.Ticks64.
func DateTime64Ticks(p uint8, tz ...string) cktype.Type[cktype.Ticks64] {
	return cktype.NewType[cktype.Ticks64](formatDateTime64SQL(p, tz))
}

func UUID() cktype.Type[cktype.UUID] { return cktype.NewType[cktype.UUID]("UUID") }
func IPv4() cktype.Type[netip.Addr]  { return cktype.NewType[netip.Addr]("IPv4") }
func IPv6() cktype.Type[netip.Addr]  { return cktype.NewType[netip.Addr]("IPv6") }

// EnumMember defines one label=value pair inside Enum8 or Enum16.
type EnumMember struct {
	Name  string
	Value int16
}

func formatEnumSQL(kind string, members []EnumMember) string {
	if len(members) == 0 {
		return kind + "()"
	}
	parts := make([]string, len(members))
	for i, m := range members {
		parts[i] = fmt.Sprintf("%s = %d", chtype.QuoteTypeLiteral(m.Name), m.Value)
	}
	return fmt.Sprintf("%s(%s)", kind, strings.Join(parts, ", "))
}

func Enum8(members ...EnumMember) cktype.Type[string] {
	return cktype.NewType[string](formatEnumSQL("Enum8", members))
}

func Enum16(members ...EnumMember) cktype.Type[string] {
	return cktype.NewType[string](formatEnumSQL("Enum16", members))
}

// Nullable wraps inner in ClickHouse Nullable(T) mapped to 2-state cktype.Nullable[T].
func Nullable[T any](inner cktype.Type[T]) cktype.Type[cktype.Nullable[T]] {
	return cktype.NewType[cktype.Nullable[T]](fmt.Sprintf("Nullable(%s)", inner.SQL()))
}

func LowCardinality[T any](inner cktype.Type[T]) cktype.Type[T] {
	return cktype.NewType[T](fmt.Sprintf("LowCardinality(%s)", inner.SQL()))
}

func Array[T any](elem cktype.Type[T]) cktype.Type[[]T] {
	return cktype.NewType[[]T](fmt.Sprintf("Array(%s)", elem.SQL()))
}

func Map[K comparable, V any](k cktype.Type[K], v cktype.Type[V]) cktype.Type[map[K]V] {
	return cktype.NewType[map[K]V](fmt.Sprintf("Map(%s, %s)", k.SQL(), v.SQL()))
}

func JSON(opts ...string) cktype.Type[cktype.JSONDoc] {
	if len(opts) == 0 {
		return cktype.NewType[cktype.JSONDoc]("JSON")
	}
	return cktype.NewType[cktype.JSONDoc](fmt.Sprintf("JSON(%s)", strings.Join(opts, ", ")))
}

func Variant(types ...cktype.AnyType) cktype.Type[cktype.Variant] {
	parts := make([]string, len(types))
	for i, t := range types {
		if t != nil {
			parts[i] = t.SQL()
		}
	}
	return cktype.NewType[cktype.Variant](fmt.Sprintf("Variant(%s)", strings.Join(parts, ", ")))
}

func Dynamic(maxTypes ...int) cktype.Type[cktype.Dynamic] {
	if len(maxTypes) == 0 {
		return cktype.NewType[cktype.Dynamic]("Dynamic")
	}
	if len(maxTypes) > 1 {
		return cktype.NewType[cktype.Dynamic]("Dynamic(invalid_multiple_args)")
	}
	return cktype.NewType[cktype.Dynamic](fmt.Sprintf("Dynamic(max_types=%d)", maxTypes[0]))
}

// TupleFieldSpec defines one named field inside NamedTuple or Nested types.
type TupleFieldSpec struct {
	Name string
	Type cktype.AnyType
}

func formatTupleElemsSQL(elems []cktype.AnyType) string {
	if len(elems) == 0 {
		return "Tuple()"
	}
	parts := make([]string, len(elems))
	for i, e := range elems {
		if e == nil || !e.Valid() {
			return "Tuple(invalid_empty_element)"
		}
		parts[i] = e.SQL()
	}
	return fmt.Sprintf("Tuple(%s)", strings.Join(parts, ", "))
}

func formatNamedFieldsSQL(kind string, fields []TupleFieldSpec) string {
	if len(fields) == 0 {
		return kind + "()"
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		if f.Name == "" {
			return kind + "(invalid_empty_field_name)"
		}
		if f.Type == nil || !f.Type.Valid() {
			return kind + "(invalid_empty_field_type)"
		}
		name := f.Name
		if sqllex.ValidateIdentifier(name) != nil {
			q, err := sqllex.QuoteBacktick(name)
			if err != nil {
				return kind + "(invalid_field_name)"
			}
			name = q
		}
		parts[i] = name + " " + f.Type.SQL()
	}
	return fmt.Sprintf("%s(%s)", kind, strings.Join(parts, ", "))
}

// Tuple constructs an unnamed ClickHouse `Tuple(T1, T2, ...)` mapped to []any.
func Tuple(elems ...cktype.AnyType) cktype.Type[[]any] {
	return cktype.NewType[[]any](formatTupleElemsSQL(elems))
}

// TupleType constructs an unnamed ClickHouse `Tuple(T1, T2, ...)` mapped to caller Go struct T.
func TupleType[T any](elems ...cktype.AnyType) cktype.Type[T] {
	return cktype.NewType[T](formatTupleElemsSQL(elems))
}

// NamedTuple constructs a named ClickHouse `Tuple(name1 T1, name2 T2, ...)` mapped to []any.
func NamedTuple(fields ...TupleFieldSpec) cktype.Type[[]any] {
	return cktype.NewType[[]any](formatNamedFieldsSQL("Tuple", fields))
}

// NamedTupleType constructs a named ClickHouse `Tuple(name1 T1, ...)` mapped to caller Go struct T.
func NamedTupleType[T any](fields ...TupleFieldSpec) cktype.Type[T] {
	return cktype.NewType[T](formatNamedFieldsSQL("Tuple", fields))
}

// Nested constructs ClickHouse `Nested(name1 T1, name2 T2, ...)` mapped to []any.
func Nested(fields ...TupleFieldSpec) cktype.Type[[]any] {
	return cktype.NewType[[]any](formatNamedFieldsSQL("Nested", fields))
}

// NestedType constructs ClickHouse `Nested(name1 T1, ...)` mapped to caller Go slice []T.
func NestedType[T any](fields ...TupleFieldSpec) cktype.Type[[]T] {
	return cktype.NewType[[]T](formatNamedFieldsSQL("Nested", fields))
}

// Geo type constructors.

func Point() cktype.Type[cktype.Point]                     { return cktype.NewType[cktype.Point]("Point") }
func Ring() cktype.Type[cktype.Ring]                       { return cktype.NewType[cktype.Ring]("Ring") }
func LineString() cktype.Type[cktype.LineString]           { return cktype.NewType[cktype.LineString]("LineString") }
func MultiPoint() cktype.Type[cktype.MultiPoint]           { return cktype.NewType[cktype.MultiPoint]("MultiPoint") }
func MultiLineString() cktype.Type[cktype.MultiLineString] { return cktype.NewType[cktype.MultiLineString]("MultiLineString") }
func Polygon() cktype.Type[cktype.Polygon]                 { return cktype.NewType[cktype.Polygon]("Polygon") }
func MultiPolygon() cktype.Type[cktype.MultiPolygon]       { return cktype.NewType[cktype.MultiPolygon]("MultiPolygon") }
func Geometry() cktype.Type[cktype.Geometry]               { return cktype.NewType[cktype.Geometry]("Geometry") }

// QBit constructs ClickHouse `QBit(elem, dim)` mapped to cktype.QBit[T].
func QBit[T cktype.QBitElement](elem cktype.Type[T], dim int) cktype.Type[cktype.QBit[T]] {
	return cktype.NewType[cktype.QBit[T]](fmt.Sprintf("QBit(%s, %d)", elem.SQL(), dim))
}

func formatAggParam(v any) string {
	switch p := v.(type) {
	case string:
		return chtype.QuoteTypeLiteral(p)
	case float64:
		return strconv.FormatFloat(p, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(p), 'g', -1, 32)
	default:
		return fmt.Sprint(p)
	}
}

// AggregateFunction constructs ClickHouse `AggregateFunction(fn[(params...)][, argTypes...])`
// mapped to cktype.AggState[T] for AggregatingMergeTree state columns.
func AggregateFunction[T any](fn string, params []any, argTypes ...cktype.AnyType) cktype.Type[cktype.AggState[T]] {
	head := fn
	if len(params) > 0 {
		pStrs := make([]string, len(params))
		for i, p := range params {
			pStrs[i] = formatAggParam(p)
		}
		head = fmt.Sprintf("%s(%s)", fn, strings.Join(pStrs, ", "))
	}
	parts := make([]string, 0, 1+len(argTypes))
	parts = append(parts, head)
	for _, a := range argTypes {
		if a != nil {
			parts = append(parts, a.SQL())
		}
	}
	return cktype.NewType[cktype.AggState[T]](fmt.Sprintf("AggregateFunction(%s)", strings.Join(parts, ", ")))
}

// SimpleAggregateFunction constructs ClickHouse `SimpleAggregateFunction(fn, arg)`.
func SimpleAggregateFunction[T any](fn string, arg cktype.Type[T]) cktype.Type[T] {
	return cktype.NewType[T](fmt.Sprintf("SimpleAggregateFunction(%s, %s)", fn, arg.SQL()))
}
