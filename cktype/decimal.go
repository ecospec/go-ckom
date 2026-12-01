package cktype

import (
	"cmp"
	"database/sql/driver"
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
		var buf [16]byte
		coef.FillBytes(buf[:])
		return decimalMagnitude(binary.BigEndian.Uint64(buf[:8]), binary.BigEndian.Uint64(buf[8:]), coef.Sign() < 0, scale), nil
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
	if s == "" {
		return Decimal{}, ErrDecimalSyntax
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]
	}
	i, digits, fraction := 0, 0, 0
	leadingZero := s != "" && s[0] == '0'
	dot := false
	for i < len(s) {
		c := s[i]
		if digit(c) {
			digits++
			if dot {
				fraction++
			}
		} else if c == '.' && !dot {
			dot = true
		} else {
			break
		}
		i++
	}
	if digits == 0 {
		return Decimal{}, ErrDecimalSyntax
	}
	mantissa := s[:i]
	exponent := 0
	if i != len(s) {
		if s[i] != 'e' && s[i] != 'E' {
			return Decimal{}, ErrDecimalSyntax
		}
		e := s[i+1:]
		negative := len(e) > 0 && e[0] == '-'
		if len(e) > 0 && (negative || e[0] == '+') {
			e = e[1:]
		}
		if e == "" {
			return Decimal{}, ErrDecimalSyntax
		}
		for j := range len(e) {
			if !digit(e[j]) {
				return Decimal{}, ErrDecimalSyntax
			}
			if exponent <= MaxDecimalInput {
				exponent = 10*exponent + int(e[j]-'0')
			}
		}
		if negative {
			exponent = -exponent
		}
	}
	scale := fraction - exponent
	zeros := max(0, -scale)
	// A leading zero before the decimal point does not consume a coefficient digit.
	if leadingZero && dot && len(mantissa) >= 2 && mantissa[1] == '.' {
		digits--
		mantissa = mantissa[1:]
	}
	if scale > MaxDecimalScale || digits+zeros > MaxDecimalDigits {
		return Decimal{}, ErrDecimalBudget
	}
	scale = max(0, scale)
	// Every coefficient with at most 38 decimal digits fits in two limbs.
	if digits+zeros <= 38 {
		var hi, lo uint64
		for j := range len(mantissa) + zeros {
			var n byte
			if j < len(mantissa) {
				if mantissa[j] == '.' {
					continue
				}
				n = mantissa[j] - '0'
			}
			carry, low := bits.Mul64(lo, 10)
			var overflow uint64
			lo, overflow = bits.Add64(low, uint64(n), 0)
			hi = hi*10 + carry + overflow
		}
		return decimalMagnitude(hi, lo, neg, int32(scale)), nil
	}
	buf := make([]byte, 0, digits+zeros)
	for j := range len(mantissa) {
		if mantissa[j] != '.' {
			buf = append(buf, mantissa[j])
		}
	}
	for range zeros {
		buf = append(buf, '0')
	}
	coef, _ := new(big.Int).SetString(string(buf), 10)
	if neg {
		coef.Neg(coef)
	}
	return decimalOwned(coef, int32(scale))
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
		var buf [16]byte
		binary.BigEndian.PutUint64(buf[:8], d.limbs[1])
		binary.BigEndian.PutUint64(buf[8:], d.limbs[0])
		out := new(big.Int).SetBytes(buf[:])
		if d.neg {
			out.Neg(out)
		}
		return out
	default:
		return new(big.Int).Set(d.large)
	}
}

// Sign returns -1, 0, or +1 according to the value of d.
func (d Decimal) Sign() int {
	switch d.kind {
	case decInt64:
		switch {
		case d.i64 < 0:
			return -1
		case d.i64 > 0:
			return 1
		default:
			return 0
		}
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
	rem := new(big.Int)
	ten := big.NewInt(10)
	for d.scale > 0 {
		q, _ := new(big.Int).QuoRem(coef, ten, rem)
		if rem.Sign() != 0 {
			break
		}
		coef = q
		d.scale--
	}
	return must(decimalOwned(coef, d.scale))
}

// String returns plain decimal text with exactly Scale fractional digits.
func (d Decimal) String() string {
	out, _ := d.AppendText(nil)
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
		i := len(buf)
		lo, hi := d.limbs[0], d.limbs[1]
		for hi != 0 || lo != 0 {
			var rem uint64
			hi, rem = hi/10, hi%10
			lo, rem = bits.Div64(rem, lo, 10)
			i--
			buf[i] = byte('0' + rem)
		}
		digits = buf[i:]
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

func scaledInt64(d Decimal, scale int32) (int64, bool) {
	if d.kind != decInt64 {
		return 0, false
	}
	if d.i64 == 0 {
		return 0, true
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
	a, b := d.scaledCoefficient(scale), r.scaledCoefficient(scale)
	if sub {
		return decimalOwned(a.Sub(a, b), scale)
	}
	return decimalOwned(a.Add(a, b), scale)
}

// Mul returns the exact product with the sum of the operand scales.
func (d Decimal) Mul(r Decimal) (Decimal, error) {
	scale := d.scale + r.scale // Each operand scale is at most MaxDecimalScale.
	if err := checkDecimalScale(scale); err != nil {
		return Decimal{}, err
	}
	if d.kind == decInt64 && r.kind == decInt64 {
		hi, lo := bits.Mul64(magnitude(d.i64), magnitude(r.i64))
		return decimalMagnitude(hi, lo, (d.i64 < 0) != (r.i64 < 0), scale), nil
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
	v, err := ParseDecimal(s)
	return setDecoded(d, v, err)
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

// Value supplies the exact text to database/sql.
func (d Decimal) Value() (driver.Value, error) { return d.String(), nil }

// Scan accepts exact integer, decimal, and textual values.
func (d *Decimal) Scan(src any) error {
	if raw, ok := src.([]byte); ok {
		return d.UnmarshalText(raw)
	}
	if text, ok := integerText(src); ok {
		return d.parse(text)
	}
	return scanText(d, src, d.parse)
}

// AppendBinary appends one exactly representable ClickHouse Decimal field.
func (s DecimalSpec) AppendBinary(dst []byte, v Decimal) ([]byte, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return dst, err
	}
	v, err = v.Quantize(int32(s.Scale), RoundExact)
	if err != nil {
		return dst, err
	}
	coef := v.Coefficient()
	if coef.CmpAbs(pow10(int32(s.Precision))) >= 0 {
		return dst, fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", s.Precision, s.Scale)
	}
	return appendSignedLE(dst, coef, width), nil
}

// ReadBinary reads one ClickHouse Decimal field and checks its declared precision.
func (s DecimalSpec) ReadBinary(src []byte) (Decimal, int, error) {
	width, err := s.ByteWidth()
	if err != nil {
		return Decimal{}, 0, err
	}
	if len(src) < width {
		return Decimal{}, 0, io.ErrUnexpectedEOF
	}
	coef := bigFromLE(src[:width], true)
	if coef.CmpAbs(pow10(int32(s.Precision))) >= 0 {
		return Decimal{}, 0, fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", s.Precision, s.Scale)
	}
	v, err := decimalOwned(coef, int32(s.Scale))
	return v, width, err
}
