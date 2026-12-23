package cktype

import (
	"cmp"
	"encoding"
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"math/big"
	"math/bits"
	"reflect"
	"strconv"
	"strings"
)

func mulLimbs(limbs []uint64, factor, carry uint64) uint64 {
	for i, value := range limbs {
		hi, lo := bits.Mul64(value, factor)
		var ov uint64
		limbs[i], ov = bits.Add64(lo, carry, 0)
		carry = hi + ov
	}
	return carry
}

func negateLimbs(limbs []uint64) {
	carry := uint64(1)
	for i, value := range limbs {
		limbs[i], carry = bits.Add64(^value, 0, carry)
	}
}

func divLimbs(limbs []uint64, divisor uint64) uint64 {
	var rem uint64
	for i := len(limbs) - 1; i >= 0; i-- {
		limbs[i], rem = bits.Div64(rem, limbs[i], divisor)
	}
	return rem
}

func wideSign(limbs []uint64, signed bool) int {
	if signed && limbs[len(limbs)-1]>>63 != 0 {
		return -1
	}
	for _, limb := range limbs {
		if limb != 0 {
			return 1
		}
	}
	return 0
}

func parseWide(limbs []uint64, s string, signed bool) error {
	if s == "" || (s[0] == '-' && !signed) {
		return fmt.Errorf("cktype: expected an ASCII base-10 integer")
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return fmt.Errorf("cktype: expected an ASCII base-10 integer")
	}
	s = strings.TrimLeft(s, "0")
	var overflow bool
	for i := range len(s) {
		if !digit(s[i]) {
			return fmt.Errorf("cktype: expected an ASCII base-10 integer")
		}
		if !overflow {
			overflow = mulLimbs(limbs, 10, uint64(s[i]-'0')) != 0
		}
	}
	last := len(limbs) - 1
	if neg {
		negateLimbs(limbs)
		overflow = overflow || limbs[last]>>63 == 0 && wideSign(limbs, false) != 0
	}
	if overflow || signed && !neg && limbs[last]>>63 != 0 {
		return fmt.Errorf("cktype: integer exceeds %d-bit range", 64*len(limbs))
	}
	return nil
}

func wideString(limbs []uint64, signed bool) string {
	var dst [79]byte
	return string(wideText(dst[:0], limbs, signed))
}

func wideText(dst []byte, limbs []uint64, signed bool) []byte {
	if signed && limbs[len(limbs)-1]>>63 != 0 {
		dst = append(dst, '-')
		negateLimbs(limbs)
	}
	var digits [78]byte
	i := len(digits)
	for wideSign(limbs[1:], false) != 0 {
		rem := divLimbs(limbs, 10_000_000_000_000_000_000)
		for range 19 {
			i--
			digits[i] = '0' + byte(rem%10)
			rem /= 10
		}
	}
	return append(strconv.AppendUint(dst, limbs[0], 10), digits[i:]...)
}

type wideInteger interface{ ~[2]uint64 | ~[4]uint64 }

func copyLimbs[T wideInteger](src []uint64) T {
	var out T
	for i := range len(out) {
		out[i] = src[i]
	}
	return out
}

func parseWideInteger[T wideInteger](s string, signed bool) (T, error) {
	var zero T
	var limbs [4]uint64
	if err := parseWide(limbs[:len(zero)], s, signed); err != nil {
		return zero, err
	}
	return copyLimbs[T](limbs[:]), nil
}

func wideFromBigInt[T wideInteger](v *big.Int, signed bool) (T, error) {
	var out T
	if v == nil {
		return out, fmt.Errorf("cktype: nil integer coefficient")
	}
	n, bitLen, neg := 64*len(out), v.BitLen(), v.Sign() < 0
	if !signed && (neg || bitLen > n) || signed && (bitLen > n || bitLen == n && (!neg || v.TrailingZeroBits() != uint(n-1))) {
		return out, fmt.Errorf("cktype: integer exceeds %d-bit range", n)
	}
	var limbs [4]uint64
	readMagnitude(limbs[:len(out)], v)
	if neg {
		negateLimbs(limbs[:len(out)])
	}
	return copyLimbs[T](limbs[:]), nil
}

func scanInteger[T any](dst *T, src any, parse func(string) (T, error), raw func([]byte) error) error {
	if s, ok := integerText(src); ok {
		return parseInto(dst, s, parse)
	}
	return scanWith(dst, src, func(s string) error { return parseInto(dst, s, parse) }, raw, nil)
}

func readWide[T wideInteger](src []byte) (T, int, error) {
	var v T
	if len(src) < len(v)*8 {
		return v, 0, io.ErrUnexpectedEOF
	}
	for i := range len(v) {
		v[i] = binary.LittleEndian.Uint64(src[i*8:])
	}
	return v, len(v) * 8, nil
}

func unmarshalWideBinary[T wideInteger](dst *T, src []byte) error {
	if len(src) != len(*dst)*8 {
		return fmt.Errorf("cktype: %s requires %d bytes, got %d", reflect.TypeFor[T]().Name(), len(*dst)*8, len(src))
	}
	_, err := consumeBinary(dst, src, readWide[T])
	return err
}

func readMagnitude(dst []uint64, v *big.Int) {
	var buf [32]byte
	be := v.FillBytes(buf[:8*len(dst)])
	for i := range dst {
		dst[i] = binary.BigEndian.Uint64(be[len(be)-8*(i+1):])
	}
}

func appendLimbs(dst []byte, limbs []uint64) []byte {
	for _, limb := range limbs {
		dst = binary.LittleEndian.AppendUint64(dst, limb)
	}
	return dst
}

func readLimbs(dst []uint64, src []byte) {
	for i := range dst {
		dst[i] = binary.LittleEndian.Uint64(src[i*8:])
	}
}

func wideBigInt(limbs []uint64, signed bool) *big.Int {
	neg := signed && limbs[len(limbs)-1]>>63 != 0
	if neg {
		negateLimbs(limbs)
	}
	return limbsBigInt(limbs, neg)
}

func limbsBigInt(limbs []uint64, neg bool) *big.Int {
	var buf [32]byte
	be := buf[:len(limbs)*8]
	for i, v := range limbs {
		binary.BigEndian.PutUint64(be[len(be)-8*(i+1):], v)
	}
	out := new(big.Int).SetBytes(be)
	if neg {
		out.Neg(out)
	}
	return out
}

func wideCompare(x, y []uint64, signed bool) int {
	last := len(x) - 1
	a, b := x[last], y[last]
	if signed {
		a, b = a^(1<<63), b^(1<<63)
	}
	if a != b {
		return cmp.Compare(a, b)
	}
	for i := last - 1; i >= 0; i-- {
		if x[i] != y[i] {
			return cmp.Compare(x[i], y[i])
		}
	}
	return 0
}

func unmarshalWide[T wideInteger](dst *T, data []byte, parse func(string) (T, error)) error {
	decode := func(s string) error { return parseInto(dst, s, parse) }
	if jsontext.Value(data).Kind() == '"' {
		return unmarshalString(data, decode)
	}
	if !jsonNumber(data) {
		return fmt.Errorf("cktype: expected JSON integer or string")
	}
	return decode(string(data))
}

var (
	_ encoding.BinaryAppender = Int128{}
	_ encoding.BinaryAppender = UInt128{}
	_ encoding.BinaryAppender = Int256{}
	_ encoding.BinaryAppender = UInt256{}
)

// Int128 is a 128-bit signed two's-complement integer (least-significant limb first).
type Int128 [2]uint64

func Int128FromInt64(v int64) Int128                     { return Int128{uint64(v), uint64(v >> 63)} }
func Int128FromBigInt(v *big.Int) (Int128, error)        { return wideFromBigInt[Int128](v, true) }
func ParseInt128(s string) (Int128, error)               { return parseWideInteger[Int128](s, true) }
func MustParseInt128(s string) Int128                    { return must(ParseInt128(s)) }
func ReadInt128Binary(src []byte) (Int128, int, error)   { return readWide[Int128](src) }
func (v Int128) BigInt() *big.Int                        { return wideBigInt(v[:], true) }
func (v Int128) String() string                          { return wideString(v[:], true) }
func (v Int128) IsZero() bool                            { return v == Int128{} }
func (v Int128) Sign() int                               { return wideSign(v[:], true) }
func (v Int128) Cmp(r Int128) int                        { return wideCompare(v[:], r[:], true) }
func (v Int128) AppendText(dst []byte) ([]byte, error)   { return wideText(dst, v[:], true), nil }
func (v Int128) MarshalText() ([]byte, error)            { return v.AppendText(nil) }
func (v *Int128) UnmarshalText(data []byte) error        { return parseInto(v, string(data), ParseInt128) }
func (v Int128) MarshalJSON() ([]byte, error)            { return marshalString(v.String()) }
func (v *Int128) UnmarshalJSON(data []byte) error        { return unmarshalWide(v, data, ParseInt128) }
func (v Int128) SQLValue() (any, error)                  { return v.String(), nil }
func (v *Int128) Scan(src any) error                     { return scanInteger(v, src, ParseInt128, nil) }
func (v Int128) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }
func (v Int128) MarshalBinary() ([]byte, error)          { return v.AppendBinary(nil) }
func (v *Int128) UnmarshalBinary(src []byte) error       { return unmarshalWideBinary(v, src) }
func (v *Int128) ReadBinary(src []byte) (int, error)     { return consumeBinary(v, src, ReadInt128Binary) }

// UInt128 is a 128-bit unsigned integer (least-significant limb first).
type UInt128 [2]uint64

func UInt128FromUint64(v uint64) UInt128                  { return UInt128{v} }
func UInt128FromBigInt(v *big.Int) (UInt128, error)       { return wideFromBigInt[UInt128](v, false) }
func ParseUInt128(s string) (UInt128, error)              { return parseWideInteger[UInt128](s, false) }
func MustParseUInt128(s string) UInt128                   { return must(ParseUInt128(s)) }
func ReadUInt128Binary(src []byte) (UInt128, int, error)  { return readWide[UInt128](src) }
func (v UInt128) BigInt() *big.Int                        { return wideBigInt(v[:], false) }
func (v UInt128) String() string                          { return wideString(v[:], false) }
func (v UInt128) IsZero() bool                            { return v == UInt128{} }
func (v UInt128) Sign() int                               { return wideSign(v[:], false) }
func (v UInt128) Cmp(r UInt128) int                       { return wideCompare(v[:], r[:], false) }
func (v UInt128) AppendText(dst []byte) ([]byte, error)   { return wideText(dst, v[:], false), nil }
func (v UInt128) MarshalText() ([]byte, error)            { return v.AppendText(nil) }
func (v *UInt128) UnmarshalText(data []byte) error        { return parseInto(v, string(data), ParseUInt128) }
func (v UInt128) MarshalJSON() ([]byte, error)            { return marshalString(v.String()) }
func (v *UInt128) UnmarshalJSON(data []byte) error        { return unmarshalWide(v, data, ParseUInt128) }
func (v UInt128) SQLValue() (any, error)                  { return v.String(), nil }
func (v *UInt128) Scan(src any) error                     { return scanInteger(v, src, ParseUInt128, nil) }
func (v UInt128) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }
func (v UInt128) MarshalBinary() ([]byte, error)          { return v.AppendBinary(nil) }
func (v *UInt128) UnmarshalBinary(src []byte) error       { return unmarshalWideBinary(v, src) }
func (v *UInt128) ReadBinary(src []byte) (int, error) {
	return consumeBinary(v, src, ReadUInt128Binary)
}

// Int256 is a 256-bit signed two's-complement integer (least-significant limb first).
type Int256 [4]uint64

func Int256FromInt64(v int64) Int256                     { h := uint64(v >> 63); return Int256{uint64(v), h, h, h} }
func Int256FromBigInt(v *big.Int) (Int256, error)        { return wideFromBigInt[Int256](v, true) }
func ParseInt256(s string) (Int256, error)               { return parseWideInteger[Int256](s, true) }
func MustParseInt256(s string) Int256                    { return must(ParseInt256(s)) }
func ReadInt256Binary(src []byte) (Int256, int, error)   { return readWide[Int256](src) }
func (v Int256) BigInt() *big.Int                        { return wideBigInt(v[:], true) }
func (v Int256) String() string                          { return wideString(v[:], true) }
func (v Int256) IsZero() bool                            { return v == Int256{} }
func (v Int256) Sign() int                               { return wideSign(v[:], true) }
func (v Int256) Cmp(r Int256) int                        { return wideCompare(v[:], r[:], true) }
func (v Int256) AppendText(dst []byte) ([]byte, error)   { return wideText(dst, v[:], true), nil }
func (v Int256) MarshalText() ([]byte, error)            { return v.AppendText(nil) }
func (v *Int256) UnmarshalText(data []byte) error        { return parseInto(v, string(data), ParseInt256) }
func (v Int256) MarshalJSON() ([]byte, error)            { return marshalString(v.String()) }
func (v *Int256) UnmarshalJSON(data []byte) error        { return unmarshalWide(v, data, ParseInt256) }
func (v Int256) SQLValue() (any, error)                  { return v.String(), nil }
func (v *Int256) Scan(src any) error                     { return scanInteger(v, src, ParseInt256, nil) }
func (v Int256) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }
func (v Int256) MarshalBinary() ([]byte, error)          { return v.AppendBinary(nil) }
func (v *Int256) UnmarshalBinary(src []byte) error       { return unmarshalWideBinary(v, src) }
func (v *Int256) ReadBinary(src []byte) (int, error)     { return consumeBinary(v, src, ReadInt256Binary) }

// UInt256 is a 256-bit unsigned integer (least-significant limb first).
type UInt256 [4]uint64

func UInt256FromUint64(v uint64) UInt256                  { return UInt256{v} }
func UInt256FromBigInt(v *big.Int) (UInt256, error)       { return wideFromBigInt[UInt256](v, false) }
func ParseUInt256(s string) (UInt256, error)              { return parseWideInteger[UInt256](s, false) }
func MustParseUInt256(s string) UInt256                   { return must(ParseUInt256(s)) }
func ReadUInt256Binary(src []byte) (UInt256, int, error)  { return readWide[UInt256](src) }
func (v UInt256) BigInt() *big.Int                        { return wideBigInt(v[:], false) }
func (v UInt256) String() string                          { return wideString(v[:], false) }
func (v UInt256) IsZero() bool                            { return v == UInt256{} }
func (v UInt256) Sign() int                               { return wideSign(v[:], false) }
func (v UInt256) Cmp(r UInt256) int                       { return wideCompare(v[:], r[:], false) }
func (v UInt256) AppendText(dst []byte) ([]byte, error)   { return wideText(dst, v[:], false), nil }
func (v UInt256) MarshalText() ([]byte, error)            { return v.AppendText(nil) }
func (v *UInt256) UnmarshalText(data []byte) error        { return parseInto(v, string(data), ParseUInt256) }
func (v UInt256) MarshalJSON() ([]byte, error)            { return marshalString(v.String()) }
func (v *UInt256) UnmarshalJSON(data []byte) error        { return unmarshalWide(v, data, ParseUInt256) }
func (v UInt256) SQLValue() (any, error)                  { return v.String(), nil }
func (v *UInt256) Scan(src any) error                     { return scanInteger(v, src, ParseUInt256, nil) }
func (v UInt256) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }
func (v UInt256) MarshalBinary() ([]byte, error)          { return v.AppendBinary(nil) }
func (v *UInt256) UnmarshalBinary(src []byte) error       { return unmarshalWideBinary(v, src) }
func (v *UInt256) ReadBinary(src []byte) (int, error) {
	return consumeBinary(v, src, ReadUInt256Binary)
}
