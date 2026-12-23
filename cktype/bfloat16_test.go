package cktype

import (
	"math"
	"testing"
)

func TestBFloat16IEEE(t *testing.T) {
	for _, tc := range []struct {
		bits uint32
		want uint16
	}{
		{0x00000000, 0x0000}, {0x80000000, 0x8000},
		{0x00008000, 0x0000}, {0x00008001, 0x0001}, {0x00018000, 0x0002},
		{0x3f807fff, 0x3f80}, {0x3f808000, 0x3f80}, {0x3f808001, 0x3f81}, {0x3f818000, 0x3f82},
		{0xbf818000, 0xbf82}, {0x007f8000, 0x0080},
		{0x7f7f7fff, 0x7f7f}, {0x7f7f8000, 0x7f80}, {0xff7f8000, 0xff80},
		{0x7f800000, 0x7f80}, {0xff800000, 0xff80},
		{0x7f800001, 0x7fc0}, {0x7fffffff, 0x7fff}, {0xff810000, 0xffc1},
	} {
		b := BFloat16FromFloat32(math.Float32frombits(tc.bits))
		equalTo(t, b.Bits(), tc.want)
		equalTo(t, math.Float32bits(b.Float32()), uint32(tc.want)<<16)
		equalTo(t, b.IsNaN(), tc.bits&0x7fffffff > 0x7f800000)
	}
	for i := range 1 << 16 {
		v := BFloat16FromBits(uint16(i))
		want := v.Bits()
		if v.IsNaN() {
			want |= 0x0040
		}
		equalTo(t, BFloat16FromFloat32(v.Float32()).Bits(), want)
	}
	equalTo(t, BFloat16(0x7f80).IsInf(1), true)
	equalTo(t, BFloat16(0xff80).IsInf(-1), true)
	equalTo(t, BFloat16(0xff80).IsInf(1), false)
}

func TestBFloat16Codecs(t *testing.T) {
	b := BFloat16FromFloat32(-1.25)
	equalTo(t, b.String(), "-1.25")
	raw, err := b.AppendText([]byte{'x'})
	requireOK(t, err)
	equalTo(t, string(raw), "x-1.25")
	raw, err = b.MarshalText()
	requireOK(t, err)
	equalTo(t, string(raw), "-1.25")
	var d BFloat16
	requireOK(t, d.UnmarshalText(raw))
	equalTo(t, d, b)
	raw, err = b.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "-1.25")
	requireOK(t, d.UnmarshalJSON(raw))
	requireOK(t, d.UnmarshalJSON([]byte(" \t-1.25\n")))
	equalTo(t, d, b)
	for _, bad := range []string{"null", "true", `"-1.25"`, "NaN", "Inf", "01", "1e40", "3.4e38", "1 2"} {
		requireError(t, d.UnmarshalJSON([]byte(bad)))
		equalTo(t, d, b)
	}
	for _, nf := range []BFloat16{0x7f80, 0xff80, 0x7fc1} {
		requireError(t, errOnly(nf.MarshalJSON()))
		raw, err := nf.MarshalText()
		requireOK(t, err)
		requireOK(t, d.UnmarshalText(raw))
		equalTo(t, d.IsNaN(), nf.IsNaN())
		equalTo(t, d.IsInf(0), nf.IsInf(0))
	}
	raw, err = b.AppendBinary([]byte{1})
	requireOK(t, err)
	equalTo(t, string(raw), "\x01\xa0\xbf")
	n, err := d.ReadBinary(append(raw[1:], 1))
	requireOK(t, err)
	equalTo(t, n, 2)
	equalTo(t, d, b)
	n, err = d.ReadBinary(raw[:1])
	requireError(t, err)
	equalTo(t, n, 0)
	equalTo(t, d, b)
	val, err := b.SQLValue()
	requireOK(t, err)
	for _, src := range []any{b, &b, float32(-1.25), val, []byte("-1.25"), "-1.25"} {
		requireOK(t, d.Scan(src))
		equalTo(t, d, b)
	}
	requireOK(t, d.Scan(int16(-2)))
	equalTo(t, d.Float32(), float32(-2))
	for _, src := range []any{nil, true, math.MaxFloat64, (*BFloat16)(nil), "bad"} {
		requireError(t, d.Scan(src))
		equalTo(t, d.Float32(), float32(-2))
	}
}
