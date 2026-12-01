package cktype

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"encoding"
	"errors"
	"io"
	"math"
	"math/big"
	"strings"
	"testing"
)

type wideValue[T any] interface {
	comparable
	encoding.TextAppender
	encoding.TextMarshaler
	encoding.BinaryAppender
	encoding.BinaryMarshaler
	driver.Valuer
	MarshalJSON() ([]byte, error)
	BigInt() *big.Int
	String() string
	IsZero() bool
	Sign() int
	Cmp(T) int
}

type wideDestination interface {
	encoding.TextUnmarshaler
	encoding.BinaryUnmarshaler
	sql.Scanner
	UnmarshalJSON([]byte) error
	ReadBinary([]byte) (int, error)
}

func checkWide[T wideValue[T]](t *testing.T, width int, signed bool, parse func(string) (T, error), mustParse func(string) T, fromBig func(*big.Int) (T, error), read func([]byte) (T, int, error)) {
	t.Helper()
	var zero T
	equalTo(t, zero.IsZero(), true)
	equalTo(t, zero.Sign(), 0)
	equalTo(t, zero.String(), "0")
	equalTo(t, zero.Cmp(zero), 0)
	equalTo(t, mustParse("+000"), zero)
	var out T
	scan := any(&out).(wideDestination)
	high := new(big.Int).Lsh(big.NewInt(1), uint(width*8))
	low := new(big.Int)
	if signed {
		high.Rsh(high, 1)
		low.Neg(high)
	}
	high.Sub(high, big.NewInt(1))
	for _, v := range []*big.Int{low, big.NewInt(1), high, new(big.Int).SetUint64(math.MaxUint64)} {
		want := v.String()
		x := mustParse(want)
		equalTo(t, x.String(), want)
		equalTo(t, x.Sign(), v.Sign())
		equalTo(t, x.Cmp(zero), v.Sign())
		equalTo(t, zero.Cmp(x), -v.Sign())
		equalTo(t, x.IsZero(), v.Sign() == 0)
		copy := x.BigInt()
		equalTo(t, copy.String(), want)
		y, err := fromBig(copy)
		requireOK(t, err)
		copy.SetInt64(123)
		equalTo(t, x, y)
		equalTo(t, x.String(), want)
		raw, err := x.MarshalText()
		requireOK(t, err)
		equalTo(t, string(raw), want)
		requireOK(t, scan.UnmarshalText(raw))
		equalTo(t, out, x)
		raw, err = x.AppendText([]byte("x"))
		requireOK(t, err)
		equalTo(t, string(raw), "x"+want)
		raw, err = x.MarshalJSON()
		requireOK(t, err)
		equalTo(t, string(raw), `"`+want+`"`)
		requireOK(t, scan.UnmarshalJSON(raw))
		equalTo(t, out, x)
		requireOK(t, scan.UnmarshalJSON([]byte(want)))
		equalTo(t, out, x)
		val, err := x.Value()
		requireOK(t, err)
		equalTo(t, val, any(want))
		for _, src := range []any{val, []byte(want), x, &x} {
			requireOK(t, scan.Scan(src))
			equalTo(t, out, x)
		}
		raw, err = x.MarshalBinary()
		requireOK(t, err)
		equalTo(t, len(raw), width)
		withPrefix, err := x.AppendBinary([]byte{0x11})
		requireOK(t, err)
		if !bytes.Equal(withPrefix, append([]byte{0x11}, raw...)) {
			t.Fatalf("bad binary append: %x", withPrefix)
		}
		requireOK(t, scan.UnmarshalBinary(raw))
		equalTo(t, out, x)
		requireError(t, scan.UnmarshalBinary(append(raw, 0xaa)))
		requireError(t, scan.UnmarshalBinary(raw[:width-1]))
		n, err := scan.ReadBinary(append(raw, 0xaa))
		requireOK(t, err)
		equalTo(t, n, width)
		equalTo(t, out, x)
		y, n, err = read(raw)
		requireOK(t, err)
		equalTo(t, y, x)
		equalTo(t, n, width)
		n, err = scan.ReadBinary(raw[:width-1])
		equalTo(t, n, 0)
		equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
		equalTo(t, out, x)
	}
	for _, invalid := range []string{"", "+", " 1", "1 ", "0x1", "1_2", "１２", "1.0", "1e2", "--1", strings.Repeat("9", 90)} {
		requireError(t, errOnly(parse(invalid)))
	}
	for _, invalid := range []*big.Int{nil, new(big.Int).Sub(low, big.NewInt(1)), new(big.Int).Add(high, big.NewInt(1))} {
		requireError(t, errOnly(fromBig(invalid)))
		if invalid != nil {
			requireError(t, errOnly(parse(invalid.String())))
		}
	}
	if !signed {
		requireError(t, errOnly(parse("-0")))
		requireError(t, scan.Scan(int64(-1)))
	}
	initial := out
	for _, invalid := range []string{"null", "true", "[]", "{}", "+1", "01", "1e2", "1.0", " 1", "1 ", `"1.0"`, `"1`, `"1" 2`} {
		requireError(t, scan.UnmarshalJSON([]byte(invalid)))
		equalTo(t, out, initial)
	}
	requireError(t, scan.UnmarshalText([]byte("bad")))
	equalTo(t, out, initial)
	for _, invalid := range []any{nil, (*T)(nil), float32(1.1), float64(1), true} {
		requireError(t, scan.Scan(invalid))
		equalTo(t, out, initial)
	}
	for _, src := range []any{int(1), int8(1), int16(1), int32(1), int64(1), uint(1), uint8(1), uint16(1), uint32(1), uint64(1)} {
		requireOK(t, scan.Scan(src))
		equalTo(t, out, mustParse("1"))
	}
	equalTo(t, mustParse("2").Cmp(mustParse("1")), 1)
	equalTo(t, mustParse("2").Cmp(mustParse("2")), 0)
	panics(t, func() { mustParse("not an integer") })
}

func TestWideIntegers(t *testing.T) {
	t.Run("Int128", func(t *testing.T) {
		checkWide(t, 16, true, ParseInt128, MustParseInt128, Int128FromBigInt, ReadInt128Binary)
	})
	t.Run("UInt128", func(t *testing.T) {
		checkWide(t, 16, false, ParseUInt128, MustParseUInt128, UInt128FromBigInt, ReadUInt128Binary)
	})
	t.Run("Int256", func(t *testing.T) {
		checkWide(t, 32, true, ParseInt256, MustParseInt256, Int256FromBigInt, ReadInt256Binary)
	})
	t.Run("UInt256", func(t *testing.T) {
		checkWide(t, 32, false, ParseUInt256, MustParseUInt256, UInt256FromBigInt, ReadUInt256Binary)
	})
	for _, n := range []int64{math.MinInt64, -2, 0, math.MaxInt64} {
		equalTo(t, Int128FromInt64(n).BigInt().Int64(), n)
		equalTo(t, Int256FromInt64(n).BigInt().Int64(), n)
	}
	equalTo(t, UInt128FromUint64(math.MaxUint64), UInt128{math.MaxUint64, 0})
	equalTo(t, UInt256FromUint64(math.MaxUint64), UInt256{math.MaxUint64, 0, 0, 0})
	v := Int128FromInt64(-2)
	wire, err := v.MarshalBinary()
	requireOK(t, err)
	if !bytes.Equal(wire, append([]byte{0xfe}, bytes.Repeat([]byte{0xff}, 15)...)) {
		t.Fatalf("Int128(-2) fixture mismatch: %x", wire)
	}
	equalTo(t, Int128{math.MaxUint64, 0}.Cmp(Int128{0, 1}), -1)
	equalTo(t, Int128FromInt64(-2).Cmp(Int128FromInt64(-1)), -1)
	equalTo(t, UInt256{7, 0, 1, 0}.Cmp(UInt256{8, 0, 0, 0}), 1)
}
