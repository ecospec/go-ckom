package cktype

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"time"
	"uuid"
)

type (
	AnyType interface {
		SQL() string
		Valid() bool
	}
	Type[T any] struct{ sql string }
	UUID        uuid.UUID
	BFloat16    uint16
	JSONDoc     struct{ raw []byte }
)

func NewType[T any](canonicalSQL string) Type[T] { return Type[T]{canonicalSQL} }
func (t Type[T]) SQL() string                    { return t.sql }
func (t Type[T]) Valid() bool                    { return t.sql != "" }
func (t Type[T]) String() string                 { return t.sql }

func digit(c byte) bool                      { return c-'0' <= 9 }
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
func jsonNumber(data []byte) bool {
	v := jsontext.Value(data)
	return len(data) != 0 && (digit(data[0]) || data[0] == '-') && digit(data[len(data)-1]) && v.Kind() == '0' && v.IsValid()
}
func unmarshalString(data []byte, parse func(string) error) error {
	if jsontext.Value(data).Kind() != '"' {
		return fmt.Errorf("cktype: expected JSON string")
	}
	out, err := jsontext.AppendUnquote(nil, trimJSON(data))
	if err != nil {
		return err
	}
	return parse(string(out))
}
func scanWith[T any](dst *T, src any, text func(string) error, raw func([]byte) error) error {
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
			*dst = *v
			return nil
		}
	case T:
		*dst = v
		return nil
	}
	return fmt.Errorf("cktype: cannot scan %T into %T", src, dst)
}
func jsonSQLValue(g jsonv2.Marshaler) (any, error) {
	raw, err := g.MarshalJSON()
	return string(raw), err
}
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
	switch {
	case rv.CanInt():
		return rv.Int(), nil
	case rv.CanUint() && rv.Uint() <= math.MaxInt64:
		return int64(rv.Uint()), nil
	case rv.CanFloat():
		return rv.Float(), nil
	case rv.Kind() == reflect.String:
		return rv.String(), nil
	case rv.Kind() == reflect.Bool:
		return rv.Bool(), nil
	}
	return nil, fmt.Errorf("cktype: unsupported SQL value %T", v)
}
func integerText(src any) (string, bool) {
	if rv := reflect.ValueOf(src); rv.CanInt() {
		return strconv.FormatInt(rv.Int(), 10), true
	} else if rv.CanUint() {
		return strconv.FormatUint(rv.Uint(), 10), true
	}
	return "", false
}
func isNilPointer(v any) bool {
	rv := reflect.ValueOf(v)
	return !rv.IsValid() || rv.Kind() == reflect.Pointer && rv.IsNil()
}

func NewUUID() UUID                                  { return UUID(uuid.New()) }
func ParseUUID(s string) (UUID, error)               { u, err := uuid.Parse(s); return UUID(u), err }
func MustParseUUID(s string) UUID                    { return must(ParseUUID(s)) }
func (u UUID) String() string                        { return uuid.UUID(u).String() }
func (u UUID) Bytes() [16]byte                       { return [16]byte(u) }
func (u UUID) IsZero() bool                          { return u == UUID{} }
func (u UUID) AppendText(dst []byte) ([]byte, error) { return uuid.UUID(u).AppendText(dst) }
func (u UUID) MarshalJSON() ([]byte, error)          { return marshalString(u.String()) }
func (u *UUID) UnmarshalJSON(data []byte) error {
	return unmarshalString(data, func(s string) error { return parseInto(u, s, ParseUUID) })
}
func (u UUID) SQLValue() (any, error) { return u.String(), nil }
func (u *UUID) Scan(src any) error {
	switch v := src.(type) {
	case uuid.UUID:
		*u = UUID(v)
		return nil
	case [16]byte:
		*u = UUID(v)
		return nil
	case []byte:
		if len(v) == 16 {
			*u = UUID(v)
			return nil
		}
	}
	if rv := reflect.ValueOf(src); rv.IsValid() && rv.Kind() == reflect.Array && rv.Len() == 16 && rv.Type().Elem().Kind() == reflect.Uint8 {
		var raw [16]byte
		for i := range 16 {
			raw[i] = uint8(rv.Index(i).Uint())
		}
		*u = UUID(raw)
		return nil
	}
	return scanWith(u, src, func(s string) error { return parseInto(u, s, ParseUUID) }, nil)
}

func BFloat16FromBits(bits uint16) BFloat16 { return BFloat16(bits) }
func BFloat16FromFloat32(f float32) BFloat16 {
	bits := math.Float32bits(f)
	if bits&0x7fffffff > 0x7f800000 {
		return BFloat16(uint16(bits>>16) | 0x0040)
	}
	return BFloat16((bits + 0x7fff + ((bits >> 16) & 1)) >> 16)
}
func (b BFloat16) Float32() float32       { return math.Float32frombits(uint32(b) << 16) }
func (b BFloat16) Bits() uint16           { return uint16(b) }
func (b BFloat16) String() string         { return strconv.FormatFloat(float64(b.Float32()), 'g', -1, 32) }
func (b BFloat16) SQLValue() (any, error) { return float64(b.Float32()), nil }
func (b *BFloat16) scanFloat(f float64) error {
	v := BFloat16FromFloat32(float32(f))
	if v&0x7fff == 0x7f80 && !math.IsInf(f, 0) {
		return fmt.Errorf("cktype: BFloat16 overflow")
	}
	*b = v
	return nil
}
func (b BFloat16) MarshalJSON() ([]byte, error) {
	if b&0x7fff >= 0x7f80 {
		return nil, fmt.Errorf("cktype: nonfinite BFloat16")
	}
	return []byte(b.String()), nil
}
func (b *BFloat16) UnmarshalJSON(data []byte) error {
	f, err := strconv.ParseFloat(string(trimJSON(data)), 32)
	if err != nil {
		return err
	}
	return b.scanFloat(f)
}
func (b *BFloat16) Scan(src any) error {
	switch v := src.(type) {
	case float32:
		return b.scanFloat(float64(v))
	case float64:
		return b.scanFloat(v)
	}
	if s, ok := integerText(src); ok {
		return b.UnmarshalJSON([]byte(s))
	}
	return scanWith(b, src, func(s string) error { return b.UnmarshalJSON([]byte(s)) }, b.UnmarshalJSON)
}

func ParseJSONDoc(raw []byte) (JSONDoc, error) {
	v := jsontext.Value(trimJSON(raw))
	if len(raw) > 16<<20 || v.Kind() != '{' || !v.IsValid() {
		return JSONDoc{}, fmt.Errorf("cktype: invalid JSONDoc object")
	}
	return JSONDoc{bytes.Clone(raw)}, nil
}
func (d JSONDoc) payload() []byte {
	if d.raw == nil {
		return []byte("{}")
	}
	return d.raw
}
func (d JSONDoc) Bytes() []byte                { return bytes.Clone(d.payload()) }
func (d JSONDoc) String() string               { return string(d.payload()) }
func (d JSONDoc) MarshalJSON() ([]byte, error) { return d.Bytes(), nil }
func (d JSONDoc) SQLValue() (any, error)       { return d.String(), nil }
func (d *JSONDoc) UnmarshalJSON(raw []byte) error {
	out, err := ParseJSONDoc(raw)
	return setDecoded(d, out, err)
}
func (d *JSONDoc) Scan(src any) error {
	if src == nil {
		*d = JSONDoc{}
		return nil
	}
	switch v := src.(type) {
	case JSONDoc:
		*d = v
		return nil
	case *JSONDoc:
		if v == nil {
			*d = JSONDoc{}
			return nil
		}
		*d = *v
		return nil
	case map[string]any:
		raw, err := jsonv2.Marshal(v)
		if err != nil {
			return err
		}
		return d.UnmarshalJSON(raw)
	}
	if !isNilPointer(src) {
		if m, ok := src.(interface{ MarshalJSON() ([]byte, error) }); ok {
			raw, err := m.MarshalJSON()
			if err != nil {
				return err
			}
			return d.UnmarshalJSON(raw)
		}
	}
	return scanWith(d, src, func(s string) error { return d.UnmarshalJSON([]byte(s)) }, d.UnmarshalJSON)
}
