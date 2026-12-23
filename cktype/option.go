package cktype

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"time"
)

// Nullable represents a 2-state SQL Nullable(T) value (Valid == false => SQL NULL).
type Nullable[T any] struct {
	Val   T
	Valid bool
}

func SomeNullable[T any](v T) Nullable[T] { return Nullable[T]{Val: v, Valid: true} }
func NullValue[T any]() Nullable[T]       { return Nullable[T]{} }
func NullableFromPtr[T any](p *T) Nullable[T] {
	if p == nil {
		return Nullable[T]{}
	}
	return Nullable[T]{Val: *p, Valid: true}
}
func (n Nullable[T]) state() OptionState {
	if n.Valid {
		return Present
	}
	return NullState
}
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
func (n Nullable[T]) Ptr() *T {
	if !n.Valid {
		return nil
	}
	v := n.Val
	return &v
}
func (n Nullable[T]) Optional() Optional[T] {
	if !n.Valid {
		return Null[T]()
	}
	return Some(n.Val)
}
func (n *Nullable[T]) set(v T, null bool, err error) error {
	if err == nil {
		*n = Nullable[T]{Val: v, Valid: !null}
	}
	return err
}
func (n Nullable[T]) MarshalJSON() ([]byte, error) {
	return marshalOptJSON(n.state(), n.Val, "valid Nullable")
}
func (n Nullable[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	return marshalOptJSONTo(enc, n.state(), n.Val, "valid Nullable")
}
func (n Nullable[T]) SQLValue() (any, error)           { return optSQLValue(n.state(), n.Val, "valid Nullable") }
func (n *Nullable[T]) UnmarshalJSON(data []byte) error { return n.set(unmarshalOpt[T](data)) }
func (n *Nullable[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return n.set(unmarshalOptFrom[T](dec))
}
func (n *Nullable[T]) Scan(src any) error { return n.set(scanOptVal[T](src)) }

// Optional is the 3-state insert/patch type (Unset, NullState, Present).
type Optional[T any] = Option[T]

// OptionState describes whether an Option is omitted, null, or present.
type OptionState uint8

const (
	Unset OptionState = iota
	NullState
	Present
)

// Option distinguishes an omitted field from explicit null and a present value.
type Option[T any] struct {
	state OptionState
	value T
}

func None[T any]() Option[T]    { return Option[T]{} }
func Null[T any]() Option[T]    { return Option[T]{state: NullState} }
func Some[T any](v T) Option[T] { return Option[T]{state: Present, value: v} }
func OptFromPtr[T any](p *T) Option[T] {
	if p == nil {
		return Null[T]()
	}
	return Some(*p)
}
func (o Option[T]) IsZero() bool       { return o.state == Unset }
func (o Option[T]) State() OptionState { return o.state }
func (o Option[T]) Get() (T, bool)     { return o.value, o.state == Present }
func (o Option[T]) IsUnset() bool      { return o.state == Unset }
func (o Option[T]) IsNull() bool       { return o.state == NullState }
func (o Option[T]) IsPresent() bool    { return o.state == Present }
func (o Option[T]) AnyValue() (any, bool) {
	if o.state != Present {
		return nil, false
	}
	return o.value, true
}
func (o *Option[T]) set(v T, null bool, err error) error {
	if err == nil {
		if null {
			*o = Null[T]()
		} else {
			*o = Some(v)
		}
	}
	return err
}
func (o Option[T]) MarshalJSON() ([]byte, error) {
	return marshalOptJSON(o.state, o.value, "present Option")
}
func (o Option[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	return marshalOptJSONTo(enc, o.state, o.value, "present Option")
}
func (o Option[T]) SQLValue() (any, error)           { return optSQLValue(o.state, o.value, "present Option") }
func (o *Option[T]) UnmarshalJSON(data []byte) error { return o.set(unmarshalOpt[T](data)) }
func (o *Option[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return o.set(unmarshalOptFrom[T](dec))
}
func (o *Option[T]) Scan(src any) error { return o.set(scanOptVal[T](src)) }

func checkOptState[T any](st OptionState, val T, label string) (bool, error) {
	if st == Unset {
		return false, fmt.Errorf("cktype: cannot encode an unset Option")
	}
	if st == NullState {
		return true, nil
	}
	if isNilPointer(val) {
		return false, fmt.Errorf("cktype: a %s requires a non-nil value", label)
	}
	return false, nil
}
func optSQLValue[T any](st OptionState, val T, label string) (any, error) {
	if isNull, err := checkOptState(st, val, label); isNull || err != nil {
		return nil, err
	}
	return convertSQLValue(val)
}
func marshalOptJSON[T any](st OptionState, val T, label string) ([]byte, error) {
	if isNull, err := checkOptState(st, val, label); err != nil {
		return nil, err
	} else if isNull {
		return []byte("null"), nil
	}
	return jsonv2.Marshal(val)
}
func marshalOptJSONTo[T any](enc *jsontext.Encoder, st OptionState, val T, label string) error {
	if isNull, err := checkOptState(st, val, label); err != nil {
		return err
	} else if isNull {
		return enc.WriteToken(jsontext.Null)
	}
	return jsonv2.MarshalEncode(enc, val)
}
func unmarshalOpt[T any](data []byte) (T, bool, error) {
	var v T
	if isJSONNull(data) {
		return v, true, nil
	}
	err := jsonv2.Unmarshal(data, &v)
	return v, false, err
}
func unmarshalOptFrom[T any](dec *jsontext.Decoder) (T, bool, error) {
	var v T
	if dec.PeekKind() == 'n' {
		_, err := dec.ReadToken()
		return v, true, err
	}
	err := jsonv2.UnmarshalDecode(dec, &v)
	return v, false, err
}
func scanOptVal[T any](src any) (T, bool, error) {
	var v T
	if src == nil {
		return v, true, nil
	}
	if scanner, ok := any(&v).(interface{ Scan(any) error }); ok {
		err := scanner.Scan(src)
		return v, false, err
	}
	err := scanPrimitive(reflect.ValueOf(&v).Elem(), reflect.ValueOf(src))
	return v, false, err
}

const (
	primSigned uint8 = iota + 1
	primUnsigned
	primFloat
	primString
	primBytes
)

var kindClass = [...]uint8{
	reflect.Int: primSigned, reflect.Int8: primSigned, reflect.Int16: primSigned, reflect.Int32: primSigned, reflect.Int64: primSigned,
	reflect.Uint: primUnsigned, reflect.Uint8: primUnsigned, reflect.Uint16: primUnsigned, reflect.Uint32: primUnsigned, reflect.Uint64: primUnsigned, reflect.Uintptr: primUnsigned,
	reflect.Float32: primFloat, reflect.Float64: primFloat, reflect.String: primString,
}

func primClass(v reflect.Value) uint8 {
	if k := int(v.Kind()); k < len(kindClass) && kindClass[k] != 0 {
		return kindClass[k]
	}
	if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
		return primBytes
	}
	return 0
}

func scanPrimitive(dst, src reflect.Value) error {
	sk, dk := primClass(src), primClass(dst)
	if sk == primBytes && (dk == primBytes || dst.Kind() == reflect.Interface && src.Type().AssignableTo(dst.Type())) {
		cloned := slices.Clone(src.Bytes())
		if dk == primBytes {
			dst.SetBytes(cloned)
			return nil
		}
		out := reflect.New(src.Type()).Elem()
		out.SetBytes(cloned)
		dst.Set(out)
		return nil
	}
	if src.Type().AssignableTo(dst.Type()) && (sk != 0 || src.Kind() == reflect.Bool || src.Type() == reflect.TypeFor[time.Time]()) {
		dst.Set(src)
		return nil
	}
	fail := func() error { return fmt.Errorf("cktype: cannot scan %s into %s without loss", src.Type(), dst.Type()) }
	var s string
	switch sk {
	case primSigned:
		s = strconv.FormatInt(src.Int(), 10)
	case primUnsigned:
		s = strconv.FormatUint(src.Uint(), 10)
	case primFloat:
		f := src.Float()
		if dk == primSigned || dk == primUnsigned {
			if f != math.Trunc(f) || math.Signbit(f) && f == 0 {
				return fail()
			}
			s = strconv.FormatFloat(f, 'f', 0, 64)
		} else {
			s = strconv.FormatFloat(f, 'g', -1, src.Type().Bits())
		}
	case primString:
		s = src.String()
	case primBytes:
		s = string(src.Bytes())
	default:
		if src.Kind() == reflect.Bool && dst.Kind() == reflect.Bool {
			dst.SetBool(src.Bool())
			return nil
		}
		if src.Type() == dst.Type() {
			dst.Set(src)
			return nil
		}
		return fail()
	}
	switch dk {
	case primSigned:
		if v, err := strconv.ParseInt(s, 10, dst.Type().Bits()); err == nil {
			dst.SetInt(v)
			return nil
		}
	case primUnsigned:
		if v, err := strconv.ParseUint(s, 10, dst.Type().Bits()); err == nil {
			dst.SetUint(v)
			return nil
		}
	case primFloat:
		f, err := strconv.ParseFloat(s, dst.Type().Bits())
		if err != nil {
			return fail()
		}
		if (sk == primSigned || sk == primUnsigned) && strconv.FormatFloat(f, 'f', 0, 64) != s {
			return fail()
		}
		if sk == primFloat {
			if f = src.Float(); dst.Type().Bits() == 32 && float64(float32(f)) != f && !math.IsNaN(f) {
				return fail()
			}
		}
		dst.SetFloat(f)
		return nil
	case primString:
		dst.SetString(s)
		return nil
	case primBytes:
		dst.SetBytes([]byte(s))
		return nil
	default:
		if dst.Kind() == reflect.Bool {
			if b, err := strconv.ParseBool(s); err == nil {
				dst.SetBool(b)
				return nil
			}
		}
	}
	return fail()
}
