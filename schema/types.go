package schema

import (
	"cmp"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

func wrapT[T any](kind, inner string) cktype.Type[T]        { return cktype.NewType[T](kind + "(" + inner + ")") }
func decT(kind string, s uint8) cktype.Type[cktype.Decimal] { return wrapT[cktype.Decimal](kind, strconv.Itoa(int(s))) }
func String() cktype.Type[string]                                                            { return cktype.NewType[string]("String") }
func FixedString(n int) cktype.Type[string]                                                  { return wrapT[string]("FixedString", strconv.Itoa(n)) }
func Bool() cktype.Type[bool]                                                                { return cktype.NewType[bool]("Bool") }
func Int8() cktype.Type[int8]                                                                { return cktype.NewType[int8]("Int8") }
func Int16() cktype.Type[int16]                                                              { return cktype.NewType[int16]("Int16") }
func Int32() cktype.Type[int32]                                                              { return cktype.NewType[int32]("Int32") }
func Int64() cktype.Type[int64]                                                              { return cktype.NewType[int64]("Int64") }
func Int128() cktype.Type[cktype.Int128]                                                     { return cktype.NewType[cktype.Int128]("Int128") }
func Int256() cktype.Type[cktype.Int256]                                                     { return cktype.NewType[cktype.Int256]("Int256") }
func UInt8() cktype.Type[uint8]                                                              { return cktype.NewType[uint8]("UInt8") }
func UInt16() cktype.Type[uint16]                                                            { return cktype.NewType[uint16]("UInt16") }
func UInt32() cktype.Type[uint32]                                                            { return cktype.NewType[uint32]("UInt32") }
func UInt64() cktype.Type[uint64]                                                            { return cktype.NewType[uint64]("UInt64") }
func UInt128() cktype.Type[cktype.UInt128]                                                   { return cktype.NewType[cktype.UInt128]("UInt128") }
func UInt256() cktype.Type[cktype.UInt256]                                                   { return cktype.NewType[cktype.UInt256]("UInt256") }
func Float32() cktype.Type[float32]                                                          { return cktype.NewType[float32]("Float32") }
func Float64() cktype.Type[float64]                                                          { return cktype.NewType[float64]("Float64") }
func BFloat16() cktype.Type[cktype.BFloat16]                                                 { return cktype.NewType[cktype.BFloat16]("BFloat16") }
func Decimal(p, s uint8) cktype.Type[cktype.Decimal]                                         { return wrapT[cktype.Decimal]("Decimal", strconv.Itoa(int(p))+", "+strconv.Itoa(int(s))) }
func Decimal32(s uint8) cktype.Type[cktype.Decimal]                                          { return decT("Decimal32", s) }
func Decimal64(s uint8) cktype.Type[cktype.Decimal]                                          { return decT("Decimal64", s) }
func Decimal128(s uint8) cktype.Type[cktype.Decimal]                                         { return decT("Decimal128", s) }
func Decimal256(s uint8) cktype.Type[cktype.Decimal]                                         { return decT("Decimal256", s) }
func Date() cktype.Type[cktype.Date]                                                         { return cktype.NewType[cktype.Date]("Date") }
func Date32() cktype.Type[cktype.Date32]                                                     { return cktype.NewType[cktype.Date32]("Date32") }
func UUID() cktype.Type[cktype.UUID]                                                         { return cktype.NewType[cktype.UUID]("UUID") }
func IPv4() cktype.Type[netip.Addr]                                                          { return cktype.NewType[netip.Addr]("IPv4") }
func IPv6() cktype.Type[netip.Addr]                                                          { return cktype.NewType[netip.Addr]("IPv6") }
func Nullable[T any](inner cktype.Type[T]) cktype.Type[cktype.Nullable[T]]                   { return wrapT[cktype.Nullable[T]]("Nullable", inner.SQL()) }
func LowCardinality[T any](inner cktype.Type[T]) cktype.Type[T]                              { return wrapT[T]("LowCardinality", inner.SQL()) }
func Array[T any](elem cktype.Type[T]) cktype.Type[[]T]                                      { return wrapT[[]T]("Array", elem.SQL()) }
func Map[K comparable, V any](k cktype.Type[K], v cktype.Type[V]) cktype.Type[map[K]V]       { return wrapT[map[K]V]("Map", k.SQL()+", "+v.SQL()) }
func Point() cktype.Type[cktype.Point]                                                       { return cktype.NewType[cktype.Point]("Point") }
func Ring() cktype.Type[cktype.Ring]                                                         { return cktype.NewType[cktype.Ring]("Ring") }
func LineString() cktype.Type[cktype.LineString]                                             { return cktype.NewType[cktype.LineString]("LineString") }
func MultiPoint() cktype.Type[cktype.MultiPoint]                                             { return cktype.NewType[cktype.MultiPoint]("MultiPoint") }
func MultiLineString() cktype.Type[cktype.MultiLineString]                                   { return cktype.NewType[cktype.MultiLineString]("MultiLineString") }
func Polygon() cktype.Type[cktype.Polygon]                                                   { return cktype.NewType[cktype.Polygon]("Polygon") }
func MultiPolygon() cktype.Type[cktype.MultiPolygon]                                         { return cktype.NewType[cktype.MultiPolygon]("MultiPolygon") }
func Geometry() cktype.Type[cktype.Geometry]                                                 { return cktype.NewType[cktype.Geometry]("Geometry") }
func QBit[T cktype.QBitElement](elem cktype.Type[T], dim int) cktype.Type[cktype.QBit[T]]    { return wrapT[cktype.QBit[T]]("QBit", elem.SQL()+", "+strconv.Itoa(dim)) }
func SimpleAggregateFunction[T any](fn string, arg cktype.Type[T]) cktype.Type[T]            { return wrapT[T]("SimpleAggregateFunction", fn+", "+arg.SQL()) }
func formatDateTimeSQL(base, prec string, tz []string) string {
	if prec == "" && len(tz) == 1 && tz[0] == "UTC" {
		return "DateTime('UTC')"
	}
	tzArg := ""
	if len(tz) > 1 {
		tzArg = "invalid_multiple_timezones"
	} else if len(tz) == 1 && tz[0] == "UTC" {
		tzArg = "'UTC'"
	} else if len(tz) == 1 {
		tzArg = chtype.QuoteTypeLiteral(tz[0])
	}
	if prec != "" && tzArg != "" {
		return base + "(" + prec + ", " + tzArg + ")"
	}
	if arg := cmp.Or(prec, tzArg); arg != "" {
		return base + "(" + arg + ")"
	}
	return base
}
func DateTime(tz ...string) cktype.Type[time.Time]                     { return cktype.NewType[time.Time](formatDateTimeSQL("DateTime", "", tz)) }
func DateTime64(p uint8, tz ...string) cktype.Type[time.Time]          { return cktype.NewType[time.Time](formatDateTimeSQL("DateTime64", strconv.Itoa(int(p)), tz)) }
func DateTime64Ticks(p uint8, tz ...string) cktype.Type[cktype.Ticks64] { return cktype.NewType[cktype.Ticks64](formatDateTimeSQL("DateTime64", strconv.Itoa(int(p)), tz)) }
type EnumMember struct {
	Name  string
	Value int16
}
func formatEnumSQL(kind string, members []EnumMember) string {
	var b strings.Builder
	write2(&b, kind, "(")
	for i, m := range members {
		writeSep(&b, i, ", ")
		write3(&b, chtype.QuoteTypeLiteral(m.Name), " = ", strconv.Itoa(int(m.Value)))
	}
	b.WriteByte(')')
	return b.String()
}
func Enum8(members ...EnumMember) cktype.Type[string]  { return cktype.NewType[string](formatEnumSQL("Enum8", members)) }
func Enum16(members ...EnumMember) cktype.Type[string] { return cktype.NewType[string](formatEnumSQL("Enum16", members)) }
func JSON(opts ...string) cktype.Type[cktype.JSONDoc] {
	if len(opts) == 0 {
		return cktype.NewType[cktype.JSONDoc]("JSON")
	}
	return wrapT[cktype.JSONDoc]("JSON", strings.Join(opts, ", "))
}
func joinTypes(kind string, types []cktype.AnyType, strict bool) string {
	var b strings.Builder
	write2(&b, kind, "(")
	for i, t := range types {
		if strict && (t == nil || !t.Valid()) {
			return kind + "(invalid_empty_element)"
		}
		writeSep(&b, i, ", ")
		if t != nil {
			b.WriteString(t.SQL())
		}
	}
	b.WriteByte(')')
	return b.String()
}
func Variant(types ...cktype.AnyType) cktype.Type[cktype.Variant] { return cktype.NewType[cktype.Variant](joinTypes("Variant", types, false)) }
func Dynamic(maxTypes ...int) cktype.Type[cktype.Dynamic] {
	if len(maxTypes) == 0 {
		return cktype.NewType[cktype.Dynamic]("Dynamic")
	}
	if len(maxTypes) > 1 {
		return cktype.NewType[cktype.Dynamic]("Dynamic(invalid_multiple_args)")
	}
	return wrapT[cktype.Dynamic]("Dynamic", "max_types="+strconv.Itoa(maxTypes[0]))
}
type TupleFieldSpec struct {
	Name string
	Type cktype.AnyType
}
func formatNamedFieldsSQL(kind string, fields []TupleFieldSpec) string {
	var b strings.Builder
	write2(&b, kind, "(")
	for i, f := range fields {
		if f.Name == "" || f.Type == nil || !f.Type.Valid() {
			return kind + "(invalid_field_spec)"
		}
		writeSep(&b, i, ", ")
		if sqllex.ValidateIdentifier(f.Name) == nil {
			b.WriteString(f.Name)
		} else if sqllex.WriteQuotedBacktick(&b, f.Name) != nil {
			return kind + "(invalid_field_name)"
		}
		write2(&b, " ", f.Type.SQL())
	}
	b.WriteByte(')')
	return b.String()
}
func Tuple(elems ...cktype.AnyType) cktype.Type[[]any]              { return cktype.NewType[[]any](joinTypes("Tuple", elems, true)) }
func TupleType[T any](elems ...cktype.AnyType) cktype.Type[T]       { return cktype.NewType[T](joinTypes("Tuple", elems, true)) }
func NamedTuple(fields ...TupleFieldSpec) cktype.Type[[]any]        { return cktype.NewType[[]any](formatNamedFieldsSQL("Tuple", fields)) }
func NamedTupleType[T any](fields ...TupleFieldSpec) cktype.Type[T] { return cktype.NewType[T](formatNamedFieldsSQL("Tuple", fields)) }
func Nested(fields ...TupleFieldSpec) cktype.Type[[]any]            { return cktype.NewType[[]any](formatNamedFieldsSQL("Nested", fields)) }
func NestedType[T any](fields ...TupleFieldSpec) cktype.Type[[]T]   { return cktype.NewType[[]T](formatNamedFieldsSQL("Nested", fields)) }
func AggregateFunction[T any](fn string, params []any, argTypes ...cktype.AnyType) cktype.Type[cktype.AggState[T]] {
	var b strings.Builder
	write2(&b, "AggregateFunction(", fn)
	if len(params) > 0 {
		b.WriteByte('(')
		for i, v := range params {
			writeSep(&b, i, ", ")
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
			write2(&b, ", ", a.SQL())
		}
	}
	b.WriteByte(')')
	return cktype.NewType[cktype.AggState[T]](b.String())
}
