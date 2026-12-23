package cktype

import (
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/bits"
	"strconv"
)

const (
	MaxDecimalDigits = 4096
	MaxDecimalScale  = 4096
	MaxDecimalInput  = 8192
)

var (
	ErrDecimalSyntax  = errors.New("cktype: invalid decimal syntax")
	ErrDecimalBudget  = errors.New("cktype: decimal budget exceeded")
	ErrDecimalInexact = errors.New("cktype: inexact decimal conversion")
)

// DecimalSpec describes the precision and scale of a ClickHouse Decimal column.
type DecimalSpec struct {
	Precision uint8
	Scale     uint8
}

func NewDecimalSpec(precision, scale uint8) (DecimalSpec, error) {
	s := DecimalSpec{Precision: precision, Scale: scale}
	if err := s.Validate(); err != nil {
		return DecimalSpec{}, err
	}
	return s, nil
}
func (s DecimalSpec) Validate() error {
	if s.Precision == 0 || s.Precision > 76 || s.Scale > s.Precision {
		return fmt.Errorf("cktype: invalid Decimal(%d,%d)", s.Precision, s.Scale)
	}
	return nil
}
func (s DecimalSpec) ByteWidth() (int, error) {
	if err := s.Validate(); err != nil {
		return 0, err
	}
	for i, maxP := range [3]uint8{9, 18, 38} {
		if s.Precision <= maxP {
			return 4 << i, nil
		}
	}
	return 32, nil
}

// RoundingMode controls how discarded fractional digits are handled.
type RoundingMode uint8

const (
	RoundHalfAwayFromZero RoundingMode = iota
	RoundHalfEven
	RoundTowardZero
	RoundFloor
	RoundCeil
	RoundExact
)

var roundingNames = [...]string{"HalfAwayFromZero", "HalfEven", "TowardZero", "Floor", "Ceil", "Exact"}

func (m RoundingMode) String() string {
	if m > RoundExact {
		return fmt.Sprintf("RoundingMode(%d)", uint8(m))
	}
	return roundingNames[m]
}
func (m RoundingMode) Validate() error {
	if m > RoundExact {
		return fmt.Errorf("cktype: invalid rounding mode %s", m)
	}
	return nil
}

type decimalKind uint8

const (
	decInt64 decimalKind = iota
	decInt128
	decBig
)

// Decimal is an immutable signed coefficient multiplied by 10^-scale (32 bytes inline).
type Decimal struct {
	large *big.Int
	limbs [2]uint64 // decInt64 stores int64(limbs[0]); decInt128 stores unsigned [lo, hi].
	scale int32
	kind  decimalKind
	neg   bool // Used by decInt128.
}

func (d Decimal) i64() int64 { return int64(d.limbs[0]) }
func decI64(coef int64, scale int32) Decimal {
	return Decimal{limbs: [2]uint64{uint64(coef)}, scale: scale}
}

var smallPowers = [...]int64{
	1, 10, 100, 1000, 10000, 100000, 1000000, 10000000, 100000000,
	1000000000, 10000000000, 100000000000, 1000000000000, 10000000000000,
	100000000000000, 1000000000000000, 10000000000000000, 100000000000000000, 1000000000000000000,
}

var (
	smallPow10Big     [77]*big.Int
	decimalWirePowers [77]UInt256
	decimalLimit      *big.Int
)

func init() {
	smallPow10Big[0], decimalWirePowers[0][0] = big.NewInt(1), 1
	ten := big.NewInt(10)
	for i := 1; i < len(smallPow10Big); i++ {
		smallPow10Big[i] = new(big.Int).Mul(smallPow10Big[i-1], ten)
		decimalWirePowers[i] = decimalWirePowers[i-1]
		mulLimbs(decimalWirePowers[i][:], 10, 0)
	}
	decimalLimit = pow10(MaxDecimalDigits)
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
		return Decimal{}, fmt.Errorf("%w: nil coefficient", ErrDecimalSyntax)
	}
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if coef.BitLen() > decimalLimit.BitLen() || coef.CmpAbs(decimalLimit) >= 0 {
		return Decimal{}, ErrDecimalBudget
	}
	return decimalOwned(new(big.Int).Set(coef), scale)
}
func decimalOwned(coef *big.Int, scale int32) (Decimal, error) {
	if coef.IsInt64() {
		return decI64(coef.Int64(), scale), nil
	}
	if coef.BitLen() <= 128 {
		var limbs [2]uint64
		readMagnitude(limbs[:], coef)
		return decimalMagnitude(limbs[1], limbs[0], coef.Sign() < 0, scale), nil
	}
	if coef.CmpAbs(decimalLimit) >= 0 {
		return Decimal{}, ErrDecimalBudget
	}
	return Decimal{large: coef, scale: scale, kind: decBig}, nil
}
func decimalMagnitude(hi, lo uint64, neg bool, scale int32) Decimal {
	if hi == 0 && (neg && lo <= 1<<63 || !neg && lo < 1<<63) {
		if neg {
			return decI64(-int64(lo), scale)
		}
		return decI64(int64(lo), scale)
	}
	return Decimal{limbs: [2]uint64{lo, hi}, scale: scale, kind: decInt128, neg: neg}
}

func ParseDecimal(s string) (Decimal, error) {
	if n := len(s); n > 0 && n <= 18 {
		i, neg := 0, s[0] == '-'
		if neg || s[0] == '+' {
			i = 1
		}
		start, dot := i, -1
		var coef int64
		valid := i < n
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
			return Decimal{limbs: [2]uint64{uint64(coef)}, scale: scale}, nil
		}
	}
	return parseDecimalSlow(s)
}

func parseDecimalSlow(s string) (Decimal, error) {
	if len(s) > MaxDecimalInput {
		return Decimal{}, ErrDecimalBudget
	}
	if s == "" {
		return Decimal{}, ErrDecimalSyntax
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]
	}
	var limbs [2]uint64
	var overflow bool
	dot, digits, end := -1, 0, 0
	for ; end < len(s); end++ {
		if c := s[end]; digit(c) {
			digits++
			if !overflow {
				overflow = mulLimbs(limbs[:], 10, uint64(c-'0')) != 0
			}
		} else if c == '.' && dot == -1 {
			dot = end
		} else {
			break
		}
	}
	if digits == 0 {
		return Decimal{}, ErrDecimalSyntax
	}
	scale := 0
	if dot >= 0 {
		scale = end - dot - 1
		if dot == 1 && s[0] == '0' {
			digits--
		}
	}
	if end < len(s) {
		if s[end] != 'e' && s[end] != 'E' {
			return Decimal{}, ErrDecimalSyntax
		}
		exp, err := decimalExponent(s[end+1:])
		if err != nil {
			return Decimal{}, err
		}
		scale -= exp
	}
	zeros := max(0, -scale)
	if scale > MaxDecimalScale || digits+zeros > MaxDecimalDigits {
		return Decimal{}, ErrDecimalBudget
	}
	scale = max(0, scale)
	if !overflow && (zeros == 0 || growDecimal(limbs[:], int32(zeros))) {
		return decimalMagnitude(limbs[1], limbs[0], neg, int32(scale)), nil
	}
	mantissa := s[:end]
	if dot >= 0 {
		mantissa = mantissa[:dot] + mantissa[dot+1:]
	}
	coef, _ := new(big.Int).SetString(mantissa, 10)
	if zeros != 0 {
		coef.Mul(coef, pow10(int32(zeros)))
	}
	if neg {
		coef.Neg(coef)
	}
	return decimalOwned(coef, int32(scale))
}

func decimalExponent(s string) (int, error) {
	if s == "" {
		return 0, ErrDecimalSyntax
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return 0, ErrDecimalSyntax
	}
	var n int
	for i := range len(s) {
		if !digit(s[i]) {
			return 0, ErrDecimalSyntax
		}
		if n <= MaxDecimalInput {
			n = 10*n + int(s[i]-'0')
		}
	}
	if neg {
		return -n, nil
	}
	return n, nil
}

func MustParseDecimal(s string) Decimal { return must(ParseDecimal(s)) }
func (d Decimal) Scale() int32          { return d.scale }
func (d Decimal) IsZero() bool          { return d.kind == decInt64 && d.limbs[0] == 0 }
func (d Decimal) Equal(r Decimal) bool  { return d.Cmp(r) == 0 }
func (d Decimal) Coefficient() *big.Int {
	switch d.kind {
	case decInt64:
		return big.NewInt(d.i64())
	case decInt128:
		return limbsBigInt(d.limbs[:], d.neg)
	default:
		return new(big.Int).Set(d.large)
	}
}
func (d Decimal) Sign() int {
	switch d.kind {
	case decInt64:
		return cmp.Compare(d.i64(), 0)
	case decInt128:
		if d.neg {
			return -1
		}
		return 1
	default:
		return d.large.Sign()
	}
}
func (d Decimal) Normalize() Decimal {
	if d.IsZero() {
		return Decimal{}
	}
	if d.kind == decInt64 {
		v := d.i64()
		for d.scale > 0 && v%10 == 0 {
			v, d.scale = v/10, d.scale-1
		}
		return decI64(v, d.scale)
	}
	coef, q, rem := d.Coefficient(), new(big.Int), new(big.Int)
	for d.scale > 0 {
		q.QuoRem(coef, smallPow10Big[1], rem)
		if rem.Sign() != 0 {
			break
		}
		coef, q, d.scale = q, coef, d.scale-1
	}
	return must(decimalOwned(coef, d.scale))
}
func (d Decimal) String() string {
	var buf [80]byte
	out, _ := d.AppendText(buf[:0])
	return string(out)
}
func (d Decimal) AppendText(dst []byte) ([]byte, error) {
	var buf [40]byte
	var digits []byte
	switch d.kind {
	case decInt64:
		digits = strconv.AppendUint(buf[:0], magnitude(d.i64()), 10)
	case decInt128:
		digits = wideText(buf[:0], d.limbs[:], false)
	default:
		digits = d.large.Append(nil, 10)
		if digits[0] == '-' {
			digits = digits[1:]
		}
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
func magnitude(v int64) uint64 {
	if v < 0 {
		return -uint64(v)
	}
	return uint64(v)
}
func (d Decimal) fixedMagnitude() ([2]uint64, bool) {
	if d.kind == decInt128 {
		return d.limbs, d.neg
	}
	return [2]uint64{magnitude(d.i64())}, d.i64() < 0
}
func growDecimal(limbs []uint64, delta int32) bool {
	if wideSign(limbs, false) == 0 {
		return true
	}
	for delta > 0 {
		step := min(delta, 18)
		if mulLimbs(limbs, uint64(smallPowers[step]), 0) != 0 {
			return false
		}
		delta -= step
	}
	return true
}
func scaledInt64(d Decimal, scale int32) (int64, bool) {
	if d.kind != decInt64 {
		return 0, false
	}
	v := d.i64()
	if d.scale == scale || v == 0 {
		return v, true
	}
	delta := scale - d.scale
	if delta >= int32(len(smallPowers)) {
		return 0, false
	}
	hi, lo := bits.Mul64(magnitude(v), uint64(smallPowers[delta]))
	if hi != 0 || lo > 1<<63 || (lo == 1<<63 && v > 0) {
		return 0, false
	}
	if v < 0 {
		return -int64(lo), true
	}
	return int64(lo), true
}
func (d Decimal) scaledCoefficient(scale int32) *big.Int {
	v := d.Coefficient()
	if scale != d.scale && v.Sign() != 0 {
		v.Mul(v, pow10(scale-d.scale))
	}
	return v
}

func (d Decimal) Add(r Decimal) (Decimal, error) {
	if d.kind|r.kind == 0 && d.scale == r.scale {
		x, y := int64(d.limbs[0]), int64(r.limbs[0])
		if z := x + y; (x^z)&(y^z) >= 0 {
			d.limbs[0] = uint64(z)
			return d, nil
		}
	}
	return d.addSub(r, false)
}
func (d Decimal) Sub(r Decimal) (Decimal, error) {
	if d.kind|r.kind == 0 && d.scale == r.scale {
		x, y := int64(d.limbs[0]), int64(r.limbs[0])
		if z := x - y; (x^y)&(x^z) >= 0 {
			d.limbs[0] = uint64(z)
			return d, nil
		}
	}
	return d.addSub(r, true)
}
func (d Decimal) addSub(r Decimal, sub bool) (Decimal, error) {
	scale := max(d.scale, r.scale)
	if x, xOK := scaledInt64(d, scale); xOK {
		if y, yOK := scaledInt64(r, scale); yOK {
			if sub {
				if z := x - y; (x^y)&(x^z) >= 0 {
					return decI64(z, scale), nil
				}
			} else if z := x + y; (x^z)&(y^z) >= 0 {
				return decI64(z, scale), nil
			}
		}
	}
	if d.kind != decBig && r.kind != decBig {
		a, an := d.fixedMagnitude()
		b, bn := r.fixedMagnitude()
		if growDecimal(a[:], scale-d.scale) && growDecimal(b[:], scale-r.scale) {
			if result, ok := addMagnitudes(a, b, an, bn != sub, scale); ok {
				return result, nil
			}
		}
	}
	a, b := d.scaledCoefficient(scale), r.scaledCoefficient(scale)
	if sub {
		return decimalOwned(a.Sub(a, b), scale)
	}
	return decimalOwned(a.Add(a, b), scale)
}
func addMagnitudes(a, b [2]uint64, an, bn bool, scale int32) (Decimal, bool) {
	if an == bn {
		lo, carry := bits.Add64(a[0], b[0], 0)
		hi, carry := bits.Add64(a[1], b[1], carry)
		return decimalMagnitude(hi, lo, an, scale), carry == 0
	}
	if wideCompare(a[:], b[:], false) < 0 {
		a, b, an = b, a, bn
	}
	lo, borrow := bits.Sub64(a[0], b[0], 0)
	hi, _ := bits.Sub64(a[1], b[1], borrow)
	return decimalMagnitude(hi, lo, an, scale), true
}
func (d Decimal) Mul(r Decimal) (Decimal, error) {
	scale := d.scale + r.scale
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if d.kind != decBig && r.kind != decBig {
		a, an := d.fixedMagnitude()
		b, bn := r.fixedMagnitude()
		hi, lo := bits.Mul64(a[0], b[0])
		crossA, carryA := bits.Mul64(a[1], b[0])
		crossB, carryB := bits.Mul64(a[0], b[1])
		hi, ovA := bits.Add64(hi, carryA, 0)
		hi, ovB := bits.Add64(hi, carryB, 0)
		if crossA|crossB|ovA|ovB == 0 && (a[1] == 0 || b[1] == 0) {
			return decimalMagnitude(hi, lo, an != bn, scale), nil
		}
	}
	a := d.Coefficient()
	return decimalOwned(a.Mul(a, r.Coefficient()), scale)
}
func checkScaleMode(scale int32, mode RoundingMode) error {
	if err := checkDecimalScale(scale); err != nil {
		return err
	}
	return mode.Validate()
}
func (d Decimal) Quo(r Decimal, scale int32, mode RoundingMode) (Decimal, error) {
	if err := checkScaleMode(scale, mode); err != nil {
		return Decimal{}, err
	}
	if r.IsZero() {
		return Decimal{}, errors.New("cktype: decimal division by zero")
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
	if err := checkScaleMode(scale, mode); err != nil {
		return Decimal{}, err
	}
	if scale == d.scale {
		return d, nil
	}
	if d.IsZero() {
		return Decimal{scale: scale}, nil
	}
	if scale > d.scale {
		if n, ok := scaledInt64(d, scale); ok {
			return decI64(n, scale), nil
		}
		return decimalOwned(d.scaledCoefficient(scale), scale)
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
			return Decimal{}, ErrDecimalInexact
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
	return decimalOwned(q, scale)
}
func (d Decimal) Cmp(r Decimal) int {
	scale := max(d.scale, r.scale)
	if x, xOK := scaledInt64(d, scale); xOK {
		if y, yOK := scaledInt64(r, scale); yOK {
			return cmp.Compare(x, y)
		}
	}
	return d.scaledCoefficient(scale).Cmp(r.scaledCoefficient(scale))
}
func (d Decimal) Neg() Decimal {
	switch d.kind {
	case decInt64:
		v := d.i64()
		return decimalMagnitude(0, magnitude(v), v > 0, d.scale)
	case decInt128:
		return decimalMagnitude(d.limbs[1], d.limbs[0], !d.neg, d.scale)
	default:
		v := d.Coefficient()
		return Decimal{large: v.Neg(v), scale: d.scale, kind: decBig}
	}
}
func (d Decimal) Abs() Decimal {
	if d.Sign() < 0 {
		return d.Neg()
	}
	return d
}
func (d Decimal) MarshalText() ([]byte, error) { return d.AppendText(nil) }
func (d *Decimal) UnmarshalText(data []byte) error {
	if len(data) > MaxDecimalInput {
		return ErrDecimalBudget
	}
	return d.parse(string(data))
}
func (d *Decimal) parse(s string) error  { return parseInto(d, s, ParseDecimal) }
func (d Decimal) SQLValue() (any, error) { return d.String(), nil }
func (d *Decimal) Scan(src any) error    { return scanInteger(d, src, ParseDecimal, d.UnmarshalText) }
func (d Decimal) MarshalJSON() ([]byte, error) {
	var buf [32]byte
	buf[0] = '"'
	out, _ := d.AppendText(buf[:1])
	return append(out, '"'), nil
}
func (d *Decimal) UnmarshalJSON(data []byte) error {
	if len(data) > 6*MaxDecimalInput+2 {
		return ErrDecimalBudget
	}
	if jsontext.Value(data).Kind() == '"' {
		return unmarshalString(data, d.parse)
	}
	if len(data) > MaxDecimalInput {
		return ErrDecimalBudget
	}
	if !jsonNumber(data) {
		return ErrDecimalSyntax
	}
	return d.parse(string(data))
}

func (s DecimalSpec) overflow() error {
	return fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", s.Precision, s.Scale)
}
func inDecimalRange(n int64, p uint8) bool {
	bound := smallPowers[p]
	return uint64(n+bound-1) < uint64(bound)*2-1
}
func (s DecimalSpec) AppendBinary(dst []byte, v Decimal) ([]byte, error) {
	p := s.Precision
	if p-1 < 18 && s.Scale <= p && v.kind == 0 && v.scale == int32(s.Scale) {
		n := int64(v.limbs[0])
		if inDecimalRange(n, p) {
			if p > 9 {
				return binary.LittleEndian.AppendUint64(dst, uint64(n)), nil
			}
			return binary.LittleEndian.AppendUint32(dst, uint32(n)), nil
		}
	}
	return s.appendBinary(dst, v)
}
func (s DecimalSpec) FromInt64(coef int64) Decimal { return decI64(coef, int32(s.Scale)) }
func (s DecimalSpec) FromInt128(v Int128) Decimal  { return decimalFromInt128(v, int32(s.Scale)) }
func (s DecimalSpec) Int64(v Decimal) (int64, error) {
	p := s.Precision
	if p-1 < 18 && s.Scale <= p && v.kind == decInt64 {
		coef := v.i64()
		switch {
		case v.scale < int32(s.Scale):
			c, ok := scaledInt64(v, int32(s.Scale))
			if !ok {
				return 0, s.overflow()
			}
			coef = c
		case v.scale > int32(s.Scale) && coef != 0:
			delta := v.scale - int32(s.Scale)
			if delta >= int32(len(smallPowers)) || coef%smallPowers[delta] != 0 {
				return 0, ErrDecimalInexact
			}
			coef /= smallPowers[delta]
		}
		if !inDecimalRange(coef, p) {
			return 0, s.overflow()
		}
		return coef, nil
	}
	var buf [32]byte
	b, err := s.appendBinary(buf[:0], v)
	if err != nil {
		return 0, err
	}
	if len(b) == 4 {
		return int64(int32(binary.LittleEndian.Uint32(b))), nil
	}
	return int64(binary.LittleEndian.Uint64(b)), nil
}

func validateDecimalSpec(spec DecimalSpec, d Decimal) (Decimal, error) {
	var buf [32]byte
	if _, err := spec.AppendBinary(buf[:0], d); err != nil {
		return Decimal{}, err
	}
	return d, nil
}
func validateUnscaled(d Decimal, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	return validateDecimalSpec(spec, d)
}
func DecimalFromUnscaledInt64(unscaled int64, prec, scale uint8) (Decimal, error) {
	return validateUnscaled(decI64(unscaled, int32(scale)), prec, scale)
}
func DecimalFromUnscaledInt128(unscaled Int128, prec, scale uint8) (Decimal, error) {
	return validateUnscaled(decimalFromInt128(unscaled, int32(scale)), prec, scale)
}
func DecimalFromUnscaledBigInt(unscaled *big.Int, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	d, err := DecimalFromBigInt(unscaled, int32(scale))
	if err != nil {
		return Decimal{}, err
	}
	return validateDecimalSpec(spec, d)
}
func ParseDecimalStrict(text string, prec, scale uint8) (Decimal, error) {
	spec, err := NewDecimalSpec(prec, scale)
	if err != nil {
		return Decimal{}, err
	}
	d, err := ParseDecimal(text)
	if err != nil {
		return Decimal{}, err
	}
	if d.scale > int32(scale) {
		return Decimal{}, fmt.Errorf("%w: %q has %d fractional digits, exceeds Decimal(%d,%d)", ErrDecimalInexact, text, d.scale, prec, scale)
	}
	rescaled, err := d.Quantize(int32(scale), RoundExact)
	if err != nil {
		return Decimal{}, err
	}
	return validateDecimalSpec(spec, rescaled)
}
func MustDecimalStrict(text string, prec, scale uint8) Decimal {
	return must(ParseDecimalStrict(text, prec, scale))
}
func decimalFromInt128(v Int128, scale int32) Decimal {
	neg, mag := v.Sign() < 0, [2]uint64(v)
	if neg {
		negateLimbs(mag[:])
	}
	return decimalMagnitude(mag[1], mag[0], neg, scale)
}
func (s DecimalSpec) appendBinary(dst []byte, v Decimal) ([]byte, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return dst, err
	}
	var limbs UInt256
	var neg bool
	if v.kind == decBig {
		if v, err = v.Quantize(int32(s.Scale), RoundExact); err != nil {
			return dst, err
		}
	}
	if v.kind == decBig {
		if v.large.BitLen() > 256 {
			return dst, s.overflow()
		}
		readMagnitude(limbs[:], v.large)
		neg = v.large.Sign() < 0
	} else {
		mag, negative := v.fixedMagnitude()
		limbs[0], limbs[1], neg = mag[0], mag[1], negative
		delta := int32(s.Scale) - v.scale
		if !growDecimal(limbs[:], delta) {
			return dst, s.overflow()
		}
		for delta < 0 && !limbs.IsZero() {
			step := min(-delta, 18)
			if divLimbs(limbs[:2], uint64(smallPowers[step])) != 0 {
				return dst, ErrDecimalInexact
			}
			delta += step
		}
	}
	if limbs.Cmp(decimalWirePowers[s.Precision]) >= 0 {
		return dst, s.overflow()
	}
	if neg {
		negateLimbs(limbs[:])
	}
	if width == 4 {
		return binary.LittleEndian.AppendUint32(dst, uint32(limbs[0])), nil
	}
	return appendLimbs(dst, limbs[:width/8]), nil
}
func (s DecimalSpec) ReadBinary(src []byte) (Decimal, int, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return Decimal{}, 0, err
	}
	if len(src) < width {
		return Decimal{}, 0, io.ErrUnexpectedEOF
	}
	if width == 4 {
		return decI64(int64(int32(binary.LittleEndian.Uint32(src))), int32(s.Scale)), 4, nil
	}
	if width == 8 {
		return decI64(int64(binary.LittleEndian.Uint64(src)), int32(s.Scale)), 8, nil
	}
	var limbs UInt256
	readLimbs(limbs[:width/8], src)
	neg := src[width-1]&0x80 != 0
	if neg {
		negateLimbs(limbs[:width/8])
	}
	if limbs[2]|limbs[3] == 0 {
		return decimalMagnitude(limbs[1], limbs[0], neg, int32(s.Scale)), width, nil
	}
	return Decimal{large: limbsBigInt(limbs[:], neg), scale: int32(s.Scale), kind: decBig}, width, nil
}
