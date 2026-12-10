package ckom

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

// TypeInfo describes an immutable ClickHouse type. Its zero value is invalid.
type TypeInfo struct{ desc chtype.TypeDesc }

// TypeField describes a tuple field. Name is empty for an unnamed field.
type TypeField struct {
	Name string
	Type TypeInfo
}

func (t TypeInfo) String() string            { return t.desc.String() }
func (t TypeInfo) Kind() string              { return t.desc.Kind().String() }
func (t TypeInfo) Valid() bool               { return t.desc.Kind() != chtype.Invalid }
func (t TypeInfo) IsNullable() bool          { return chtype.IsNullable(t.desc) }
func (t TypeInfo) IsNumeric() bool           { return chtype.IsNumeric(t.desc) }
func (t TypeInfo) Precision() uint8          { return t.desc.Precision() }
func (t TypeInfo) Scale() uint8              { return t.desc.Scale() }
func (t TypeInfo) Timezone() string          { return t.desc.Timezone() }
func (t TypeInfo) FixedLen() int             { return t.desc.FixedLen() }
func (t TypeInfo) QBitDim() int              { return t.desc.QBitDim() }
func (t TypeInfo) Elem() TypeInfo            { return TypeInfo{t.desc.Elem()} }
func (t TypeInfo) Key() TypeInfo             { return TypeInfo{t.desc.Key()} }
func (t TypeInfo) Value() TypeInfo           { return TypeInfo{t.desc.Value()} }
func (t TypeInfo) UnwrapStorage() TypeInfo   { return TypeInfo{chtype.UnwrapStorage(t.desc)} }
func (t TypeInfo) UnwrapValue() TypeInfo     { return TypeInfo{chtype.UnwrapValueType(t.desc)} }
func (t TypeInfo) Equal(other TypeInfo) bool { return t.desc.Equal(other.desc) }

// TupleFields returns a copy of the tuple fields in declaration order, or nil.
func (t TypeInfo) TupleFields() []TypeField {
	fields := t.desc.TupleFields()
	if len(fields) == 0 {
		return nil
	}
	out := make([]TypeField, len(fields))
	for i, field := range fields {
		out[i] = TypeField{Name: field.Name, Type: TypeInfo{field.Type}}
	}
	return out
}

// Variants returns a copy of the Variant members in canonical order, or nil.
func (t TypeInfo) Variants() []TypeInfo { return wrapTypeInfos(t.desc.Variants()) }

// AggFunc returns the aggregate function signature, or an empty string.
func (t TypeInfo) AggFunc() string { return t.desc.AggFunc() }

// AggArgs returns a copy of the aggregate argument types in declaration order, or nil.
func (t TypeInfo) AggArgs() []TypeInfo { return wrapTypeInfos(t.desc.AggArgs()) }

func wrapTypeInfos(descs []chtype.TypeDesc) []TypeInfo {
	if len(descs) == 0 {
		return nil
	}
	types := make([]TypeInfo, len(descs))
	for i, desc := range descs {
		types[i] = TypeInfo{desc}
	}
	return types
}

// ParseTypeInfo parses a complete ClickHouse type declaration.
func ParseTypeInfo(decl string) (TypeInfo, error) {
	d, err := chtype.Parse(decl)
	return TypeInfo{d}, err
}

// NormalizeAggregateSignature validates and canonicalizes an aggregate signature.
func NormalizeAggregateSignature(sig string) (string, error) {
	return chtype.NormalizeAggregateFunctionSignature(sig)
}

// ValidateIdentifier checks the grammar for one identifier segment.
func ValidateIdentifier(name string) error { return sqllex.ValidateIdentifier(name) }

// ValidateSingleStatement checks statement boundaries and removes a trailing terminator.
func ValidateSingleStatement(stmt string) (string, error) {
	return sqllex.ValidateSingleStatement(stmt)
}

// AnyDataType is the heterogeneous form of DataType.
type AnyDataType interface {
	TypeInfo() TypeInfo
	irType() chtype.TypeDesc
	typeError() error
}

// ConvertNativeParameter validates a parameter and converts compatible scalar values to their Native representation.
func (t TypeInfo) ConvertNativeParameter(value any) (any, error) {
	value = normalizeIRValue(t.desc, value)
	if _, err := chtype.FormatNativeParam(t.desc, value); err != nil {
		return nil, validationError("parameter", err)
	}
	if value != nil {
		if converted, ok := batchScalar(t.desc, value); ok {
			return converted, nil
		}
	}
	return value, nil
}

// DataType couples a ClickHouse type with its Go value type. An invalid
// declaration is reported when used to build a query or DDL statement.
type DataType[T any] struct {
	desc   chtype.TypeDesc
	nested []ir.ColumnDef
	err    error
}

func (t DataType[T]) String() string          { return t.desc.String() }
func (t DataType[T]) TypeInfo() TypeInfo      { return TypeInfo{t.desc} }
func (t DataType[T]) irType() chtype.TypeDesc { return t.desc }
func (t DataType[T]) typeError() error {
	if t.err != nil {
		return t.err
	}
	if t.desc.Kind() == chtype.Invalid {
		return fmt.Errorf("missing ClickHouse type")
	}
	return nil
}

// DataTypeFromInfo associates parsed SQL metadata with the caller's Go type.
func DataTypeFromInfo[T any](info TypeInfo) (DataType[T], error) {
	t := DataType[T]{desc: info.desc}
	t.err = t.typeError()
	return t, t.err
}

func parseDataType[T any](decl string) DataType[T] {
	d, err := chtype.Parse(decl)
	return DataType[T]{desc: d, err: err}
}

var scalarTypes = func() [chtype.IntervalYear + 1]chtype.TypeDesc {
	var types [chtype.IntervalYear + 1]chtype.TypeDesc
	for _, kind := range []chtype.Kind{
		chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.Int128, chtype.Int256,
		chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64, chtype.UInt128, chtype.UInt256,
		chtype.Float32, chtype.Float64, chtype.BFloat16, chtype.Bool, chtype.String,
		chtype.UUID, chtype.IPv4, chtype.IPv6, chtype.Date, chtype.Date32, chtype.Time,
		chtype.Point, chtype.Ring, chtype.LineString, chtype.MultiLineString, chtype.Polygon, chtype.MultiPolygon,
		chtype.MultiPoint, chtype.Geometry,
		chtype.IntervalNanosecond, chtype.IntervalMicrosecond, chtype.IntervalMillisecond,
		chtype.IntervalSecond, chtype.IntervalMinute, chtype.IntervalHour, chtype.IntervalDay,
		chtype.IntervalWeek, chtype.IntervalMonth, chtype.IntervalQuarter, chtype.IntervalYear,
	} {
		types[kind] = chtype.MustParse(kind.String())
	}
	return types
}()

func typeArguments(types []AnyDataType) ([]string, error) {
	args := make([]string, len(types))
	for i, typ := range types {
		if isNil(typ) {
			return nil, fmt.Errorf("missing type argument")
		}
		if err := typ.typeError(); err != nil {
			return nil, err
		}
		args[i] = typ.irType().String()
	}
	return args, nil
}

func compositeType[T any](name string, types ...AnyDataType) DataType[T] {
	args, err := typeArguments(types)
	if err != nil {
		return DataType[T]{err: err}
	}
	return parseDataType[T](name + "(" + strings.Join(args, ", ") + ")")
}

func FixedString(length int) DataType[string] {
	return parseDataType[string](fmt.Sprintf("FixedString(%d)", length))
}

func DateTime(tz ...string) DataType[time.Time] {
	return instantType[time.Time]("DateTime", nil, tz)
}

func DateTime32(tz ...string) DataType[time.Time] {
	return instantType[time.Time]("DateTime32", nil, tz)
}

func DateTime64(precision uint8, tz ...string) DataType[cktype.DateTime64] {
	return instantType[cktype.DateTime64]("DateTime64", []string{strconv.Itoa(int(precision))}, tz)
}

func instantType[T any](name string, args, tz []string) DataType[T] {
	if len(tz) > 1 {
		return DataType[T]{err: fmt.Errorf("%s accepts one timezone", name)}
	}
	if len(tz) == 1 {
		if _, err := time.LoadLocation(tz[0]); err != nil {
			return DataType[T]{err: err}
		}
		args = append(args, sqllex.QuoteSQLString(tz[0]))
	}
	if len(args) != 0 {
		name += "(" + strings.Join(args, ", ") + ")"
	}
	return parseDataType[T](name)
}

func Time64(precision uint8) DataType[cktype.Time64] {
	return parseDataType[cktype.Time64](fmt.Sprintf("Time64(%d)", precision))
}

func Decimal(precision, scale uint8) DataType[cktype.Decimal] {
	return parseDataType[cktype.Decimal]("Decimal(" + strconv.Itoa(int(precision)) + ", " + strconv.Itoa(int(scale)) + ")")
}

func Decimal32(scale uint8) DataType[cktype.Decimal] {
	return parseDataType[cktype.Decimal](fmt.Sprintf("Decimal32(%d)", scale))
}

func Decimal64(scale uint8) DataType[cktype.Decimal] {
	return parseDataType[cktype.Decimal](fmt.Sprintf("Decimal64(%d)", scale))
}

func Decimal128(scale uint8) DataType[cktype.Decimal] {
	return parseDataType[cktype.Decimal](fmt.Sprintf("Decimal128(%d)", scale))
}

func Decimal256(scale uint8) DataType[cktype.Decimal] {
	return parseDataType[cktype.Decimal](fmt.Sprintf("Decimal256(%d)", scale))
}

// EnumMember pairs a nonempty label with its stored signed integer.
type EnumMember struct {
	Label string
	Value int
}

func Enum8(members ...EnumMember) DataType[string]          { return Enum8As[string](members...) }
func Enum16(members ...EnumMember) DataType[string]         { return Enum16As[string](members...) }
func Enum8As[S ~string](members ...EnumMember) DataType[S]  { return enumType[S]("Enum8", members) }
func Enum16As[S ~string](members ...EnumMember) DataType[S] { return enumType[S]("Enum16", members) }

func quoteTypeArgument(s string) string {
	// Preserve malformed input so the type parser rejects it.
	if !utf8.ValidString(s) {
		return sqllex.QuoteSQLString(s)
	}
	return chtype.QuoteTypeLiteral(s)
}

func enumType[S ~string](name string, members []EnumMember) DataType[S] {
	args := make([]string, len(members))
	for i, member := range members {
		if member.Label == "" {
			return DataType[S]{err: fmt.Errorf("%s labels must be nonempty", name)}
		}
		args[i] = fmt.Sprintf("%s = %d", quoteTypeArgument(member.Label), member.Value)
	}
	return parseDataType[S](name + "(" + strings.Join(args, ", ") + ")")
}

func Nullable[T any](inner DataType[T]) DataType[cktype.Option[T]] {
	return compositeType[cktype.Option[T]]("Nullable", inner)
}
func LowCardinality[T any](inner DataType[T]) DataType[T] {
	return compositeType[T]("LowCardinality", inner)
}
func Array[T any](elem DataType[T]) DataType[[]T] { return compositeType[[]T]("Array", elem) }
func Map[K comparable, V any](key DataType[K], value DataType[V]) DataType[[]cktype.MapEntry[K, V]] {
	return compositeType[[]cktype.MapEntry[K, V]]("Map", key, value)
}
func Variant(members ...AnyDataType) DataType[cktype.Variant] {
	return compositeType[cktype.Variant]("Variant", members...)
}

func Dynamic(maxTypes ...int) DataType[cktype.Dynamic] {
	switch len(maxTypes) {
	case 0:
		return parseDataType[cktype.Dynamic]("Dynamic")
	case 1:
		return parseDataType[cktype.Dynamic](fmt.Sprintf("Dynamic(max_types = %d)", maxTypes[0]))
	default:
		return DataType[cktype.Dynamic]{err: fmt.Errorf("Dynamic accepts one max_types value")}
	}
}

func QBit[T cktype.QBitElement](elem DataType[T], dim int) DataType[cktype.QBit[T]] {
	if err := elem.typeError(); err != nil {
		return DataType[cktype.QBit[T]]{err: err}
	}
	return parseDataType[cktype.QBit[T]](fmt.Sprintf("QBit(%s, %d)", elem, dim))
}

// NestedField is a named field in a Nested column.
type NestedField struct {
	name string
	typ  AnyDataType
}

func Field[T any](name string, typ DataType[T]) NestedField { return NestedField{name, typ} }

func Nested(fields ...NestedField) DataType[[]map[string]any] {
	args := make([]string, len(fields))
	defs := make([]ir.ColumnDef, len(fields))
	for i, field := range fields {
		if err := ValidateIdentifier(field.name); err != nil {
			return DataType[[]map[string]any]{err: err}
		}
		if err := field.typ.typeError(); err != nil {
			return DataType[[]map[string]any]{err: err}
		}
		d := field.typ.irType()
		args[i], defs[i] = field.name+" "+d.String(), ir.ColumnDef{Name: field.name, Type: d}
	}
	t := parseDataType[[]map[string]any]("Nested(" + strings.Join(args, ", ") + ")")
	t.nested = defs
	return t
}

// JSONOption is a checked JSON column declaration option.
type JSONOption struct {
	sql string
	err error
}

func MaxDynamicPaths(n int) JSONOption {
	return JSONOption{sql: fmt.Sprintf("max_dynamic_paths = %d", n)}
}
func MaxDynamicTypes(n int) JSONOption {
	return JSONOption{sql: fmt.Sprintf("max_dynamic_types = %d", n)}
}

func JSONHintPath[T any](path string, typ DataType[T]) JSONOption {
	return JSONOption{sql: path + " " + typ.String(), err: cmp.Or(sqllex.ValidatePath(path), typ.typeError())}
}
func SkipPath(path string) JSONOption {
	return JSONOption{sql: "SKIP " + path, err: sqllex.ValidatePath(path)}
}
func SkipRegexp(pattern string) JSONOption {
	return JSONOption{sql: "SKIP REGEXP " + quoteTypeArgument(pattern)}
}
func JSON(opts ...JSONOption) DataType[cktype.JSONDoc] {
	if len(opts) == 0 {
		return parseDataType[cktype.JSONDoc]("JSON")
	}
	args := make([]string, len(opts))
	for i, option := range opts {
		if option.err != nil {
			return DataType[cktype.JSONDoc]{err: option.err}
		}
		if option.sql == "" {
			return DataType[cktype.JSONDoc]{err: fmt.Errorf("empty JSON option")}
		}
		args[i] = option.sql
	}
	return parseDataType[cktype.JSONDoc]("JSON(" + strings.Join(args, ", ") + ")")
}

func AggregateFunction[T any](signature string, args ...AnyDataType) DataType[cktype.AggState[T]] {
	return aggregateType[cktype.AggState[T]]("AggregateFunction", signature, args...)
}
func SimpleAggregateFunction[T any](fnName string, val DataType[T]) DataType[T] {
	return aggregateType[T]("SimpleAggregateFunction", fnName, val)
}

func aggregateType[T any](name, signature string, types ...AnyDataType) DataType[T] {
	sig, err := NormalizeAggregateSignature(signature)
	if err != nil {
		return DataType[T]{err: err}
	}
	args, err := typeArguments(types)
	if err != nil {
		return DataType[T]{err: err}
	}
	return parseDataType[T](name + "(" + strings.Join(append([]string{sig}, args...), ", ") + ")")
}

// AnyColumn describes a column for schema registration.
type AnyColumn interface {
	Name() string
	TypeInfo() TypeInfo
	irColumnDef() ir.ColumnDef
	columnStateValue() columnState
}

// WriteColumn is a column that can be named as an insert target.
type WriteColumn interface {
	AnyColumn
	irWriteColumn() ir.ColumnDef
}

// BindableColumn retains its concrete column role when bound to a table.
type BindableColumn[C any] interface {
	AnyColumn
	bindColumn(owner, source uint64, name, alias string) C
}

// ColExpr is a typed reference to a readable column.
type ColExpr[T any] interface {
	Expr[T]
	Name() string
	columnRef() ir.ColumnRef
}

type columnState struct {
	def                     ir.ColumnDef
	ref                     ir.ColumnRef
	read                    *expressionData
	owner                   uint64
	err, keyErr             error
	codec, ttl, defaultExpr expressionData
}

// Col is a typed readable column reference.
type Col[T any] struct{ columnState }

func (c Col[T]) Name() string       { return c.def.Name }
func (c Col[T]) TypeInfo() TypeInfo { return TypeInfo{c.def.Type} }
func (c Col[T]) columnRef() ir.ColumnRef {
	ref := c.ref
	ref.Name, ref.Key, ref.Type = c.def.Name, c.def.Key, c.def.Type
	ref.Computed = c.def.Role == ir.ColumnAlias || c.def.Role == ir.ColumnMaterialized
	ref.Ephemeral = c.def.Role == ir.ColumnEphemeral
	return ref
}
func (c Col[T]) irExpr() ir.ExprNode {
	if c.read != nil {
		return c.read.node
	}
	return c.columnRef()
}
func (c Col[T]) exprType() chtype.TypeDesc       { return c.def.Type }
func (c Col[T]) cachedExprData() *expressionData { return c.read }
func (c Col[T]) exprData() expressionData {
	if c.read != nil {
		return *c.read
	}
	ref := c.columnRef()
	return expressionData{node: ref, typ: c.def.Type, err: cmp.Or(c.err, c.keyErr), refs: []ir.ColumnRef{ref}}
}
func (Col[T]) valueType() (v T)                { return }
func (c Col[T]) irColumnDef() ir.ColumnDef     { return c.def }
func (c Col[T]) columnStateValue() columnState { return c.columnState }
func (c Col[T]) bound(owner, source uint64, name, alias string) Col[T] {
	c.owner, c.ref.SourceID, c.ref.SourceName, c.ref.SourceAlias = owner, source, name, alias
	c.read = nil
	c.read = new(c.exprData())
	return c
}

// WritableCol is a readable column that can be included in INSERT.
type WritableCol[T any] struct{ Col[T] }

func (c WritableCol[T]) irWriteColumn() ir.ColumnDef { return c.def }
func (c WritableCol[T]) bindColumn(owner, source uint64, name, alias string) WritableCol[T] {
	return WritableCol[T]{c.Col.bound(owner, source, name, alias)}
}

// ComputedCol is a readable MATERIALIZED or ALIAS column.
type ComputedCol[T any] struct{ Col[T] }

func (c ComputedCol[T]) bindColumn(owner, source uint64, name, alias string) ComputedCol[T] {
	return ComputedCol[T]{c.Col.bound(owner, source, name, alias)}
}

// EphemeralCol is an insert-only column with an optional DDL default.
type EphemeralCol[T any] struct{ col Col[T] }

func (c EphemeralCol[T]) Name() string                  { return c.col.Name() }
func (c EphemeralCol[T]) TypeInfo() TypeInfo            { return c.col.TypeInfo() }
func (c EphemeralCol[T]) irColumnDef() ir.ColumnDef     { return c.col.def }
func (c EphemeralCol[T]) irWriteColumn() ir.ColumnDef   { return c.col.def }
func (c EphemeralCol[T]) columnStateValue() columnState { return c.col.columnState }
func (c EphemeralCol[T]) bindColumn(owner, source uint64, name, alias string) EphemeralCol[T] {
	return EphemeralCol[T]{c.col.bound(owner, source, name, alias)}
}

// Ref provides a reference for sibling column expressions in DDL.
func (c EphemeralCol[T]) Ref() Expr[T] { return c.col }

// Column declares a writable column. AddColumn or ColFrom binds its source.
func Column[T any](name string, typ DataType[T]) WritableCol[T] {
	def := ir.ColumnDef{Name: name, Type: typ.desc, Nested: typ.nested}
	err := cmp.Or(sqllex.ValidatePath(name), typ.typeError())
	return WritableCol[T]{Col[T]{columnState{def: def, err: err}}}
}

func (c WritableCol[T]) setDefault(mode ir.DefaultMode, role ir.ColumnRole, value any, e AnyExpr) Col[T] {
	c.def.DefaultMode, c.def.Role, c.def.DefaultValue = mode, role, value
	c.read = nil
	c.def.DefaultExpr, c.defaultExpr = nil, expressionData{}
	if e != nil || mode == ir.DefaultExpr || mode == ir.DefaultMaterialized || mode == ir.DefaultAlias {
		c.defaultExpr = dataOf(e)
		c.def.DefaultExpr = c.defaultExpr.node
	}
	return c.Col
}

func (c WritableCol[T]) Default(v T) WritableCol[T] {
	return WritableCol[T]{c.setDefault(ir.DefaultValue, ir.ColumnWritable, normalizeIRValue(c.def.Type, v), nil)}
}
func (c WritableCol[T]) DefaultExpr(e Expr[T]) WritableCol[T] {
	return WritableCol[T]{c.setDefault(ir.DefaultExpr, ir.ColumnWritable, nil, e)}
}
func (c WritableCol[T]) Materialized(e Expr[T]) ComputedCol[T] {
	return ComputedCol[T]{c.setDefault(ir.DefaultMaterialized, ir.ColumnMaterialized, nil, e)}
}
func (c WritableCol[T]) Alias(e Expr[T]) ComputedCol[T] {
	return ComputedCol[T]{c.setDefault(ir.DefaultAlias, ir.ColumnAlias, nil, e)}
}
func (c WritableCol[T]) Ephemeral(e ...Expr[T]) EphemeralCol[T] {
	if len(e) > 1 {
		c.err = cmp.Or(c.err, fmt.Errorf("EPHEMERAL accepts one default expression"))
	}
	col := c.setDefault(ir.DefaultEphemeral, ir.ColumnEphemeral, nil, nil)
	if len(e) != 0 {
		col.defaultExpr = dataOf(e[0])
		col.def.DefaultExpr = col.defaultExpr.node
	}
	return EphemeralCol[T]{col}
}

// CodecSpec describes a codec and its DDL arguments.
type CodecSpec struct {
	Name string
	Args []AnyExpr
}

func NewCodec(name string, args ...AnyExpr) CodecSpec {
	return CodecSpec{Name: name, Args: slices.Clone(args)}
}

func (c Col[T]) withCodecs(codecs []CodecSpec) Col[T] {
	c.codec = expressionData{}
	c.def.Codecs = make([]ir.CodecSpec, len(codecs))
	for i, codec := range codecs {
		args, err := ddlExprs(codec.Args, &c.codec.refs)
		c.codec.err = cmp.Or(c.codec.err, ValidateIdentifier(codec.Name), err)
		c.def.Codecs[i] = ir.CodecSpec{Name: codec.Name, Args: args}
	}
	return c
}

func (c Col[T]) withTTL(expr AnyExpr) Col[T] {
	c.ttl = dataOf(expr)
	c.def.TTL = c.ttl.node
	return c
}

func (c Col[T]) withKey(key string) Col[T] {
	c.def.Key, c.keyErr = key, ValidateIdentifier(key)
	c.read = nil
	return c
}

func CodecZSTD(level ...int) CodecSpec        { return integerCodec("ZSTD", level) }
func CodecLZ4() CodecSpec                     { return NewCodec("LZ4") }
func CodecLZ4HC(level ...int) CodecSpec       { return integerCodec("LZ4HC", level) }
func CodecDelta(bytes ...int) CodecSpec       { return integerCodec("Delta", bytes) }
func CodecDoubleDelta(bytes ...int) CodecSpec { return integerCodec("DoubleDelta", bytes) }
func CodecGorilla(bytes ...int) CodecSpec     { return integerCodec("Gorilla", bytes) }
func CodecT64() CodecSpec                     { return NewCodec("T64") }
func CodecNone() CodecSpec                    { return NewCodec("NONE") }
func integerCodec(name string, values []int) CodecSpec {
	args := make([]AnyExpr, len(values))
	for i, value := range values {
		args[i] = LiteralAny(value)
	}
	return NewCodec(name, args...)
}

func Int8() DataType[int8]   { return DataType[int8]{desc: scalarTypes[chtype.Int8]} }
func Int16() DataType[int16] { return DataType[int16]{desc: scalarTypes[chtype.Int16]} }
func Int32() DataType[int32] { return DataType[int32]{desc: scalarTypes[chtype.Int32]} }
func Int64() DataType[int64] { return DataType[int64]{desc: scalarTypes[chtype.Int64]} }
func Int128() DataType[cktype.Int128] {
	return DataType[cktype.Int128]{desc: scalarTypes[chtype.Int128]}
}
func Int256() DataType[cktype.Int256] {
	return DataType[cktype.Int256]{desc: scalarTypes[chtype.Int256]}
}
func UInt8() DataType[uint8]   { return DataType[uint8]{desc: scalarTypes[chtype.UInt8]} }
func UInt16() DataType[uint16] { return DataType[uint16]{desc: scalarTypes[chtype.UInt16]} }
func UInt32() DataType[uint32] { return DataType[uint32]{desc: scalarTypes[chtype.UInt32]} }
func UInt64() DataType[uint64] { return DataType[uint64]{desc: scalarTypes[chtype.UInt64]} }
func UInt128() DataType[cktype.UInt128] {
	return DataType[cktype.UInt128]{desc: scalarTypes[chtype.UInt128]}
}
func UInt256() DataType[cktype.UInt256] {
	return DataType[cktype.UInt256]{desc: scalarTypes[chtype.UInt256]}
}
func Float32() DataType[float32] { return DataType[float32]{desc: scalarTypes[chtype.Float32]} }
func Float64() DataType[float64] { return DataType[float64]{desc: scalarTypes[chtype.Float64]} }
func BFloat16() DataType[cktype.BFloat16] {
	return DataType[cktype.BFloat16]{desc: scalarTypes[chtype.BFloat16]}
}
func Bool() DataType[bool]        { return DataType[bool]{desc: scalarTypes[chtype.Bool]} }
func String() DataType[string]    { return DataType[string]{desc: scalarTypes[chtype.String]} }
func UUID() DataType[cktype.UUID] { return DataType[cktype.UUID]{desc: scalarTypes[chtype.UUID]} }
func IPv4() DataType[netip.Addr]  { return DataType[netip.Addr]{desc: scalarTypes[chtype.IPv4]} }
func IPv6() DataType[netip.Addr]  { return DataType[netip.Addr]{desc: scalarTypes[chtype.IPv6]} }
func Date() DataType[cktype.Date] { return DataType[cktype.Date]{desc: scalarTypes[chtype.Date]} }
func Date32() DataType[cktype.Date32] {
	return DataType[cktype.Date32]{desc: scalarTypes[chtype.Date32]}
}
func Time() DataType[cktype.Time]   { return DataType[cktype.Time]{desc: scalarTypes[chtype.Time]} }
func Point() DataType[cktype.Point] { return DataType[cktype.Point]{desc: scalarTypes[chtype.Point]} }
func Ring() DataType[cktype.Ring]   { return DataType[cktype.Ring]{desc: scalarTypes[chtype.Ring]} }
func LineString() DataType[cktype.LineString] {
	return DataType[cktype.LineString]{desc: scalarTypes[chtype.LineString]}
}
func MultiLineString() DataType[cktype.MultiLineString] {
	return DataType[cktype.MultiLineString]{desc: scalarTypes[chtype.MultiLineString]}
}
func Polygon() DataType[cktype.Polygon] {
	return DataType[cktype.Polygon]{desc: scalarTypes[chtype.Polygon]}
}
func MultiPolygon() DataType[cktype.MultiPolygon] {
	return DataType[cktype.MultiPolygon]{desc: scalarTypes[chtype.MultiPolygon]}
}
func MultiPoint() DataType[cktype.MultiPoint] {
	return DataType[cktype.MultiPoint]{desc: scalarTypes[chtype.MultiPoint]}
}
func Geometry() DataType[cktype.Geometry] {
	return DataType[cktype.Geometry]{desc: scalarTypes[chtype.Geometry]}
}
func IntervalNanosecond() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalNanosecond]}
}
func IntervalMicrosecond() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalMicrosecond]}
}
func IntervalMillisecond() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalMillisecond]}
}
func IntervalSecond() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalSecond]}
}
func IntervalMinute() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalMinute]}
}
func IntervalHour() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalHour]}
}
func IntervalDay() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalDay]}
}
func IntervalWeek() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalWeek]}
}
func IntervalMonth() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalMonth]}
}
func IntervalQuarter() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalQuarter]}
}
func IntervalYear() DataType[cktype.Interval] {
	return DataType[cktype.Interval]{desc: scalarTypes[chtype.IntervalYear]}
}

// Pair holds a 2-element ClickHouse tuple in positional order.
type Pair[A, B any] struct {
	V1 A
	V2 B
}

func (v Pair[A, B]) tupleElements() []any { return []any{v.V1, v.V2} }
func Tuple2[A, B any](a DataType[A], b DataType[B]) DataType[Pair[A, B]] {
	return compositeType[Pair[A, B]]("Tuple", a, b)
}

// Triple holds a 3-element ClickHouse tuple in positional order.
type Triple[A, B, C any] struct {
	V1 A
	V2 B
	V3 C
}

func (v Triple[A, B, C]) tupleElements() []any { return []any{v.V1, v.V2, v.V3} }
func Tuple3[A, B, C any](a DataType[A], b DataType[B], c DataType[C]) DataType[Triple[A, B, C]] {
	return compositeType[Triple[A, B, C]]("Tuple", a, b, c)
}

// Quad holds a 4-element ClickHouse tuple in positional order.
type Quad[A, B, C, D any] struct {
	V1 A
	V2 B
	V3 C
	V4 D
}

func (v Quad[A, B, C, D]) tupleElements() []any { return []any{v.V1, v.V2, v.V3, v.V4} }
func Tuple4[A, B, C, D any](a DataType[A], b DataType[B], c DataType[C], d DataType[D]) DataType[Quad[A, B, C, D]] {
	return compositeType[Quad[A, B, C, D]]("Tuple", a, b, c, d)
}

// Quint holds a 5-element ClickHouse tuple in positional order.
type Quint[A, B, C, D, E any] struct {
	V1 A
	V2 B
	V3 C
	V4 D
	V5 E
}

func (v Quint[A, B, C, D, E]) tupleElements() []any { return []any{v.V1, v.V2, v.V3, v.V4, v.V5} }
func Tuple5[A, B, C, D, E any](a DataType[A], b DataType[B], c DataType[C], d DataType[D], e DataType[E]) DataType[Quint[A, B, C, D, E]] {
	return compositeType[Quint[A, B, C, D, E]]("Tuple", a, b, c, d, e)
}
func (c WritableCol[T]) Codec(codecs ...CodecSpec) WritableCol[T] {
	c.Col = c.Col.withCodecs(codecs)
	return c
}
func (c WritableCol[T]) TTL(expr AnyExpr) WritableCol[T] {
	c.Col = c.Col.withTTL(expr)
	return c
}
func (c WritableCol[T]) Comment(text string) WritableCol[T] {
	c.Col.def.Comment, c.Col.def.HasComment = text, true
	return c
}
func (c WritableCol[T]) Key(key string) WritableCol[T] {
	c.Col = c.Col.withKey(key)
	return c
}
func (c WritableCol[T]) RequiredOnInsert() WritableCol[T] {
	c.Col.def.RequiredOnInsert = true
	return c
}
func (c ComputedCol[T]) Codec(codecs ...CodecSpec) ComputedCol[T] {
	c.Col = c.Col.withCodecs(codecs)
	return c
}
func (c ComputedCol[T]) TTL(expr AnyExpr) ComputedCol[T] {
	c.Col = c.Col.withTTL(expr)
	return c
}
func (c ComputedCol[T]) Comment(text string) ComputedCol[T] {
	c.Col.def.Comment, c.Col.def.HasComment = text, true
	return c
}
func (c ComputedCol[T]) Key(key string) ComputedCol[T] {
	c.Col = c.Col.withKey(key)
	return c
}
func (c EphemeralCol[T]) Codec(codecs ...CodecSpec) EphemeralCol[T] {
	c.col = c.col.withCodecs(codecs)
	return c
}
func (c EphemeralCol[T]) TTL(expr AnyExpr) EphemeralCol[T] {
	c.col = c.col.withTTL(expr)
	return c
}
func (c EphemeralCol[T]) Comment(text string) EphemeralCol[T] {
	c.col.def.Comment, c.col.def.HasComment = text, true
	return c
}
func (c EphemeralCol[T]) Key(key string) EphemeralCol[T] {
	c.col = c.col.withKey(key)
	return c
}
func (c EphemeralCol[T]) RequiredOnInsert() EphemeralCol[T] {
	c.col.def.RequiredOnInsert = true
	return c
}
