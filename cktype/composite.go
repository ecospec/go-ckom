package cktype

import (
	"bytes"
	"cmp"
	"database/sql/driver"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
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

func checkedName(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && utf8.ValidString(s)
}

func cloneTagged(v any) any {
	switch v := v.(type) {
	case []byte:
		return bytes.Clone(v)
	case jsontext.Value:
		return v.Clone()
	default:
		return v
	}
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
		if err := jsonv2.Unmarshal(raw, &out); err == nil {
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

// Variant represents the active member of a ClickHouse Variant.
// Its zero value represents null. JSON uses a type/value object to retain the type tag.
type Variant taggedValue

// NullVariant returns the null value.
func NullVariant() Variant { return Variant{} }

// NewVariant constructs a tagged value and takes an owned copy of byte payloads.
func NewVariant(typeName string, value any) (Variant, error) {
	v, err := newTagged(typeName, value)
	return Variant(v), err
}

// VariantAs retrieves the payload when the tag and Go type match. After JSON
// decoding it decodes the retained payload into T using JSON v2.
func VariantAs[T any](v Variant, typeName string) (T, bool) {
	return taggedAs[T](taggedValue(v), typeName)
}

// Type returns the type tag, or an empty string for null.
func (v Variant) Type() string { return v.typeName }

// Value returns the payload, copying byte slices. Values read from JSON
// retain their original JSON payload as jsontext.Value.
func (v Variant) Value() any { return cloneTagged(v.value) }

// IsNull reports whether the value represents null.
func (v Variant) IsNull() bool { return v.typeName == "" }

// String returns a diagnostic spelling of the tagged value.
func (v Variant) String() string { return taggedValue(v).string() }

// MarshalJSON encodes null or a type/value object.
func (v Variant) MarshalJSON() ([]byte, error) { return taggedValue(v).marshal() }

// UnmarshalJSON decodes null or a type/value object.
func (v *Variant) UnmarshalJSON(data []byte) error {
	out, err := parseTagged(data)
	return setDecoded(v, Variant(out), err)
}

// Dynamic represents a value and its runtime ClickHouse type.
// Its zero value represents null. JSON uses a type/value object to retain the type tag.
type Dynamic taggedValue

// NullDynamic returns the null value.
func NullDynamic() Dynamic { return Dynamic{} }

// NewDynamic constructs a tagged value and takes an owned copy of byte payloads.
func NewDynamic(typeName string, value any) (Dynamic, error) {
	v, err := newTagged(typeName, value)
	return Dynamic(v), err
}

// DynamicAs retrieves the payload when the tag and Go type match. After JSON
// decoding it decodes the retained payload into T using JSON v2.
func DynamicAs[T any](v Dynamic, typeName string) (T, bool) {
	return taggedAs[T](taggedValue(v), typeName)
}

// Type returns the type tag, or an empty string for null.
func (v Dynamic) Type() string { return v.typeName }

// Value returns the payload, copying byte slices. Values read from JSON
// retain their original JSON payload as jsontext.Value.
func (v Dynamic) Value() any { return cloneTagged(v.value) }

// IsNull reports whether the value represents null.
func (v Dynamic) IsNull() bool { return v.typeName == "" }

// String returns a diagnostic spelling of the tagged value.
func (v Dynamic) String() string { return taggedValue(v).string() }

// MarshalJSON encodes null or a type/value object.
func (v Dynamic) MarshalJSON() ([]byte, error) { return taggedValue(v).marshal() }

// UnmarshalJSON decodes null or a type/value object.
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

// NewAggState copies payload and associates it with the full aggregate signature.
func NewAggState[T any](signature string, payload []byte) (AggState[T], error) {
	if !checkedName(signature) {
		return AggState[T]{}, fmt.Errorf("cktype: aggregate state requires a signature")
	}
	return AggState[T]{signature: signature, payload: bytes.Clone(payload)}, nil
}

// Signature returns the aggregate signature.
func (a AggState[T]) Signature() string { return a.signature }

// Payload returns an owned copy of the opaque state.
func (a AggState[T]) Payload() []byte { return bytes.Clone(a.payload) }

// AppendPayload appends the opaque state.
func (a AggState[T]) AppendPayload(dst []byte) []byte { return append(dst, a.payload...) }

// Len returns the payload size in bytes.
func (a AggState[T]) Len() int { return len(a.payload) }

// IsZero reports whether the state has no signature or payload.
func (a AggState[T]) IsZero() bool { return a.signature == "" }

// Equal compares both the aggregate signature and its opaque payload.
func (a AggState[T]) Equal(r AggState[T]) bool {
	return a.signature == r.signature && bytes.Equal(a.payload, r.payload)
}

// String returns the signature and payload size.
func (a AggState[T]) String() string {
	return fmt.Sprintf("%s (%d bytes)", a.signature, a.Len())
}

// MarshalJSON encodes the signature and base64 payload. The zero state uses null.
func (a AggState[T]) MarshalJSON() ([]byte, error) {
	if a.IsZero() {
		return []byte("null"), nil
	}
	return jsonv2.Marshal(aggStateJSON{Signature: a.signature, Payload: a.payload})
}

// UnmarshalJSON decodes a signature and base64 payload, or resets on null.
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
	MapCollisionError     MapCollisionPolicy = iota // Reject duplicate keys.
	MapCollisionKeepFirst                           // Use the earliest entry for each key.
	MapCollisionKeepLast                            // Use the latest entry for each key.
)

// EntriesToMap converts ordered entries to a Go map using the requested duplicate policy.
func EntriesToMap[K comparable, V any](entries []MapEntry[K, V], policy MapCollisionPolicy) (map[K]V, error) {
	if policy > MapCollisionKeepLast {
		return nil, fmt.Errorf("cktype: invalid map collision policy %d", policy)
	}
	out := make(map[K]V, len(entries))
	for _, entry := range entries {
		if key := reflect.ValueOf(entry.Key); key.IsValid() && !key.Comparable() {
			return nil, fmt.Errorf("cktype: key of type %T cannot be used in a map", entry.Key)
		}
		if _, exists := out[entry.Key]; exists {
			switch policy {
			case MapCollisionError:
				return nil, fmt.Errorf("cktype: duplicate map key %v", entry.Key)
			case MapCollisionKeepFirst:
				continue
			}
		}
		out[entry.Key] = entry.Value
	}
	return out, nil
}

// MapToEntries returns entries in ascending key order. Keys that compare equal
// have unspecified relative order (for example, multiple floating-point NaNs).
func MapToEntries[K cmp.Ordered, V any](m map[K]V) []MapEntry[K, V] {
	out := make([]MapEntry[K, V], 0, len(m))
	for k, v := range m {
		out = append(out, MapEntry[K, V]{Key: k, Value: v})
	}
	slices.SortFunc(out, func(a, b MapEntry[K, V]) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// Point is a pair of Cartesian coordinates.
type Point [2]float64

// NewPoint constructs a point with two finite coordinates.
func NewPoint(x, y float64) (Point, error) {
	p := Point{x, y}
	if err := p.Validate(); err != nil {
		return Point{}, err
	}
	return p, nil
}

// X returns the first coordinate.
func (p Point) X() float64 { return p[0] }

// Y returns the second coordinate.
func (p Point) Y() float64 { return p[1] }

// IsFinite reports whether both coordinates are finite.
func (p Point) IsFinite() bool { return finite(p.X()) && finite(p.Y()) }

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// Validate checks that both coordinates are finite.
func (p Point) Validate() error {
	if !p.IsFinite() {
		return fmt.Errorf("cktype: point coordinates must be finite")
	}
	return nil
}

// AppendBinary appends two little-endian Float64 coordinates.
func (p Point) AppendBinary(dst []byte) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return dst, err
	}
	dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(p.X()))
	return binary.LittleEndian.AppendUint64(dst, math.Float64bits(p.Y())), nil
}

// ReadBinary consumes exactly two Float64 coordinates.
func (p *Point) ReadBinary(src []byte) (int, error) {
	if len(src) < 16 {
		return 0, io.ErrUnexpectedEOF
	}
	v, err := NewPoint(math.Float64frombits(binary.LittleEndian.Uint64(src)), math.Float64frombits(binary.LittleEndian.Uint64(src[8:])))
	if err != nil {
		return 0, err
	}
	*p = v
	return 16, nil
}

// MarshalJSON encodes a two-element coordinate array.
func (p Point) MarshalJSON() ([]byte, error) {
	return jsonv2.Marshal([2]float64(p))
}

// UnmarshalJSON requires two finite numeric coordinates.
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

// AppendText appends the JSON coordinate array.
func (p Point) AppendText(dst []byte) ([]byte, error) {
	raw, err := p.MarshalJSON()
	if err != nil {
		return dst, err
	}
	return append(dst, raw...), nil
}

// MarshalText returns the JSON coordinate array.
func (p Point) MarshalText() ([]byte, error) { return p.MarshalJSON() }

// UnmarshalText parses a JSON coordinate array.
func (p *Point) UnmarshalText(data []byte) error { return p.UnmarshalJSON(data) }

// Value supplies a JSON coordinate array to database/sql.
func (p Point) Value() (driver.Value, error) { return geometryValue(p) }

// Scan accepts a Point or JSON coordinate array.
func (p *Point) Scan(src any) error { return scanGeometry(p, src, p.UnmarshalJSON) }

func geometryValue(g jsonv2.Marshaler) (driver.Value, error) {
	raw, err := g.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

func validateParts[P interface{ Validate() error }](parts []P) error {
	for i, part := range parts {
		if err := part.Validate(); err != nil {
			return fmt.Errorf("cktype: geometry element %d: %w", i, err)
		}
	}
	return nil
}

func scanGeometry[G interface{ Validate() error }](dst *G, src any, parse func([]byte) error) error {
	var out G
	err := scanText(&out, src, func(s string) error { return parse([]byte(s)) })
	switch src.(type) {
	case string, []byte:
		return err
	}
	if err != nil {
		return err
	}
	return setDecoded(dst, out, out.Validate())
}

// Ring is a sequence of points defining a ring.
type Ring []Point

// Validate checks all coordinates for finiteness.
func (g Ring) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g Ring) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Point(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *Ring) UnmarshalJSON(raw []byte) error {
	var out []Point
	err := unmarshalArray(raw, &out)
	return setDecoded(g, Ring(out), err)
}

// Value supplies the JSON array to database/sql.
func (g Ring) Value() (driver.Value, error) { return geometryValue(g) }

// Scan accepts a Ring or a JSON geometry array.
func (g *Ring) Scan(src any) error { return scanGeometry(g, src, g.UnmarshalJSON) }

// LineString is an ordered sequence of points.
type LineString []Point

// Validate checks all coordinates for finiteness.
func (g LineString) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g LineString) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Point(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *LineString) UnmarshalJSON(raw []byte) error {
	var out []Point
	err := unmarshalArray(raw, &out)
	return setDecoded(g, LineString(out), err)
}

// Value supplies the JSON array to database/sql.
func (g LineString) Value() (driver.Value, error) { return geometryValue(g) }

// Scan accepts a LineString or a JSON geometry array.
func (g *LineString) Scan(src any) error { return scanGeometry(g, src, g.UnmarshalJSON) }

// MultiLineString is a sequence of line strings.
type MultiLineString []LineString

// Validate checks all coordinates for finiteness.
func (g MultiLineString) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g MultiLineString) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]LineString(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *MultiLineString) UnmarshalJSON(raw []byte) error {
	var out []LineString
	err := unmarshalArray(raw, &out)
	return setDecoded(g, MultiLineString(out), err)
}

// Value supplies the JSON array to database/sql.
func (g MultiLineString) Value() (driver.Value, error) { return geometryValue(g) }

// Scan accepts a MultiLineString or a JSON geometry array.
func (g *MultiLineString) Scan(src any) error { return scanGeometry(g, src, g.UnmarshalJSON) }

// Polygon is a sequence of rings.
type Polygon []Ring

// Validate checks all coordinates for finiteness.
func (g Polygon) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g Polygon) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Ring(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *Polygon) UnmarshalJSON(raw []byte) error {
	var out []Ring
	err := unmarshalArray(raw, &out)
	return setDecoded(g, Polygon(out), err)
}

// Value supplies the JSON array to database/sql.
func (g Polygon) Value() (driver.Value, error) { return geometryValue(g) }

// Scan accepts a Polygon or a JSON geometry array.
func (g *Polygon) Scan(src any) error { return scanGeometry(g, src, g.UnmarshalJSON) }

// MultiPolygon is a sequence of polygons.
type MultiPolygon []Polygon

// Validate checks all coordinates for finiteness.
func (g MultiPolygon) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g MultiPolygon) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Polygon(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *MultiPolygon) UnmarshalJSON(raw []byte) error {
	var out []Polygon
	err := unmarshalArray(raw, &out)
	return setDecoded(g, MultiPolygon(out), err)
}

// Value supplies the JSON array to database/sql.
func (g MultiPolygon) Value() (driver.Value, error) { return geometryValue(g) }

// Scan accepts a MultiPolygon or a JSON geometry array.
func (g *MultiPolygon) Scan(src any) error { return scanGeometry(g, src, g.UnmarshalJSON) }

// QBitElement is one of ClickHouse's floating-point QBit element types.
type QBitElement interface{ BFloat16 | float32 | float64 }

// QBit owns a fixed-dimensional vector. The zero value is an empty,
// uninitialized vector. Constructed vectors contain at least one element.
type QBit[T QBitElement] struct {
	values []T
}

// NewQBit copies a nonempty vector.
func NewQBit[T QBitElement](values []T) (QBit[T], error) {
	if len(values) == 0 {
		return QBit[T]{}, fmt.Errorf("cktype: QBit requires at least one element")
	}
	return QBit[T]{values: slices.Clone(values)}, nil
}

// MustNewQBit copies a nonempty vector and panics on error.
func MustNewQBit[T QBitElement](values []T) QBit[T] { return must(NewQBit(values)) }

// Dim returns the vector dimension.
func (q QBit[T]) Dim() int { return len(q.values) }

// Values returns an owned copy of the vector.
func (q QBit[T]) Values() []T { return slices.Clone(q.values) }

// At returns an element and panics if i is outside the vector.
func (q QBit[T]) At(i int) T { return q.values[i] }

// IsZero reports whether the vector is uninitialized.
func (q QBit[T]) IsZero() bool { return q.Dim() == 0 }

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

// Equal compares all element bit patterns, including signed zeros and NaNs.
func (q QBit[T]) Equal(r QBit[T]) bool {
	return slices.EqualFunc(q.values, r.values, func(a, b T) bool { return qbitBits(a) == qbitBits(b) })
}

// ElementBits returns the element width in bits, even for an empty vector.
func (q QBit[T]) ElementBits() int {
	return int(reflect.TypeFor[T]().Size()) * 8
}

// String returns a diagnostic spelling of the vector.
func (q QBit[T]) String() string { return fmt.Sprint(q.values) }

// MarshalJSON emits a nonempty JSON numeric array.
func (q QBit[T]) MarshalJSON() ([]byte, error) {
	if q.IsZero() {
		return nil, fmt.Errorf("cktype: cannot encode an empty QBit")
	}
	return jsonv2.Marshal(q.values)
}

// UnmarshalJSON decodes a nonempty numeric array.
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

// Value supplies JSON vector text to database/sql.
func (q QBit[T]) Value() (driver.Value, error) {
	raw, err := q.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

// Scan accepts JSON vector text, a QBit, or copies a slice of its element type.
func (q *QBit[T]) Scan(src any) error {
	if values, ok := src.([]T); ok {
		v, err := NewQBit(values)
		return setDecoded(q, v, err)
	}
	return scanText(q, src, func(s string) error { return q.UnmarshalJSON([]byte(s)) })
}
