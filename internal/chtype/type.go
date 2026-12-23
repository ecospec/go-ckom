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
	"github.com/ecospec/go-ckom/internal/wire"
)

// MaxNestingDepth counts type edges below the root declaration.
const MaxNestingDepth = 100

type Kind uint8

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
	Time
	Time64
	Decimal
	Enum8
	Enum16
	Nullable
	LowCardinality
	Array
	Tuple
	Map
	Nested
	Variant
	Dynamic
	JSON
	Object
	QBit
	SimpleAggregateFunction
	AggregateFunction
	Point
	Ring
	LineString
	MultiLineString
	Polygon
	MultiPolygon
	DateTime32
	MultiPoint
	Geometry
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

type typeFlags uint8

const (
	requiresArgs typeFlags = 1 << iota
	noNullable
	noLowCardinality
	qbitElement
	instant
	acceptsNull
)

type typeSpec struct {
	name   string
	bits   int
	flags  typeFlags
	signed bool
	read   func(*wire.Reader, int) (any, error)
}

var typeSpecs = [...]typeSpec{
	Nothing:                 {name: "Nothing", flags: acceptsNull},
	Null:                    {name: "Null", flags: acceptsNull},
	Bool:                    {name: "Bool", read: readPrimitive((*wire.Reader).ReadBool)},
	Int8:                    {name: "Int8", bits: 8, signed: true, read: readPrimitive((*wire.Reader).ReadInt8)},
	Int16:                   {name: "Int16", bits: 16, signed: true, read: readPrimitive((*wire.Reader).ReadInt16)},
	Int32:                   {name: "Int32", bits: 32, signed: true, read: readPrimitive((*wire.Reader).ReadInt32)},
	Int64:                   {name: "Int64", bits: 64, signed: true, read: readPrimitive((*wire.Reader).ReadInt64)},
	Int128:                  {name: "Int128", bits: 128, signed: true, read: fixedRead(cktype.ReadInt128Binary)},
	Int256:                  {name: "Int256", bits: 256, signed: true, read: fixedRead(cktype.ReadInt256Binary)},
	UInt8:                   {name: "UInt8", bits: 8, read: readPrimitive((*wire.Reader).ReadUInt8)},
	UInt16:                  {name: "UInt16", bits: 16, read: readPrimitive((*wire.Reader).ReadUInt16)},
	UInt32:                  {name: "UInt32", bits: 32, read: readPrimitive((*wire.Reader).ReadUInt32)},
	UInt64:                  {name: "UInt64", bits: 64, read: readPrimitive((*wire.Reader).ReadUInt64)},
	UInt128:                 {name: "UInt128", bits: 128, read: fixedRead(cktype.ReadUInt128Binary)},
	UInt256:                 {name: "UInt256", bits: 256, read: fixedRead(cktype.ReadUInt256Binary)},
	Float32:                 {name: "Float32", flags: qbitElement, read: readPrimitive((*wire.Reader).ReadFloat32)},
	Float64:                 {name: "Float64", flags: qbitElement, read: readPrimitive((*wire.Reader).ReadFloat64)},
	BFloat16:                {name: "BFloat16", flags: qbitElement},
	String:                  {name: "String"},
	FixedString:             {name: "FixedString", flags: requiresArgs},
	UUID:                    {name: "UUID", bits: 128, read: fixedRead(cktype.ReadUUIDClickHouseBinary)},
	IPv4:                    {name: "IPv4"},
	IPv6:                    {name: "IPv6"},
	Date:                    {name: "Date"},
	Date32:                  {name: "Date32", bits: 32, read: fixedRead(readDate32)},
	DateTime:                {name: "DateTime", flags: instant},
	DateTime64:              {name: "DateTime64", flags: requiresArgs | instant},
	Time:                    {name: "Time"},
	Time64:                  {name: "Time64", flags: requiresArgs},
	Decimal:                 {name: "Decimal", flags: requiresArgs},
	Enum8:                   {name: "Enum8", bits: 8, signed: true, flags: requiresArgs},
	Enum16:                  {name: "Enum16", bits: 16, signed: true, flags: requiresArgs},
	Nullable:                {name: "Nullable", flags: requiresArgs | noNullable | acceptsNull},
	LowCardinality:          {name: "LowCardinality", flags: requiresArgs | noLowCardinality},
	Array:                   {name: "Array", flags: requiresArgs | noNullable | noLowCardinality},
	Tuple:                   {name: "Tuple", flags: requiresArgs | noNullable | noLowCardinality},
	Map:                     {name: "Map", flags: requiresArgs | noNullable | noLowCardinality},
	Nested:                  {name: "Nested", flags: requiresArgs | noNullable | noLowCardinality},
	Variant:                 {name: "Variant", flags: requiresArgs | noNullable | noLowCardinality | acceptsNull},
	Dynamic:                 {name: "Dynamic", flags: noNullable | noLowCardinality | acceptsNull},
	JSON:                    {name: "JSON", flags: noLowCardinality},
	Object:                  {name: "Object", flags: requiresArgs},
	QBit:                    {name: "QBit", flags: requiresArgs},
	SimpleAggregateFunction: {name: "SimpleAggregateFunction", flags: requiresArgs},
	AggregateFunction:       {name: "AggregateFunction", flags: requiresArgs},
	Point:                   {name: "Point"},
	Ring:                    {name: "Ring"},
	LineString:              {name: "LineString"},
	MultiLineString:         {name: "MultiLineString"},
	Polygon:                 {name: "Polygon"},
	MultiPolygon:            {name: "MultiPolygon"},
	DateTime32:              {name: "DateTime32", flags: instant},
	MultiPoint:              {name: "MultiPoint"},
	Geometry:                {name: "Geometry", flags: noNullable | noLowCardinality | acceptsNull},
	IntervalNanosecond:      {name: "IntervalNanosecond", bits: 64, signed: true, read: readInterval(cktype.Nanosecond)},
	IntervalMicrosecond:     {name: "IntervalMicrosecond", bits: 64, signed: true, read: readInterval(cktype.Microsecond)},
	IntervalMillisecond:     {name: "IntervalMillisecond", bits: 64, signed: true, read: readInterval(cktype.Millisecond)},
	IntervalSecond:          {name: "IntervalSecond", bits: 64, signed: true, read: readInterval(cktype.Second)},
	IntervalMinute:          {name: "IntervalMinute", bits: 64, signed: true, read: readInterval(cktype.Minute)},
	IntervalHour:            {name: "IntervalHour", bits: 64, signed: true, read: readInterval(cktype.Hour)},
	IntervalDay:             {name: "IntervalDay", bits: 64, signed: true, read: readInterval(cktype.Day)},
	IntervalWeek:            {name: "IntervalWeek", bits: 64, signed: true, read: readInterval(cktype.Week)},
	IntervalMonth:           {name: "IntervalMonth", bits: 64, signed: true, read: readInterval(cktype.Month)},
	IntervalQuarter:         {name: "IntervalQuarter", bits: 64, signed: true, read: readInterval(cktype.Quarter)},
	IntervalYear:            {name: "IntervalYear", bits: 64, signed: true, read: readInterval(cktype.Year)},
	Identifier:              {name: "Identifier", flags: noNullable | noLowCardinality},
}

func (k Kind) has(flags typeFlags) bool { return typeSpecs[k].flags&flags != 0 }

// IntervalUnit returns the cktype.IntervalUnit corresponding to an Interval* kind.
func (k Kind) IntervalUnit() (cktype.IntervalUnit, bool) {
	if k >= IntervalNanosecond && k <= IntervalYear {
		return cktype.IntervalUnit(k - IntervalNanosecond + 1), true
	}
	return 0, false
}

// IntervalKind returns the chtype.Kind corresponding to u.
func IntervalKind(u cktype.IntervalUnit) (Kind, bool) {
	if !u.Valid() {
		return Invalid, false
	}
	return IntervalNanosecond + Kind(u-cktype.Nanosecond), true
}

func (k Kind) String() string {
	if int(k) >= len(typeSpecs) {
		return ""
	}
	return typeSpecs[k].name
}

var primitiveKinds = [...]Kind{
	reflect.Bool: Bool, reflect.String: String,
	reflect.Int: Int64, reflect.Int8: Int8, reflect.Int16: Int16, reflect.Int32: Int32, reflect.Int64: Int64,
	reflect.Uint: UInt64, reflect.Uint8: UInt8, reflect.Uint16: UInt16, reflect.Uint32: UInt32, reflect.Uint64: UInt64,
	reflect.Float32: Float32, reflect.Float64: Float64,
}

// GoScalarKind identifies Go primitive carriers and the named numeric types.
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
	return GoPrimitiveKind(reflect.TypeFor[T]().Kind())
}

// GoPrimitiveKind identifies the ClickHouse carrier for a Go primitive kind.
func GoPrimitiveKind(k reflect.Kind) Kind {
	if int(k) < len(primitiveKinds) {
		return primitiveKinds[k]
	}
	return Invalid
}

type Field struct {
	Name string // Empty for an unnamed tuple position.
	Type TypeDesc
}

type EnumMember struct {
	Name  string
	Value int16
}

type JSONHint struct {
	Path string
	Type TypeDesc
}

// TypeDesc is an immutable type declaration. Its zero value is invalid.
// Slice accessors return copies that the caller can modify.
type TypeDesc struct{ *typeNode }

type typeNode struct {
	kind           Kind
	formatted      string
	decimalAlias   string
	precision      uint8
	scale          uint8
	timezone       string
	loadLocation   func() (*time.Location, error)
	number         int // FixedString length or QBit dimension.
	enum           []EnumMember
	args           []TypeDesc
	fields         []Field
	agg            string
	dynamicTypes   int // Zero when omitted.
	dynamicPaths   int
	hasDynamicPath bool
	hints          []JSONHint
	skips          []string
	regexps        []string
}

var invalidNode typeNode

func (d TypeDesc) node() *typeNode {
	if d.typeNode == nil {
		return &invalidNode
	}
	return d.typeNode
}

func (d TypeDesc) Valid() bool      { return d.Kind() != Invalid }
func (d TypeDesc) Kind() Kind       { return d.node().kind }
func (d TypeDesc) Precision() uint8 { return d.node().precision }

func (d TypeDesc) Scale() uint8 { return d.node().scale }

func (d TypeDesc) DecimalSpec() cktype.DecimalSpec {
	if d.Kind() == Decimal {
		return cktype.DecimalSpec{Precision: d.precision, Scale: d.scale}
	}
	return cktype.DecimalSpec{}
}

func (d TypeDesc) CanonicalDecimal() TypeDesc {
	if d.Kind() != Decimal || d.decimalAlias == "" {
		return d
	}
	n := *d.typeNode
	n.decimalAlias, n.formatted = "", ""
	return TypeDesc{&n}
}

func (d TypeDesc) FixedLen() int {
	if d.Kind() != FixedString {
		return 0
	}
	return d.number
}

func (d TypeDesc) Timezone() string { return d.node().timezone }

func (d TypeDesc) Location() (*time.Location, error) {
	if d.typeNode == nil || d.loadLocation == nil {
		return time.UTC, nil
	}
	return d.loadLocation()
}

func (n *typeNode) setTimezone(zone string) {
	n.timezone = zone
	n.loadLocation = nil
	if zone != "UTC" && zone != "" {
		n.loadLocation = sync.OnceValues(func() (*time.Location, error) {
			return time.LoadLocation(zone)
		})
	}
}

func (d TypeDesc) DateTime64Spec() (cktype.DateTime64Spec, error) {
	loc, err := d.Location()
	return cktype.DateTime64Spec{Precision: d.Precision(), Location: loc}, err
}

func (d TypeDesc) EnumMembers() []EnumMember { return slices.Clone(d.node().enum) }

func (d TypeDesc) Elem() TypeDesc {
	switch d.Kind() {
	case Array, Nullable, LowCardinality, QBit:
		return d.args[0]
	}
	return TypeDesc{}
}

func (d TypeDesc) Key() TypeDesc {
	if d.Kind() != Map {
		return TypeDesc{}
	}
	return d.args[0]
}

func (d TypeDesc) Value() TypeDesc {
	if d.Kind() != Map {
		return TypeDesc{}
	}
	return d.args[1]
}

func (d TypeDesc) TupleFields() []Field {
	if d.Kind() != Tuple {
		return nil
	}
	return slices.Clone(d.fields)
}

func (d TypeDesc) NestedFields() []Field {
	if d.Kind() != Nested {
		return nil
	}
	return slices.Clone(d.fields)
}

// NestedRecord returns the named tuple that ClickHouse stores per Nested
// element: Nested(a A, b B) reads as Array(Tuple(a A, b B)).
func (d TypeDesc) NestedRecord() TypeDesc {
	if d.Kind() != Nested {
		return TypeDesc{}
	}
	return TypeDesc{&typeNode{kind: Tuple, fields: d.fields}}
}

func (d TypeDesc) Variants() []TypeDesc {
	if d.Kind() != Variant {
		return nil
	}
	return slices.Clone(d.args)
}

// MaxDynamicTypes returns the configured limit, or zero when it is omitted.
func (d TypeDesc) MaxDynamicTypes() int { return d.node().dynamicTypes }

// MaxDynamicPaths returns the configured limit, or zero when it is omitted.
func (d TypeDesc) MaxDynamicPaths() int { return d.node().dynamicPaths }

func (d TypeDesc) HasMaxDynamicPaths() bool {
	return d.Kind() == JSON && d.hasDynamicPath
}

func (d TypeDesc) JSONHints() []JSONHint { return slices.Clone(d.node().hints) }

func (d TypeDesc) JSONSkips() []string { return slices.Clone(d.node().skips) }

func (d TypeDesc) JSONSkipRegexps() []string { return slices.Clone(d.node().regexps) }

func (d TypeDesc) QBitDim() int {
	if d.Kind() != QBit {
		return 0
	}
	return d.number
}

func (d TypeDesc) AggFunc() string { return d.node().agg }

func (d TypeDesc) AggArgs() []TypeDesc {
	switch d.Kind() {
	case SimpleAggregateFunction, AggregateFunction:
		return slices.Clone(d.args)
	}
	return nil
}

func (d TypeDesc) String() string { return d.Format() }

// Equal compares canonical declarations after normalizing decimal aliases.
func (d TypeDesc) Equal(other TypeDesc) bool {
	return d == other || d.canonicalFormat() == other.canonicalFormat()
}

func (d TypeDesc) Format() string { return d.formatString(false) }

func (d TypeDesc) canonicalFormat() string { return d.formatString(true) }

func (d TypeDesc) formatString(canonical bool) string {
	k := d.Kind()
	if d.typeNode == &bareTypes[k] {
		if canonical && k == DateTime32 {
			return DateTime.String()
		}
		return k.String()
	}
	if !canonical && d.node().formatted != "" {
		return d.formatted
	}
	var out strings.Builder
	d.format(&out, canonical)
	return out.String()
}

func (d TypeDesc) format(out *strings.Builder, canonical bool) {
	k := d.Kind()
	if k == Decimal && d.decimalAlias != "" && !canonical {
		out.WriteString(d.decimalAlias)
	} else if k == DateTime32 && canonical {
		out.WriteString(DateTime.String())
	} else {
		out.WriteString(k.String())
	}
	count := 0
	arg := func() {
		if count == 0 {
			out.WriteByte('(')
		} else {
			out.WriteString(", ")
		}
		count++
	}
	num := func(n int) {
		arg()
		out.WriteString(strconv.Itoa(n))
	}
	lit := func(s string) {
		arg()
		out.WriteString(QuoteTypeLiteral(s))
	}
	switch k {
	case FixedString:
		num(d.number)
	case Decimal:
		if d.decimalAlias == "" || canonical {
			num(int(d.precision))
		}
		num(int(d.scale))
	case DateTime, DateTime32, DateTime64, Time64:
		if k != DateTime && k != DateTime32 {
			num(int(d.precision))
		}
		if d.timezone != "" {
			lit(d.timezone)
		}
	case Object:
		lit("json")
	case Enum8, Enum16:
		for _, member := range d.enum {
			lit(member.Name)
			fmt.Fprintf(out, " = %d", member.Value)
		}
	case Tuple, Nested:
		for _, field := range d.fields {
			arg()
			if field.Name != "" {
				out.WriteString(formatFieldName(field.Name))
				out.WriteByte(' ')
			}
			field.Type.format(out, canonical)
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
		for _, hint := range d.hints {
			arg()
			out.WriteString(formatJSONPath(hint.Path, "SKIP"))
			out.WriteByte(' ')
			hint.Type.format(out, canonical)
		}
		for _, skip := range d.skips {
			arg()
			out.WriteString("SKIP ")
			out.WriteString(formatJSONPath(skip, "REGEXP"))
		}
		for _, pattern := range d.regexps {
			arg()
			out.WriteString("SKIP REGEXP ")
			out.WriteString(QuoteTypeLiteral(pattern))
		}
	case Array, Nullable, LowCardinality, Map, Variant, QBit, SimpleAggregateFunction, AggregateFunction:
		if d.agg != "" {
			arg()
			out.WriteString(d.agg)
		}
		if k == Variant && canonical {
			members := make([]string, 0, len(d.args))
			for _, typ := range d.args {
				members = append(members, typ.canonicalFormat())
			}
			slices.Sort(members)
			for _, member := range members {
				arg()
				out.WriteString(member)
			}
		} else {
			for _, typ := range d.args {
				arg()
				typ.format(out, canonical)
			}
		}
		if k == QBit {
			num(d.number)
		}
	}
	if count != 0 {
		out.WriteByte(')')
	}
}

func formatFieldName(name string) string {
	if sqllex.ValidateIdentifier(name) == nil {
		return name
	}
	quoted, _ := sqllex.QuoteBacktick(name)
	return quoted
}

func formatJSONPath(path, keyword string) string {
	if path != keyword && validateUnquotedJSONPath(path) == nil {
		return path
	}
	quoted, _ := sqllex.QuoteBacktick(path) // The parser rejects empty paths and controls.
	return quoted
}

// QuoteTypeLiteral escapes decoded controls and invalid UTF-8 bytes for type declarations.
func QuoteTypeLiteral(s string) string {
	var out strings.Builder
	out.WriteByte('\'')
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r < 32 || r == 127 || r == utf8.RuneError && size == 1 {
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
