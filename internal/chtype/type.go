// Package chtype parses ClickHouse type declarations and encodes typed values.
package chtype

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

const MaxNestingDepth = 100

type (
	Kind      uint8
	typeFlags uint8
	typeSpec  struct {
		name   string
		bits   int
		flags  typeFlags
		signed bool
	}
	Field struct {
		Name string
		Type TypeDesc
	}
	EnumMember struct {
		Name  string
		Value int16
	}
	JSONHint struct {
		Path string
		Type TypeDesc
	}
	TypeDesc struct{ *typeNode }
	typeNode struct {
		kind                        Kind
		formatted, canonical        string
		nullableNode                *typeNode
		decimalAlias, timezone, agg string
		precision, scale            uint8
		loadLocation                func() (*time.Location, error)
		number                      int
		enum                        []EnumMember
		args                        []TypeDesc
		fields                      []Field
		dynamicTypes, dynamicPaths  int
		hasDynamicPath              bool
		hints                       []JSONHint
		skips, regexps              []string
	}
)

const (
	Invalid Kind = iota
	Nothing
	Null
	Bool
	Int8
	Int16
	Int32
	Int64
	Int128
	Int256
	UInt8
	UInt16
	UInt32
	UInt64
	UInt128
	UInt256
	Float32
	Float64
	BFloat16
	String
	FixedString
	UUID
	IPv4
	IPv6
	Date
	Date32
	DateTime
	DateTime64
	Decimal
	Enum8
	Enum16
	Nullable
	LowCardinality
	Array
	Tuple
	Map
	Variant
	Dynamic
	JSON
	QBit
	AggregateFunction
	SimpleAggregateFunction
	IntervalNanosecond
	IntervalMicrosecond
	IntervalMillisecond
	IntervalSecond
	IntervalMinute
	IntervalHour
	IntervalDay
	IntervalWeek
	IntervalMonth
	IntervalQuarter
	IntervalYear
	Identifier
)

const (
	requiresArgs typeFlags = 1 << iota
	noNullable
	noLowCardinality
	qbitElement
	instant
	acceptsNull
)

var (
	invalidNode typeNode
	typeSpecs   = [...]typeSpec{
		Nothing: {"Nothing", 0, acceptsNull, false}, Null: {"Null", 0, acceptsNull, false}, Bool: {"Bool", 0, 0, false},
		Int8: {"Int8", 8, 0, true}, Int16: {"Int16", 16, 0, true}, Int32: {"Int32", 32, 0, true}, Int64: {"Int64", 64, 0, true},
		Int128: {"Int128", 128, 0, true}, Int256: {"Int256", 256, 0, true},
		UInt8: {"UInt8", 8, 0, false}, UInt16: {"UInt16", 16, 0, false}, UInt32: {"UInt32", 32, 0, false}, UInt64: {"UInt64", 64, 0, false},
		UInt128: {"UInt128", 128, 0, false}, UInt256: {"UInt256", 256, 0, false},
		Float32: {"Float32", 0, qbitElement, false}, Float64: {"Float64", 0, qbitElement, false}, BFloat16: {"BFloat16", 0, qbitElement, false},
		String: {"String", 0, 0, false}, FixedString: {"FixedString", 0, requiresArgs, false}, UUID: {"UUID", 128, 0, false},
		IPv4: {"IPv4", 0, 0, false}, IPv6: {"IPv6", 0, 0, false}, Date: {"Date", 0, 0, false}, Date32: {"Date32", 32, 0, false},
		DateTime: {"DateTime", 0, instant, false}, DateTime64: {"DateTime64", 0, requiresArgs | instant, false},
		Decimal: {"Decimal", 0, requiresArgs, false}, Enum8: {"Enum8", 8, requiresArgs, true}, Enum16: {"Enum16", 16, requiresArgs, true},
		Nullable: {"Nullable", 0, requiresArgs | noNullable | acceptsNull, false}, LowCardinality: {"LowCardinality", 0, requiresArgs | noLowCardinality, false},
		Array: {"Array", 0, requiresArgs | noNullable | noLowCardinality, false}, Tuple: {"Tuple", 0, requiresArgs | noNullable | noLowCardinality, false},
		Map: {"Map", 0, requiresArgs | noNullable | noLowCardinality, false}, Variant: {"Variant", 0, requiresArgs | noNullable | noLowCardinality | acceptsNull, false},
		Dynamic: {"Dynamic", 0, noNullable | noLowCardinality | acceptsNull, false}, JSON: {"JSON", 0, noLowCardinality, false},
		QBit: {"QBit", 0, requiresArgs, false}, AggregateFunction: {"AggregateFunction", 0, requiresArgs, false},
		SimpleAggregateFunction: {"SimpleAggregateFunction", 0, requiresArgs | noNullable | noLowCardinality, false},
		Identifier:              {"Identifier", 0, noNullable | noLowCardinality, false},
	}
	primitiveKinds = [...]Kind{
		reflect.Bool: Bool, reflect.String: String,
		reflect.Int: Int64, reflect.Int8: Int8, reflect.Int16: Int16, reflect.Int32: Int32, reflect.Int64: Int64,
		reflect.Uint: UInt64, reflect.Uint8: UInt8, reflect.Uint16: UInt16, reflect.Uint32: UInt32, reflect.Uint64: UInt64,
		reflect.Float32: Float32, reflect.Float64: Float64,
	}
)

func (k Kind) has(flags typeFlags) bool { return typeSpecs[k].flags&flags != 0 }
func (k Kind) String() string {
	if int(k) < len(typeSpecs) {
		return typeSpecs[k].name
	}
	return ""
}
func (k Kind) IntervalUnit() (cktype.IntervalUnit, bool) {
	if k >= IntervalNanosecond && k <= IntervalYear {
		return cktype.IntervalUnit(k - IntervalNanosecond + 1), true
	}
	return 0, false
}
func IntervalKind(u cktype.IntervalUnit) (Kind, bool) {
	if !u.Valid() {
		return Invalid, false
	}
	return IntervalNanosecond + Kind(u-cktype.Nanosecond), true
}
func GoScalarKind[T any]() Kind {
	var zero T
	switch any(zero).(type) {
	case cktype.Decimal:
		return Decimal
	case cktype.BFloat16:
		return BFloat16
	case cktype.Int128:
		return Int128
	case cktype.Int256:
		return Int256
	case cktype.UInt128:
		return UInt128
	case cktype.UInt256:
		return UInt256
	}
	if k := int(reflect.TypeFor[T]().Kind()); k < len(primitiveKinds) {
		return primitiveKinds[k]
	}
	return Invalid
}

func (d TypeDesc) node() *typeNode {
	if d.typeNode == nil {
		return &invalidNode
	}
	return d.typeNode
}
func (d TypeDesc) Valid() bool             { return d.Kind() != Invalid }
func (d TypeDesc) Kind() Kind              { return d.node().kind }
func (d TypeDesc) Precision() uint8        { return d.node().precision }
func (d TypeDesc) Scale() uint8            { return d.node().scale }
func (d TypeDesc) Timezone() string        { return d.node().timezone }
func (d TypeDesc) AggFunc() string         { return d.node().agg }
func (d TypeDesc) String() string          { return d.Format() }
func (d TypeDesc) Format() string          { return d.formatString(false) }
func (d TypeDesc) canonicalFormat() string { return d.formatString(true) }
func (d TypeDesc) Equal(o TypeDesc) bool   { return d == o || d.canonicalFormat() == o.canonicalFormat() }
func (d TypeDesc) Key() TypeDesc {
	if d.Kind() == Map {
		return d.args[0]
	}
	return TypeDesc{}
}
func (d TypeDesc) Value() TypeDesc {
	if d.Kind() == Map {
		return d.args[1]
	}
	return TypeDesc{}
}
func (d TypeDesc) Elem() TypeDesc {
	if k := d.Kind(); k == Array || k == Nullable || k == LowCardinality || k == QBit || k == SimpleAggregateFunction {
		return d.args[0]
	}
	return TypeDesc{}
}
func (d TypeDesc) TupleFields() []Field { return slices.Clone(d.node().fields) }
func (d TypeDesc) Variants() []TypeDesc { return slices.Clone(d.node().args) }
func (d TypeDesc) AggArgs() []TypeDesc  { return slices.Clone(d.node().args) }
func (d TypeDesc) JSONHint(path string) (TypeDesc, bool) {
	for _, h := range d.node().hints {
		if h.Path == path {
			return h.Type, true
		}
	}
	return TypeDesc{}, false
}
func (d TypeDesc) DecimalSpec() cktype.DecimalSpec {
	return cktype.DecimalSpec{Precision: d.Precision(), Scale: d.Scale()}
}
func (d TypeDesc) Location() (*time.Location, error) {
	if d.typeNode == nil || d.loadLocation == nil {
		return time.UTC, nil
	}
	return d.loadLocation()
}
func (n *typeNode) setTimezone(zone string) {
	n.timezone, n.loadLocation = zone, nil
	if zone != "UTC" && zone != "" {
		n.loadLocation = sync.OnceValues(func() (*time.Location, error) { return time.LoadLocation(zone) })
	}
}
func WrapNullable(d TypeDesc) TypeDesc {
	if !d.Valid() || IsNullable(d) {
		return d
	}
	if d.typeNode != nil && d.nullableNode != nil {
		return TypeDesc{d.nullableNode}
	}
	if wrapped, err := Parse("Nullable(" + d.Format() + ")"); err == nil {
		return wrapped
	}
	return d
}
func (d TypeDesc) formatString(canonical bool) string {
	k := d.Kind()
	if d.typeNode == &bareTypes[k] {
		return k.String()
	}
	if canonical && d.node().canonical != "" {
		return d.canonical
	}
	if !canonical && d.node().formatted != "" {
		return d.formatted
	}
	var out strings.Builder
	d.format(&out, canonical)
	return out.String()
}
func (d TypeDesc) format(out *strings.Builder, canonical bool) {
	k, name := d.Kind(), d.Kind().String()
	if k == Decimal && d.decimalAlias != "" && !canonical {
		name = d.decimalAlias
	}
	out.WriteString(name)
	count := 0
	arg := func() {
		if count == 0 {
			out.WriteByte('(')
		} else {
			out.WriteString(", ")
		}
		count++
	}
	num := func(n int) { arg(); out.WriteString(strconv.Itoa(n)) }
	lit := func(s string) { arg(); out.WriteString(QuoteTypeLiteral(s)) }
	switch k {
	case FixedString:
		num(d.number)
	case Decimal:
		if d.decimalAlias == "" || canonical {
			num(int(d.precision))
		}
		num(int(d.scale))
	case DateTime, DateTime64:
		if k == DateTime64 {
			num(int(d.precision))
		}
		if d.timezone != "" {
			lit(d.timezone)
		}
	case Enum8, Enum16:
		for _, m := range d.enum {
			lit(m.Name)
			fmt.Fprintf(out, " = %d", m.Value)
		}
	case Tuple:
		for _, f := range d.fields {
			arg()
			if f.Name != "" {
				out.WriteString(quoteIfNeeded(f.Name, sqllex.ValidateIdentifier(f.Name) == nil) + " ")
			}
			f.Type.format(out, canonical)
		}
	case Dynamic, JSON:
		if d.hasDynamicPath {
			arg()
			fmt.Fprintf(out, "max_dynamic_paths=%d", d.dynamicPaths)
		}
		if d.dynamicTypes != 0 {
			arg()
			key := "max_dynamic_types"
			if k == Dynamic {
				key = "max_types"
			}
			fmt.Fprintf(out, "%s=%d", key, d.dynamicTypes)
		}
		for _, h := range d.hints {
			arg()
			out.WriteString(quoteIfNeeded(h.Path, h.Path != "SKIP" && validateUnquotedJSONPath(h.Path) == nil) + " ")
			h.Type.format(out, canonical)
		}
		for _, skip := range d.skips {
			arg()
			out.WriteString("SKIP " + quoteIfNeeded(skip, skip != "REGEXP" && validateUnquotedJSONPath(skip) == nil))
		}
		for _, pattern := range d.regexps {
			arg()
			out.WriteString("SKIP REGEXP " + QuoteTypeLiteral(pattern))
		}
	case Array, Nullable, LowCardinality, Map, Variant, QBit, AggregateFunction, SimpleAggregateFunction:
		if d.agg != "" {
			arg()
			out.WriteString(d.agg)
		}
		for _, typ := range d.args {
			arg()
			typ.format(out, canonical)
		}
		if k == QBit {
			num(d.number)
		}
	}
	if count != 0 {
		out.WriteByte(')')
	}
}
func quoteIfNeeded(s string, valid bool) string {
	if valid {
		return s
	}
	q, _ := sqllex.QuoteBacktick(s)
	return q
}
func QuoteTypeLiteral(s string) string {
	var out strings.Builder
	out.WriteByte('\'')
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r < 32 || r == 127 || (r == utf8.RuneError && size == 1) {
			out.WriteString(sqllex.EscapeSQLSingleQuoted(s[start:i]))
			fmt.Fprintf(&out, "\\x%02X", s[i])
			start = i + 1
		}
		i += size
	}
	out.WriteString(sqllex.EscapeSQLSingleQuoted(s[start:]))
	out.WriteByte('\'')
	return out.String()
}
