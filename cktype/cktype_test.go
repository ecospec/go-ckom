package cktype_test

import (
	jsonv2 "encoding/json/v2"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func TestDecimalCoreAndBinary(t *testing.T) {
	a := cktype.MustParseDecimal("12345.6789")
	b := cktype.MustParseDecimal("-2345.6701")
	sum, err := a.Add(b)
	if err != nil || sum.String() != "10000.0088" {
		t.Fatalf("Add = (%s, %v)", sum, err)
	}
	diff, err := a.Sub(b)
	if err != nil || diff.String() != "14691.3490" {
		t.Fatalf("Sub = (%s, %v)", diff, err)
	}
	prod, err := cktype.MustParseDecimal("1.25").Mul(cktype.MustParseDecimal("4.0"))
	if err != nil || prod.String() != "5.000" {
		t.Fatalf("Mul = (%s, %v)", prod, err)
	}
	quot, err := cktype.MustParseDecimal("10").Quo(cktype.MustParseDecimal("3"), 4, cktype.RoundHalfEven)
	if err != nil || quot.String() != "3.3333" {
		t.Fatalf("Quo = (%s, %v)", quot, err)
	}
	spec, err := cktype.NewDecimalSpec(18, 4)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := spec.AppendBinary(nil, a)
	if err != nil || len(raw) != 8 {
		t.Fatalf("AppendBinary = (%d, %v)", len(raw), err)
	}
	back, n, err := spec.ReadBinary(raw)
	if err != nil || n != 8 || !back.Equal(a) {
		t.Fatalf("ReadBinary = (%s, %d, %v)", back, n, err)
	}
	if coef, err := spec.Int64(a); err != nil || coef != 123456789 {
		t.Fatalf("spec.Int64 = (%d, %v)", coef, err)
	}
	if !spec.FromInt64(123456789).Equal(a) {
		t.Fatal("spec.FromInt64 mismatch")
	}
	if d, err := cktype.ParseDecimalStrict("12.3", 10, 2); err != nil || d.String() != "12.30" {
		t.Fatalf("ParseDecimalStrict = (%s, %v)", d, err)
	}
	if _, err := cktype.ParseDecimalStrict("12.345", 10, 2); err == nil {
		t.Fatal("expected ParseDecimalStrict scale error")
	}
	if _, err := cktype.DecimalFromUnscaledInt64(999, 2, 0); err == nil {
		t.Fatal("expected bounds overflow")
	}
	if _, err := cktype.DecimalFromUnscaledBigInt(big.NewInt(42), 5, 2); err != nil {
		t.Fatalf("DecimalFromUnscaledBigInt: %v", err)
	}
}

func TestWideIntsUUIDBFloat16Interval(t *testing.T) {
	i128 := cktype.MustParseInt128("-170141183460469231731687303715884105728")
	if i128.String() != "-170141183460469231731687303715884105728" {
		t.Fatalf("Int128 = %s", i128)
	}
	u256 := cktype.MustParseUInt256("1234567890123456789012345678901234567890")
	raw, _ := u256.AppendBinary(nil)
	gotU256, n, err := cktype.ReadUInt256Binary(raw)
	if err != nil || n != 32 || gotU256 != u256 {
		t.Fatalf("UInt256 roundtrip = (%s, %d, %v)", gotU256, n, err)
	}
	u := cktype.MustParseUUID("01234567-89ab-cdef-0123-456789abcdef")
	ub := u.AppendClickHouseBinary(nil)
	if got, n, err := cktype.ReadUUIDClickHouseBinary(ub); err != nil || n != 16 || got != u {
		t.Fatalf("UUID roundtrip = (%s, %d, %v)", got, n, err)
	}
	bf := cktype.BFloat16FromFloat32(3.5)
	if bf.Float32() != 3.5 || cktype.BFloat16FromFloat32(float32(math.Inf(1))).IsInf(1) != true {
		t.Fatalf("BFloat16 = %v", bf)
	}
	iv, err := cktype.NewInterval(5, cktype.Day)
	if err != nil || iv.Int64() != 5 || iv.Unit() != cktype.Day {
		t.Fatalf("Interval = (%v, %v)", iv, err)
	}
}

func TestTemporalAndTicks64(t *testing.T) {
	d := cktype.MustParseDate("2025-01-02")
	if d.String() != "2025-01-02" {
		t.Fatalf("Date = %s", d)
	}
	d32 := cktype.MustParseDate32("1900-01-01")
	if d32.String() != "1900-01-01" {
		t.Fatalf("Date32 = %s", d32)
	}
	ts := time.Date(2026, 6, 15, 12, 30, 45, 123_000_000, time.UTC)
	tk, err := cktype.Ticks64FromTime(ts, 3, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	back, err := tk.Time()
	if err != nil || !back.Equal(ts) {
		t.Fatalf("Ticks64 roundtrip = (%v, %v)", back, err)
	}
	if s, err := cktype.FormatTime64Param(ts, 3, "UTC"); err != nil || s != "2026-06-15 12:30:45.123" {
		t.Fatalf("FormatTime64Param = (%q, %v)", s, err)
	}
	var scanned cktype.Ticks64
	if err := scanned.Scan("2026-06-15 12:30:45.123"); err != nil || scanned.Ticks != tk.Ticks {
		t.Fatalf("Ticks64.Scan = (%+v, %v)", scanned, err)
	}
	t64, err := cktype.ParseTime64("-12:34:56.789", 3)
	if err != nil || t64.String() != "-12:34:56.789" {
		t.Fatalf("Time64 = (%s, %v)", t64, err)
	}
}

func TestNullableOptionJSONAndComposites(t *testing.T) {
	var nul cktype.Nullable[int64]
	if err := jsonv2.Unmarshal([]byte("42"), &nul); err != nil || !nul.Valid || nul.Val != 42 {
		t.Fatalf("Nullable JSON = (%+v, %v)", nul, err)
	}
	var opt cktype.Option[string]
	if !opt.IsUnset() || !opt.IsZero() {
		t.Fatal("zero Option must be Unset")
	}
	if err := opt.Scan(nil); err != nil || !opt.IsNull() {
		t.Fatalf("Option.Scan(nil) = (%+v, %v)", opt, err)
	}
	if err := opt.Scan("hi"); err != nil || !opt.IsPresent() {
		t.Fatalf("Option.Scan(hi) = (%+v, %v)", opt, err)
	}
	if got, ok := opt.Get(); !ok || got != "hi" {
		t.Fatalf("Option.Get = (%q, %v)", got, ok)
	}
	doc, err := cktype.ParseJSONDoc([]byte(`{"a":1,"b":"x"}`))
	if err != nil || string(doc.Bytes()) != `{"a":1,"b":"x"}` {
		t.Fatalf("JSONDoc = (%q, %v)", doc.Bytes(), err)
	}
	v, err := cktype.NewVariant("Int64", int64(7))
	if err != nil || v.Type() != "Int64" {
		t.Fatalf("Variant = (%+v, %v)", v, err)
	}
	dyn, err := cktype.NewDynamic("String", "abc")
	if err != nil || dyn.Type() != "String" {
		t.Fatalf("Dynamic = (%+v, %v)", dyn, err)
	}
	g, err := cktype.NewGeometry(cktype.Point{1.5, 2.5})
	if err != nil || g.Type() != "Point" {
		t.Fatalf("Geometry = (%+v, %v)", g, err)
	}
	qb, err := cktype.NewQBit([]float32{1, 2, 3, 4})
	if err != nil || qb.Dim() != 4 {
		t.Fatalf("QBit = (%+v, %v)", qb, err)
	}
}
