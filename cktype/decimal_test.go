package cktype

import (
	"bytes"
	"errors"
	"math"
	"math/big"
	"strings"
	"sync"
	"testing"
)

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func requireError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
}

func panics(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("expected panic")
		}
	}()
	f()
}

func equalTo[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDecimalParseRepresentations(t *testing.T) {
	for _, tc := range []struct {
		input, text string
		scale       int32
		kind        decimalKind
		sign        int
	}{
		{"-0.00", "0.00", 2, decInt64, 0},
		{"+1.250", "1.250", 3, decInt64, 1},
		{".25E+1", "2.5", 1, decInt64, 1},
		{"1.e+2", "100", 0, decInt64, 1},
		{"-70e-4", "-0.0070", 4, decInt64, -1},
		{"1e-2", "0.01", 2, decInt64, 1},
		{"9223372036854775807", "9223372036854775807", 0, decInt64, 1},
		{"-9223372036854775808", "-9223372036854775808", 0, decInt64, -1},
		{"9223372036854775808", "9223372036854775808", 0, decInt128, 1},
		{"-18446744073709551615.0", "-18446744073709551615.0", 1, decInt128, -1},
		{"340282366920938463463374607431768211455", "340282366920938463463374607431768211455", 0, decInt128, 1},
		{"-340282366920938463463374607431768211456", "-340282366920938463463374607431768211456", 0, decBig, -1},
		{"1.2345678901234567890123456789012345678900", "1.2345678901234567890123456789012345678900", 40, decBig, 1},
	} {
		t.Run(tc.input, func(t *testing.T) {
			d := MustParseDecimal(tc.input)
			equalTo(t, d.String(), tc.text)
			equalTo(t, d.Scale(), tc.scale)
			equalTo(t, d.kind, tc.kind)
			equalTo(t, d.Sign(), tc.sign)
			equalTo(t, d.IsZero(), tc.sign == 0)
			raw, err := d.AppendText([]byte("prefix"))
			requireOK(t, err)
			equalTo(t, string(raw), "prefix"+tc.text)
			a, b := d.Coefficient(), d.Coefficient()
			equalTo(t, a.String(), b.String())
			if a == b {
				t.Fatal("Coefficient shared pointers")
			}
			a.SetInt64(999)
			equalTo(t, d.String(), tc.text)
			v, err := DecimalFromBigInt(b, tc.scale)
			requireOK(t, err)
			b.SetInt64(999)
			equalTo(t, v.String(), tc.text)
			equalTo(t, v.Equal(d), true)
		})
	}
	equalTo(t, Decimal{}.String(), "0")
	equalTo(t, Decimal{}.Scale(), 0)
	constructed, err := NewDecimal(math.MinInt64, 2)
	requireOK(t, err)
	equalTo(t, constructed.String(), "-92233720368547758.08")
	equalTo(t, MustParseDecimal("-0.00").neg, false)
	equalTo(t, MustParseDecimal("0e-4096").String(), "0."+strings.Repeat("0", MaxDecimalScale))
	equalTo(t, MustParseDecimal(MustParseDecimal("1e-4096").String()).String(), "0."+strings.Repeat("0", MaxDecimalScale-1)+"1")

	for _, s := range []string{"", ".", "+", "-", "+.", " 1", "1 ", "１", "1_0", "1,2", "1..2", "1e", "1e+", "1e-2x", "1e9999999999999999x", "e2", "0x1p0"} {
		_, err := ParseDecimal(s)
		if !errors.Is(err, ErrDecimalSyntax) {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range []string{
		strings.Repeat(" ", MaxDecimalInput+1), strings.Repeat("9", MaxDecimalDigits+1),
		"1e4096", "1e-4097", "9e999999999999999999999999", "0e-999999999999999999999999",
	} {
		_, err := ParseDecimal(s)
		if !errors.Is(err, ErrDecimalBudget) {
			t.Errorf("len %d: %v", len(s), err)
		}
	}
	panics(t, func() { MustParseDecimal("err") })
	for _, scale := range []int32{-1, MaxDecimalScale + 1, math.MaxInt32} {
		_, err := NewDecimal(0, scale)
		equalTo(t, errors.Is(err, ErrDecimalBudget), true)
		_, err = DecimalFromBigInt(big.NewInt(0), scale)
		equalTo(t, errors.Is(err, ErrDecimalBudget), true)
	}
	_, err = DecimalFromBigInt(nil, 0)
	equalTo(t, errors.Is(err, ErrDecimalSyntax), true)
	_, err = DecimalFromBigInt(pow10(MaxDecimalDigits), 0)
	equalTo(t, errors.Is(err, ErrDecimalBudget), true)
	_, err = DecimalFromBigInt(pow10(MaxDecimalDigits+100), 0)
	equalTo(t, errors.Is(err, ErrDecimalBudget), true)
}

func TestDecimalArithmetic(t *testing.T) {
	for _, tc := range []struct {
		a, b, add, sub, mul string
	}{
		{"1.20", "2.3", "3.50", "-1.10", "2.760"},
		{"-2", "1.1", "-0.9", "-3.1", "-2.2"},
		{"2.50", "0", "2.50", "2.50", "0.00"},
		{"-4", "0.00", "-4.00", "-4.00", "0.00"},
		{"9223372036854775807", "1", "9223372036854775808", "9223372036854775806", "9223372036854775807"},
		{"-9223372036854775808", "1", "-9223372036854775807", "-9223372036854775809", "-9223372036854775808"},
		{"9223372036854775807", "-1", "9223372036854775806", "9223372036854775808", "-9223372036854775807"},
		{"-9223372036854775808", "-1", "-9223372036854775809", "-9223372036854775807", "9223372036854775808"},
		{"-9223372036854775808", "-9223372036854775808", "-18446744073709551616", "0", "85070591730234615865843651857942052864"},
		{"-922337203685477580.8", "0", "-922337203685477580.8", "-922337203685477580.8", "0.0"},
		{"1234567890123456789012345678901234567890", "2", "1234567890123456789012345678901234567892", "1234567890123456789012345678901234567888", "2469135780246913578024691357802469135780"},
	} {
		a, b := MustParseDecimal(tc.a), MustParseDecimal(tc.b)
		for _, op := range []struct {
			f    func(Decimal) (Decimal, error)
			want string
		}{{a.Add, tc.add}, {a.Sub, tc.sub}, {a.Mul, tc.mul}} {
			out, err := op.f(b)
			requireOK(t, err)
			equalTo(t, out.String(), op.want)
			if out.IsZero() {
				equalTo(t, out.kind, decInt64)
				equalTo(t, out.neg, false)
			}
		}
	}
	for _, s := range []string{"-9223372036854775808", "9223372036854775808", "-18446744073709551616", "-0.00", "1.25", "3402823669209384634633746074317682114550"} {
		d := MustParseDecimal(s)
		equalTo(t, d.Neg().Neg().String(), d.String())
		equalTo(t, d.Abs().Sign(), max(d.Sign(), -d.Sign()))
		equalTo(t, d.Cmp(d.Neg()), d.Sign())
	}
	for input, want := range map[string]string{
		"0.000": "0", "1.200": "1.2", "130.0000": "130", "123.456": "123.456",
		"1234567890123456789012345678901234567890.000": "1234567890123456789012345678901234567890",
		"922337203685477580.700":                       "922337203685477580.7",
	} {
		a := MustParseDecimal(input)
		b := a.Normalize()
		equalTo(t, b.String(), want)
		equalTo(t, a.Equal(b), true)
	}
	equalTo(t, MustParseDecimal("-0.00").Equal(Decimal{}), true)
	equalTo(t, MustParseDecimal("1.20").Equal(MustParseDecimal("1.2")), true)
	equalTo(t, MustParseDecimal("99999999999999999999.01").Cmp(MustParseDecimal("99999999999999999999.02")), -1)
	out, err := MustParseDecimal("1").Add(MustParseDecimal("1e-20"))
	requireOK(t, err)
	equalTo(t, out.String(), "1.00000000000000000001")
	out, err = MustParseDecimal("922337203685477580").Add(MustParseDecimal(".8"))
	requireOK(t, err)
	equalTo(t, out.String(), "922337203685477580.8")
	out, err = MustParseDecimal("-1152921504606846976").Add(MustParseDecimal(".0"))
	requireOK(t, err)
	equalTo(t, out.String(), "-1152921504606846976.0")
	out, err = MustParseDecimal("-100").Add(MustParseDecimal(".2"))
	requireOK(t, err)
	equalTo(t, out.String(), "-99.8")
	_, err = MustParseDecimal("1e-4096").Mul(MustParseDecimal(".1"))
	equalTo(t, errors.Is(err, ErrDecimalBudget), true)
	for _, op := range []func(Decimal) (Decimal, error){
		MustParseDecimal("1e4095").Add, MustParseDecimal("-1e4095").Sub, MustParseDecimal("1e4095").Mul,
	} {
		_, err = op(MustParseDecimal("1.1"))
		equalTo(t, errors.Is(err, ErrDecimalBudget), true)
	}
}

func TestDecimalRounding(t *testing.T) {
	for _, tc := range []struct {
		s    string
		want [5]string
	}{
		{"-1.25", [5]string{"-1.3", "-1.2", "-1.2", "-1.3", "-1.2"}},
		{"1.25", [5]string{"1.3", "1.2", "1.2", "1.2", "1.3"}},
		{"-1.35", [5]string{"-1.4", "-1.4", "-1.3", "-1.4", "-1.3"}},
		{"1.35", [5]string{"1.4", "1.4", "1.3", "1.3", "1.4"}},
		{"-1.24", [5]string{"-1.2", "-1.2", "-1.2", "-1.3", "-1.2"}},
		{"0.06", [5]string{"0.1", "0.1", "0.0", "0.0", "0.1"}},
		{"-0.01", [5]string{"0.0", "0.0", "0.0", "-0.1", "0.0"}},
	} {
		d := MustParseDecimal(tc.s)
		for i, want := range tc.want {
			mode := RoundingMode(i)
			if mode.String() == "" {
				t.Fatal("missing rounding name")
			}
			out, err := d.Quantize(1, mode)
			requireOK(t, err)
			equalTo(t, out.String(), want)
			out, err = d.Quo(MustParseDecimal("1"), 1, mode)
			requireOK(t, err)
			equalTo(t, out.String(), want)
		}
		_, err := d.Quantize(1, RoundExact)
		equalTo(t, errors.Is(err, ErrDecimalInexact), true)
	}
	for _, tc := range []struct {
		a, b string
		p    int32
		m    RoundingMode
		want string
	}{
		{"1", "8", 3, RoundExact, "0.125"},
		{"1", "8", 2, RoundHalfEven, "0.12"},
		{"5", "-4", 1, RoundHalfAwayFromZero, "-1.3"},
		{"1.00", "2", 0, RoundCeil, "1"},
		{"1.00", "2.00", 1, RoundExact, "0.5"},
		{"0.00", "-2", 3, RoundExact, "0.000"},
	} {
		out, err := MustParseDecimal(tc.a).Quo(MustParseDecimal(tc.b), tc.p, tc.m)
		requireOK(t, err)
		equalTo(t, out.String(), tc.want)
	}
	for _, tc := range []struct {
		s    string
		p    int32
		want string
	}{
		{"1.20", 1, "1.2"}, {"1.20", 2, "1.20"}, {"1.20", 3, "1.200"},
		{"-0.00", 3, "0.000"}, {"0.000", 2, "0.00"},
		{"9223372036854775807", 1, "9223372036854775807.0"},
	} {
		out, err := MustParseDecimal(tc.s).Quantize(tc.p, RoundExact)
		requireOK(t, err)
		equalTo(t, out.String(), tc.want)
	}
	x := MustParseDecimal("1")
	for _, err := range []error{
		errOnly(x.Quo(Decimal{}, 1, RoundExact)), errOnly(x.Quo(x, -1, RoundExact)),
		errOnly(x.Quo(x, 1, 99)), errOnly(x.Quantize(-1, RoundExact)), errOnly(x.Quantize(1, 99)),
	} {
		requireError(t, err)
	}
	equalTo(t, RoundingMode(99).String(), "RoundingMode(99)")
}

func errOnly[T any](_ T, err error) error { return err }

func TestDecimalCodecs(t *testing.T) {
	d := MustParseDecimal("1.250")
	for _, s := range []string{"1.250", `"1.250"`, `"1.25\u0030"`, "1250e-3"} {
		requireOK(t, d.UnmarshalJSON([]byte(s)))
		equalTo(t, d.String(), "1.250")
	}
	for _, s := range []string{"null", "true", "[]", "{}", "+1", ".5", "01", "1.", "1e", `" 1"`, `"1" trailing`, "1 2", " 1", "1\n", `"\ud800"`} {
		requireError(t, d.UnmarshalJSON([]byte(s)))
		equalTo(t, d.String(), "1.250")
	}
	requireError(t, d.UnmarshalJSON(bytes.Repeat([]byte{'9'}, 6*MaxDecimalInput+3)))
	requireError(t, d.UnmarshalJSON(bytes.Repeat([]byte{'9'}, MaxDecimalInput+1)))
	requireError(t, d.UnmarshalText(bytes.Repeat([]byte{'9'}, MaxDecimalInput+1)))
	requireOK(t, d.UnmarshalText([]byte("-1.250")))
	raw, err := d.MarshalText()
	requireOK(t, err)
	equalTo(t, string(raw), "-1.250")
	raw, err = d.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `"-1.250"`)
	val, err := d.SQLValue()
	requireOK(t, err)
	equalTo(t, val, any("-1.250"))
	for _, src := range []any{"1.250", []byte("1.250"), MustParseDecimal("1.250"), new(MustParseDecimal("1.250"))} {
		requireOK(t, d.Scan(src))
		equalTo(t, d.String(), "1.250")
	}
	for _, src := range []any{int(5), int8(5), int16(5), int32(5), int64(5), uint(5), uint8(5), uint16(5), uint32(5), uint64(5)} {
		requireOK(t, d.Scan(src))
		equalTo(t, d.String(), "5")
	}
	requireOK(t, d.Scan(uint64(math.MaxUint64)))
	equalTo(t, d.String(), "18446744073709551615")
	for _, src := range []any{float32(1), float64(1), nil, (*Decimal)(nil), true} {
		requireError(t, d.Scan(src))
		equalTo(t, d.String(), "18446744073709551615")
	}

	for _, tc := range []struct{ p, width uint8 }{{1, 4}, {9, 4}, {10, 8}, {18, 8}, {19, 16}, {38, 16}, {39, 32}, {76, 32}} {
		s, err := NewDecimalSpec(tc.p, 1)
		requireOK(t, err)
		width, err := s.ByteWidth()
		requireOK(t, err)
		equalTo(t, width, int(tc.width))
		for _, v := range []Decimal{MustParseDecimal("-.2"), MustParseDecimal("0"), MustParseDecimal("0.200"), MustParseDecimal(strings.Repeat("9", int(tc.p)) + "e-1")} {
			wire, err := s.AppendBinary([]byte{1}, v)
			requireOK(t, err)
			equalTo(t, len(wire), width+1)
			equalTo(t, wire[0], 1)
			if v.Sign() < 0 && !bytes.Equal(wire[1:], append([]byte{0xfe}, bytes.Repeat([]byte{0xff}, width-1)...)) {
				t.Fatalf("negative little-endian fixture: %x", wire)
			}
			out, n, err := s.ReadBinary(append(wire[1:], 0xaa))
			requireOK(t, err)
			equalTo(t, n, width)
			equalTo(t, out.Equal(v), true)
			equalTo(t, out.Scale(), 1)
			_, n, err = s.ReadBinary(wire[1:width])
			equalTo(t, n, 0)
			requireError(t, err)
		}
		for _, sign := range []int64{-1, 1} {
			o := new(big.Int).Mul(pow10(int32(tc.p)), big.NewInt(sign))
			out, n, err := s.ReadBinary(appendSignedLE(nil, o, width))
			requireOK(t, err)
			equalTo(t, n, width)
			equalTo(t, out.Coefficient().Cmp(o), 0)
			equalTo(t, out.Scale(), 1)
			v, err := DecimalFromBigInt(o, 1)
			requireOK(t, err)
			dst, err := s.AppendBinary([]byte{1, 2}, v)
			requireError(t, err)
			equalTo(t, string(dst), "\x01\x02")
		}
	}
	// ClickHouse server arithmetic (sum(Decimal(38,18)), +, WITH TOTALS) can emit
	// full signed 128-bit values exceeding 10^38 - 1 on the wire.
	spec38 := DecimalSpec{Precision: 38, Scale: 18}
	maxI128 := MustParseInt128("170141183460469231731687303715884105727")
	minI128 := MustParseInt128("-170141183460469231731687303715884105728")
	for _, tc := range []struct {
		raw  Int128
		want string
	}{
		{maxI128, "170141183460469231731.687303715884105727"},
		{minI128, "-170141183460469231731.687303715884105728"},
	} {
		wire, err := tc.raw.AppendBinary(nil)
		requireOK(t, err)
		got, n, err := spec38.ReadBinary(wire)
		requireOK(t, err)
		equalTo(t, n, 16)
		equalTo(t, got.String(), tc.want)
	}
	for _, s := range []DecimalSpec{{0, 0}, {77, 0}, {1, 2}} {
		requireError(t, errOnly(NewDecimalSpec(s.Precision, s.Scale)))
		requireError(t, errOnly(s.AppendBinary(nil, d)))
		_, _, err := s.ReadBinary(nil)
		requireError(t, err)
	}
	_, err = (DecimalSpec{9, 1}).AppendBinary(nil, MustParseDecimal("1.25"))
	equalTo(t, errors.Is(err, ErrDecimalInexact), true)
}

func TestDecimalConcurrentOwnership(t *testing.T) {
	const spelling = "123456789012345678901234567890123456789012345678901234567890.000"
	coef := MustParseDecimal(spelling).Coefficient()
	d, err := DecimalFromBigInt(coef, 3)
	requireOK(t, err)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				d.Coefficient().SetInt64(1)
				out, err := d.Add(d.Neg())
				if err != nil || out.String() != "0.000" || d.String() != spelling {
					t.Errorf("shared decimal changed: %s, %s, %v", d, out, err)
					return
				}
			}
		})
	}
	coef.SetInt64(123)
	wg.Wait()
}
