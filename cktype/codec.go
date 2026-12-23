// Package cktype provides Go values and codecs for ClickHouse data types.
package cktype

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"time"
	"uuid"
)

// AnyType is implemented by every typed ClickHouse type descriptor (Type[T]).
type AnyType interface {
	SQL() string
	Valid() bool
}

// Type[T] is an immutable ClickHouse type descriptor bound to Go carrier T.
type Type[T any] struct{ sql string }

// NewType constructs a Type[T] carrying the canonical ClickHouse type spelling.
func NewType[T any](canonicalSQL string) Type[T] { return Type[T]{sql: canonicalSQL} }
func (t Type[T]) SQL() string                    { return t.sql }
func (t Type[T]) Valid() bool                    { return t.sql != "" }
func (t Type[T]) String() string                 { return t.sql }

func digit(c byte) bool                      { return c >= '0' && c <= '9' }
func trimJSON(b []byte) []byte               { return bytes.Trim(b, " \t\r\n") }
func isJSONNull(b []byte) bool               { return bytes.Equal(trimJSON(b), []byte("null")) }
func marshalString(s string) ([]byte, error) { return jsontext.AppendQuote(nil, s) }
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func setDecoded[T any](dst *T, v T, err error) error {
	if err == nil {
		*dst = v
	}
	return err
}
func parseInto[T any](dst *T, s string, parse func(string) (T, error)) error {
	v, err := parse(s)
	return setDecoded(dst, v, err)
}
func consumeBinary[T any](dst *T, src []byte, read func([]byte) (T, int, error)) (int, error) {
	v, n, err := read(src)
	return n, setDecoded(dst, v, err)
}
func readUint16[T ~uint16](dst *T, src []byte) (int, error) {
	if len(src) < 2 {
		return 0, io.ErrUnexpectedEOF
	}
	*dst = T(binary.LittleEndian.Uint16(src))
	return 2, nil
}
func readFixed[T any](src []byte, width int, decode func([]byte) (T, error)) (T, int, error) {
	if len(src) < width {
		var zero T
		return zero, 0, io.ErrUnexpectedEOF
	}
	out, err := decode(src)
	if err != nil {
		return out, 0, err
	}
	return out, width, nil
}
func jsonString(data []byte) (string, error) {
	if jsontext.Value(data).Kind() != '"' {
		return "", fmt.Errorf("cktype: expected JSON string")
	}
	out, err := jsontext.AppendUnquote(nil, trimJSON(data))
	return string(out), err
}
func jsonNumber(data []byte) bool {
	v := jsontext.Value(data)
	return len(data) != 0 && (digit(data[0]) || data[0] == '-') && digit(data[len(data)-1]) && v.Kind() == '0' && v.IsValid()
}
func unmarshalString(data []byte, parse func(string) error) error {
	s, err := jsonString(data)
	if err != nil {
		return err
	}
	return parse(s)
}
func unmarshalArray[T any](data []byte, dst *T) error {
	if jsontext.Value(data).Kind() != '[' {
		return fmt.Errorf("cktype: expected JSON array")
	}
	return jsonv2.Unmarshal(data, dst)
}
func scanWith[T any](dst *T, src any, text func(string) error, raw func([]byte) error, check func(T) error) error {
	switch v := src.(type) {
	case string:
		return text(v)
	case []byte:
		if raw != nil {
			return raw(v)
		}
		return text(string(v))
	case *T:
		if v != nil {
			src = *v
		}
	}
	if v, ok := src.(T); ok {
		if check != nil {
			return setDecoded(dst, v, check(v))
		}
		*dst = v
		return nil
	}
	return fmt.Errorf("cktype: cannot scan %T into %T", src, dst)
}
func scanText[T any](dst *T, src any, parse func(string) error) error {
	return scanWith(dst, src, parse, nil, nil)
}
func scanJSON[T any](dst *T, src any, parse func([]byte) error, check func(T) error) error {
	return scanWith(dst, src, func(s string) error { return parse([]byte(s)) }, parse, check)
}
func jsonSQLValue(g jsonv2.Marshaler) (any, error) {
	raw, err := g.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

// convertSQLValue converts a Go value into a scalar SQL value without importing database/sql.
func convertSQLValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	if sv, ok := v.(interface{ SQLValue() (any, error) }); ok {
		return sv.SQLValue()
	}
	switch x := v.(type) {
	case bool, int64, float64, string, []byte, time.Time:
		return x, nil
	case int:
		return int64(x), nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		return convertSQLValue(rv.Elem().Interface())
	}
	switch primClass(rv) {
	case primSigned:
		return rv.Int(), nil
	case primUnsigned:
		if u := rv.Uint(); u <= math.MaxInt64 {
			return int64(u), nil
		}
		return nil, fmt.Errorf("cktype: unsigned integer %d overflows int64", rv.Uint())
	case primFloat:
		return rv.Float(), nil
	case primString:
		return rv.String(), nil
	case primBytes:
		return rv.Bytes(), nil
	}
	if rv.Kind() == reflect.Bool {
		return rv.Bool(), nil
	}
	return nil, fmt.Errorf("cktype: unsupported SQL value type %T", v)
}

func integerText(src any) (string, bool) {
	rv := reflect.ValueOf(src)
	switch primClass(rv) {
	case primSigned:
		return strconv.FormatInt(rv.Int(), 10), true
	case primUnsigned:
		return strconv.FormatUint(rv.Uint(), 10), true
	}
	return "", false
}
func isNilPointer(v any) bool {
	rv := reflect.ValueOf(v)
	return !rv.IsValid() || rv.Kind() == reflect.Pointer && rv.IsNil()
}

// UUID is a UUID in RFC 9562 byte order.
type UUID uuid.UUID

func NewUUID() UUID                    { return UUID(uuid.New()) }
func NewUUIDv7() UUID                  { return UUID(uuid.NewV7()) }
func ParseUUID(s string) (UUID, error) { u, err := uuid.Parse(s); return UUID(u), err }
func MustParseUUID(s string) UUID      { return must(ParseUUID(s)) }
func UUIDFromBytes(src []byte) (UUID, error) {
	if len(src) != 16 {
		return UUID{}, fmt.Errorf("cktype: UUID requires 16 bytes, got %d", len(src))
	}
	return UUID(src), nil
}
func (u UUID) String() string                        { return uuid.UUID(u).String() }
func (u UUID) Bytes() [16]byte                       { return [16]byte(u) }
func (u UUID) IsZero() bool                          { return u == UUID{} }
func (u UUID) Compare(v UUID) int                    { return uuid.UUID(u).Compare(uuid.UUID(v)) }
func (u UUID) AppendText(dst []byte) ([]byte, error) { return uuid.UUID(u).AppendText(dst) }
func (u UUID) MarshalText() ([]byte, error)          { return u.AppendText(nil) }
func (u *UUID) UnmarshalText(data []byte) error      { return u.parse(string(data)) }
func (u *UUID) parse(s string) error                 { return parseInto(u, s, ParseUUID) }
func (u UUID) MarshalJSON() ([]byte, error)          { return marshalString(u.String()) }
func (u *UUID) UnmarshalJSON(data []byte) error      { return unmarshalString(data, u.parse) }
func (u UUID) SQLValue() (any, error)                { return u.String(), nil }
func (u *UUID) Scan(src any) error {
	switch v := src.(type) {
	case uuid.UUID:
		*u = UUID(v)
		return nil
	case []byte:
		if len(v) == 16 {
			*u = UUID(v)
			return nil
		}
	}
	return scanText(u, src, u.parse)
}
func (u UUID) AppendClickHouseBinary(dst []byte) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, binary.BigEndian.Uint64(u[:8]))
	return binary.LittleEndian.AppendUint64(dst, binary.BigEndian.Uint64(u[8:]))
}
func (u *UUID) ReadClickHouseBinary(src []byte) (int, error) {
	return consumeBinary(u, src, ReadUUIDClickHouseBinary)
}
func ReadUUIDClickHouseBinary(src []byte) (UUID, int, error) {
	if len(src) < 16 {
		return UUID{}, 0, io.ErrUnexpectedEOF
	}
	var u UUID
	binary.BigEndian.PutUint64(u[:8], binary.LittleEndian.Uint64(src[:8]))
	binary.BigEndian.PutUint64(u[8:], binary.LittleEndian.Uint64(src[8:]))
	return u, 16, nil
}

// BFloat16 stores one bfloat16 bit pattern.
type BFloat16 uint16

func BFloat16FromBits(bits uint16) BFloat16 { return BFloat16(bits) }

// BFloat16FromFloat32 rounds f to nearest, ties to even, preserving NaN sign/payload.
func BFloat16FromFloat32(f float32) BFloat16 {
	bits := math.Float32bits(f)
	if bits&0x7fffffff > 0x7f800000 {
		return BFloat16(uint16(bits>>16) | 0x0040)
	}
	return BFloat16((bits + 0x7fff + ((bits >> 16) & 1)) >> 16)
}
func (b BFloat16) Float32() float32             { return math.Float32frombits(uint32(b) << 16) }
func (b BFloat16) Bits() uint16                 { return uint16(b) }
func (b BFloat16) IsNaN() bool                  { return b&0x7fff > 0x7f80 }
func (b BFloat16) IsInf(sign int) bool          { return math.IsInf(float64(b.Float32()), sign) }
func (b BFloat16) String() string               { return strconv.FormatFloat(float64(b.Float32()), 'g', -1, 32) }
func (b BFloat16) MarshalText() ([]byte, error) { return b.AppendText(nil) }
func (b BFloat16) AppendText(dst []byte) ([]byte, error) {
	return strconv.AppendFloat(dst, float64(b.Float32()), 'g', -1, 32), nil
}
func (b *BFloat16) UnmarshalText(data []byte) error { return b.parse(string(data)) }
func (b BFloat16) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint16(dst, b.Bits()), nil
}
func (b *BFloat16) ReadBinary(src []byte) (int, error) { return readUint16(b, src) }
func (b BFloat16) SQLValue() (any, error)              { return float64(b.Float32()), nil }
func (b *BFloat16) parse(s string) error {
	f, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return err
	}
	return b.scanFloat(f)
}
func (b *BFloat16) scanFloat(f float64) error {
	v := BFloat16FromFloat32(float32(f))
	if v.IsInf(0) && !math.IsInf(f, 0) {
		return fmt.Errorf("cktype: number outside finite BFloat16 range")
	}
	*b = v
	return nil
}
func (b BFloat16) MarshalJSON() ([]byte, error) {
	if b.IsNaN() || b.IsInf(0) {
		return nil, fmt.Errorf("cktype: nonfinite BFloat16 has no JSON number")
	}
	return b.AppendText(nil)
}
func (b *BFloat16) UnmarshalJSON(data []byte) error {
	if data = trimJSON(data); !jsonNumber(data) {
		return fmt.Errorf("cktype: expected JSON number")
	}
	return b.parse(string(data))
}
func (b *BFloat16) Scan(src any) error {
	switch v := src.(type) {
	case float32:
		return b.scanFloat(float64(v))
	case float64:
		return b.scanFloat(v)
	}
	if s, ok := integerText(src); ok {
		return b.parse(s)
	}
	return scanText(b, src, b.parse)
}

const (
	DefaultMaxJSONDocBytes = 16 << 20
	DefaultMaxJSONDocDepth = 128
)

type jsonDocOptions struct{ size, depth int }

// JSONDocOption configures validation of a JSON document.
type JSONDocOption func(*jsonDocOptions)

func WithMaxJSONBytes(n int) JSONDocOption { return func(o *jsonDocOptions) { o.size = n } }
func WithMaxJSONDepth(n int) JSONDocOption { return func(o *jsonDocOptions) { o.depth = n } }

// JSONDoc is an immutable validated JSON object. Its zero value represents {}.
type JSONDoc struct{ raw []byte }

// ParseJSONDoc validates and copies one JSON object, preserving original spelling.
func ParseJSONDoc(raw []byte, opts ...JSONDocOption) (JSONDoc, error) {
	cfg := jsonDocOptions{size: DefaultMaxJSONDocBytes, depth: DefaultMaxJSONDocDepth}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.size < 1 || cfg.depth < 1 {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc limits must be positive")
	}
	if len(raw) > cfg.size {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc exceeds %d bytes", cfg.size)
	}
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(false), jsontext.AllowInvalidUTF8(false))
	if dec.PeekKind() != '{' {
		return JSONDoc{}, fmt.Errorf("cktype: JSONDoc requires an object")
	}
	for {
		if _, err := dec.ReadToken(); err != nil {
			return JSONDoc{}, err
		}
		if depth := dec.StackDepth(); depth > cfg.depth {
			return JSONDoc{}, fmt.Errorf("cktype: JSONDoc exceeds depth %d", cfg.depth)
		} else if depth == 0 {
			break
		}
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err != nil {
			return JSONDoc{}, err
		}
		return JSONDoc{}, fmt.Errorf("cktype: trailing JSON after document")
	}
	return JSONDoc{raw: bytes.Clone(raw)}, nil
}
func MustParseJSONDoc(raw []byte) JSONDoc { return must(ParseJSONDoc(raw)) }
func (d JSONDoc) payload() []byte {
	if d.raw == nil {
		return []byte("{}")
	}
	return d.raw
}
func (d JSONDoc) IsZero() bool                          { return d.raw == nil }
func (d JSONDoc) Bytes() []byte                         { return d.AppendJSON(nil) }
func (d JSONDoc) AppendJSON(dst []byte) []byte          { return append(dst, d.payload()...) }
func (d JSONDoc) String() string                        { return string(d.payload()) }
func (d JSONDoc) MarshalJSON() ([]byte, error)          { return d.Bytes(), nil }
func (d JSONDoc) MarshalText() ([]byte, error)          { return d.Bytes(), nil }
func (d JSONDoc) AppendText(dst []byte) ([]byte, error) { return d.AppendJSON(dst), nil }
func (d *JSONDoc) UnmarshalText(raw []byte) error       { return d.UnmarshalJSON(raw) }
func (d JSONDoc) SQLValue() (any, error)                { return d.String(), nil }
func (d *JSONDoc) Scan(src any) error                   { return scanJSON(d, src, d.UnmarshalJSON, nil) }
func (d *JSONDoc) UnmarshalJSON(raw []byte) error {
	out, err := ParseJSONDoc(raw)
	return setDecoded(d, out, err)
}

// Path looks up nested object keys; JSON null returns ok true.
func (d JSONDoc) Path(path ...string) (value jsontext.Value, ok bool, err error) {
	raw := jsontext.Value(d.payload())
	for _, key := range path {
		if raw.Kind() != '{' {
			return nil, false, nil
		}
		dec := jsontext.NewDecoder(bytes.NewReader(raw))
		_, _ = dec.ReadToken()
		var found jsontext.Value
		for dec.PeekKind() != '}' {
			name, err := dec.ReadToken()
			if err != nil {
				return nil, false, err
			}
			if name.String() == key {
				if found, err = dec.ReadValue(); err != nil {
					return nil, false, err
				}
				break
			}
			if err := dec.SkipValue(); err != nil {
				return nil, false, err
			}
		}
		if found == nil {
			return nil, false, nil
		}
		raw = found
	}
	return raw.Clone(), true, nil
}

// JSONAs decodes d into T with the given JSON v2 options.
func JSONAs[T any](d JSONDoc, opts ...jsonv2.Options) (T, error) {
	var out, zero T
	if err := jsonv2.Unmarshal(d.payload(), &out, opts...); err != nil {
		return zero, err
	}
	return out, nil
}
