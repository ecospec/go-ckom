package cktype

import (
	"math"
	"math/big"
	"testing"
	"time"
)

func TestNullableTwoStateSemantics(t *testing.T) {
	n := NullValue[string]()
	if n.Valid || !n.IsNull() {
		t.Fatalf("expected NULL, got %+v", n)
	}
	if n.Or("fallback") != "fallback" {
		t.Fatalf("expected fallback")
	}
	if n.Ptr() != nil {
		t.Fatalf("expected nil pointer")
	}
	if sv, err := n.SQLValue(); err != nil || sv != nil {
		t.Fatalf("expected nil SQLValue, got %v, %v", sv, err)
	}

	s := SomeNullable("ok")
	if !s.Valid || s.IsNull() || s.Val != "ok" {
		t.Fatalf("expected valid value, got %+v", s)
	}
	if v, ok := s.Get(); !ok || v != "ok" {
		t.Fatalf("unexpected Get: %q, %v", v, ok)
	}
	if p := s.Ptr(); p == nil || *p != "ok" {
		t.Fatalf("unexpected Ptr: %v", p)
	}
	if opt := s.Optional(); !opt.IsPresent() {
		t.Fatalf("expected Present Optional")
	}
	if opt := n.Optional(); !opt.IsNull() {
		t.Fatalf("expected Null Optional")
	}

	// Scan structurally satisfies sql.Scanner without importing database/sql.
	var scanned Nullable[Decimal]
	var _ interface{ Scan(any) error } = &scanned
	if err := scanned.Scan("123.450"); err != nil {
		t.Fatalf("Scan decimal: %v", err)
	}
	if !scanned.Valid || scanned.Val.String() != "123.450" {
		t.Fatalf("unexpected scanned value: %+v", scanned)
	}
	if err := scanned.Scan(nil); err != nil {
		t.Fatalf("Scan nil: %v", err)
	}
	if scanned.Valid {
		t.Fatalf("expected NULL after Scan(nil)")
	}
}

func TestDecimalStrictAndUnscaledConstructors(t *testing.T) {
	// Strict parsing rejects silent fractional truncation.
	if _, err := ParseDecimalStrict("1.234", 10, 2); err == nil {
		t.Fatalf("expected error on excess fractional digits")
	}
	// Precision overflow rejected.
	if _, err := DecimalFromUnscaledInt64(1_000_000_000, 9, 2); err == nil {
		t.Fatalf("expected precision overflow error for 10-digit value in Decimal(9,2)")
	}
	if _, err := DecimalFromUnscaledInt64(math.MinInt64, 18, 2); err == nil {
		t.Fatalf("expected precision overflow error for MinInt64 in Decimal(18,2)")
	}
	d, err := DecimalFromUnscaledInt64(12345, 10, 2)
	if err != nil || d.String() != "123.45" {
		t.Fatalf("unexpected DecimalFromUnscaledInt64: %v, %v", d, err)
	}

	// Inline 2-limb Int128 Decimal(38,18) > $9.23 (exceeds int64) with zero *big.Int heap spill.
	i128 := MustParseInt128("123456789012345678901234567890")
	d128, err := DecimalFromUnscaledInt128(i128, 38, 18)
	if err != nil {
		t.Fatalf("DecimalFromUnscaledInt128: %v", err)
	}
	if d128.kind != decInt128 || d128.large != nil {
		t.Fatalf("expected inline decInt128 without heap *big.Int, got kind=%d large=%v", d128.kind, d128.large)
	}
	if got, want := d128.String(), "123456789012.345678901234567890"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	bi, _ := new(big.Int).SetString("-99999999999999999999999999999999999999", 10)
	dBig, err := DecimalFromUnscaledBigInt(bi, 38, 18)
	if err != nil {
		t.Fatalf("DecimalFromUnscaledBigInt: %v", err)
	}
	if got := dBig.String(); got != "-99999999999999999999.999999999999999999" {
		t.Fatalf("unexpected big decimal: %s", got)
	}
}

func TestTicks64AndDateTime64TimeBoundsWithoutUnixNano(t *testing.T) {
	// Zero time.Time rejected.
	if err := ValidateDateTime64Time(time.Time{}); err == nil {
		t.Fatalf("expected error for zero time.Time")
	}
	// Pre-1900 rejected.
	if err := ValidateDateTime64Time(time.Date(1899, 12, 31, 23, 59, 59, 0, time.UTC)); err == nil {
		t.Fatalf("expected error for pre-1900 timestamp")
	}
	// Post-2299 rejected.
	if err := ValidateDateTime64Time(time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Fatalf("expected error for post-2299 timestamp")
	}
	// Post-2262 (where time.Time.UnixNano overflows!) MUST succeed cleanly for DateTime64(3) and DateTime64(6).
	y2280 := time.Date(2280, 6, 15, 12, 34, 56, 789_000_000, time.UTC)
	ticks, err := Ticks64FromTime(y2280, 3, "UTC")
	if err != nil {
		t.Fatalf("Ticks64FromTime year 2280: %v", err)
	}
	rt, err := ticks.Time()
	if err != nil || !rt.Equal(y2280) {
		t.Fatalf("roundtrip year 2280 mismatch: got %v (%v), want %v", rt, err, y2280)
	}
	formatted, err := FormatTime64Param(y2280, 3, "UTC")
	if err != nil || formatted != "2280-06-15 12:34:56.789" {
		t.Fatalf("FormatTime64Param year 2280: got %q, err=%v", formatted, err)
	}
	// DateTime64(9) in year 2280 explicitly reports int64 overflow instead of silent wrap.
	if _, err := Ticks64FromTime(y2280, 9, "UTC"); err == nil {
		t.Fatalf("expected int64 overflow error for DateTime64(9) in year 2280")
	}

	// Ticks64.Scan and SQLValue support nil, Ticks64, DateTime64, time.Time, and canonical strings.
	var scanned Ticks64
	var _ interface{ Scan(any) error } = &scanned
	if err := scanned.Scan(ticks); err != nil || scanned != ticks {
		t.Fatalf("Scan(Ticks64) = %+v, %v", scanned, err)
	}
	if sv, err := scanned.SQLValue(); err != nil || sv != "2280-06-15 12:34:56.789" {
		t.Fatalf("SQLValue = %v, %v", sv, err)
	}
	dt64 := MustParseDateTime64("2025-03-04 05:06:07.123456", 6)
	if err := scanned.Scan(dt64); err != nil || scanned.Precision != 6 || scanned.Ticks != dt64.Ticks() {
		t.Fatalf("Scan(DateTime64) = %+v, %v", scanned, err)
	}
	if err := scanned.Scan(nil); err != nil || scanned != (Ticks64{}) {
		t.Fatalf("Scan(nil) = %+v, %v", scanned, err)
	}
	tmNano := time.Date(2025, 3, 4, 5, 6, 7, 123_456_789, time.UTC)
	if err := scanned.Scan(tmNano); err != nil || scanned.Precision != 9 {
		t.Fatalf("Scan(time.Time nano) = %+v, %v", scanned, err)
	}
	if rt, err := scanned.Time(); err != nil || !rt.Equal(tmNano) {
		t.Fatalf("Time() nano mismatch: %v (%v)", rt, err)
	}
	// Pre-configured precision is preserved on time.Time scan.
	preset := Ticks64{Precision: 3, TZ: "UTC"}
	if err := preset.Scan(tmNano); err != nil || preset.Precision != 3 {
		t.Fatalf("Scan(time.Time preset prec=3) = %+v, %v", preset, err)
	}
	if sv, err := preset.SQLValue(); err != nil || sv != "2025-03-04 05:06:07.123" {
		t.Fatalf("SQLValue preset prec=3 = %v, %v", sv, err)
	}
	var fromStr Ticks64
	if err := fromStr.Scan("2025-03-04 05:06:07.123456"); err != nil || fromStr.Precision != 6 {
		t.Fatalf("Scan(string) = %+v, %v", fromStr, err)
	}
	if sv, err := fromStr.SQLValue(); err != nil || sv != "2025-03-04 05:06:07.123456" {
		t.Fatalf("SQLValue from string = %v, %v", sv, err)
	}
	if err := fromStr.Scan(12345); err == nil {
		t.Fatalf("expected error scanning int into Ticks64")
	}
}
