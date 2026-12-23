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

// OptionState describes whether an Option is omitted, null, or present.
type OptionState uint8

const (
	Unset     OptionState = iota // Omitted.
	NullState                    // Explicit null.
	Present                      // Contains a Go value.
)

// Option distinguishes an omitted field from explicit null and a present value.
// Use the JSON tag ",omitzero" to omit unset fields.
type Option[T any] struct {
	state OptionState
	value T
}

// None returns an unset Option.
func None[T any]() Option[T] { return Option[T]{} }

// Null returns an explicitly null Option.
func Null[T any]() Option[T] { return Option[T]{state: NullState} }

// Some wraps a present value, including a zero value of T.
func Some[T any](v T) Option[T] { return Option[T]{state: Present, value: v} }

// OptFromPtr maps nil to explicit null and copies the value of a non-nil pointer.
func OptFromPtr[T any](p *T) Option[T] {
	if p == nil {
		return Null[T]()
	}
	return Some(*p)
}

// IsZero reports whether o is unset, for JSON omitzero.
func (o Option[T]) IsZero() bool { return o.IsUnset() }

// State returns the current state.
func (o Option[T]) State() OptionState { return o.state }

// Get returns the contained value and whether it is present.
func (o Option[T]) Get() (T, bool) { return o.value, o.IsPresent() }

// AnyValue returns the contained value boxed as any without reflection.
func (o Option[T]) AnyValue() (any, bool) {
	if !o.IsPresent() {
		return nil, false
	}
	return o.value, true
}

// IsUnset reports whether the option is omitted.
func (o Option[T]) IsUnset() bool { return o.state == Unset }

// IsNull reports whether the option explicitly represents null.
func (o Option[T]) IsNull() bool { return o.state == NullState }

// IsPresent reports whether the option contains a value.
func (o Option[T]) IsPresent() bool { return o.state == Present }

func (o Option[T]) checkValue() error {
	if o.IsUnset() {
		return fmt.Errorf("cktype: cannot encode an unset Option")
	}
	if o.IsPresent() && isNilPointer(o.value) {
		return fmt.Errorf("cktype: a present Option requires a non-nil value")
	}
	return nil
}

// MarshalJSON encodes explicit null or a present value, and rejects an unset Option.
func (o Option[T]) MarshalJSON() ([]byte, error) {
	if err := o.checkValue(); err != nil {
		return nil, err
	}
	if o.IsNull() {
		return []byte("null"), nil
	}
	return jsonv2.Marshal(o.value)
}

// MarshalJSONTo streams an Option through the JSON v2 encoder.
func (o Option[T]) MarshalJSONTo(enc *jsontext.Encoder) error {
	if err := o.checkValue(); err != nil {
		return err
	}
	if o.IsNull() {
		return enc.WriteToken(jsontext.Null)
	}
	return jsonv2.MarshalEncode(enc, o.value)
}

// UnmarshalJSON decodes null or a value into o.
func (o *Option[T]) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		*o = Null[T]()
		return nil
	}
	return o.decodePresent(func(v *T) error { return jsonv2.Unmarshal(data, v) })
}

// UnmarshalJSONFrom decodes one value from the JSON v2 decoder.
func (o *Option[T]) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == 'n' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		*o = Null[T]()
		return nil
	}
	return o.decodePresent(func(v *T) error { return jsonv2.UnmarshalDecode(dec, v) })
}

func (o *Option[T]) decodePresent(decode func(*T) error) error {
	var v T
	if err := decode(&v); err != nil {
		return err
	}
	*o = Some(v)
	return nil
}

// SQLValue delegates a present value for SQL adapters and maps explicit null to SQL NULL.
func (o Option[T]) SQLValue() (any, error) {
	if err := o.checkValue(); err != nil {
		return nil, err
	}
	if o.IsNull() {
		return nil, nil
	}
	return convertSQLValue(o.value)
}

// Scan maps SQL NULL to an explicit null. For other values, it uses T's
// scanner when available and otherwise converts SQL primitives exactly.
func (o *Option[T]) Scan(src any) error {
	if src == nil {
		*o = Null[T]()
		return nil
	}
	return o.decodePresent(func(v *T) error {
		if scanner, ok := any(v).(interface{ Scan(any) error }); ok {
			return scanner.Scan(src)
		}
		return scanPrimitive(reflect.ValueOf(v).Elem(), reflect.ValueOf(src))
	})
}

func scanPrimitive(dst, src reflect.Value) error {
	const (
		signed = iota
		unsigned
		floating
		text
		bytes
		other
	)
	classify := func(v reflect.Value) int {
		switch v.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return signed
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return unsigned
		case reflect.Float32, reflect.Float64:
			return floating
		case reflect.String:
			return text
		case reflect.Slice:
			if v.Type().Elem().Kind() == reflect.Uint8 {
				return bytes
			}
		}
		return other
	}
	srcKind, dstKind := classify(src), classify(dst)
	if srcKind == bytes {
		if dstKind == bytes {
			dst.SetBytes(slices.Clone(src.Bytes()))
			return nil
		}
		if dst.Kind() == reflect.Interface && src.Type().AssignableTo(dst.Type()) {
			out := reflect.New(src.Type()).Elem()
			out.SetBytes(slices.Clone(src.Bytes()))
			dst.Set(out)
			return nil
		}
	}
	if src.Type().AssignableTo(dst.Type()) &&
		(srcKind != other || src.Kind() == reflect.Bool || src.Type() == reflect.TypeFor[time.Time]()) {
		dst.Set(src)
		return nil
	}
	fail := func() error {
		return fmt.Errorf("cktype: cannot scan %s into %s without loss", src.Type(), dst.Type())
	}

	// Format numeric sources at their original precision, then parse at the
	// destination width. Cross-family numeric conversions must also round trip.
	var s string
	switch srcKind {
	case signed:
		s = strconv.FormatInt(src.Int(), 10)
	case unsigned:
		s = strconv.FormatUint(src.Uint(), 10)
	case floating:
		f := src.Float()
		if dstKind == signed || dstKind == unsigned {
			if f != math.Trunc(f) || math.Signbit(f) && f == 0 {
				return fail()
			}
			s = strconv.FormatFloat(f, 'f', 0, 64)
		} else {
			s = strconv.FormatFloat(f, 'g', -1, src.Type().Bits())
		}
	case text:
		s = src.String()
	case bytes:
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

	switch dstKind {
	case signed:
		v, err := strconv.ParseInt(s, 10, dst.Type().Bits())
		if err != nil {
			return fail()
		}
		dst.SetInt(v)
	case unsigned:
		v, err := strconv.ParseUint(s, 10, dst.Type().Bits())
		if err != nil {
			return fail()
		}
		dst.SetUint(v)
	case floating:
		f, err := strconv.ParseFloat(s, dst.Type().Bits())
		if err != nil {
			return fail()
		}
		switch srcKind {
		case signed, unsigned:
			if strconv.FormatFloat(f, 'f', 0, 64) != s {
				return fail()
			}
		case floating:
			// The short spelling of a Float32 can round to a different Float64.
			f = src.Float()
			if dst.Type().Bits() == 32 && float64(float32(f)) != f && !math.IsNaN(f) {
				return fail()
			}
		}
		dst.SetFloat(f)
	case text:
		dst.SetString(s)
	case bytes:
		dst.SetBytes([]byte(s))
	default:
		if dst.Kind() != reflect.Bool {
			return fail()
		}
		b, err := strconv.ParseBool(s)
		if err != nil {
			return fail()
		}
		dst.SetBool(b)
	}
	return nil
}
