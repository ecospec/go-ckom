package cktype_test

import (
	jsonv2 "encoding/json/v2"
	"math/big"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func TestDecimalTemporalWideAndComposites(t *testing.T) {
	a, b := cktype.MustParseDecimal("12345.6789"), cktype.MustParseDecimal("-2345.6701")
	sum, err1 := a.Add(b)
	diff, err2 := a.Sub(b)
	prod, err3 := cktype.MustParseDecimal("1.25").Mul(cktype.MustParseDecimal("4.0"))
	quot, err4 := cktype.MustParseDecimal("10").Quo(cktype.MustParseDecimal("3"), 4, cktype.RoundHalfEven)
	spec, err5 := cktype.NewDecimalSpec(18, 4)
	raw, err6 := spec.AppendBinary(nil, a)
	if err1 != nil || sum.String() != "10000.0088" || err2 != nil || diff.String() != "14691.3490" ||
		err3 != nil || prod.String() != "5.000" || err4 != nil || quot.String() != "3.3333" ||
		err5 != nil || err6 != nil || len(raw) != 8 {
		t.Fatalf("Decimal math/binary failed: %v %v %v %v %v %v", err1, err2, err3, err4, err5, err6)
	}
	if _, err := cktype.DecimalFromUnscaledInt64(999, 2, 0); err == nil {
		t.Fatal("expected bounds overflow")
	}
	if _, err := cktype.DecimalFromUnscaledBigInt(big.NewInt(42), 5, 2); err != nil {
		t.Fatalf("DecimalFromUnscaledBigInt: %v", err)
	}

	i128 := cktype.MustParseInt128("-170141183460469231731687303715884105728")
	u256 := cktype.MustParseUInt256("1234567890123456789012345678901234567890")
	u := cktype.MustParseUUID("01234567-89ab-cdef-0123-456789abcdef")
	bf := cktype.BFloat16FromFloat32(3.5)
	iv, err := cktype.NewInterval(5, cktype.Day)
	if err != nil || i128.String() != "-170141183460469231731687303715884105728" ||
		u256.String() != "1234567890123456789012345678901234567890" || u.String() != "01234567-89ab-cdef-0123-456789abcdef" ||
		bf.Float32() != 3.5 || iv.Int64() != 5 {
		t.Fatal("wide/uuid/bf16/interval mismatch")
	}

	ts := time.Date(2026, 6, 15, 12, 30, 45, 123_000_000, time.UTC)
	tk, err1 := cktype.Ticks64FromTime(ts, 3, "UTC")
	back, err2 := tk.Time()
	param, err3 := cktype.FormatTime64Param(ts, 3, "UTC")
	var scanned cktype.Ticks64
	if err1 != nil || err2 != nil || err3 != nil || !back.Equal(ts) || param != "2026-06-15 12:30:45.123" ||
		scanned.Scan("2026-06-15 12:30:45.123") != nil || scanned.Ticks != tk.Ticks ||
		cktype.MustParseDate("2025-01-02").String() != "2025-01-02" || cktype.MustParseDate32("1900-01-01").String() != "1900-01-01" {
		t.Fatal("temporal mismatch")
	}

	var nul cktype.Nullable[int64]
	if err := jsonv2.Unmarshal([]byte("42"), &nul); err != nil || !nul.Valid || nul.Val != 42 || !cktype.Null[string]().IsNull() || cktype.Some("hi").Or("x") != "hi" {
		t.Fatalf("Nullable failed: %+v %v", nul, err)
	}
	doc, e1 := cktype.ParseJSONDoc([]byte(`{"a":1,"b":"x"}`))
	v, e2 := cktype.NewVariant("Int64", int64(7))
	dyn, e3 := cktype.NewDynamic("String", "abc")
	qb, e4 := cktype.NewQBit([]float32{1, 2, 3, 4})
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil ||
		string(doc.Bytes()) != `{"a":1,"b":"x"}` || v.Type() != "Int64" || dyn.Type() != "String" || qb.Dim() != 4 {
		t.Fatalf("composites failed: %v %v %v %v", e1, e2, e3, e4)
	}
	var sDoc cktype.JSONDoc
	var sVar cktype.Variant
	var sDyn cktype.Dynamic
	if err := sDoc.Scan(map[string]any{"k": "v"}); err != nil || sDoc.String() != `{"k":"v"}` {
		t.Fatalf("JSONDoc.Scan map: %v %s", err, sDoc)
	}
	if err := sVar.Scan(mockDriverVariant{typ: "Int64", val: int64(99)}); err != nil || sVar.Type() != "Int64" || sVar.Value() != int64(99) {
		t.Fatalf("Variant.Scan: %v %+v", err, sVar)
	}
	if err := sDyn.Scan(mockDriverVariant{nilVal: true}); err != nil || !sDyn.IsNull() {
		t.Fatalf("Dynamic.Scan nil: %v %+v", err, sDyn)
	}
}

type mockDriverVariant struct {
	typ    string
	val    any
	nilVal bool
}

func (m mockDriverVariant) Nil() bool    { return m.nilVal }
func (m mockDriverVariant) Type() string { return m.typ }
func (m mockDriverVariant) Any() any     { return m.val }
