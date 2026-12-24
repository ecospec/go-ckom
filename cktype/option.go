package cktype

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
)

// Nullable represents a SQL Nullable(T) value (Valid == false => SQL NULL).
type Nullable[T any] struct {
	Val   T
	Valid bool
}

func Some[T any](v T) Nullable[T]    { return Nullable[T]{Val: v, Valid: true} }
func Null[T any]() Nullable[T]       { return Nullable[T]{} }
func (n Nullable[T]) Get() (T, bool) { return n.Val, n.Valid }
func (n Nullable[T]) IsNull() bool   { return !n.Valid }
func (n Nullable[T]) AnyValue() (any, bool) {
	if !n.Valid {
		return nil, false
	}
	return n.Val, true
}
func (n Nullable[T]) Or(fallback T) T {
	if n.Valid {
		return n.Val
	}
	return fallback
}
func (n Nullable[T]) MarshalJSON() ([]byte, error) {
	if !n.Valid {
		return []byte("null"), nil
	}
	return jsonv2.Marshal(n.Val)
}
func (n Nullable[T]) SQLValue() (any, error) {
	if !n.Valid {
		return nil, nil
	}
	return convertSQLValue(n.Val)
}
func (n *Nullable[T]) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*n = Nullable[T]{}
		return nil
	}
	var v T
	if err := jsonv2.Unmarshal(data, &v); err != nil {
		return err
	}
	*n = Some(v)
	return nil
}
func (n *Nullable[T]) Scan(src any) error {
	if src == nil {
		*n = Nullable[T]{}
		return nil
	}
	var v T
	if sc, ok := any(&v).(interface{ Scan(any) error }); ok {
		if err := sc.Scan(src); err != nil {
			return err
		}
		*n = Some(v)
		return nil
	}
	dst, sv := reflect.ValueOf(&v).Elem(), reflect.ValueOf(src)
	if sv.Kind() == reflect.Slice && sv.Type().Elem().Kind() == reflect.Uint8 && dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Uint8 {
		dst.SetBytes(slices.Clone(sv.Bytes()))
		*n = Some(v)
		return nil
	}
	if sv.Type().AssignableTo(dst.Type()) {
		dst.Set(sv)
		*n = Some(v)
		return nil
	}
	return fmt.Errorf("cktype: cannot scan %s into %s", sv.Type(), dst.Type())
}
