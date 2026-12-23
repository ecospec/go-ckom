package cktype

import (
	"encoding/binary"
	"errors"
	"math/big"
	"math/rand/v2"
	"testing"
)

func TestFixedLimbsAgainstBigInt(t *testing.T) {
	r := rand.New(rand.NewPCG(12, 81))
	for range 250 {
		v := UInt256{r.Uint64(), r.Uint64(), r.Uint64(), r.Uint64()}
		unsigned := v.BigInt().String()
		if got := v.String(); got != unsigned {
			t.Fatalf("UInt256 text = %q, want %q", got, unsigned)
		}
		if out, err := ParseUInt256(unsigned); err != nil || out != v {
			t.Fatalf("ParseUInt256(%q) = %v, %v", unsigned, out, err)
		}
		s := Int256(v)
		signed := s.BigInt().String()
		if got := s.String(); got != signed {
			t.Fatalf("Int256 text = %q, want %q", got, signed)
		}
		if out, err := ParseInt256(signed); err != nil || out != s {
			t.Fatalf("ParseInt256(%q) = %v, %v", signed, out, err)
		}
		a, b := Int128{r.Uint64(), r.Uint64()}, Int128{r.Uint64(), r.Uint64()}
		x, y := MustParseDecimal(a.BigInt().String()), MustParseDecimal(b.BigInt().String())
		for _, op := range []struct {
			got  func(Decimal) (Decimal, error)
			want func(*big.Int, *big.Int) *big.Int
		}{
			{x.Add, new(big.Int).Add},
			{x.Sub, new(big.Int).Sub},
			{x.Mul, new(big.Int).Mul},
		} {
			got, err := op.got(y)
			if want := op.want(a.BigInt(), b.BigInt()); err != nil || got.Coefficient().Cmp(want) != 0 {
				t.Fatalf("arithmetic on %s and %s = %s, %v; want %s", x, y, got, err, want)
			}
		}
	}
}

func TestDecimalFixedBinaryScaleAndOverflow(t *testing.T) {
	for _, precision := range []uint8{9, 18, 38, 76} {
		spec := DecimalSpec{Precision: precision, Scale: 3}
		width, _ := spec.ByteWidth()
		for _, text := range []string{"-123.45", "-123.45000", "0.00000", "123"} {
			d := MustParseDecimal(text)
			var buf [32]byte
			got, err := spec.AppendBinary(buf[:0], d)
			coefficient := new(big.Int).Quo(new(big.Int).Mul(d.Coefficient(), pow10(3)), pow10(d.Scale()))
			want := appendSignedLE(nil, coefficient, width)
			if string(got) != string(want) || err != nil {
				t.Fatalf("%v append %s = %x, %v; want %x", spec, d, got, err, want)
			}
			decoded, n, err := spec.ReadBinary(got)
			if n != width || err != nil || decoded.Cmp(d) != 0 || decoded.Scale() != 3 {
				t.Fatalf("%v read %x = %v, %d, %v", spec, got, decoded, n, err)
			}
		}
	}
	spec := DecimalSpec{Precision: 9}
	if _, err := spec.AppendBinary(nil, MustParseDecimal("1.0001")); !errors.Is(err, ErrDecimalInexact) {
		t.Fatalf("inexact conversion: %v", err)
	}
	src := binary.LittleEndian.AppendUint32(nil, 1_000_000_000)
	got, n, err := spec.ReadBinary(src)
	if n != 4 || err != nil || got.String() != "1000000000" {
		t.Fatalf("storage-width wire coefficient read = %v, %d, %v", got, n, err)
	}
	if _, err := spec.AppendBinary(nil, got); err == nil {
		t.Fatalf("AppendBinary accepted coefficient >= 10^Precision")
	}
}
