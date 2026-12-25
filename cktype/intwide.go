package cktype

import (
	"encoding/binary"
	"fmt"
	"math/big"
)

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
func wideBigInt(limbs []uint64, signed bool) *big.Int {
	out := limbsBigInt(limbs, false)
	if signed && limbs[len(limbs)-1]>>63 != 0 {
		out.Sub(out, new(big.Int).Lsh(big.NewInt(1), uint(64*len(limbs))))
	}
	return out
}
func readMagnitude(dst []uint64, v *big.Int) {
	var buf [32]byte
	be := v.FillBytes(buf[:8*len(dst)])
	for i := range dst {
		dst[i] = binary.BigEndian.Uint64(be[len(be)-8*(i+1):])
	}
}
func bigToTwosComp(dst []uint64, v *big.Int, signed bool) error {
	if v == nil {
		return fmt.Errorf("cktype: nil integer")
	}
	n, bitLen, neg := 64*len(dst), v.BitLen(), v.Sign() < 0
	if !signed && (neg || bitLen > n) || signed && (bitLen > n || bitLen == n && (!neg || v.TrailingZeroBits() != uint(n-1))) {
		return fmt.Errorf("cktype: integer exceeds %d-bit range", n)
	}
	if neg {
		v = new(big.Int).Add(v, new(big.Int).Lsh(big.NewInt(1), uint(n)))
	}
	readMagnitude(dst, v)
	return nil
}

type wideInteger interface{ ~[2]uint64 | ~[4]uint64 }

func wideFromBigInt[T wideInteger](v *big.Int, signed bool) (T, error) {
	var out T
	var limbs [4]uint64
	if err := bigToTwosComp(limbs[:len(out)], v, signed); err != nil {
		return out, err
	}
	for i := range len(out) {
		out[i] = limbs[i]
	}
	return out, nil
}
func parseWideInteger[T wideInteger](s string, signed bool) (T, error) {
	var zero T
	if s == "" || (s[0] == '-' && !signed) {
		return zero, fmt.Errorf("cktype: invalid integer")
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return zero, fmt.Errorf("cktype: invalid integer")
	}
	return wideFromBigInt[T](v, signed)
}
func scanInteger[T any](dst *T, src any, parse func(string) (T, error), raw func([]byte) error) error {
	switch v := src.(type) {
	case *big.Int:
		if v == nil {
			return fmt.Errorf("cktype: nil integer")
		}
		return parseInto(dst, v.String(), parse)
	case big.Int:
		return parseInto(dst, v.String(), parse)
	}
	if s, ok := integerText(src); ok {
		return parseInto(dst, s, parse)
	}
	return scanWith(dst, src, func(s string) error { return parseInto(dst, s, parse) }, raw)
}

type (
	Int128  [2]uint64
	UInt128 [2]uint64
	Int256  [4]uint64
	UInt256 [4]uint64
)

func Int128FromBigInt(v *big.Int) (Int128, error)   { return wideFromBigInt[Int128](v, true) }
func ParseInt128(s string) (Int128, error)          { return parseWideInteger[Int128](s, true) }
func MustParseInt128(s string) Int128               { return must(ParseInt128(s)) }
func (v Int128) BigInt() *big.Int                   { return wideBigInt(v[:], true) }
func (v Int128) String() string                     { return v.BigInt().String() }
func (v Int128) SQLValue() (any, error)             { return v.String(), nil }
func (v *Int128) Scan(src any) error                { return scanInteger(v, src, ParseInt128, nil) }
func UInt128FromBigInt(v *big.Int) (UInt128, error) { return wideFromBigInt[UInt128](v, false) }
func ParseUInt128(s string) (UInt128, error)        { return parseWideInteger[UInt128](s, false) }
func (v UInt128) BigInt() *big.Int                  { return wideBigInt(v[:], false) }
func (v UInt128) String() string                    { return v.BigInt().String() }
func (v UInt128) SQLValue() (any, error)            { return v.String(), nil }
func (v *UInt128) Scan(src any) error               { return scanInteger(v, src, ParseUInt128, nil) }
func Int256FromBigInt(v *big.Int) (Int256, error)   { return wideFromBigInt[Int256](v, true) }
func ParseInt256(s string) (Int256, error)          { return parseWideInteger[Int256](s, true) }
func (v Int256) BigInt() *big.Int                   { return wideBigInt(v[:], true) }
func (v Int256) String() string                     { return v.BigInt().String() }
func (v Int256) SQLValue() (any, error)             { return v.String(), nil }
func (v *Int256) Scan(src any) error                { return scanInteger(v, src, ParseInt256, nil) }
func UInt256FromBigInt(v *big.Int) (UInt256, error) { return wideFromBigInt[UInt256](v, false) }
func ParseUInt256(s string) (UInt256, error)        { return parseWideInteger[UInt256](s, false) }
func MustParseUInt256(s string) UInt256             { return must(ParseUInt256(s)) }
func (v UInt256) BigInt() *big.Int                  { return wideBigInt(v[:], false) }
func (v UInt256) String() string                    { return v.BigInt().String() }
func (v UInt256) SQLValue() (any, error)            { return v.String(), nil }
func (v *UInt256) Scan(src any) error               { return scanInteger(v, src, ParseUInt256, nil) }
