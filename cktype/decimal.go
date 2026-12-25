package cktype

import (
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

const (
	MaxDecimalDigits = 76
	MaxDecimalScale  = 76
)

var (
	ErrDecimalBudget = errors.New("cktype: decimal budget exceeded")
	smallPowers      = [...]int64{1, 1e1, 1e2, 1e3, 1e4, 1e5, 1e6, 1e7, 1e8, 1e9, 1e10, 1e11, 1e12, 1e13, 1e14, 1e15, 1e16, 1e17, 1e18}
	smallPow10Big    [77]*big.Int
)

func init() {
	smallPow10Big[0] = big.NewInt(1)
	ten := big.NewInt(10)
	for i := 1; i < len(smallPow10Big); i++ {
		smallPow10Big[i] = new(big.Int).Mul(smallPow10Big[i-1], ten)
	}
}

type DecimalSpec struct{ Precision, Scale uint8 }

func NewDecimalSpec(precision, scale uint8) (DecimalSpec, error) {
	s := DecimalSpec{precision, scale}
	return s, s.Validate()
}
func (s DecimalSpec) Validate() error {
	if s.Precision == 0 || s.Precision > 76 || s.Scale > s.Precision {
		return fmt.Errorf("cktype: invalid Decimal(%d,%d)", s.Precision, s.Scale)
	}
	return nil
}

type RoundingMode uint8

const (
	RoundHalfAwayFromZero RoundingMode = iota
	RoundHalfEven
	RoundTowardZero
	RoundFloor
	RoundCeil
	RoundExact
)

// Decimal is a pointer-free exact decimal supporting all ClickHouse Decimal32/64/128/256 values.
type Decimal struct {
	limbs     [4]uint64
	scale     int32
	wide, neg bool
}

func (d Decimal) i64() int64 { return int64(d.limbs[0]) }
func decI64(coef int64, scale int32) Decimal {
	return Decimal{limbs: [4]uint64{uint64(coef)}, scale: scale}
}
func magnitude(v int64) uint64 {
	if v < 0 {
		return -uint64(v)
	}
	return uint64(v)
}
func pow10(n int32) *big.Int {
	if n < int32(len(smallPow10Big)) {
		return smallPow10Big[n]
	}
	return new(big.Int).Exp(smallPow10Big[1], big.NewInt(int64(n)), nil)
}
func checkDecimalScale(s int32) error {
	if s < 0 || s > MaxDecimalScale {
		return fmt.Errorf("%w: scale %d outside [0,%d]", ErrDecimalBudget, s, MaxDecimalScale)
	}
	return nil
}
func NewDecimal(coef int64, scale int32) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	return decI64(coef, scale), nil
}
func DecimalFromBigInt(coef *big.Int, scale int32) (Decimal, error) {
	if coef == nil {
		return Decimal{}, errors.New("cktype: nil decimal coefficient")
	}
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if coef.IsInt64() {
		return decI64(coef.Int64(), scale), nil
	}
	if coef.BitLen() > 256 || coef.CmpAbs(smallPow10Big[MaxDecimalDigits]) >= 0 {
		return Decimal{}, ErrDecimalBudget
	}
	var limbs [4]uint64
	readMagnitude(limbs[:], coef)
	return Decimal{limbs: limbs, scale: scale, wide: true, neg: coef.Sign() < 0}, nil
}

func ParseDecimal(s string) (Decimal, error) {
	if n := len(s); n > 0 && n <= 18 {
		i, neg := 0, s[0] == '-'
		if neg || s[0] == '+' {
			i = 1
		}
		start, dot, coef, valid := i, -1, int64(0), i < n
		for ; i < n; i++ {
			if d := s[i] - '0'; d <= 9 {
				coef = coef*10 + int64(d)
			} else if s[i] == '.' && dot < 0 {
				dot = i
			} else {
				valid = false
				break
			}
		}
		if valid && (dot < 0 || n-start > 1) {
			var scale int32
			if dot >= 0 {
				scale = int32(n - 1 - dot)
			}
			if neg {
				coef = -coef
			}
			return Decimal{limbs: [4]uint64{uint64(coef)}, scale: scale}, nil
		}
	}
	return parseDecimalSlow(s)
}
func parseDecimalSlow(s string) (Decimal, error) {
	if len(s) > 256 {
		return Decimal{}, ErrDecimalBudget
	}
	mant, expStr, hasExp := s, "", false
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mant, expStr, hasExp = s[:i], s[i+1:], true
	}
	if mant == "" {
		return Decimal{}, errors.New("cktype: invalid decimal syntax")
	}
	neg := mant[0] == '-'
	if neg || mant[0] == '+' {
		mant = mant[1:]
	}
	intPart, fracPart, hasDot := strings.Cut(mant, ".")
	if strings.ContainsRune(fracPart, '.') || len(intPart)+len(fracPart) == 0 {
		return Decimal{}, errors.New("cktype: invalid decimal syntax")
	}
	digits := intPart + fracPart
	for i := range len(digits) {
		if !digit(digits[i]) {
			return Decimal{}, errors.New("cktype: invalid decimal syntax")
		}
	}
	scale := 0
	if hasDot {
		scale = len(fracPart)
	}
	if hasExp {
		exp, err := strconv.Atoi(expStr)
		if err != nil {
			return Decimal{}, errors.New("cktype: invalid decimal syntax")
		}
		scale -= exp
	}
	if scale > MaxDecimalScale {
		return Decimal{}, ErrDecimalBudget
	}
	coef, _ := new(big.Int).SetString(digits, 10)
	if scale < 0 {
		if -scale > MaxDecimalDigits {
			return Decimal{}, ErrDecimalBudget
		}
		coef.Mul(coef, pow10(int32(-scale)))
		scale = 0
	}
	if neg {
		coef.Neg(coef)
	}
	return DecimalFromBigInt(coef, int32(scale))
}

func MustParseDecimal(s string) Decimal { return must(ParseDecimal(s)) }
func (d Decimal) Scale() int32          { return d.scale }
func (d Decimal) IsZero() bool          { return !d.wide && d.limbs[0] == 0 }
func (d Decimal) Equal(r Decimal) bool  { return d.Cmp(r) == 0 }
func (d Decimal) Coefficient() *big.Int {
	if !d.wide {
		return big.NewInt(d.i64())
	}
	return limbsBigInt(d.limbs[:], d.neg)
}
func (d Decimal) Sign() int {
	if !d.wide {
		return cmp.Compare(d.i64(), 0)
	}
	if d.neg {
		return -1
	}
	return 1
}
func (d Decimal) String() string {
	var buf [80]byte
	out, _ := d.AppendText(buf[:0])
	return string(out)
}
func (d Decimal) AppendText(dst []byte) ([]byte, error) {
	var buf [80]byte
	var digits []byte
	if !d.wide {
		digits = strconv.AppendUint(buf[:0], magnitude(d.i64()), 10)
	} else {
		digits = limbsBigInt(d.limbs[:], false).Append(buf[:0], 10)
	}
	if d.Sign() < 0 {
		dst = append(dst, '-')
	}
	if d.scale == 0 {
		return append(dst, digits...), nil
	}
	if cut := len(digits) - int(d.scale); cut > 0 {
		return append(append(append(dst, digits[:cut]...), '.'), digits[cut:]...), nil
	} else {
		dst = append(dst, '0', '.')
		for range -cut {
			dst = append(dst, '0')
		}
		return append(dst, digits...), nil
	}
}
func (d Decimal) scaledCoefficient(scale int32) *big.Int {
	v := d.Coefficient()
	if scale != d.scale && v.Sign() != 0 {
		v.Mul(v, pow10(scale-d.scale))
	}
	return v
}
func (d Decimal) Add(r Decimal) (Decimal, error) {
	if !d.wide && !r.wide && d.scale == r.scale {
		x, y := int64(d.limbs[0]), int64(r.limbs[0])
		if z := x + y; (x^z)&(y^z) >= 0 {
			d.limbs[0] = uint64(z)
			return d, nil
		}
	}
	scale := max(d.scale, r.scale)
	a := d.scaledCoefficient(scale)
	return DecimalFromBigInt(a.Add(a, r.scaledCoefficient(scale)), scale)
}
func (d Decimal) Sub(r Decimal) (Decimal, error) {
	if !d.wide && !r.wide && d.scale == r.scale {
		x, y := int64(d.limbs[0]), int64(r.limbs[0])
		if z := x - y; (x^y)&(x^z) >= 0 {
			d.limbs[0] = uint64(z)
			return d, nil
		}
	}
	scale := max(d.scale, r.scale)
	a := d.scaledCoefficient(scale)
	return DecimalFromBigInt(a.Sub(a, r.scaledCoefficient(scale)), scale)
}
func (d Decimal) Mul(r Decimal) (Decimal, error) {
	a := d.Coefficient()
	return DecimalFromBigInt(a.Mul(a, r.Coefficient()), d.scale+r.scale)
}
func (d Decimal) Quo(r Decimal, scale int32, mode RoundingMode) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil || mode > RoundExact || r.IsZero() {
		return Decimal{}, cmp.Or(err, errors.New("cktype: invalid decimal division"))
	}
	if d.IsZero() {
		return Decimal{scale: scale}, nil
	}
	a, b := d.Coefficient(), r.Coefficient()
	if exp := scale + r.scale - d.scale; exp > 0 {
		a.Mul(a, pow10(exp))
	} else if exp < 0 {
		b.Mul(b, pow10(-exp))
	}
	return roundedDecimal(a, b, scale, mode)
}
func (d Decimal) Quantize(scale int32, mode RoundingMode) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil || mode > RoundExact {
		return Decimal{}, cmp.Or(err, fmt.Errorf("cktype: invalid rounding mode %d", mode))
	}
	if scale == d.scale {
		return d, nil
	}
	if d.IsZero() {
		return Decimal{scale: scale}, nil
	}
	if scale > d.scale {
		return DecimalFromBigInt(d.scaledCoefficient(scale), scale)
	}
	return roundedDecimal(d.Coefficient(), pow10(d.scale-scale), scale, mode)
}
func roundedDecimal(a, b *big.Int, scale int32, mode RoundingMode) (Decimal, error) {
	q, rem := new(big.Int), new(big.Int)
	q.QuoRem(a, b, rem)
	if rem.Sign() != 0 {
		sign, adjust := a.Sign()*b.Sign(), false
		switch mode {
		case RoundExact:
			return Decimal{}, errors.New("cktype: inexact decimal conversion")
		case RoundFloor:
			adjust = sign < 0
		case RoundCeil:
			adjust = sign > 0
		case RoundHalfAwayFromZero, RoundHalfEven:
			c := rem.Lsh(rem, 1).CmpAbs(b)
			adjust = c > 0 || (c == 0 && (mode == RoundHalfAwayFromZero || q.Bit(0) != 0))
		}
		if adjust {
			q.Add(q, big.NewInt(int64(sign)))
		}
	}
	return DecimalFromBigInt(q, scale)
}
func (d Decimal) Cmp(r Decimal) int {
	if !d.wide && !r.wide && d.scale == r.scale {
		return cmp.Compare(d.i64(), r.i64())
	}
	scale := max(d.scale, r.scale)
	return d.scaledCoefficient(scale).Cmp(r.scaledCoefficient(scale))
}
func (d Decimal) MarshalText() ([]byte, error) { return d.AppendText(nil) }
func (d *Decimal) UnmarshalText(data []byte) error {
	if len(data) > 256 {
		return ErrDecimalBudget
	}
	return parseInto(d, string(data), ParseDecimal)
}
func (d Decimal) SQLValue() (any, error) { return d.String(), nil }
func (d *Decimal) Scan(src any) error {
	if !isNilPointer(src) {
		if dsrc, ok := src.(interface {
			Coefficient() *big.Int
			Exponent() int32
		}); ok {
			exp := dsrc.Exponent()
			if exp > MaxDecimalDigits || exp < -MaxDecimalScale {
				return ErrDecimalBudget
			}
			coef := dsrc.Coefficient()
			if exp > 0 {
				coef = new(big.Int).Mul(coef, pow10(exp))
				exp = 0
			}
			out, err := DecimalFromBigInt(coef, -exp)
			return setDecoded(d, out, err)
		}
	}
	if err := scanInteger(d, src, ParseDecimal, d.UnmarshalText); err == nil {
		return nil
	} else if s, ok := src.(fmt.Stringer); ok && !isNilPointer(src) {
		return parseInto(d, s.String(), ParseDecimal)
	} else {
		return err
	}
}
func (d Decimal) MarshalJSON() ([]byte, error) {
	var buf [32]byte
	buf[0] = '"'
	out, _ := d.AppendText(buf[:1])
	return append(out, '"'), nil
}
func (d *Decimal) UnmarshalJSON(data []byte) error {
	if jsontext.Value(data).Kind() == '"' {
		return unmarshalString(data, func(s string) error { return parseInto(d, s, ParseDecimal) })
	}
	if !jsonNumber(data) {
		return errors.New("cktype: invalid decimal JSON")
	}
	return parseInto(d, string(data), ParseDecimal)
}

func (s DecimalSpec) AppendBinary(dst []byte, v Decimal) ([]byte, error) {
	if p := s.Precision; p-1 < 18 && s.Scale <= p && !v.wide && v.scale == int32(s.Scale) {
		n, bound := int64(v.limbs[0]), smallPowers[p]
		if uint64(n+bound-1) < uint64(bound)*2-1 {
			if p > 9 {
				return binary.LittleEndian.AppendUint64(dst, uint64(n)), nil
			}
			return binary.LittleEndian.AppendUint32(dst, uint32(n)), nil
		}
	}
	return s.appendBinary(dst, v)
}
func (s DecimalSpec) appendBinary(dst []byte, v Decimal) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return dst, err
	}
	aligned, err := v.Quantize(int32(s.Scale), RoundExact)
	if err != nil {
		return dst, err
	}
	coef := aligned.Coefficient()
	if coef.CmpAbs(smallPow10Big[s.Precision]) >= 0 {
		return dst, fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", s.Precision, s.Scale)
	}
	switch {
	case s.Precision <= 9:
		return binary.LittleEndian.AppendUint32(dst, uint32(coef.Int64())), nil
	case s.Precision <= 18:
		return binary.LittleEndian.AppendUint64(dst, uint64(coef.Int64())), nil
	case s.Precision <= 38:
		var limbs [2]uint64
		_ = bigToTwosComp(limbs[:], coef, true)
		return binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint64(dst, limbs[0]), limbs[1]), nil
	default:
		var limbs [4]uint64
		_ = bigToTwosComp(limbs[:], coef, true)
		for _, l := range limbs {
			dst = binary.LittleEndian.AppendUint64(dst, l)
		}
		return dst, nil
	}
}
func checkSpec(prec, scale uint8, d Decimal) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	var buf [32]byte
	if _, err := spec.AppendBinary(buf[:0], d); err != nil {
		return Decimal{}, err
	}
	return d, nil
}
func DecimalFromUnscaledInt64(unscaled int64, prec, scale uint8) (Decimal, error) {
	return checkSpec(prec, scale, decI64(unscaled, int32(scale)))
}
func DecimalFromUnscaledInt128(unscaled Int128, prec, scale uint8) (Decimal, error) {
	return DecimalFromUnscaledBigInt(unscaled.BigInt(), prec, scale)
}
func DecimalFromUnscaledBigInt(unscaled *big.Int, prec, scale uint8) (Decimal, error) {
	d, err := DecimalFromBigInt(unscaled, int32(scale))
	if err != nil {
		return Decimal{}, err
	}
	return checkSpec(prec, scale, d)
}
