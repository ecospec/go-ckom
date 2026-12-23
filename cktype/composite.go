package cktype

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

type taggedValue struct {
	typeName string
	value    any
}
type taggedJSON struct {
	Type  string         `json:"type"`
	Value jsontext.Value `json:"value"`
}

func checkedName(s string) bool { return s != "" && s == strings.TrimSpace(s) && utf8.ValidString(s) }
func cloneTagged(v any) any {
	switch v := v.(type) {
	case []byte:
		return bytes.Clone(v)
	case jsontext.Value:
		return v.Clone()
	}
	return v
}
func newTagged(name string, value any) (taggedValue, error) {
	if !checkedName(name) || isNilPointer(value) {
		return taggedValue{}, fmt.Errorf("cktype: non-null tagged values require a type name and value")
	}
	if raw, ok := value.(jsontext.Value); ok && (!raw.IsValid() || isJSONNull(raw)) {
		return taggedValue{}, fmt.Errorf("cktype: invalid tagged JSON payload")
	}
	return taggedValue{typeName: name, value: cloneTagged(value)}, nil
}
func taggedAs[T any](v taggedValue, name string) (T, bool) {
	var zero T
	if v.typeName == "" || v.typeName != name {
		return zero, false
	}
	if out, ok := cloneTagged(v.value).(T); ok {
		return out, true
	}
	if raw, ok := v.value.(jsontext.Value); ok {
		var out T
		if jsonv2.Unmarshal(raw, &out) == nil {
			return out, true
		}
	}
	return zero, false
}
func (v taggedValue) marshal() ([]byte, error) {
	if v.typeName == "" {
		return []byte("null"), nil
	}
	raw, err := jsonv2.Marshal(v.value)
	if err != nil {
		return nil, err
	}
	if isJSONNull(raw) {
		return nil, fmt.Errorf("cktype: tagged payload encoded as null")
	}
	return jsonv2.Marshal(taggedJSON{Type: v.typeName, Value: raw})
}
func (v taggedValue) sqlValue() (any, error) {
	if v.typeName == "" {
		return nil, nil
	}
	raw, err := v.marshal()
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}
func (v taggedValue) string() string {
	if v.typeName == "" {
		return "NULL"
	}
	return fmt.Sprintf("%s(%v)", v.typeName, v.value)
}
func parseTagged(data []byte) (taggedValue, error) {
	if isJSONNull(data) {
		return taggedValue{}, nil
	}
	var in taggedJSON
	if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return taggedValue{}, err
	}
	return newTagged(in.Type, in.Value)
}
func scanTagged[T ~struct {
	typeName string
	value    any
}](dst *T, src any, label string) error {
	if p, ok := src.(*T); ok {
		if p == nil {
			*dst = T{}
			return nil
		}
		src = *p
	}
	switch x := src.(type) {
	case nil:
		*dst = T{}
		return nil
	case T:
		tv := taggedValue(x)
		*dst = T(taggedValue{typeName: tv.typeName, value: cloneTagged(tv.value)})
		return nil
	case string:
		out, err := parseTagged([]byte(x))
		return setDecoded(dst, T(out), err)
	case []byte:
		out, err := parseTagged(x)
		return setDecoded(dst, T(out), err)
	}
	return fmt.Errorf("cktype: cannot scan %T into *%s", src, label)
}

// Variant represents the active member of a ClickHouse Variant (zero value is null).
type Variant taggedValue

func NullVariant() Variant { return Variant{} }
func NewVariant(typeName string, value any) (Variant, error) {
	v, err := newTagged(typeName, value)
	return Variant(v), err
}
func VariantAs[T any](v Variant, typeName string) (T, bool) {
	return taggedAs[T](taggedValue(v), typeName)
}
func (v Variant) Type() string                 { return v.typeName }
func (v Variant) Value() any                   { return cloneTagged(v.value) }
func (v Variant) IsNull() bool                 { return v.typeName == "" }
func (v Variant) String() string               { return taggedValue(v).string() }
func (v Variant) MarshalJSON() ([]byte, error) { return taggedValue(v).marshal() }
func (v Variant) SQLValue() (any, error)       { return taggedValue(v).sqlValue() }
func (v *Variant) Scan(src any) error          { return scanTagged(v, src, "Variant") }
func (v *Variant) UnmarshalJSON(data []byte) error {
	out, err := parseTagged(data)
	return setDecoded(v, Variant(out), err)
}

// Dynamic represents a value and its runtime ClickHouse type (zero value is null).
type Dynamic taggedValue

func NullDynamic() Dynamic { return Dynamic{} }
func NewDynamic(typeName string, value any) (Dynamic, error) {
	v, err := newTagged(typeName, value)
	return Dynamic(v), err
}
func DynamicAs[T any](v Dynamic, typeName string) (T, bool) {
	return taggedAs[T](taggedValue(v), typeName)
}
func (v Dynamic) Type() string                 { return v.typeName }
func (v Dynamic) Value() any                   { return cloneTagged(v.value) }
func (v Dynamic) IsNull() bool                 { return v.typeName == "" }
func (v Dynamic) String() string               { return taggedValue(v).string() }
func (v Dynamic) MarshalJSON() ([]byte, error) { return taggedValue(v).marshal() }
func (v Dynamic) SQLValue() (any, error)       { return taggedValue(v).sqlValue() }
func (v *Dynamic) Scan(src any) error          { return scanTagged(v, src, "Dynamic") }
func (v *Dynamic) UnmarshalJSON(data []byte) error {
	out, err := parseTagged(data)
	return setDecoded(v, Dynamic(out), err)
}

// AggState owns an opaque ClickHouse aggregate state. T is its finalized Go type.
type AggState[T any] struct {
	signature string
	payload   []byte
}
type aggStateJSON struct {
	Signature string `json:"signature"`
	Payload   []byte `json:"payload"`
}

func NewAggState[T any](signature string, payload []byte) (AggState[T], error) {
	if !checkedName(signature) {
		return AggState[T]{}, fmt.Errorf("cktype: aggregate state requires a signature")
	}
	return AggState[T]{signature: signature, payload: bytes.Clone(payload)}, nil
}
func (a AggState[T]) Signature() string               { return a.signature }
func (a AggState[T]) Payload() []byte                 { return bytes.Clone(a.payload) }
func (a AggState[T]) AppendPayload(dst []byte) []byte { return append(dst, a.payload...) }
func (a AggState[T]) Len() int                        { return len(a.payload) }
func (a AggState[T]) IsZero() bool                    { return a.signature == "" }
func (a AggState[T]) String() string                  { return fmt.Sprintf("%s (%d bytes)", a.signature, a.Len()) }
func (a AggState[T]) Equal(r AggState[T]) bool {
	return a.signature == r.signature && bytes.Equal(a.payload, r.payload)
}
func (a AggState[T]) MarshalJSON() ([]byte, error) {
	if a.IsZero() {
		return []byte("null"), nil
	}
	return jsonv2.Marshal(aggStateJSON{Signature: a.signature, Payload: a.payload})
}
func (a *AggState[T]) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*a = AggState[T]{}
		return nil
	}
	var in aggStateJSON
	if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	v, err := NewAggState[T](in.Signature, in.Payload)
	return setDecoded(a, v, err)
}

// MapEntry is one member of an ordered ClickHouse Map value.
type MapEntry[K, V any] struct {
	Key   K
	Value V
}

// MapCollisionPolicy controls conversion of duplicate entries to a Go map.
type MapCollisionPolicy uint8

const (
	MapCollisionError MapCollisionPolicy = iota
	MapCollisionKeepFirst
	MapCollisionKeepLast
)

func EntriesToMap[K comparable, V any](entries []MapEntry[K, V], policy MapCollisionPolicy) (map[K]V, error) {
	if policy > MapCollisionKeepLast {
		return nil, fmt.Errorf("cktype: invalid map collision policy %d", policy)
	}
	out := make(map[K]V, len(entries))
	for _, e := range entries {
		if key := reflect.ValueOf(e.Key); key.IsValid() && !key.Comparable() {
			return nil, fmt.Errorf("cktype: key of type %T cannot be used in a map", e.Key)
		}
		if _, exists := out[e.Key]; exists {
			if policy == MapCollisionError {
				return nil, fmt.Errorf("cktype: duplicate map key %v", e.Key)
			}
			if policy == MapCollisionKeepFirst {
				continue
			}
		}
		out[e.Key] = e.Value
	}
	return out, nil
}
func MapToEntries[K cmp.Ordered, V any](m map[K]V) []MapEntry[K, V] {
	out := make([]MapEntry[K, V], 0, len(m))
	for k, v := range m {
		out = append(out, MapEntry[K, V]{Key: k, Value: v})
	}
	slices.SortFunc(out, func(a, b MapEntry[K, V]) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// Point is a pair of finite Cartesian coordinates.
type Point [2]float64

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
func NewPoint(x, y float64) (Point, error) {
	p := Point{x, y}
	if err := p.Validate(); err != nil {
		return Point{}, err
	}
	return p, nil
}
func (p Point) X() float64                       { return p[0] }
func (p Point) Y() float64                       { return p[1] }
func (p Point) IsFinite() bool                   { return finite(p[0]) && finite(p[1]) }
func (p Point) MarshalJSON() ([]byte, error)     { return jsonv2.Marshal([2]float64(p)) }
func (p Point) MarshalText() ([]byte, error)     { return p.MarshalJSON() }
func (p *Point) UnmarshalText(data []byte) error { return p.UnmarshalJSON(data) }
func (p Point) SQLValue() (any, error)           { return jsonSQLValue(p) }
func (p *Point) Scan(src any) error              { return scanGeo(p, src, p.UnmarshalJSON) }
func (p Point) Validate() error {
	if !p.IsFinite() {
		return fmt.Errorf("cktype: point coordinates must be finite")
	}
	return nil
}
func (p Point) AppendBinary(dst []byte) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return dst, err
	}
	dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(p[0]))
	return binary.LittleEndian.AppendUint64(dst, math.Float64bits(p[1])), nil
}
func (p *Point) ReadBinary(src []byte) (int, error) {
	v, n, err := readFixed(src, 16, func(b []byte) (Point, error) {
		return NewPoint(math.Float64frombits(binary.LittleEndian.Uint64(b)), math.Float64frombits(binary.LittleEndian.Uint64(b[8:])))
	})
	return n, setDecoded(p, v, err)
}
func (p Point) AppendText(dst []byte) ([]byte, error) {
	raw, err := p.MarshalJSON()
	if err != nil {
		return dst, err
	}
	return append(dst, raw...), nil
}
func (p *Point) UnmarshalJSON(data []byte) error {
	var raw [2]jsontext.Value
	if err := unmarshalArray(data, &raw); err != nil {
		return err
	}
	var out Point
	for i, v := range raw {
		if !jsonNumber(v) {
			return fmt.Errorf("cktype: expected a numeric point coordinate")
		}
		if err := jsonv2.Unmarshal(v, &out[i]); err != nil {
			return err
		}
	}
	*p = out
	return nil
}

func validateParts[P interface{ Validate() error }](parts []P) error {
	for i, part := range parts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("cktype: geometry element %d: %w", i, err)
		}
	}
	return nil
}
func decodeGeometry[S ~[]P, P any](dst *S, raw []byte) error {
	var parts []P
	err := unmarshalArray(raw, &parts)
	return setDecoded(dst, S(parts), err)
}
func scanGeo[T interface{ Validate() error }](dst *T, src any, parse func([]byte) error) error {
	return scanJSON(dst, src, parse, T.Validate)
}

type Ring []Point

func (g Ring) Validate() error                 { return validateParts(g) }
func (g Ring) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]Point(g)) }
func (g *Ring) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g Ring) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *Ring) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

type LineString []Point

func (g LineString) Validate() error                 { return validateParts(g) }
func (g LineString) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]Point(g)) }
func (g *LineString) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g LineString) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *LineString) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

type MultiLineString []LineString

func (g MultiLineString) Validate() error                 { return validateParts(g) }
func (g MultiLineString) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]LineString(g)) }
func (g *MultiLineString) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g MultiLineString) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *MultiLineString) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

type Polygon []Ring

func (g Polygon) Validate() error                 { return validateParts(g) }
func (g Polygon) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]Ring(g)) }
func (g *Polygon) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g Polygon) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *Polygon) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

type MultiPolygon []Polygon

func (g MultiPolygon) Validate() error                 { return validateParts(g) }
func (g MultiPolygon) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]Polygon(g)) }
func (g *MultiPolygon) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g MultiPolygon) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *MultiPolygon) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

type MultiPoint []Point

func (g MultiPoint) Validate() error                 { return validateParts(g) }
func (g MultiPoint) MarshalJSON() ([]byte, error)    { return jsonv2.Marshal([]Point(g)) }
func (g *MultiPoint) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }
func (g MultiPoint) SQLValue() (any, error)          { return jsonSQLValue(g) }
func (g *MultiPoint) Scan(src any) error             { return scanGeo(g, src, g.UnmarshalJSON) }

// Geometry represents a ClickHouse Geometry union (zero value is null).
type Geometry struct {
	typeName string
	value    any
	untagged bool
}

func NullGeometry() Geometry { return Geometry{} }

func cloneGeo(v any) any {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Slice {
		return cloneTagged(v)
	}
	if rv.IsNil() {
		return v
	}
	out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	if rv.Type().Elem().Kind() != reflect.Slice {
		reflect.Copy(out, rv)
		return out.Interface()
	}
	for i := range rv.Len() {
		out.Index(i).Set(reflect.ValueOf(cloneGeo(rv.Index(i).Interface())))
	}
	return out.Interface()
}
func validateGeoValue(v any) (string, any, error) {
	if rv := reflect.ValueOf(v); rv.IsValid() && rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "", nil, fmt.Errorf("cktype: nil %T in Geometry", v)
		}
		v = rv.Elem().Interface()
	}
	switch x := v.(type) {
	case Point, Ring, LineString, MultiLineString, Polygon, MultiPolygon, MultiPoint:
		return reflect.TypeOf(x).Name(), cloneGeo(x), x.(interface{ Validate() error }).Validate()
	}
	return "", nil, fmt.Errorf("cktype: unsupported Geometry value of type %T", v)
}
func NewGeometry(value any) (Geometry, error) {
	name, cloned, err := validateGeoValue(value)
	if err != nil {
		return Geometry{}, err
	}
	return Geometry{typeName: name, value: cloned}, nil
}
func GeometryAs[T any](g Geometry) (T, bool) {
	var zero T
	if g.IsNull() {
		return zero, false
	}
	if out, ok := cloneGeo(g.value).(T); ok {
		return out, true
	}
	if !g.untagged {
		return zero, false
	}
	switch v := g.value.(type) {
	case LineString:
		switch any(zero).(type) {
		case Ring:
			return any(Ring(slices.Clone(v))).(T), true
		case MultiPoint:
			return any(MultiPoint(slices.Clone(v))).(T), true
		case Polygon, MultiLineString, MultiPolygon:
			if len(v) == 0 {
				return reflect.MakeSlice(reflect.TypeFor[T](), 0, 0).Interface().(T), true
			}
		}
	case Polygon:
		if _, ok := any(zero).(MultiLineString); ok {
			out := make(MultiLineString, len(v))
			for i, r := range v {
				out[i] = LineString(slices.Clone(r))
			}
			return any(out).(T), true
		}
	}
	return zero, false
}
func (g Geometry) Type() string   { return g.typeName }
func (g Geometry) Value() any     { return cloneGeo(g.value) }
func (g Geometry) IsNull() bool   { return g.typeName == "" }
func (g Geometry) String() string { return taggedValue{typeName: g.typeName, value: g.value}.string() }
func (g Geometry) Validate() error {
	if g.IsNull() {
		return nil
	}
	_, _, err := validateGeoValue(g.value)
	return err
}
func (g Geometry) MarshalJSON() ([]byte, error) {
	return taggedValue{typeName: g.typeName, value: g.value}.marshal()
}

func unmarshalGeo[T any, P interface {
	*T
	UnmarshalJSON([]byte) error
}](raw []byte) (Geometry, error) {
	var v T
	if err := P(&v).UnmarshalJSON(raw); err != nil {
		return Geometry{}, err
	}
	return NewGeometry(v)
}

var geoDecoders = map[string]func([]byte) (Geometry, error){
	"Point": unmarshalGeo[Point, *Point], "Ring": unmarshalGeo[Ring, *Ring],
	"LineString": unmarshalGeo[LineString, *LineString], "MultiLineString": unmarshalGeo[MultiLineString, *MultiLineString],
	"Polygon": unmarshalGeo[Polygon, *Polygon], "MultiPolygon": unmarshalGeo[MultiPolygon, *MultiPolygon],
	"MultiPoint": unmarshalGeo[MultiPoint, *MultiPoint],
}
var rawGeoNames = [...]string{1: "Point", 2: "LineString", 3: "Polygon", 4: "MultiPolygon"}

func (g *Geometry) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*g = Geometry{}
		return nil
	}
	switch jsontext.Value(data).Kind() {
	case '{':
		var in taggedJSON
		if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if !checkedName(in.Type) || !in.Value.IsValid() || isJSONNull(in.Value) {
			return fmt.Errorf("cktype: invalid tagged Geometry payload")
		}
		dec, ok := geoDecoders[in.Type]
		if !ok {
			return fmt.Errorf("cktype: unsupported Geometry member type %q", in.Type)
		}
		out, err := dec(in.Value)
		return setDecoded(g, out, err)
	case '[':
		depth, err := geoArrayDepth(jsontext.Value(data), 0)
		if err != nil {
			return err
		}
		if depth < 1 || depth > 4 {
			return fmt.Errorf("cktype: invalid Geometry coordinate array depth %d", depth)
		}
		out, err := geoDecoders[rawGeoNames[depth]](data)
		out.untagged = depth > 1
		return setDecoded(g, out, err)
	}
	return fmt.Errorf("cktype: expected null, JSON object, or coordinate array for Geometry")
}

func geoArrayDepth(raw jsontext.Value, level int) (int, error) {
	if level > 4 {
		return 0, fmt.Errorf("cktype: Geometry coordinate nesting exceeds 4")
	}
	var items []jsontext.Value
	if err := unmarshalArray(raw, &items); err != nil {
		return 0, err
	}
	if len(items) == 0 {
		return 2, nil
	}
	maxSub := 0
	for _, item := range items {
		switch item.Kind() {
		case '0':
			if maxSub != 0 {
				return 0, fmt.Errorf("cktype: mixed coordinate element kinds in Geometry")
			}
			return 1, nil
		case '[':
			sub, err := geoArrayDepth(item, level+1)
			if err != nil {
				return 0, err
			}
			maxSub = max(maxSub, sub)
		default:
			return 0, fmt.Errorf("cktype: invalid Geometry coordinate element")
		}
	}
	return 1 + maxSub, nil
}

// QBitElement is one of ClickHouse's supported QBit element types.
type QBitElement interface{ BFloat16 | float32 | float64 }

// QBit owns a fixed-dimensional vector (zero value is uninitialized).
type QBit[T QBitElement] struct{ values []T }

func NewQBit[T QBitElement](values []T) (QBit[T], error) {
	if len(values) == 0 {
		return QBit[T]{}, fmt.Errorf("cktype: QBit requires at least one element")
	}
	return QBit[T]{values: slices.Clone(values)}, nil
}
func MustNewQBit[T QBitElement](values []T) QBit[T] { return must(NewQBit(values)) }
func (q QBit[T]) Dim() int                          { return len(q.values) }
func (q QBit[T]) Values() []T                       { return slices.Clone(q.values) }
func (q QBit[T]) At(i int) T                        { return q.values[i] }
func (q QBit[T]) IsZero() bool                      { return len(q.values) == 0 }
func (q QBit[T]) ElementBits() int                  { return int(reflect.TypeFor[T]().Size()) * 8 }
func (q QBit[T]) String() string                    { return fmt.Sprint(q.values) }
func (q QBit[T]) SQLValue() (any, error)            { return jsonSQLValue(q) }
func (q QBit[T]) Equal(r QBit[T]) bool {
	return slices.EqualFunc(q.values, r.values, func(a, b T) bool { return qbitBits(a) == qbitBits(b) })
}
func qbitBits[T QBitElement](v T) uint64 {
	switch v := any(v).(type) {
	case BFloat16:
		return uint64(v.Bits())
	case float32:
		return uint64(math.Float32bits(v))
	default:
		return math.Float64bits(v.(float64))
	}
}
func (q QBit[T]) MarshalJSON() ([]byte, error) {
	if q.IsZero() {
		return nil, fmt.Errorf("cktype: cannot encode an empty QBit")
	}
	return jsonv2.Marshal(q.values)
}
func (q *QBit[T]) UnmarshalJSON(raw []byte) error {
	var in []*T
	if err := unmarshalArray(raw, &in); err != nil {
		return err
	}
	if len(in) == 0 {
		return fmt.Errorf("cktype: QBit requires at least one element")
	}
	out := make([]T, len(in))
	for i, v := range in {
		if v == nil {
			return fmt.Errorf("cktype: null QBit element at index %d", i)
		}
		out[i] = *v
	}
	*q = QBit[T]{values: out}
	return nil
}
func (q *QBit[T]) Scan(src any) error {
	switch x := src.(type) {
	case []T:
		v, err := NewQBit(x)
		return setDecoded(q, v, err)
	case []any:
		if len(x) == 0 {
			return fmt.Errorf("cktype: QBit requires at least one element")
		}
		out := make([]T, len(x))
		for i, item := range x {
			el, err := coerceQBitElement[T](item)
			if err != nil {
				return fmt.Errorf("cktype: QBit element %d: %w", i, err)
			}
			out[i] = el
		}
		*q = QBit[T]{values: out}
		return nil
	}
	return scanJSON(q, src, q.UnmarshalJSON, nil)
}
func coerceQBitElement[T QBitElement](v any) (T, error) {
	var zero T
	if x, ok := v.(T); ok {
		return x, nil
	}
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case BFloat16:
		f = float64(x.Float32())
	default:
		return zero, fmt.Errorf("cannot convert %T to %T", v, zero)
	}
	switch any(zero).(type) {
	case BFloat16:
		var bf BFloat16
		err := bf.scanFloat(f)
		return any(bf).(T), err
	case float32:
		if out := float32(f); !math.IsInf(f, 0) && math.IsInf(float64(out), 0) {
			return zero, fmt.Errorf("value %g overflows float32", f)
		} else {
			return any(out).(T), nil
		}
	default:
		return any(f).(T), nil
	}
}
