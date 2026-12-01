package cktype

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strconv"
)

// BFloat16 stores one bfloat16 bit pattern.
type BFloat16 uint16

// BFloat16FromBits constructs a value without altering its bits.
func BFloat16FromBits(bits uint16) BFloat16 { return BFloat16(bits) }

// BFloat16FromFloat32 rounds f to nearest, with ties to even. NaNs become
// quiet NaNs and retain their sign and any payload bits that fit.
func BFloat16FromFloat32(f float32) BFloat16 {
	bits := math.Float32bits(f)
	if bits&0x7fffffff > 0x7f800000 {
		return BFloat16(uint16(bits>>16) | 0x0040)
	}
	return BFloat16((bits + 0x7fff + ((bits >> 16) & 1)) >> 16)
}

// Float32 widens b exactly, including its sign bit.
func (b BFloat16) Float32() float32 { return math.Float32frombits(uint32(b) << 16) }

// Bits returns the original bfloat16 bit pattern.
func (b BFloat16) Bits() uint16 { return uint16(b) }

// IsNaN reports whether b is a NaN.
func (b BFloat16) IsNaN() bool { return b&0x7fff > 0x7f80 }

// IsInf reports whether b is an infinity of the requested sign. Zero matches either sign.
func (b BFloat16) IsInf(sign int) bool { return math.IsInf(float64(b.Float32()), sign) }

// String returns decimal floating-point text.
func (b BFloat16) String() string { return strconv.FormatFloat(float64(b.Float32()), 'g', -1, 32) }

// AppendText appends decimal floating-point text.
func (b BFloat16) AppendText(dst []byte) ([]byte, error) {
	return strconv.AppendFloat(dst, float64(b.Float32()), 'g', -1, 32), nil
}

// MarshalText returns decimal floating-point text, including nonfinite spellings.
func (b BFloat16) MarshalText() ([]byte, error) { return b.AppendText(nil) }

// UnmarshalText parses a Float32 spelling and rounds it to bfloat16.
func (b *BFloat16) UnmarshalText(data []byte) error { return b.parse(string(data)) }

func (b *BFloat16) parse(s string) error {
	f, err := strconv.ParseFloat(s, 32)
	if err != nil {
		return err
	}
	return b.scanFloat(f)
}

func (b *BFloat16) scanFloat(f float64) error {
	v := BFloat16FromFloat32(float32(f))
	if v.IsInf(0) && !math.IsInf(f, 0) {
		return fmt.Errorf("cktype: number outside finite BFloat16 range")
	}
	*b = v
	return nil
}

// MarshalJSON emits a JSON number for finite values.
func (b BFloat16) MarshalJSON() ([]byte, error) {
	if b.IsNaN() || b.IsInf(0) {
		return nil, fmt.Errorf("cktype: nonfinite BFloat16 has no JSON number")
	}
	return b.AppendText(nil)
}

// UnmarshalJSON parses a finite JSON number.
func (b *BFloat16) UnmarshalJSON(data []byte) error {
	data = bytes.Trim(data, " \t\r\n")
	if !jsonNumber(data) {
		return fmt.Errorf("cktype: expected JSON number")
	}
	return b.parse(string(data))
}

// AppendBinary appends the raw 16-bit little-endian pattern.
func (b BFloat16) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint16(dst, b.Bits()), nil
}

// ReadBinary consumes one raw bfloat16 pattern.
func (b *BFloat16) ReadBinary(src []byte) (int, error) {
	if len(src) < 2 {
		return 0, io.ErrUnexpectedEOF
	}
	*b = BFloat16FromBits(binary.LittleEndian.Uint16(src))
	return 2, nil
}

// Value supplies a float64 to database/sql.
func (b BFloat16) Value() (driver.Value, error) { return float64(b.Float32()), nil }

// Scan accepts numeric driver values, BFloat16 values, and floating-point text.
func (b *BFloat16) Scan(src any) error {
	switch v := src.(type) {
	case BFloat16, *BFloat16:
		return scanText(b, src, b.parse)
	case float32:
		return b.scanFloat(float64(v))
	case float64:
		return b.scanFloat(v)
	}
	if s, ok := integerText(src); ok {
		return b.parse(s)
	}
	return scanText(b, src, b.parse)
}
