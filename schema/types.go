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

var (
	decCache = map[uint16]string{
		10<<8 | 2: "Decimal(10, 2)", 18<<8 | 2: "Decimal(18, 2)", 18<<8 | 4: "Decimal(18, 4)",
		18<<8 | 6: "Decimal(18, 6)", 18<<8 | 8: "Decimal(18, 8)", 20<<8 | 4: "Decimal(20, 4)",
		20<<8 | 5: "Decimal(20, 5)", 38<<8 | 4: "Decimal(38, 4)", 38<<8 | 6: "Decimal(38, 6)",
		38<<8 | 8: "Decimal(38, 8)", 38<<8 | 18: "Decimal(38, 18)",
	}
	nullCache = map[string]string{"String": "Nullable(String)", "Int64": "Nullable(Int64)", "UInt64": "Nullable(UInt64)", "Float64": "Nullable(Float64)", "Bool": "Nullable(Bool)"}
	arrCache  = map[string]string{"UInt8": "Array(UInt8)", "UInt64": "Array(UInt64)", "Int64": "Array(Int64)", "String": "Array(String)", "Float32": "Array(Float32)", "Float64": "Array(Float64)"}
)

func wrapT[T any](kind, inner string) cktype.Type[T] {
	return cktype.NewType[T](kind + "(" + inner + ")")
}
func decT(kind string, s uint8) cktype.Type[cktype.Decimal] {
	return wrapT[cktype.Decimal](kind, strconv.Itoa(int(s)))
}
func String() cktype.Type[string]            { return cktype.NewType[string]("String") }
func FixedString(n int) cktype.Type[string]  { return wrapT[string]("FixedString", strconv.Itoa(n)) }
func Bool() cktype.Type[bool]                { return cktype.NewType[bool]("Bool") }
func Int8() cktype.Type[int8]                { return cktype.NewType[int8]("Int8") }
func Int16() cktype.Type[int16]              { return cktype.NewType[int16]("Int16") }
func Int32() cktype.Type[int32]              { return cktype.NewType[int32]("Int32") }
func Int64() cktype.Type[int64]              { return cktype.NewType[int64]("Int64") }
func Int128() cktype.Type[cktype.Int128]     { return cktype.NewType[cktype.Int128]("Int128") }
func Int256() cktype.Type[cktype.Int256]     { return cktype.NewType[cktype.Int256]("Int256") }
func UInt8() cktype.Type[uint8]              { return cktype.NewType[uint8]("UInt8") }
func UInt16() cktype.Type[uint16]            { return cktype.NewType[uint16]("UInt16") }
func UInt32() cktype.Type[uint32]            { return cktype.NewType[uint32]("UInt32") }
func UInt64() cktype.Type[uint64]            { return cktype.NewType[uint64]("UInt64") }
func UInt128() cktype.Type[cktype.UInt128]   { return cktype.NewType[cktype.UInt128]("UInt128") }
func UInt256() cktype.Type[cktype.UInt256]   { return cktype.NewType[cktype.UInt256]("UInt256") }
func Float32() cktype.Type[float32]          { return cktype.NewType[float32]("Float32") }
func Float64() cktype.Type[float64]          { return cktype.NewType[float64]("Float64") }
func BFloat16() cktype.Type[cktype.BFloat16] { return cktype.NewType[cktype.BFloat16]("BFloat16") }
func Decimal(p, s uint8) cktype.Type[cktype.Decimal] {
	if cached, ok := decCache[uint16(p)<<8|uint16(s)]; ok {
		return cktype.NewType[cktype.Decimal](cached)
	}
	return wrapT[cktype.Decimal]("Decimal", strconv.Itoa(int(p))+", "+strconv.Itoa(int(s)))
}
func Decimal32(s uint8) cktype.Type[cktype.Decimal]  { return decT("Decimal32", s) }
func Decimal64(s uint8) cktype.Type[cktype.Decimal]  { return decT("Decimal64", s) }
func Decimal128(s uint8) cktype.Type[cktype.Decimal] { return decT("Decimal128", s) }
func Decimal256(s uint8) cktype.Type[cktype.Decimal] { return decT("Decimal256", s) }
func Date() cktype.Type[cktype.Date]                 { return cktype.NewType[cktype.Date]("Date") }
func Date32() cktype.Type[cktype.Date32]             { return cktype.NewType[cktype.Date32]("Date32") }
func UUID() cktype.Type[cktype.UUID]                 { return cktype.NewType[cktype.UUID]("UUID") }
func IPv4() cktype.Type[netip.Addr]                  { return cktype.NewType[netip.Addr]("IPv4") }
func IPv6() cktype.Type[netip.Addr]                  { return cktype.NewType[netip.Addr]("IPv6") }
func Nullable[T any](inner cktype.Type[T]) cktype.Type[cktype.Nullable[T]] {
	if cached, ok := nullCache[inner.SQL()]; ok {
		return cktype.NewType[cktype.Nullable[T]](cached)
	}
	return wrapT[cktype.Nullable[T]]("Nullable", inner.SQL())
}
func LowCardinality[T any](inner cktype.Type[T]) cktype.Type[T] {
	if inner.SQL() == "String" {
		return cktype.NewType[T]("LowCardinality(String)")
	}
	return wrapT[T]("LowCardinality", inner.SQL())
}
func Array[T any](elem cktype.Type[T]) cktype.Type[[]T] {
	if cached, ok := arrCache[elem.SQL()]; ok {
		return cktype.NewType[[]T](cached)
	}
	return wrapT[[]T]("Array", elem.SQL())
}
func Map[K comparable, V any](k cktype.Type[K], v cktype.Type[V]) cktype.Type[map[K]V] {
	return wrapT[map[K]V]("Map", k.SQL()+", "+v.SQL())
}
func QBit[T cktype.QBitElement](elem cktype.Type[T], dim int) cktype.Type[cktype.QBit[T]] {
	return wrapT[cktype.QBit[T]]("QBit", elem.SQL()+", "+strconv.Itoa(dim))
}

func formatDateTimeSQL(base string, prec int, tz []string) string {
	if len(tz) == 1 && tz[0] == "UTC" {
		switch prec {
		case -1:
			return "DateTime('UTC')"
		case 3:
			return "DateTime64(3, 'UTC')"
		case 6:
			return "DateTime64(6, 'UTC')"
		}
	}
	if len(tz) > 1 {
		return base + "(invalid_multiple_timezones)"
	}
	if prec >= 0 {
		if len(tz) == 1 {
			return base + "(" + strconv.Itoa(prec) + ", " + chtype.QuoteTypeLiteral(tz[0]) + ")"
		}
		return base + "(" + strconv.Itoa(prec) + ")"
	}
	if len(tz) == 1 {
		return base + "(" + chtype.QuoteTypeLiteral(tz[0]) + ")"
	}
	return base
}
func DateTime(tz ...string) cktype.Type[time.Time] {
	return cktype.NewType[time.Time](formatDateTimeSQL("DateTime", -1, tz))
}
func DateTime64(p uint8, tz ...string) cktype.Type[time.Time] {
	return cktype.NewType[time.Time](formatDateTimeSQL("DateTime64", int(p), tz))
}

// Ticks64 declares a ClickHouse DateTime64(p [, tz]) column bound to exact
// integer tick representation cktype.Ticks64 instead of time.Time.
func Ticks64(p uint8, tz ...string) cktype.Type[cktype.Ticks64] {
	return cktype.NewType[cktype.Ticks64](formatDateTimeSQL("DateTime64", int(p), tz))
}

type EnumMember struct {
	Name  string
	Value int16
}

func formatEnumSQL(kind string, members []EnumMember) string {
	var b strings.Builder
	b.WriteString(kind + "(")
	for i, m := range members {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(chtype.QuoteTypeLiteral(m.Name) + " = " + strconv.Itoa(int(m.Value)))
	}
	b.WriteByte(')')
	return b.String()
}
func Enum8(members ...EnumMember) cktype.Type[string] {
	return cktype.NewType[string](formatEnumSQL("Enum8", members))
}
func Enum16(members ...EnumMember) cktype.Type[string] {
	return cktype.NewType[string](formatEnumSQL("Enum16", members))
}
func JSON(opts ...string) cktype.Type[cktype.JSONDoc] {
	if len(opts) == 0 {
		return cktype.NewType[cktype.JSONDoc]("JSON")
	}
	return wrapT[cktype.JSONDoc]("JSON", strings.Join(opts, ", "))
}
func Variant(types ...cktype.AnyType) cktype.Type[cktype.Variant] {
	var b strings.Builder
	b.WriteString("Variant(")
	for i, t := range types {
		if i > 0 {
			b.WriteString(", ")
		}
		if t != nil {
			b.WriteString(t.SQL())
		}
	}
	b.WriteByte(')')
	return cktype.NewType[cktype.Variant](b.String())
}
func Dynamic(maxTypes ...int) cktype.Type[cktype.Dynamic] {
	switch len(maxTypes) {
	case 0:
		return cktype.NewType[cktype.Dynamic]("Dynamic")
	case 1:
		return wrapT[cktype.Dynamic]("Dynamic", "max_types="+strconv.Itoa(maxTypes[0]))
	default:
		return cktype.NewType[cktype.Dynamic]("Dynamic(invalid_multiple_args)")
	}
}
func AggregateFunction[T any](fn string, params []any, argTypes ...cktype.AnyType) cktype.Type[cktype.AggState[T]] {
	var b strings.Builder
	b.WriteString("AggregateFunction(" + fn)
	if len(params) > 0 {
		b.WriteByte('(')
		for i, v := range params {
			if i > 0 {
				b.WriteString(", ")
			}
			if s, ok := v.(string); ok {
				b.WriteString(chtype.QuoteTypeLiteral(s))
			} else {
				fmt.Fprint(&b, v)
			}
		}
		b.WriteByte(')')
	}
	for _, a := range argTypes {
		if a != nil {
			b.WriteString(", " + a.SQL())
		}
	}
	b.WriteByte(')')
	return cktype.NewType[cktype.AggState[T]](b.String())
}

// SimpleAggregateFunction declares a ClickHouse SimpleAggregateFunction(fn, T)
// column whose stored, inserted, and queried value has Go type T directly.
func SimpleAggregateFunction[T any](fn string, typ cktype.Type[T]) cktype.Type[T] {
	return wrapT[T]("SimpleAggregateFunction", fn+", "+typ.SQL())
}

// TupleField describes one named element in a ClickHouse named Tuple column.
type TupleField struct {
	Name string
	Type cktype.AnyType
}

// Tuple declares an unnamed ClickHouse Tuple(T1, T2, ...) column represented as []any.
func Tuple(types ...cktype.AnyType) cktype.Type[[]any] {
	var b strings.Builder
	b.WriteString("Tuple(")
	for i, t := range types {
		if i > 0 {
			b.WriteString(", ")
		}
		if t != nil {
			b.WriteString(t.SQL())
		}
	}
	b.WriteByte(')')
	return cktype.NewType[[]any](b.String())
}

// NamedTuple declares a named ClickHouse Tuple(name1 T1, name2 T2, ...) column
// represented as map[string]any (or scannable into a matching Go struct).
func NamedTuple(fields ...TupleField) cktype.Type[map[string]any] {
	var b strings.Builder
	b.WriteString("Tuple(")
	for i, f := range fields {
		if i > 0 {
			b.WriteString(", ")
		}
		if f.Name != "" {
			if sqllex.ValidateIdentifier(f.Name) == nil {
				b.WriteString(f.Name)
			} else {
				_ = sqllex.WriteQuotedBacktick(&b, f.Name)
			}
			b.WriteByte(' ')
		}
		if f.Type != nil {
			b.WriteString(f.Type.SQL())
		}
	}
	b.WriteByte(')')
	return cktype.NewType[map[string]any](b.String())
}
