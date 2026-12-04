// Package chtype parses ClickHouse type declarations and encodes typed values.
package chtype

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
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
)

var kindNames = [...]string{
	Invalid: "", Nothing: "Nothing", Null: "Null", Bool: "Bool",
	Int8: "Int8", Int16: "Int16", Int32: "Int32", Int64: "Int64", Int128: "Int128", Int256: "Int256",
	UInt8: "UInt8", UInt16: "UInt16", UInt32: "UInt32", UInt64: "UInt64", UInt128: "UInt128", UInt256: "UInt256",
	Float32: "Float32", Float64: "Float64", BFloat16: "BFloat16", String: "String", FixedString: "FixedString",
	UUID: "UUID", IPv4: "IPv4", IPv6: "IPv6", Date: "Date", Date32: "Date32", DateTime: "DateTime",
	DateTime64: "DateTime64", Time: "Time", Time64: "Time64", Decimal: "Decimal", Enum8: "Enum8", Enum16: "Enum16",
	Nullable: "Nullable", LowCardinality: "LowCardinality", Array: "Array", Tuple: "Tuple", Map: "Map",
	Nested: "Nested", Variant: "Variant", Dynamic: "Dynamic", JSON: "JSON", Object: "Object", QBit: "QBit",
	SimpleAggregateFunction: "SimpleAggregateFunction", AggregateFunction: "AggregateFunction",
	Point: "Point", Ring: "Ring", LineString: "LineString", MultiLineString: "MultiLineString",
	Polygon: "Polygon", MultiPolygon: "MultiPolygon",
}

func (k Kind) String() string {
	if int(k) >= len(kindNames) {
		return ""
	}
	return kindNames[k]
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

func (d TypeDesc) Kind() Kind {
	if d.typeNode == nil {
		return Invalid
	}
	return d.kind
}

func (d TypeDesc) Precision() uint8 {
	if d.typeNode == nil {
		return 0
	}
	return d.precision
}

func (d TypeDesc) Scale() uint8 {
	if d.Kind() != Decimal {
		return 0
	}
	return d.scale
}

func (d TypeDesc) DecimalSpec() cktype.DecimalSpec {
	if d.Kind() != Decimal {
		return cktype.DecimalSpec{}
	}
	return cktype.DecimalSpec{Precision: d.precision, Scale: d.scale}
}

func (d TypeDesc) CanonicalDecimal() TypeDesc {
	if d.Kind() != Decimal || d.decimalAlias == "" {
		return d
	}
	n := *d.typeNode
	n.decimalAlias = ""
	return TypeDesc{&n}
}

func (d TypeDesc) FixedLen() int {
	if d.Kind() != FixedString {
		return 0
	}
	return d.number
}

func (d TypeDesc) Timezone() string {
	if d.typeNode == nil {
		return ""
	}
	return d.timezone
}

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

func (d TypeDesc) EnumMembers() []EnumMember {
	if d.typeNode == nil {
		return nil
	}
	return slices.Clone(d.enum)
}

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

func (d TypeDesc) Variants() []TypeDesc {
	if d.Kind() != Variant {
		return nil
	}
	return slices.Clone(d.args)
}

// MaxDynamicTypes returns the configured limit, or zero when it is omitted.
func (d TypeDesc) MaxDynamicTypes() int {
	if d.typeNode == nil {
		return 0
	}
	return d.dynamicTypes
}

// MaxDynamicPaths returns the configured limit, or zero when it is omitted.
func (d TypeDesc) MaxDynamicPaths() int {
	if d.typeNode == nil {
		return 0
	}
	return d.dynamicPaths
}

func (d TypeDesc) HasMaxDynamicPaths() bool {
	return d.Kind() == JSON && d.hasDynamicPath
}

func (d TypeDesc) JSONHints() []JSONHint {
	if d.Kind() != JSON {
		return nil
	}
	return slices.Clone(d.hints)
}

func (d TypeDesc) JSONSkips() []string {
	if d.Kind() != JSON {
		return nil
	}
	return slices.Clone(d.skips)
}

func (d TypeDesc) JSONSkipRegexps() []string {
	if d.Kind() != JSON {
		return nil
	}
	return slices.Clone(d.regexps)
}

func (d TypeDesc) QBitDim() int {
	if d.Kind() != QBit {
		return 0
	}
	return d.number
}

func (d TypeDesc) AggFunc() string {
	if d.typeNode == nil {
		return ""
	}
	return d.agg
}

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

func (d TypeDesc) Format() string {
	var out strings.Builder
	d.format(&out, false)
	return out.String()
}

func (d TypeDesc) canonicalFormat() string {
	var out strings.Builder
	d.format(&out, true)
	return out.String()
}

func (d TypeDesc) format(out *strings.Builder, canonical bool) {
	k := d.Kind()
	if k == Decimal && d.decimalAlias != "" && !canonical {
		out.WriteString(d.decimalAlias)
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
		out.WriteString(quoteTypeLiteral(s))
	}
	switch k {
	case FixedString:
		num(d.number)
	case Decimal:
		if d.decimalAlias == "" || canonical {
			num(int(d.precision))
		}
		num(int(d.scale))
	case DateTime, DateTime64, Time64:
		if k != DateTime {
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
				out.WriteString(field.Name)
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
			out.WriteString(quoteTypeLiteral(pattern))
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

func formatJSONPath(path, keyword string) string {
	if path != keyword && validateUnquotedJSONPath(path) == nil {
		return path
	}
	quoted, _ := sqllex.QuoteBacktick(path) // The parser rejects empty paths and controls.
	return quoted
}

// Escape decoded controls and invalid UTF-8 bytes so Format obeys the input grammar.
func quoteTypeLiteral(s string) string {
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
