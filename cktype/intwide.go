package cktype

import (
	"cmp"
	"database/sql/driver"
	"encoding"
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"math/big"
	"slices"
)

func bigFromLE(src []byte, signed bool) *big.Int {
	var buf [32]byte
	be := buf[:len(src)]
	copy(be, src)
	slices.Reverse(be)
	v := new(big.Int).SetBytes(be)
	if signed && be[0]&0x80 != 0 {
		v.Sub(v, new(big.Int).Lsh(big.NewInt(1), uint(8*len(be))))
	}
	return v
}

// appendSignedLE takes an already range-checked coefficient.
func appendSignedLE(dst []byte, v *big.Int, width int) []byte {
	var buf [32]byte
	be := buf[:width]
	if v.Sign() < 0 {
		v = new(big.Int).Add(v, new(big.Int).Lsh(big.NewInt(1), uint(8*width)))
	}
	v.FillBytes(be)
	slices.Reverse(be)
	return append(dst, be...)
}

func parseWide(s string, width int, signed bool) (*big.Int, error) {
	invalid := func() (*big.Int, error) {
		return nil, fmt.Errorf("cktype: expected an ASCII base-10 integer")
	}
	if s == "" || (s[0] == '-' && !signed) {
		return invalid()
	}
	neg := s[0] == '-'
	if neg || s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return invalid()
	}
	first := len(s)
	for i := range len(s) {
		if !digit(s[i]) {
			return invalid()
		}
		if first == len(s) && s[i] != '0' {
			first = i
		}
	}
	// At most 39 or 78 significant decimal digits fit in 128 or 256 bits.
	if len(s)-first > width*39/16 {
		return nil, fmt.Errorf("cktype: integer exceeds %d-bit range", width*8)
	}
	if first == len(s) {
		return new(big.Int), nil
	}
	v, _ := new(big.Int).SetString(s[first:], 10)
	if neg {
		v.Neg(v)
	}
	return v, nil
}

func wideFromBigInt(dst []uint64, v *big.Int, signed bool) error {
	n := 64 * len(dst)
	if v == nil {
		return fmt.Errorf("cktype: nil integer coefficient")
	}
	fits := v.Sign() >= 0 && v.BitLen() <= n
	if signed {
		fits = v.BitLen() < n || (v.Sign() < 0 && v.BitLen() == n && v.TrailingZeroBits() == uint(n-1))
	}
	if !fits {
		return fmt.Errorf("cktype: integer exceeds %d-bit range", n)
	}
	var buf [32]byte
	return readLimbs(dst, appendSignedLE(buf[:0], v, n/8))
}

func appendLimbs(dst []byte, limbs []uint64) []byte {
	for _, limb := range limbs {
		dst = binary.LittleEndian.AppendUint64(dst, limb)
	}
	return dst
}

func readLimbs(dst []uint64, src []byte) error {
	if len(src) < len(dst)*8 {
		return io.ErrUnexpectedEOF
	}
	for i := range dst {
		dst[i] = binary.LittleEndian.Uint64(src[i*8:])
	}
	return nil
}

func wideBigInt(limbs []uint64, signed bool) *big.Int {
	var buf [32]byte
	return bigFromLE(appendLimbs(buf[:0], limbs), signed)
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

func unmarshalWide(data []byte, parse func(string) error) error {
	if jsontext.Value(data).Kind() == '"' {
		return unmarshalString(data, parse)
	}
	if !jsonNumber(data) {
		return fmt.Errorf("cktype: expected JSON integer or string")
	}
	return parse(string(data))
}

// Int128 is a 128-bit signed two’s-complement integer with least-significant limb first.
type Int128 [2]uint64

var _ encoding.BinaryAppender = Int128{}

// Int128FromInt64 extends v to 128 bits.
func Int128FromInt64(v int64) Int128 {
	if v < 0 {
		return Int128{uint64(v), ^uint64(0)}
	}
	return Int128{uint64(v)}
}

// Int128FromBigInt copies v if it is within range.
func Int128FromBigInt(v *big.Int) (Int128, error) {
	var out Int128
	err := wideFromBigInt(out[:], v, true)
	return out, err
}

// ParseInt128 parses a base-ten integer within the Int128 range.
func ParseInt128(s string) (Int128, error) {
	v, err := parseWide(s, 16, true)
	if err != nil {
		return Int128{}, err
	}
	return Int128FromBigInt(v)
}

// MustParseInt128 parses s and panics on error.
func MustParseInt128(s string) Int128 { return must(ParseInt128(s)) }

// BigInt returns a caller-owned copy of v.
func (v Int128) BigInt() *big.Int { return wideBigInt(v[:], true) }

// String returns the exact base-ten spelling.
func (v Int128) String() string { return v.BigInt().String() }

// IsZero reports whether v equals zero.
func (v Int128) IsZero() bool { return v == Int128{} }

// Sign returns the sign of v.
func (v Int128) Sign() int {
	if v.IsZero() {
		return 0
	}
	if v[1]>>63 != 0 {
		return -1
	}
	return 1
}

// Cmp compares v and r numerically.
func (v Int128) Cmp(r Int128) int { return wideCompare(v[:], r[:], true) }

// AppendText appends the exact base-ten spelling.
func (v Int128) AppendText(dst []byte) ([]byte, error) { return v.BigInt().Append(dst, 10), nil }

// MarshalText returns the exact base-ten spelling.
func (v Int128) MarshalText() ([]byte, error) { return v.AppendText(nil) }

// UnmarshalText parses an exact base-ten value.
func (v *Int128) UnmarshalText(data []byte) error { return v.parse(string(data)) }

func (v *Int128) parse(s string) error {
	out, err := ParseInt128(s)
	return setDecoded(v, out, err)
}

// MarshalJSON encodes the exact integer as a JSON string.
func (v Int128) MarshalJSON() ([]byte, error) { return marshalString(v.String()) }

// UnmarshalJSON accepts a JSON string or a bare JSON integer.
func (v *Int128) UnmarshalJSON(data []byte) error { return unmarshalWide(data, v.parse) }

// Value supplies the exact integer text to database/sql.
func (v Int128) Value() (driver.Value, error) { return v.String(), nil }

// Scan accepts exact integer and textual values.
func (v *Int128) Scan(src any) error {
	if s, ok := integerText(src); ok {
		return v.parse(s)
	}
	return scanText(v, src, v.parse)
}

// AppendBinary appends 16 little-endian bytes.
func (v Int128) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }

// MarshalBinary returns 16 little-endian bytes.
func (v Int128) MarshalBinary() ([]byte, error) { return v.AppendBinary(nil) }

// UnmarshalBinary requires exactly 16 little-endian bytes.
func (v *Int128) UnmarshalBinary(src []byte) error {
	if len(src) != 16 {
		return fmt.Errorf("cktype: Int128 requires 16 bytes, got %d", len(src))
	}
	_, err := v.ReadBinary(src)
	return err
}

// ReadBinary consumes one Int128 field from the head of src.
func (v *Int128) ReadBinary(src []byte) (int, error) {
	out, n, err := ReadInt128Binary(src)
	return n, setDecoded(v, out, err)
}

// ReadInt128Binary reads one little-endian Int128 field.
func ReadInt128Binary(src []byte) (Int128, int, error) {
	var v Int128
	if err := readLimbs(v[:], src); err != nil {
		return v, 0, err
	}
	return v, 16, nil
}

// UInt128 is a 128-bit unsigned integer with least-significant limb first.
type UInt128 [2]uint64

var _ encoding.BinaryAppender = UInt128{}

// UInt128FromUint64 extends v to 128 bits.
func UInt128FromUint64(v uint64) UInt128 {
	return UInt128{uint64(v)}
}

// UInt128FromBigInt copies v if it is within range.
func UInt128FromBigInt(v *big.Int) (UInt128, error) {
	var out UInt128
	err := wideFromBigInt(out[:], v, false)
	return out, err
}

// ParseUInt128 parses a base-ten integer within the UInt128 range.
func ParseUInt128(s string) (UInt128, error) {
	v, err := parseWide(s, 16, false)
	if err != nil {
		return UInt128{}, err
	}
	return UInt128FromBigInt(v)
}

// MustParseUInt128 parses s and panics on error.
func MustParseUInt128(s string) UInt128 { return must(ParseUInt128(s)) }

// BigInt returns a caller-owned copy of v.
func (v UInt128) BigInt() *big.Int { return wideBigInt(v[:], false) }

// String returns the exact base-ten spelling.
func (v UInt128) String() string { return v.BigInt().String() }

// IsZero reports whether v equals zero.
func (v UInt128) IsZero() bool { return v == UInt128{} }

// Sign returns the sign of v.
func (v UInt128) Sign() int {
	if v.IsZero() {
		return 0
	}
	return 1
}

// Cmp compares v and r numerically.
func (v UInt128) Cmp(r UInt128) int { return wideCompare(v[:], r[:], false) }

// AppendText appends the exact base-ten spelling.
func (v UInt128) AppendText(dst []byte) ([]byte, error) { return v.BigInt().Append(dst, 10), nil }

// MarshalText returns the exact base-ten spelling.
func (v UInt128) MarshalText() ([]byte, error) { return v.AppendText(nil) }

// UnmarshalText parses an exact base-ten value.
func (v *UInt128) UnmarshalText(data []byte) error { return v.parse(string(data)) }

func (v *UInt128) parse(s string) error {
	out, err := ParseUInt128(s)
	return setDecoded(v, out, err)
}

// MarshalJSON encodes the exact integer as a JSON string.
func (v UInt128) MarshalJSON() ([]byte, error) { return marshalString(v.String()) }

// UnmarshalJSON accepts a JSON string or a bare JSON integer.
func (v *UInt128) UnmarshalJSON(data []byte) error { return unmarshalWide(data, v.parse) }

// Value supplies the exact integer text to database/sql.
func (v UInt128) Value() (driver.Value, error) { return v.String(), nil }

// Scan accepts exact integer and textual values.
func (v *UInt128) Scan(src any) error {
	if s, ok := integerText(src); ok {
		return v.parse(s)
	}
	return scanText(v, src, v.parse)
}

// AppendBinary appends 16 little-endian bytes.
func (v UInt128) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }

// MarshalBinary returns 16 little-endian bytes.
func (v UInt128) MarshalBinary() ([]byte, error) { return v.AppendBinary(nil) }

// UnmarshalBinary requires exactly 16 little-endian bytes.
func (v *UInt128) UnmarshalBinary(src []byte) error {
	if len(src) != 16 {
		return fmt.Errorf("cktype: UInt128 requires 16 bytes, got %d", len(src))
	}
	_, err := v.ReadBinary(src)
	return err
}

// ReadBinary consumes one UInt128 field from the head of src.
func (v *UInt128) ReadBinary(src []byte) (int, error) {
	out, n, err := ReadUInt128Binary(src)
	return n, setDecoded(v, out, err)
}

// ReadUInt128Binary reads one little-endian UInt128 field.
func ReadUInt128Binary(src []byte) (UInt128, int, error) {
	var v UInt128
	if err := readLimbs(v[:], src); err != nil {
		return v, 0, err
	}
	return v, 16, nil
}

// Int256 is a 256-bit signed two’s-complement integer with least-significant limb first.
type Int256 [4]uint64

var _ encoding.BinaryAppender = Int256{}

// Int256FromInt64 extends v to 256 bits.
func Int256FromInt64(v int64) Int256 {
	if v < 0 {
		return Int256{uint64(v), ^uint64(0), ^uint64(0), ^uint64(0)}
	}
	return Int256{uint64(v)}
}

// Int256FromBigInt copies v if it is within range.
func Int256FromBigInt(v *big.Int) (Int256, error) {
	var out Int256
	err := wideFromBigInt(out[:], v, true)
	return out, err
}

// ParseInt256 parses a base-ten integer within the Int256 range.
func ParseInt256(s string) (Int256, error) {
	v, err := parseWide(s, 32, true)
	if err != nil {
		return Int256{}, err
	}
	return Int256FromBigInt(v)
}

// MustParseInt256 parses s and panics on error.
func MustParseInt256(s string) Int256 { return must(ParseInt256(s)) }

// BigInt returns a caller-owned copy of v.
func (v Int256) BigInt() *big.Int { return wideBigInt(v[:], true) }

// String returns the exact base-ten spelling.
func (v Int256) String() string { return v.BigInt().String() }

// IsZero reports whether v equals zero.
func (v Int256) IsZero() bool { return v == Int256{} }

// Sign returns the sign of v.
func (v Int256) Sign() int {
	if v.IsZero() {
		return 0
	}
	if v[3]>>63 != 0 {
		return -1
	}
	return 1
}

// Cmp compares v and r numerically.
func (v Int256) Cmp(r Int256) int { return wideCompare(v[:], r[:], true) }

// AppendText appends the exact base-ten spelling.
func (v Int256) AppendText(dst []byte) ([]byte, error) { return v.BigInt().Append(dst, 10), nil }

// MarshalText returns the exact base-ten spelling.
func (v Int256) MarshalText() ([]byte, error) { return v.AppendText(nil) }

// UnmarshalText parses an exact base-ten value.
func (v *Int256) UnmarshalText(data []byte) error { return v.parse(string(data)) }

func (v *Int256) parse(s string) error {
	out, err := ParseInt256(s)
	return setDecoded(v, out, err)
}

// MarshalJSON encodes the exact integer as a JSON string.
func (v Int256) MarshalJSON() ([]byte, error) { return marshalString(v.String()) }

// UnmarshalJSON accepts a JSON string or a bare JSON integer.
func (v *Int256) UnmarshalJSON(data []byte) error { return unmarshalWide(data, v.parse) }

// Value supplies the exact integer text to database/sql.
func (v Int256) Value() (driver.Value, error) { return v.String(), nil }

// Scan accepts exact integer and textual values.
func (v *Int256) Scan(src any) error {
	if s, ok := integerText(src); ok {
		return v.parse(s)
	}
	return scanText(v, src, v.parse)
}

// AppendBinary appends 32 little-endian bytes.
func (v Int256) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }

// MarshalBinary returns 32 little-endian bytes.
func (v Int256) MarshalBinary() ([]byte, error) { return v.AppendBinary(nil) }

// UnmarshalBinary requires exactly 32 little-endian bytes.
func (v *Int256) UnmarshalBinary(src []byte) error {
	if len(src) != 32 {
		return fmt.Errorf("cktype: Int256 requires 32 bytes, got %d", len(src))
	}
	_, err := v.ReadBinary(src)
	return err
}

// ReadBinary consumes one Int256 field from the head of src.
func (v *Int256) ReadBinary(src []byte) (int, error) {
	out, n, err := ReadInt256Binary(src)
	return n, setDecoded(v, out, err)
}

// ReadInt256Binary reads one little-endian Int256 field.
func ReadInt256Binary(src []byte) (Int256, int, error) {
	var v Int256
	if err := readLimbs(v[:], src); err != nil {
		return v, 0, err
	}
	return v, 32, nil
}

// UInt256 is a 256-bit unsigned integer with least-significant limb first.
type UInt256 [4]uint64

var _ encoding.BinaryAppender = UInt256{}

// UInt256FromUint64 extends v to 256 bits.
func UInt256FromUint64(v uint64) UInt256 {
	return UInt256{uint64(v)}
}

// UInt256FromBigInt copies v if it is within range.
func UInt256FromBigInt(v *big.Int) (UInt256, error) {
	var out UInt256
	err := wideFromBigInt(out[:], v, false)
	return out, err
}

// ParseUInt256 parses a base-ten integer within the UInt256 range.
func ParseUInt256(s string) (UInt256, error) {
	v, err := parseWide(s, 32, false)
	if err != nil {
		return UInt256{}, err
	}
	return UInt256FromBigInt(v)
}

// MustParseUInt256 parses s and panics on error.
func MustParseUInt256(s string) UInt256 { return must(ParseUInt256(s)) }

// BigInt returns a caller-owned copy of v.
func (v UInt256) BigInt() *big.Int { return wideBigInt(v[:], false) }

// String returns the exact base-ten spelling.
func (v UInt256) String() string { return v.BigInt().String() }

// IsZero reports whether v equals zero.
func (v UInt256) IsZero() bool { return v == UInt256{} }

// Sign returns the sign of v.
func (v UInt256) Sign() int {
	if v.IsZero() {
		return 0
	}
	return 1
}

// Cmp compares v and r numerically.
func (v UInt256) Cmp(r UInt256) int { return wideCompare(v[:], r[:], false) }

// AppendText appends the exact base-ten spelling.
func (v UInt256) AppendText(dst []byte) ([]byte, error) { return v.BigInt().Append(dst, 10), nil }

// MarshalText returns the exact base-ten spelling.
func (v UInt256) MarshalText() ([]byte, error) { return v.AppendText(nil) }

// UnmarshalText parses an exact base-ten value.
func (v *UInt256) UnmarshalText(data []byte) error { return v.parse(string(data)) }

func (v *UInt256) parse(s string) error {
	out, err := ParseUInt256(s)
	return setDecoded(v, out, err)
}

// MarshalJSON encodes the exact integer as a JSON string.
func (v UInt256) MarshalJSON() ([]byte, error) { return marshalString(v.String()) }

// UnmarshalJSON accepts a JSON string or a bare JSON integer.
func (v *UInt256) UnmarshalJSON(data []byte) error { return unmarshalWide(data, v.parse) }

// Value supplies the exact integer text to database/sql.
func (v UInt256) Value() (driver.Value, error) { return v.String(), nil }

// Scan accepts exact integer and textual values.
func (v *UInt256) Scan(src any) error {
	if s, ok := integerText(src); ok {
		return v.parse(s)
	}
	return scanText(v, src, v.parse)
}

// AppendBinary appends 32 little-endian bytes.
func (v UInt256) AppendBinary(dst []byte) ([]byte, error) { return appendLimbs(dst, v[:]), nil }

// MarshalBinary returns 32 little-endian bytes.
func (v UInt256) MarshalBinary() ([]byte, error) { return v.AppendBinary(nil) }

// UnmarshalBinary requires exactly 32 little-endian bytes.
func (v *UInt256) UnmarshalBinary(src []byte) error {
	if len(src) != 32 {
		return fmt.Errorf("cktype: UInt256 requires 32 bytes, got %d", len(src))
	}
	_, err := v.ReadBinary(src)
	return err
}

// ReadBinary consumes one UInt256 field from the head of src.
func (v *UInt256) ReadBinary(src []byte) (int, error) {
	out, n, err := ReadUInt256Binary(src)
	return n, setDecoded(v, out, err)
}

// ReadUInt256Binary reads one little-endian UInt256 field.
func ReadUInt256Binary(src []byte) (UInt256, int, error) {
	var v UInt256
	if err := readLimbs(v[:], src); err != nil {
		return v, 0, err
	}
	return v, 32, nil
}
