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

// Decimal limits bound parsing, scale alignment, and arithmetic independently of
// the ClickHouse column's (usually smaller) precision and scale.
const (
	// MaxDecimalDigits bounds the coefficient and its expanded decimal spelling.
	MaxDecimalDigits = 4096
	// MaxDecimalScale is the maximum number of fractional places.
	MaxDecimalScale = 4096
	// MaxDecimalInput bounds the number of input bytes before parsing.
	MaxDecimalInput = 8192
)

var (
	// ErrDecimalSyntax reports an invalid decimal literal.
	ErrDecimalSyntax = errors.New("cktype: invalid decimal syntax")
	// ErrDecimalBudget reports a decimal that exceeds the input, digit, or scale limits.
	ErrDecimalBudget = errors.New("cktype: decimal budget exceeded")
	// ErrDecimalInexact reports a conversion that would discard nonzero digits.
	ErrDecimalInexact = errors.New("cktype: inexact decimal conversion")
)

// DecimalSpec describes the precision and scale of a ClickHouse Decimal column.
type DecimalSpec struct {
	Precision uint8
	Scale     uint8
}

// NewDecimalSpec validates a ClickHouse decimal declaration.
func NewDecimalSpec(precision, scale uint8) (DecimalSpec, error) {
	s := DecimalSpec{Precision: precision, Scale: scale}
	if err := s.Validate(); err != nil {
		return DecimalSpec{}, err
	}
	return s, nil
}

// Validate checks the supported ClickHouse precision and scale ranges.
func (s DecimalSpec) Validate() error {
	if s.Precision == 0 || s.Precision > 76 || s.Scale > s.Precision {
		return fmt.Errorf("cktype: invalid Decimal(%d,%d)", s.Precision, s.Scale)
	}
	return nil
}

// ByteWidth returns the fixed width of a coefficient in a ClickHouse column.
func (s DecimalSpec) ByteWidth() (int, error) {
	if err := s.Validate(); err != nil {
		return 0, err
	}
	switch {
	case s.Precision <= 9:
		return 4, nil
	case s.Precision <= 18:
		return 8, nil
	case s.Precision <= 38:
		return 16, nil
	default:
		return 32, nil
	}
}

// RoundingMode controls how discarded fractional digits are handled.
type RoundingMode uint8

const (
	RoundHalfAwayFromZero RoundingMode = iota // Nearest, with ties away from zero.
	RoundHalfEven                             // Nearest, with ties to an even coefficient.
	RoundTowardZero                           // Truncate toward zero.
	RoundFloor                                // Round toward negative infinity.
	RoundCeil                                 // Round toward positive infinity.
	RoundExact                                // Require an exact result.
)

var roundingNames = [...]string{"HalfAwayFromZero", "HalfEven", "TowardZero", "Floor", "Ceil", "Exact"}

// String returns the name of the rounding mode.
func (m RoundingMode) String() string {
	if m > RoundExact {
		return fmt.Sprintf("RoundingMode(%d)", uint8(m))
	}
	return roundingNames[m]
}

// Validate reports whether m is a supported rounding mode.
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

// Decimal is an immutable signed coefficient multiplied by 10 to the power of
// its negated scale. Its zero value represents zero at scale zero.
type Decimal struct {
	large *big.Int
	limbs [2]uint64 // Magnitude, least significant limb first.
	i64   int64
	scale int32
	kind  decimalKind
	neg   bool // Used by decInt128.
}

var smallPowers = [...]int64{
	1, 10, 100, 1000, 10000, 100000, 1000000, 10000000, 100000000,
	1000000000, 10000000000, 100000000000, 1000000000000,
	10000000000000, 100000000000000, 1000000000000000,
	10000000000000000, 100000000000000000, 1000000000000000000,
}

func pow10(n int32) *big.Int {
	if n < int32(len(smallPowers)) {
		return big.NewInt(smallPowers[n])
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

var decimalLimit = pow10(MaxDecimalDigits)

func checkDecimalScale(s int32) error {
	if s < 0 || s > MaxDecimalScale {
		return fmt.Errorf("%w: scale %d outside [0,%d]", ErrDecimalBudget, s, MaxDecimalScale)
	}
	return nil
}

// NewDecimal constructs an exact decimal from a signed coefficient.
func NewDecimal(coef int64, scale int32) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	return Decimal{i64: coef, scale: scale}, nil
}

// DecimalFromBigInt copies coef and constructs an exact decimal.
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

// decimalOwned takes ownership of an internal coefficient.
func decimalOwned(coef *big.Int, scale int32) (Decimal, error) {
	if coef.IsInt64() {
		return Decimal{i64: coef.Int64(), scale: scale}, nil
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
	if hi == 0 {
		if neg && lo <= 1<<63 {
			return Decimal{i64: -int64(lo), scale: scale}
		}
		if lo < 1<<63 {
			return Decimal{i64: int64(lo), scale: scale}
		}
	}
	return Decimal{limbs: [2]uint64{lo, hi}, scale: scale, kind: decInt128, neg: neg}
}

// ParseDecimal accepts ASCII decimal text with an optional sign, decimal point,
// and base-ten exponent. It preserves the resulting nonnegative scale.
func ParseDecimal(s string) (Decimal, error) {
	if len(s) > MaxDecimalInput {
		return Decimal{}, ErrDecimalBudget
	}
	if len(s) <= 18 {
		if d, ok := parseShortDecimal(s); ok {
			return d, nil
		}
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
		c := s[end]
		if digit(c) {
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
		// The conventional zero before the decimal point is budget-free.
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
		n = -n
	}
	return n, nil
}

// A sign or decimal point leaves at most 18 digits, which fit in int64.
func parseShortDecimal(s string) (Decimal, bool) {
	if s == "" {
		return Decimal{}, false
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]

	}
	var coef int64
	dot := -1
	for i := range len(s) {
		if c := s[i]; digit(c) {
			coef = coef*10 + int64(c-'0')
		} else if c == '.' && dot == -1 {
			dot = i
		} else {
			return Decimal{}, false
		}
	}
	if s == "" || s == "." {
		return Decimal{}, false
	}
	if neg {
		coef = -coef
	}
	var scale int32
	if dot >= 0 {
		scale = int32(len(s) - dot - 1)
	}
	return Decimal{i64: coef, scale: scale}, true
}

// MustParseDecimal parses s and panics if it is invalid.
func MustParseDecimal(s string) Decimal { return must(ParseDecimal(s)) }

// Scale returns the number of fractional digits stored by d.
func (d Decimal) Scale() int32 { return d.scale }

// Coefficient returns a new, caller-owned signed coefficient.
func (d Decimal) Coefficient() *big.Int {
	switch d.kind {
	case decInt64:
		return big.NewInt(d.i64)
	case decInt128:
		return limbsBigInt(d.limbs[:], d.neg)
	default:
		return new(big.Int).Set(d.large)
	}
}

// Sign returns -1, 0, or +1 according to the value of d.
func (d Decimal) Sign() int {
	switch d.kind {
	case decInt64:
		return cmp.Compare(d.i64, 0)
	case decInt128:
		if d.neg {
			return -1
		}
		return 1
	default:
		return d.large.Sign()
	}
}

// IsZero reports whether d is numerically zero at any scale.
func (d Decimal) IsZero() bool { return d.kind == decInt64 && d.i64 == 0 }

// Normalize removes trailing fractional zeros.
func (d Decimal) Normalize() Decimal {
	if d.IsZero() {
		return Decimal{}
	}
	if d.kind == decInt64 {
		for d.scale > 0 && d.i64%10 == 0 {
			d.i64 /= 10
			d.scale--
		}
		return d
	}
	coef := d.Coefficient()
	q, rem := new(big.Int), new(big.Int)
	ten := big.NewInt(10)
	for d.scale > 0 {
		q.QuoRem(coef, ten, rem)
		if rem.Sign() != 0 {
			break
		}
		coef, q = q, coef
		d.scale--
	}
	return must(decimalOwned(coef, d.scale))
}

// String returns plain decimal text with exactly Scale fractional digits.
func (d Decimal) String() string {
	var buf [80]byte
	out, _ := d.AppendText(buf[:0])
	return string(out)
}

// AppendText appends the exact decimal text, preserving scale.
func (d Decimal) AppendText(dst []byte) ([]byte, error) {
	var buf [40]byte
	var digits []byte
	switch d.kind {
	case decInt64:
		digits = strconv.AppendUint(buf[:0], magnitude(d.i64), 10)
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
	cut := len(digits) - int(d.scale)
	if cut > 0 {
		dst = append(dst, digits[:cut]...)
		dst = append(dst, '.')
		return append(dst, digits[cut:]...), nil
	}
	dst = append(dst, '0', '.')
	for range -cut {
		dst = append(dst, '0')
	}
	return append(dst, digits...), nil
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
	return [2]uint64{magnitude(d.i64)}, d.i64 < 0
}

// growDecimal aligns a nonnegative magnitude to a higher scale.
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
	if d.scale == scale || d.i64 == 0 {
		return d.i64, true
	}
	delta := scale - d.scale
	if delta >= int32(len(smallPowers)) {
		return 0, false
	}
	hi, lo := bits.Mul64(magnitude(d.i64), uint64(smallPowers[delta]))
	if hi != 0 || lo > 1<<63 || (lo == 1<<63 && d.i64 > 0) {
		return 0, false
	}
	if d.i64 < 0 {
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

// Add returns the exact sum at the greater operand scale.
func (d Decimal) Add(r Decimal) (Decimal, error) { return d.addSub(r, false) }

// Sub returns the exact difference at the greater operand scale.
func (d Decimal) Sub(r Decimal) (Decimal, error) { return d.addSub(r, true) }

func (d Decimal) addSub(r Decimal, sub bool) (Decimal, error) {
	scale := max(d.scale, r.scale)
	x, xOK := scaledInt64(d, scale)
	y, yOK := scaledInt64(r, scale)
	if xOK && yOK {
		if sub {
			z := x - y
			if (x^y)&(x^z) >= 0 {
				return Decimal{i64: z, scale: scale}, nil
			}
		} else {
			z := x + y
			if (x^z)&(y^z) >= 0 {
				return Decimal{i64: z, scale: scale}, nil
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
		if carry != 0 {
			return Decimal{}, false
		}
		return decimalMagnitude(hi, lo, an, scale), true
	}
	if wideCompare(a[:], b[:], false) < 0 {
		a, b, an = b, a, bn
	}
	lo, borrow := bits.Sub64(a[0], b[0], 0)
	hi, _ := bits.Sub64(a[1], b[1], borrow)
	return decimalMagnitude(hi, lo, an, scale), true
}

// Mul returns the exact product with the sum of the operand scales.
func (d Decimal) Mul(r Decimal) (Decimal, error) {
	scale := d.scale + r.scale // Each operand scale is at most MaxDecimalScale.
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if d.kind != decBig && r.kind != decBig {
		a, an := d.fixedMagnitude()
		b, bn := r.fixedMagnitude()
		hi, lo := bits.Mul64(a[0], b[0])
		crossA, carryA := bits.Mul64(a[1], b[0])
		crossB, carryB := bits.Mul64(a[0], b[1])
		hi, overflowA := bits.Add64(hi, carryA, 0)
		hi, overflowB := bits.Add64(hi, carryB, 0)
		if crossA|crossB|overflowA|overflowB == 0 && (a[1] == 0 || b[1] == 0) {
			return decimalMagnitude(hi, lo, an != bn, scale), nil
		}
	}
	a := d.Coefficient()
	return decimalOwned(a.Mul(a, r.Coefficient()), scale)
}

// Quo divides d by r and rounds to the specified scale.
func (d Decimal) Quo(r Decimal, scale int32, mode RoundingMode) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if err := mode.Validate(); err != nil {
		return Decimal{}, err
	}
	if r.IsZero() {
		return Decimal{}, errors.New("cktype: decimal division by zero")
	}
	if d.IsZero() {
		return Decimal{scale: scale}, nil
	}
	a, b := d.Coefficient(), r.Coefficient()
	switch exp := scale + r.scale - d.scale; {
	case exp > 0:
		a.Mul(a, pow10(exp))
	case exp < 0:
		b.Mul(b, pow10(-exp))
	}
	return roundedDecimal(a, b, scale, mode)
}

// Quantize changes the scale, applying mode if fractional digits are discarded.
func (d Decimal) Quantize(scale int32, mode RoundingMode) (Decimal, error) {
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if err := mode.Validate(); err != nil {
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
			return Decimal{i64: n, scale: scale}, nil
		}
		return decimalOwned(d.scaledCoefficient(scale), scale)
	}
	return roundedDecimal(d.Coefficient(), pow10(d.scale-scale), scale, mode)
}

func roundedDecimal(a, b *big.Int, scale int32, mode RoundingMode) (Decimal, error) {
	q, rem := new(big.Int), new(big.Int)
	q.QuoRem(a, b, rem)
	if rem.Sign() != 0 {
		sign := a.Sign() * b.Sign()
		var adjust bool
		switch mode {
		case RoundExact:
			return Decimal{}, ErrDecimalInexact
		case RoundFloor:
			adjust = sign < 0
		case RoundCeil:
			adjust = sign > 0
		case RoundHalfAwayFromZero, RoundHalfEven:
			cmp := rem.Lsh(rem, 1).CmpAbs(b)
			adjust = cmp > 0 || (cmp == 0 && (mode == RoundHalfAwayFromZero || q.Bit(0) != 0))
		}
		if adjust {
			q.Add(q, big.NewInt(int64(sign)))
		}
	}
	return decimalOwned(q, scale)
}

// Cmp compares numeric values, ignoring differences in scale.
func (d Decimal) Cmp(r Decimal) int {
	scale := max(d.scale, r.scale)
	x, xOK := scaledInt64(d, scale)
	y, yOK := scaledInt64(r, scale)
	if xOK && yOK {
		return cmp.Compare(x, y)
	}
	return d.scaledCoefficient(scale).Cmp(r.scaledCoefficient(scale))
}

// Equal reports numeric equality, independent of scale.
func (d Decimal) Equal(r Decimal) bool { return d.Cmp(r) == 0 }

// Neg returns the additive inverse at the same scale.
func (d Decimal) Neg() Decimal {
	switch d.kind {
	case decInt64:
		return decimalMagnitude(0, magnitude(d.i64), d.i64 > 0, d.scale)
	case decInt128:
		return decimalMagnitude(d.limbs[1], d.limbs[0], !d.neg, d.scale)
	default:
		v := d.Coefficient()
		return Decimal{large: v.Neg(v), scale: d.scale, kind: decBig}
	}
}

// Abs returns the absolute value at the same scale.
func (d Decimal) Abs() Decimal {
	if d.Sign() < 0 {
		return d.Neg()
	}
	return d
}

// MarshalText returns exact decimal text.
func (d Decimal) MarshalText() ([]byte, error) { return d.AppendText(nil) }

// UnmarshalText parses exact decimal text.
func (d *Decimal) UnmarshalText(data []byte) error {
	if len(data) > MaxDecimalInput {
		return ErrDecimalBudget
	}
	return d.parse(string(data))
}

func (d *Decimal) parse(s string) error {
	return parseInto(d, s, ParseDecimal)
}

// MarshalJSON encodes decimal text as a JSON string.
func (d Decimal) MarshalJSON() ([]byte, error) {
	out, _ := d.AppendText([]byte{'"'})
	return append(out, '"'), nil
}

// UnmarshalJSON accepts a decimal string or a bare JSON number.
func (d *Decimal) UnmarshalJSON(data []byte) error {
	// A JSON escape may represent a single decimal character in six bytes.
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

// SQLValue supplies the exact text for SQL adapters.
func (d Decimal) SQLValue() (any, error) { return d.String(), nil }

// Scan accepts exact integer, decimal, and textual values.
func (d *Decimal) Scan(src any) error {
	return scanInteger(d, src, ParseDecimal, d.UnmarshalText)
}

var decimalWirePowers = func() [77]UInt256 {
	var powers [77]UInt256
	powers[0][0] = 1
	for i := 1; i < len(powers); i++ {
		powers[i] = powers[i-1]
		mulLimbs(powers[i][:], 10, 0)
	}
	return powers
}()

func (s DecimalSpec) overflow() error {
	return fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", s.Precision, s.Scale)
}

// AppendBinary appends one exactly representable ClickHouse Decimal field.
func (s DecimalSpec) AppendBinary(dst []byte, v Decimal) ([]byte, error) {
	p := s.Precision
	if p > 0 && p <= 18 && s.Scale <= p && v.kind == decInt64 && v.scale == int32(s.Scale) {
		if v.i64 <= -smallPowers[p] || v.i64 >= smallPowers[p] {
			return dst, s.overflow()
		}
		if p <= 9 {
			return binary.LittleEndian.AppendUint32(dst, uint32(v.i64)), nil
		}
		return binary.LittleEndian.AppendUint64(dst, uint64(v.i64)), nil
	}
	return s.appendBinary(dst, v)
}

func (s DecimalSpec) appendBinary(dst []byte, v Decimal) ([]byte, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return dst, err
	}
	var limbs UInt256
	var neg bool
	if v.kind == decBig {
		v, err = v.Quantize(int32(s.Scale), RoundExact)
		if err != nil {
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

// ReadBinary reads one ClickHouse Decimal field fitting its storage bit-width.
// ClickHouse server arithmetic (such as sum(Decimal(38, 18)), addition, or
// WITH TOTALS) can legitimately return wire values up to the signed storage
// integer limit (32/64/128/256 bits) exceeding 10^Precision - 1.
func (s DecimalSpec) ReadBinary(src []byte) (Decimal, int, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return Decimal{}, 0, err
	}
	if len(src) < width {
		return Decimal{}, 0, io.ErrUnexpectedEOF
	}
	if width <= 8 {
		var n int64
		if width == 4 {
			n = int64(int32(binary.LittleEndian.Uint32(src)))
		} else {
			n = int64(binary.LittleEndian.Uint64(src))
		}
		return Decimal{i64: n, scale: int32(s.Scale)}, width, nil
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
	coef := limbsBigInt(limbs[:], neg)
	return Decimal{large: coef, scale: int32(s.Scale), kind: decBig}, width, nil
}
