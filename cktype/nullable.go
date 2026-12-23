package cktype

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"reflect"
)

// Nullable represents a 2-state SQL Nullable(T) value: either SQL NULL
// (Valid == false) or a present value (Valid == true).
//
// Use Nullable[T] for SQL query expressions and scan destinations.
// Use Optional[T] for 3-state insert omission / JSON patches (Unset vs Null vs Present).
type Nullable[T any] struct {
	Val   T
	Valid bool
}

// SomeNullable wraps a present non-null value into a 2-state Nullable[T].
func SomeNullable[T any](v T) Nullable[T] { return Nullable[T]{Val: v, Valid: true} }

// NullValue returns a 2-state SQL NULL Nullable[T].
func NullValue[T any]() Nullable[T] { return Nullable[T]{} }

// NullableFromPtr maps nil to SQL NULL and copies the pointee otherwise.
func NullableFromPtr[T any](p *T) Nullable[T] {
	if p == nil {
		return Nullable[T]{}
	}
	return Nullable[T]{Val: *p, Valid: true}
}

// Get returns the value and whether it is non-null.
func (n Nullable[T]) Get() (T, bool) { return n.Val, n.Valid }

// AnyValue returns the contained value boxed as any without reflection.
func (n Nullable[T]) AnyValue() (any, bool) {
	if !n.Valid {
		return nil, false
	}
	return n.Val, true
}

// IsNull reports whether n is SQL NULL.
func (n Nullable[T]) IsNull() bool { return !n.Valid }

// Or returns the contained value when Valid, or fallback otherwise.
func (n Nullable[T]) Or(fallback T) T {
	if n.Valid {
		return n.Val
	}
	return fallback
}

// Ptr returns a pointer to a copy of the value when Valid, or nil otherwise.
func (n Nullable[T]) Ptr() *T {
	if !n.Valid {
		return nil
	}
	v := n.Val
	return &v
}

// Optional converts a 2-state Nullable[T] into an explicit Null or Present Optional[T].
func (n Nullable[T]) Optional() Optional[T] {
	if !n.Valid {
		return Null[T]()
	}
	return Some(n.Val)
}

// MarshalJSON encodes SQL NULL as JSON null or marshals the contained value.
func (n Nullable[T]) MarshalJSON() ([]byte, error) {
	if !n.Valid {
		return []byte("null"), nil
	}
	if isNilPointer(n.Val) {
		return nil, fmt.Errorf("cktype: a valid Nullable requires a non-nil value")
	}
	return jsonv2.Marshal(n.Val)
}

// MarshalJSONTo streams n through the JSON v2 encoder.
func (n Nullable[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if !n.Valid {
		return enc.WriteToken(jsontext.Null)
	}
	if isNilPointer(n.Val) {
		return fmt.Errorf("cktype: a valid Nullable requires a non-nil value")
	}
	return jsonv2.MarshalEncode(enc, n.Val)
}

// UnmarshalJSON decodes JSON null or a value into n.
func (n *Nullable[T]) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*n = Nullable[T]{}
		return nil
	}
	var v T
	if err := jsonv2.Unmarshal(data, &v); err != nil {
		return err
	}
	*n = SomeNullable(v)
	return nil
}

// UnmarshalJSONFrom decodes one value from the JSON v2 decoder.
func (n *Nullable[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		*n = Nullable[T]{}
		return nil
	}
	var v T
	if err := jsonv2.UnmarshalDecode(dec, &v); err != nil {
		return err
	}
	*n = SomeNullable(v)
	return nil
}

// SQLValue converts n into a scalar SQL value for SQL adapters without importing database/sql.
func (n Nullable[T]) SQLValue() (any, error) {
	if !n.Valid {
		return nil, nil
	}
	if isNilPointer(n.Val) {
		return nil, fmt.Errorf("cktype: a valid Nullable requires a non-nil value")
	}
	return convertSQLValue(n.Val)
}

// Scan structurally implements database/sql.Scanner without importing database/sql.
func (n *Nullable[T]) Scan(src any) error {
	if src == nil {
		*n = Nullable[T]{}
		return nil
	}
	var v T
	if scanner, ok := any(&v).(interface{ Scan(any) error }); ok {
		if err := scanner.Scan(src); err != nil {
			return err
		}
		*n = SomeNullable(v)
		return nil
	}
	if err := scanPrimitive(reflect.ValueOf(&v).Elem(), reflect.ValueOf(src)); err != nil {
		return err
	}
	*n = SomeNullable(v)
	return nil
}

// Optional is the 3-state insert/patch type (Unset, NullState, Present).
// It aliases Option during the v2 migration so both names remain interoperable.
type Optional[T any] = Option[T]
