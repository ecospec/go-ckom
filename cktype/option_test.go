package cktype

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"math"
	"strings"
	"testing"
	"time"
)

func optionValue[T any](t *testing.T, o Option[T]) T {
	t.Helper()
	v, ok := o.Get()
	if !ok {
		t.Fatalf("option state %d lacks a value", o.State())
	}
	return v
}

func TestOptionJSON(t *testing.T) {
	type row struct {
		Omitted Option[int] `json:"omitted,omitzero"`
		Null    Option[int] `json:"null,omitzero"`
		Zero    Option[int] `json:"zero,omitzero"`
	}
	initial := row{None[int](), Null[int](), Some(0)}
	raw, err := jsonv2.Marshal(initial)
	requireOK(t, err)
	equalTo(t, string(raw), `{"null":null,"zero":0}`)
	var got row
	requireOK(t, jsonv2.Unmarshal(raw, &got))
	equalTo(t, got, initial)
	equalTo(t, got.Omitted.IsZero(), true)
	equalTo(t, got.Omitted.IsUnset(), true)
	equalTo(t, got.Omitted.State(), Unset)
	equalTo(t, got.Null.IsZero(), false)
	equalTo(t, got.Null.IsNull(), true)
	equalTo(t, got.Null.State(), NullState)
	equalTo(t, got.Zero.IsPresent(), true)
	equalTo(t, got.Zero.State(), Present)
	equalTo(t, optionValue(t, got.Zero), 0)
	_, ok := got.Null.Get()
	equalTo(t, ok, false)
	equalTo(t, OptFromPtr[int](nil), Null[int]())
	equalTo(t, OptFromPtr(new(3)), Some(3))

	for _, o := range []Option[int]{None[int](), Null[int](), Some(5)} {
		raw, err := o.MarshalJSON()
		if o.IsUnset() {
			requireError(t, err)
			requireError(t, errOnly(jsonv2.Marshal(o)))
			requireError(t, errOnly(jsonv2.Marshal([]Option[int]{o})))
			continue
		}
		requireOK(t, err)
		want := "5"
		if o.IsNull() {
			want = "null"
		}
		equalTo(t, string(raw), want)
		var dec Option[int]
		requireOK(t, dec.UnmarshalJSON(raw))
		equalTo(t, dec, o)
		var out bytes.Buffer
		requireOK(t, o.MarshalJSONTo(jsontext.NewEncoder(&out)))
		equalTo(t, strings.TrimSpace(out.String()), want)
	}
	requireError(t, errOnly(Some[*int](nil).MarshalJSON()))
	requireError(t, errOnly(Some[any](nil).MarshalJSON()))
	requireError(t, errOnly(Some[any]((*int)(nil)).MarshalJSON()))
	requireError(t, errOnly(jsonv2.Marshal(Some[*int](nil))))
	raw, err = jsonv2.Marshal(Some(new(0)))
	requireOK(t, err)
	equalTo(t, string(raw), "0")
	raw, err = Some(false).MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "false")
	raw, err = Some("").MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `""`)
	dec := Some(9)
	for _, bad := range []string{"nope", "null true", "[]", `"2"`, "0.1", "1 2"} {
		requireError(t, dec.UnmarshalJSON([]byte(bad)))
		equalTo(t, dec, Some(9))
	}
	for _, bad := range []string{"nox", `"wrong"`, "{"} {
		requireError(t, dec.UnmarshalJSONFrom(jsontext.NewDecoder(strings.NewReader(bad))))
		equalTo(t, dec, Some(9))
	}
	stream := jsontext.NewDecoder(strings.NewReader("null 17"))
	requireOK(t, dec.UnmarshalJSONFrom(stream))
	equalTo(t, dec, Null[int]())
	requireOK(t, dec.UnmarshalJSONFrom(stream))
	equalTo(t, dec, Some(17))
}

func TestOptionSQL(t *testing.T) {
	for _, o := range []Option[int]{None[int](), Null[int](), Some(7)} {
		v, err := o.SQLValue()
		switch o.State() {
		case Unset:
			requireError(t, err)
		case NullState:
			requireOK(t, err)
			equalTo(t, v, nil)
		case Present:
			requireOK(t, err)
			equalTo(t, v, any(int64(7)))
		}
	}
	requireError(t, errOnly(Some[*int](nil).SQLValue()))
	requireError(t, errOnly(Some[any](nil).SQLValue()))
	requireError(t, errOnly(Some(uint64(math.MaxUint64)).SQLValue()))
	v, err := Some(MustParseDecimal("1.200")).SQLValue()
	requireOK(t, err)
	equalTo(t, v, any("1.200"))

	d := Some(MustParseDecimal("1.200"))
	requireError(t, d.Scan(1.2))
	equalTo(t, optionValue(t, d).String(), "1.200")
	requireOK(t, d.Scan([]byte("2.500")))
	equalTo(t, optionValue(t, d).String(), "2.500")
	requireOK(t, d.Scan(nil))
	equalTo(t, d, Null[Decimal]())

	b := []byte("source")
	var ob Option[[]byte]
	requireOK(t, ob.Scan(b))
	b[0] = 'X'
	equalTo(t, string(optionValue(t, ob)), "source")
	requireOK(t, ob.Scan("text"))
	equalTo(t, string(optionValue(t, ob)), "text")
	requireOK(t, ob.Scan([]byte(nil)))
	equalTo(t, optionValue(t, ob) == nil, true)
	var anyOpt Option[any]
	requireOK(t, anyOpt.Scan(b))
	b[1] = 'X'
	equalTo(t, string(optionValue(t, anyOpt).([]byte)), "Xource")
	requireOK(t, anyOpt.Scan(time.Unix(0, 0)))
	equalTo(t, optionValue(t, anyOpt), any(time.Unix(0, 0)))
	requireError(t, anyOpt.Scan((*int)(nil)))
	requireError(t, anyOpt.Scan(map[string]any{}))
	type bytesAlias []byte
	var namedBytes Option[bytesAlias]
	requireOK(t, namedBytes.Scan(b))
	b[2] = 'X'
	equalTo(t, string(optionValue(t, namedBytes)), "XXurce")

	type signedByte int8
	var si Option[signedByte]
	for _, src := range []any{int64(127), uint8(127), []byte("127"), "127", float64(127), signedByte(127)} {
		requireOK(t, si.Scan(src))
		equalTo(t, optionValue(t, si), 127)
	}
	for _, src := range []any{int64(-129), uint16(128), int64(128), "bad", float64(127.1), math.Copysign(0, -1), math.NaN(), math.Inf(1), struct{}{}} {
		requireError(t, si.Scan(src))
		equalTo(t, optionValue(t, si), 127)
	}
	var ui Option[uint8]
	for _, src := range []any{uint16(255), int64(255), "255", float32(255)} {
		requireOK(t, ui.Scan(src))
		equalTo(t, optionValue(t, ui), 255)
	}
	for _, src := range []any{uint16(256), int64(-1), float64(1.1), "-1", float64(-1), true} {
		requireError(t, ui.Scan(src))
		equalTo(t, optionValue(t, ui), 255)
	}
	var f32 Option[float32]
	for _, src := range []any{float64(1.25), float32(1.25), "1.25", []byte("1.25")} {
		requireOK(t, f32.Scan(src))
		equalTo(t, optionValue(t, f32), 1.25)
	}
	requireOK(t, f32.Scan(uint16(127)))
	equalTo(t, optionValue(t, f32), 127)
	for _, src := range []any{math.MaxFloat64, uint64(1)<<48 | 1, float64(1.1), "bad"} {
		requireError(t, f32.Scan(src))
		equalTo(t, optionValue(t, f32), 127)
	}
	var f64 Option[float64]
	requireOK(t, f64.Scan(float32(1.1)))
	equalTo(t, optionValue(t, f64), float64(float32(1.1)))
	requireOK(t, f64.Scan(math.Inf(-1)))
	equalTo(t, math.IsInf(optionValue(t, f64), -1), true)
	type flag bool
	var obool Option[flag]
	for _, src := range []any{true, flag(true), []byte("true"), "1", int64(1)} {
		requireOK(t, obool.Scan(src))
		equalTo(t, optionValue(t, obool), true)
	}
	requireError(t, obool.Scan("maybe"))
	requireError(t, obool.Scan(2))
	type byteValue uint8
	var namedElements Option[[]byteValue]
	requireOK(t, namedElements.Scan([]byte{4, 5}))
	equalTo(t, optionValue(t, namedElements)[0], byteValue(4))
	var badType Option[complex128]
	requireError(t, badType.Scan("123"))
	var txt Option[string]
	requireOK(t, txt.Scan([]byte("source")))
	equalTo(t, optionValue(t, txt), "source")
	requireOK(t, txt.Scan(float32(1.125)))
	equalTo(t, optionValue(t, txt), "1.125")
}
