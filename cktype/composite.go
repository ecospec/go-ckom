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

// SQLValue supplies nil for null or tagged JSON text for SQL adapters.
func (v Variant) SQLValue() (any, error) {
	if v.IsNull() {
		return nil, nil
	}
	return jsonSQLValue(v)
}

// Scan accepts nil, Variant, or tagged JSON text/bytes.
func (v *Variant) Scan(src any) error {
	switch x := src.(type) {
	case nil:
		*v = NullVariant()
		return nil
	case Variant:
		*v = Variant{typeName: x.typeName, value: cloneTagged(x.value)}
		return nil
	case *Variant:
		if x == nil {
			*v = NullVariant()
			return nil
		}
		*v = Variant{typeName: x.typeName, value: cloneTagged(x.value)}
		return nil
	case string:
		return v.UnmarshalJSON([]byte(x))
	case []byte:
		return v.UnmarshalJSON(x)
	default:
		return fmt.Errorf("cktype: cannot scan %T into *Variant", src)
	}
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

// SQLValue supplies nil for null or tagged JSON text for SQL adapters.
func (v Dynamic) SQLValue() (any, error) {
	if v.IsNull() {
		return nil, nil
	}
	return jsonSQLValue(v)
}

// Scan accepts nil, Dynamic, or tagged JSON text/bytes.
func (v *Dynamic) Scan(src any) error {
	switch x := src.(type) {
	case nil:
		*v = NullDynamic()
		return nil
	case Dynamic:
		*v = Dynamic{typeName: x.typeName, value: cloneTagged(x.value)}
		return nil
	case *Dynamic:
		if x == nil {
			*v = NullDynamic()
			return nil
		}
		*v = Dynamic{typeName: x.typeName, value: cloneTagged(x.value)}
		return nil
	case string:
		return v.UnmarshalJSON([]byte(x))
	case []byte:
		return v.UnmarshalJSON(x)
	default:
		return fmt.Errorf("cktype: cannot scan %T into *Dynamic", src)
	}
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
	v, n, err := readFixed(src, 16, func(b []byte) (Point, error) {
		x := math.Float64frombits(binary.LittleEndian.Uint64(b))
		y := math.Float64frombits(binary.LittleEndian.Uint64(b[8:]))
		return NewPoint(x, y)
	})
	return n, setDecoded(p, v, err)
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

// SQLValue supplies a JSON coordinate array for SQL adapters.
func (p Point) SQLValue() (any, error) { return jsonSQLValue(p) }

// Scan accepts a Point or JSON coordinate array.
func (p *Point) Scan(src any) error { return scanJSON(p, src, p.UnmarshalJSON, Point.Validate) }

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

// Ring is a sequence of points defining a ring.
type Ring []Point

// Validate checks all coordinates for finiteness.
func (g Ring) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g Ring) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Point(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *Ring) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g Ring) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a Ring or a JSON geometry array.
func (g *Ring) Scan(src any) error { return scanJSON(g, src, g.UnmarshalJSON, Ring.Validate) }

// LineString is an ordered sequence of points.
type LineString []Point

// Validate checks all coordinates for finiteness.
func (g LineString) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g LineString) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Point(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *LineString) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g LineString) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a LineString or a JSON geometry array.
func (g *LineString) Scan(src any) error {
	return scanJSON(g, src, g.UnmarshalJSON, LineString.Validate)
}

// MultiLineString is a sequence of line strings.
type MultiLineString []LineString

// Validate checks all coordinates for finiteness.
func (g MultiLineString) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g MultiLineString) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]LineString(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *MultiLineString) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g MultiLineString) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a MultiLineString or a JSON geometry array.
func (g *MultiLineString) Scan(src any) error {
	return scanJSON(g, src, g.UnmarshalJSON, MultiLineString.Validate)
}

// Polygon is a sequence of rings.
type Polygon []Ring

// Validate checks all coordinates for finiteness.
func (g Polygon) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g Polygon) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Ring(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *Polygon) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g Polygon) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a Polygon or a JSON geometry array.
func (g *Polygon) Scan(src any) error { return scanJSON(g, src, g.UnmarshalJSON, Polygon.Validate) }

// MultiPolygon is a sequence of polygons.
type MultiPolygon []Polygon

// Validate checks all coordinates for finiteness.
func (g MultiPolygon) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g MultiPolygon) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Polygon(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *MultiPolygon) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g MultiPolygon) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a MultiPolygon or a JSON geometry array.
func (g *MultiPolygon) Scan(src any) error {
	return scanJSON(g, src, g.UnmarshalJSON, MultiPolygon.Validate)
}

// MultiPoint is a sequence of points.
type MultiPoint []Point

// Validate checks all coordinates for finiteness.
func (g MultiPoint) Validate() error { return validateParts(g) }

// MarshalJSON encodes an array of geometry elements.
func (g MultiPoint) MarshalJSON() ([]byte, error) { return jsonv2.Marshal([]Point(g)) }

// UnmarshalJSON decodes an array of geometry elements.
func (g *MultiPoint) UnmarshalJSON(raw []byte) error { return decodeGeometry(g, raw) }

// SQLValue supplies the JSON array for SQL adapters.
func (g MultiPoint) SQLValue() (any, error) { return jsonSQLValue(g) }

// Scan accepts a MultiPoint or a JSON geometry array.
func (g *MultiPoint) Scan(src any) error {
	return scanJSON(g, src, g.UnmarshalJSON, MultiPoint.Validate)
}

// Geometry represents a ClickHouse Geometry union holding one of Point, Ring,
// LineString, MultiLineString, Polygon, MultiPolygon, or MultiPoint.
// Its zero value represents null.
type Geometry struct {
	typeName string
	value    any
	untagged bool
}

// NullGeometry returns the null Geometry value.
func NullGeometry() Geometry { return Geometry{} }

func cloneGeo(v any) any {
	switch x := v.(type) {
	case Point:
		return x
	case Ring:
		return slices.Clone(x)
	case LineString:
		return slices.Clone(x)
	case MultiPoint:
		return slices.Clone(x)
	case MultiLineString:
		out := make(MultiLineString, len(x))
		for i, ls := range x {
			out[i] = slices.Clone(ls)
		}
		return out
	case Polygon:
		out := make(Polygon, len(x))
		for i, r := range x {
			out[i] = slices.Clone(r)
		}
		return out
	case MultiPolygon:
		out := make(MultiPolygon, len(x))
		for i, p := range x {
			out[i] = cloneGeo(p).(Polygon)
		}
		return out
	default:
		return cloneTagged(v)
	}
}

func validateGeoValue(v any) (string, any, error) {
	switch x := v.(type) {
	case Point:
		return "Point", x, x.Validate()
	case *Point:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil Point in Geometry")
		}
		return "Point", *x, x.Validate()
	case Ring:
		return "Ring", cloneGeo(x), x.Validate()
	case *Ring:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil Ring in Geometry")
		}
		return "Ring", cloneGeo(*x), x.Validate()
	case LineString:
		return "LineString", cloneGeo(x), x.Validate()
	case *LineString:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil LineString in Geometry")
		}
		return "LineString", cloneGeo(*x), x.Validate()
	case MultiLineString:
		return "MultiLineString", cloneGeo(x), x.Validate()
	case *MultiLineString:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil MultiLineString in Geometry")
		}
		return "MultiLineString", cloneGeo(*x), x.Validate()
	case Polygon:
		return "Polygon", cloneGeo(x), x.Validate()
	case *Polygon:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil Polygon in Geometry")
		}
		return "Polygon", cloneGeo(*x), x.Validate()
	case MultiPolygon:
		return "MultiPolygon", cloneGeo(x), x.Validate()
	case *MultiPolygon:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil MultiPolygon in Geometry")
		}
		return "MultiPolygon", cloneGeo(*x), x.Validate()
	case MultiPoint:
		return "MultiPoint", cloneGeo(x), x.Validate()
	case *MultiPoint:
		if x == nil {
			return "", nil, fmt.Errorf("cktype: nil MultiPoint in Geometry")
		}
		return "MultiPoint", cloneGeo(*x), x.Validate()
	default:
		return "", nil, fmt.Errorf("cktype: unsupported Geometry value of type %T", v)
	}
}

// NewGeometry constructs a validated Geometry from a concrete geo value.
func NewGeometry(value any) (Geometry, error) {
	name, cloned, err := validateGeoValue(value)
	if err != nil {
		return Geometry{}, err
	}
	return Geometry{typeName: name, value: cloned}, nil
}

// GeometryAs extracts the concrete geo value when g holds T (or, for raw JSON
// arrays without a type tag, when T matches the coordinate nesting shape).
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
		case Polygon:
			if len(v) == 0 {
				return any(Polygon{}).(T), true
			}
		case MultiLineString:
			if len(v) == 0 {
				return any(MultiLineString{}).(T), true
			}
		case MultiPolygon:
			if len(v) == 0 {
				return any(MultiPolygon{}).(T), true
			}
		}
	case Polygon:
		switch any(zero).(type) {
		case MultiLineString:
			out := make(MultiLineString, len(v))
			for i, r := range v {
				out[i] = LineString(slices.Clone(r))
			}
			return any(out).(T), true
		}
	}
	return zero, false
}

// Type returns the geo member type name, or an empty string for null.
func (g Geometry) Type() string { return g.typeName }

// Value returns an owned copy of the underlying geo value, or nil for null.
func (g Geometry) Value() any { return cloneGeo(g.value) }

// IsNull reports whether g represents null.
func (g Geometry) IsNull() bool { return g.typeName == "" }

// String returns a diagnostic spelling of g.
func (g Geometry) String() string {
	return taggedValue{typeName: g.typeName, value: g.value}.string()
}

// Validate checks that g is either null or holds a finite geo value.
func (g Geometry) Validate() error {
	if g.IsNull() {
		return nil
	}
	_, _, err := validateGeoValue(g.value)
	return err
}

// MarshalJSON encodes null or a tagged {"type": ..., "value": ...} object.
func (g Geometry) MarshalJSON() ([]byte, error) {
	if g.IsNull() {
		return []byte("null"), nil
	}
	return taggedValue{typeName: g.typeName, value: g.value}.marshal()
}

// UnmarshalJSON decodes null, a tagged {"type": ..., "value": ...} object,
// or a raw JSON coordinate array returned by ClickHouse HTTP JSON.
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
		var val any
		var err error
		switch in.Type {
		case "Point":
			var p Point
			err = p.UnmarshalJSON(in.Value)
			val = p
		case "Ring":
			var r Ring
			err = r.UnmarshalJSON(in.Value)
			val = r
		case "LineString":
			var ls LineString
			err = ls.UnmarshalJSON(in.Value)
			val = ls
		case "MultiLineString":
			var mls MultiLineString
			err = mls.UnmarshalJSON(in.Value)
			val = mls
		case "Polygon":
			var poly Polygon
			err = poly.UnmarshalJSON(in.Value)
			val = poly
		case "MultiPolygon":
			var mp MultiPolygon
			err = mp.UnmarshalJSON(in.Value)
			val = mp
		case "MultiPoint":
			var mp MultiPoint
			err = mp.UnmarshalJSON(in.Value)
			val = mp
		default:
			return fmt.Errorf("cktype: unsupported Geometry member type %q", in.Type)
		}
		if err != nil {
			return err
		}
		out, err := NewGeometry(val)
		return setDecoded(g, out, err)
	case '[':
		out, err := parseRawGeometryJSON(data)
		return setDecoded(g, out, err)
	default:
		return fmt.Errorf("cktype: expected null, JSON object, or coordinate array for Geometry")
	}
}

func parseRawGeometryJSON(data []byte) (Geometry, error) {
	depth, err := geoArrayDepth(jsontext.Value(data))
	if err != nil {
		return Geometry{}, err
	}
	switch depth {
	case 1:
		var p Point
		if err := p.UnmarshalJSON(data); err != nil {
			return Geometry{}, err
		}
		return NewGeometry(p)
	case 2:
		var ls LineString
		if err := ls.UnmarshalJSON(data); err != nil {
			return Geometry{}, err
		}
		g, err := NewGeometry(ls)
		g.untagged = true
		return g, err
	case 3:
		var poly Polygon
		if err := poly.UnmarshalJSON(data); err != nil {
			return Geometry{}, err
		}
		g, err := NewGeometry(poly)
		g.untagged = true
		return g, err
	case 4:
		var mpoly MultiPolygon
		if err := mpoly.UnmarshalJSON(data); err != nil {
			return Geometry{}, err
		}
		g, err := NewGeometry(mpoly)
		g.untagged = true
		return g, err
	default:
		return Geometry{}, fmt.Errorf("cktype: invalid Geometry coordinate array depth %d", depth)
	}
}

func geoArrayDepth(raw jsontext.Value) (int, error) {
	return geoArrayDepthBounded(raw, 0)
}

func geoArrayDepthBounded(raw jsontext.Value, level int) (int, error) {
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
			sub, err := geoArrayDepthBounded(item, level+1)
			if err != nil {
				return 0, err
			}
			if sub > maxSub {
				maxSub = sub
			}
		default:
			return 0, fmt.Errorf("cktype: invalid Geometry coordinate element")
		}
	}
	return 1 + maxSub, nil
}

// QBitElement is one of ClickHouse's supported QBit element types.
type QBitElement interface {
	BFloat16 | float32 | float64
}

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

// SQLValue supplies JSON vector text for SQL adapters.
func (q QBit[T]) SQLValue() (any, error) { return jsonSQLValue(q) }

// Scan accepts JSON vector text, a QBit, a slice of its element type, or []any
// containing coercible floating-point elements.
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
		if err := bf.scanFloat(f); err != nil {
			return zero, err
		}
		return any(bf).(T), nil
	case float32:
		out := float32(f)
		if !math.IsInf(f, 0) && math.IsInf(float64(out), 0) {
			return zero, fmt.Errorf("value %g overflows float32", f)
		}
		return any(out).(T), nil
	default:
		return any(f).(T), nil
	}
}
