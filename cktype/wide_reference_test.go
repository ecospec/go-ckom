package cktype

import (
	"math/big"
	"slices"
	"testing"
)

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

func TestWideFromBigIntBoundaries(t *testing.T) {
	checkWideFromBigInt(t, Int128FromBigInt, ParseInt128, 128, true)
	checkWideFromBigInt(t, UInt128FromBigInt, ParseUInt128, 128, false)
	checkWideFromBigInt(t, Int256FromBigInt, ParseInt256, 256, true)
	checkWideFromBigInt(t, UInt256FromBigInt, ParseUInt256, 256, false)
}

func checkWideFromBigInt[T wideInteger](t *testing.T, convert func(*big.Int) (T, error), parse func(string) (T, error), bits uint, signed bool) {
	t.Helper()
	one := big.NewInt(1)
	minimum := new(big.Int)
	limit := new(big.Int).Lsh(one, bits)
	if signed {
		limit.Rsh(limit, 1)
		minimum.Neg(limit)
	}
	for _, n := range []*big.Int{minimum, big.NewInt(0), new(big.Int).Sub(limit, one)} {
		want, err := parse(n.String())
		if err != nil {
			t.Fatal(err)
		}
		if got, err := convert(n); err != nil || got != want {
			t.Fatalf("convert %s = %v, %v; want %v", n, got, err, want)
		}
	}
	var zero T
	for _, n := range []*big.Int{nil, limit, new(big.Int).Sub(minimum, one)} {
		if got, err := convert(n); err == nil || got != zero {
			t.Fatalf("convert %v = %v, %v; want zero and an error", n, got, err)
		}
	}
}
