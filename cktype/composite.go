package cktype

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

type (
	taggedValue struct {
		typeName string
		value    any
	}
	taggedJSON struct {
		Type  string         `json:"type"`
		Value jsontext.Value `json:"value"`
	}
	Variant         struct{ taggedValue }
	Dynamic         struct{ taggedValue }
	AggState[T any] struct {
		signature string
		payload   []byte
	}
	QBitElement         interface{ BFloat16 | float32 | float64 }
	QBit[T QBitElement] struct{ values []T }
)

func cloneTagged(v any) any {
	if b, ok := v.([]byte); ok {
		return bytes.Clone(b)
	}
	if j, ok := v.(jsontext.Value); ok {
		return j.Clone()
	}
	return v
}
func newTagged(name string, value any) (taggedValue, error) {
	if name == "" || name != strings.TrimSpace(name) || isNilPointer(value) {
		return taggedValue{}, fmt.Errorf("cktype: tagged value requires type name and non-nil value")
	}
	return taggedValue{name, cloneTagged(value)}, nil
}
func (v taggedValue) Type() string { return v.typeName }
func (v taggedValue) Value() any   { return cloneTagged(v.value) }
func (v taggedValue) IsNull() bool { return v.typeName == "" }
func (v taggedValue) String() string {
	if v.typeName == "" {
		return "NULL"
	}
	return fmt.Sprintf("%s(%v)", v.typeName, v.value)
}
func (v taggedValue) MarshalJSON() ([]byte, error) {
	if v.typeName == "" {
		return []byte("null"), nil
	}
	raw, err := jsonv2.Marshal(v.value)
	if err != nil {
		return nil, err
	}
	return jsonv2.Marshal(taggedJSON{v.typeName, raw})
}
func (v taggedValue) SQLValue() (any, error) {
	if v.typeName == "" {
		return nil, nil
	}
	return jsonSQLValue(v)
}
func (v *taggedValue) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*v = taggedValue{}
		return nil
	}
	var in taggedJSON
	if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	out, err := newTagged(in.Type, in.Value)
	return setDecoded(v, out, err)
}

func NewVariant(typeName string, value any) (Variant, error) {
	v, err := newTagged(typeName, value)
	return Variant{v}, err
}
func NewDynamic(typeName string, value any) (Dynamic, error) {
	v, err := newTagged(typeName, value)
	return Dynamic{v}, err
}
func normalizeScannedTaggedInner(val any) any {
	if val == nil {
		return nil
	}
	rv := reflect.ValueOf(val)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		return normalizeScannedTaggedInner(rv.Elem().Interface())
	}
	if rv.Kind() == reflect.Array && rv.Len() == 16 && rv.Type().Elem().Kind() == reflect.Uint8 {
		var u UUID
		for i := range 16 {
			u[i] = uint8(rv.Index(i).Uint())
		}
		return u
	}
	return val
}
func (v *taggedValue) scanTagged(src any) error {
	if src == nil {
		*v = taggedValue{}
		return nil
	}
	switch x := src.(type) {
	case Variant:
		*v = x.taggedValue
		return nil
	case *Variant:
		if x == nil {
			*v = taggedValue{}
			return nil
		}
		*v = x.taggedValue
		return nil
	case Dynamic:
		*v = x.taggedValue
		return nil
	case *Dynamic:
		if x == nil {
			*v = taggedValue{}
			return nil
		}
		*v = x.taggedValue
		return nil
	case string:
		return v.UnmarshalJSON([]byte(x))
	case []byte:
		return v.UnmarshalJSON(x)
	}
	if isNilPointer(src) {
		*v = taggedValue{}
		return nil
	}
	if dv, ok := src.(interface {
		Nil() bool
		Type() string
		Any() any
	}); ok {
		if dv.Nil() || strings.TrimSpace(dv.Type()) == "" {
			*v = taggedValue{}
			return nil
		}
		inner := normalizeScannedTaggedInner(dv.Any())
		if inner == nil {
			*v = taggedValue{}
			return nil
		}
		out, err := newTagged(strings.TrimSpace(dv.Type()), inner)
		return setDecoded(v, out, err)
	}
	return fmt.Errorf("cktype: cannot scan %T into tagged value", src)
}
func (v *Variant) Scan(src any) error { return v.scanTagged(src) }
func (d *Dynamic) Scan(src any) error { return d.scanTagged(src) }
func (a AggState[T]) Payload() []byte { return bytes.Clone(a.payload) }
func (a AggState[T]) String() string {
	return fmt.Sprintf("%s (%d bytes)", a.signature, len(a.payload))
}

func NewQBit[T QBitElement](values []T) (QBit[T], error) {
	if len(values) == 0 {
		return QBit[T]{}, fmt.Errorf("cktype: empty QBit")
	}
	return QBit[T]{slices.Clone(values)}, nil
}
func (q QBit[T]) Dim() int               { return len(q.values) }
func (q QBit[T]) Values() []T            { return slices.Clone(q.values) }
func (q QBit[T]) String() string         { return fmt.Sprint(q.values) }
func (q QBit[T]) SQLValue() (any, error) { return jsonSQLValue(q) }
func (q QBit[T]) MarshalJSON() ([]byte, error) {
	if len(q.values) == 0 {
		return nil, fmt.Errorf("cktype: empty QBit")
	}
	return jsonv2.Marshal(q.values)
}
func (q *QBit[T]) UnmarshalJSON(raw []byte) error {
	var in []T
	if err := jsonv2.Unmarshal(raw, &in); err != nil || len(in) == 0 {
		return cmp.Or(err, fmt.Errorf("cktype: empty QBit"))
	}
	q.values = in
	return nil
}
func (q *QBit[T]) Scan(src any) error {
	if x, ok := src.([]T); ok {
		v, err := NewQBit(x)
		return setDecoded(q, v, err)
	}
	if _, isBF16 := any((*T)(nil)).(*BFloat16); isBF16 {
		if x, ok := src.([]float32); ok {
			if len(x) == 0 {
				return fmt.Errorf("cktype: empty QBit")
			}
			out := make([]BFloat16, len(x))
			for i, f := range x {
				out[i] = BFloat16FromFloat32(f)
			}
			q.values = any(out).([]T)
			return nil
		}
	}
	return scanWith(q, src, func(s string) error { return q.UnmarshalJSON([]byte(s)) }, q.UnmarshalJSON)
}
