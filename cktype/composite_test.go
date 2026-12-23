package cktype

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"math"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestTaggedValues(t *testing.T) {
	const integer = "9007199254740993"
	v, err := NewVariant("Int64", int64(9007199254740993))
	requireOK(t, err)
	equalTo(t, v.Type(), "Int64")
	equalTo(t, v.Value(), any(int64(9007199254740993)))
	equalTo(t, v.String(), "Int64("+integer+")")
	equalTo(t, v.IsNull(), false)
	n, ok := VariantAs[int64](v, "Int64")
	equalTo(t, n, 9007199254740993)
	equalTo(t, ok, true)
	_, ok = VariantAs[int64](v, "UInt64")
	equalTo(t, ok, false)
	_, ok = VariantAs[uint64](v, "Int64")
	equalTo(t, ok, false)
	raw, err := v.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `{"type":"Int64","value":9007199254740993}`)
	var restored Variant
	requireOK(t, restored.UnmarshalJSON(raw))
	n, ok = VariantAs[int64](restored, "Int64")
	equalTo(t, n, 9007199254740993)
	equalTo(t, ok, true)
	equalTo(t, string(restored.Value().(jsontext.Value)), integer)
	_, ok = VariantAs[bool](restored, "Int64")
	equalTo(t, ok, false)
	restored.Value().(jsontext.Value)[0] = '!'
	equalTo(t, string(restored.Value().(jsontext.Value)), integer)
	for _, bad := range []string{
		"1", "[]", "x", `{}`, `{"type":"Int64"}`, `{"type":"Int64","value":null}`,
		`{"type":"","value":1}`, `{"type":"x","type":"x","value":1}`,
		`{"type":"x","value":1,"extra":true}`,
	} {
		requireError(t, restored.UnmarshalJSON([]byte(bad)))
		n, ok := VariantAs[int64](restored, "Int64")
		equalTo(t, n, 9007199254740993)
		equalTo(t, ok, true)
	}
	requireOK(t, restored.UnmarshalJSON([]byte(" null ")))
	equalTo(t, restored.IsNull(), true)
	equalTo(t, restored.String(), "NULL")
	equalTo(t, restored.Type(), "")
	equalTo(t, restored.Value(), nil)
	_, ok = VariantAs[any](restored, "")
	equalTo(t, ok, false)
	raw, err = NullVariant().MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "null")
	for _, name := range []string{"", " ", " Type", "Type ", "\xff"} {
		requireError(t, errOnly(NewVariant(name, 42)))
	}
	for _, payload := range []any{nil, (*int)(nil), jsontext.Value("bad"), jsontext.Value("null")} {
		requireError(t, errOnly(NewVariant("Type", payload)))
	}
	v, err = NewVariant("Type", make(chan int))
	requireOK(t, err)
	requireError(t, errOnly(v.MarshalJSON()))
	v, err = NewVariant("Type", NullVariant())
	requireOK(t, err)
	requireError(t, errOnly(v.MarshalJSON()))

	data := []byte{0x01, 0xff}
	d, err := NewDynamic("String", data)
	requireOK(t, err)
	data[0] = 0xf0
	b, ok := DynamicAs[[]byte](d, "String")
	equalTo(t, ok, true)
	equalTo(t, string(b), "\x01\xff")
	b[0] = 0xfa
	d.Value().([]byte)[1] = 0xfa
	equalTo(t, string(d.Value().([]byte)), "\x01\xff")
	equalTo(t, d.IsNull(), false)
	equalTo(t, d.Type(), "String")
	equalTo(t, d.String(), "String([1 255])")
	_, ok = DynamicAs[[]byte](d, "FixedString(2)")
	equalTo(t, ok, false)
	raw, err = d.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `{"type":"String","value":"Af8="}`)
	var got Dynamic
	requireOK(t, got.UnmarshalJSON(raw))
	b, ok = DynamicAs[[]byte](got, "String")
	equalTo(t, ok, true)
	equalTo(t, string(b), "\x01\xff")
	requireError(t, got.UnmarshalJSON([]byte(`{"value":1}`)))
	equalTo(t, got.Type(), "String")
	requireOK(t, got.UnmarshalJSON([]byte("null")))
	equalTo(t, got.IsNull(), true)
	equalTo(t, got.String(), "NULL")
	raw, err = NullDynamic().MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "null")
	requireError(t, errOnly(NewDynamic("", 42)))

	exact := jsontext.Value("1.00e+03")
	v, err = NewVariant("Decimal(10, 2)", exact)
	requireOK(t, err)
	exact[0] = '!'
	raw, err = v.MarshalJSON()
	requireOK(t, err)
	if !bytes.Contains(raw, []byte("1.00e+03")) {
		t.Fatalf("numeric spelling changed: %s", raw)
	}

	// Variant and Dynamic Scan / SQLValue round-trips.
	var sv Variant
	var _ interface{ Scan(any) error } = &sv
	requireOK(t, sv.Scan(v))
	svVal, err := sv.SQLValue()
	requireOK(t, err)
	requireOK(t, sv.Scan(svVal))
	equalTo(t, sv.Type(), "Decimal(10, 2)")
	requireOK(t, sv.Scan(nil))
	equalTo(t, sv.IsNull(), true)
	svNull, err := sv.SQLValue()
	requireOK(t, err)
	equalTo(t, svNull, nil)
	requireError(t, sv.Scan(123))

	var sd Dynamic
	var _ interface{ Scan(any) error } = &sd
	dStr, err := NewDynamic("String", "hello")
	requireOK(t, err)
	requireOK(t, sd.Scan(dStr))
	sdVal, err := sd.SQLValue()
	requireOK(t, err)
	equalTo(t, sdVal, any(`{"type":"String","value":"hello"}`))
	requireOK(t, sd.Scan(sdVal))
	sOut, ok := DynamicAs[string](sd, "String")
	equalTo(t, ok, true)
	equalTo(t, sOut, "hello")
	requireOK(t, sd.Scan(nil))
	equalTo(t, sd.IsNull(), true)
	sdNull, err := sd.SQLValue()
	requireOK(t, err)
	equalTo(t, sdNull, nil)
	requireError(t, sd.Scan(123))
}

func TestAggState(t *testing.T) {
	const sign = "AggregateFunction(uniqExact, UInt64)"
	raw := []byte{1, 2, 0xff}
	a, err := NewAggState[uint64](sign, raw)
	requireOK(t, err)
	raw[0] = 0xff
	a.Payload()[1] = 0xff
	equalTo(t, a.Signature(), sign)
	equalTo(t, a.Len(), 3)
	equalTo(t, a.IsZero(), false)
	equalTo(t, string(a.AppendPayload([]byte{'x'})), "x\x01\x02\xff")
	equalTo(t, a.String(), sign+" (3 bytes)")
	equalTo(t, a.Equal(a), true)
	equalTo(t, a.Equal(AggState[uint64]{}), false)
	equalTo(t, (AggState[uint64]{}).IsZero(), true)
	b, err := a.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(b), `{"signature":"AggregateFunction(uniqExact, UInt64)","payload":"AQL/"}`)
	var out AggState[uint64]
	requireOK(t, out.UnmarshalJSON(b))
	equalTo(t, a.Equal(out), true)
	for _, s := range []string{"{}", `{"signature":"x","payload":"**"}`, `{"signature":"x","payload":[]}`, `{"signature":"x","payload":"AQL/","bad":42}`, "[]"} {
		requireError(t, out.UnmarshalJSON([]byte(s)))
		equalTo(t, a.Equal(out), true)
	}
	other, err := NewAggState[uint64](sign, nil)
	requireOK(t, err)
	equalTo(t, other.IsZero(), false)
	equalTo(t, other.Len(), 0)
	equalTo(t, other.Equal(a), false)
	requireError(t, errOnly(NewAggState[uint64](" ", nil)))
	requireOK(t, out.UnmarshalJSON([]byte("null")))
	equalTo(t, out.IsZero(), true)
	b, err = out.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(b), "null")
}

func TestMapEntries(t *testing.T) {
	entries := []MapEntry[string, int]{{"foo", 1}, {"bar", 2}, {"foo", 3}}
	requireError(t, errOnly(EntriesToMap(entries, MapCollisionError)))
	requireError(t, errOnly(EntriesToMap(entries, 99)))
	first, err := EntriesToMap(entries, MapCollisionKeepFirst)
	requireOK(t, err)
	equalTo(t, first["foo"], 1)
	equalTo(t, first["bar"], 2)
	last, err := EntriesToMap(entries, MapCollisionKeepLast)
	requireOK(t, err)
	equalTo(t, last["foo"], 3)
	order := MapToEntries(last)
	if !reflect.DeepEqual(order, []MapEntry[string, int]{{"bar", 2}, {"foo", 3}}) {
		t.Fatalf("map order: %v", order)
	}
	_, err = EntriesToMap([]MapEntry[any, int]{{[]byte("bad"), 1}}, MapCollisionError)
	requireError(t, err)
	withNil, err := EntriesToMap([]MapEntry[any, int]{{nil, 1}}, MapCollisionError)
	requireOK(t, err)
	equalTo(t, withNil[nil], 1)
	floats := MapToEntries(map[float64]int{math.NaN(): 20, 2.0: 30, 1.0: 40})
	equalTo(t, math.IsNaN(floats[0].Key), true)
	equalTo(t, floats[0].Value, 20)
	equalTo(t, floats[1].Key, 1.0)
	equalTo(t, floats[2].Key, 2.0)
}

type geoValue interface {
	Validate() error
	SQLValue() (any, error)
	MarshalJSON() ([]byte, error)
}

type geoDestination interface {
	Scan(any) error
	UnmarshalJSON([]byte) error
}

func checkGeometry[T geoValue](t *testing.T, g T, want string, invalid T) {
	t.Helper()
	requireOK(t, g.Validate())
	requireError(t, invalid.Validate())
	raw, err := g.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), want)
	sqlValue, err := g.SQLValue()
	requireOK(t, err)
	equalTo(t, sqlValue, any(want))
	requireError(t, errOnly(invalid.MarshalJSON()))
	requireError(t, errOnly(invalid.SQLValue()))
	var out T
	ptr := any(&out).(geoDestination)
	requireOK(t, ptr.UnmarshalJSON(raw))
	for _, src := range []any{g, &g, raw, sqlValue} {
		requireOK(t, ptr.Scan(src))
		raw, err := out.MarshalJSON()
		requireOK(t, err)
		equalTo(t, string(raw), want)
	}
	for _, src := range []any{invalid, &invalid, nil, (*T)(nil), "null", "{}", []byte("[null]"), "[[null]]"} {
		requireError(t, ptr.Scan(src))
		raw, err := out.MarshalJSON()
		requireOK(t, err)
		equalTo(t, string(raw), want)
	}
}

func TestGeometry(t *testing.T) {
	p, err := NewPoint(1.25, -2.5)
	requireOK(t, err)
	bad := Point{math.NaN(), 1}
	requireError(t, errOnly(NewPoint(1, math.Inf(-1))))
	equalTo(t, p.X(), 1.25)
	equalTo(t, p.Y(), -2.5)
	equalTo(t, p.IsFinite(), true)
	equalTo(t, bad.IsFinite(), false)
	checkGeometry(t, p, "[1.25,-2.5]", bad)
	checkGeometry(t, Ring{p}, "[[1.25,-2.5]]", Ring{bad})
	checkGeometry(t, LineString{p}, "[[1.25,-2.5]]", LineString{bad})
	checkGeometry(t, MultiLineString{{p}}, "[[[1.25,-2.5]]]", MultiLineString{{bad}})
	checkGeometry(t, Polygon{{p}}, "[[[1.25,-2.5]]]", Polygon{{bad}})
	checkGeometry(t, MultiPolygon{{{p}}}, "[[[[1.25,-2.5]]]]", MultiPolygon{{{bad}}})
	checkGeometry(t, MultiPoint{p}, "[[1.25,-2.5]]", MultiPoint{bad})
	raw, err := p.AppendText([]byte{'x'})
	requireOK(t, err)
	equalTo(t, string(raw), "x[1.25,-2.5]")
	raw, err = p.MarshalText()
	requireOK(t, err)
	var out Point
	requireOK(t, out.UnmarshalText(raw))
	equalTo(t, out, p)
	for _, s := range []string{"[1]", "[1,2,3]", "[null,2]", `["1",2]`, "[1e999,2]", "[1,2] []"} {
		requireError(t, out.UnmarshalJSON([]byte(s)))
		equalTo(t, out, p)
	}
	raw, err = p.AppendBinary([]byte{0x12})
	requireOK(t, err)
	equalTo(t, binary.LittleEndian.Uint64(raw[1:9]), math.Float64bits(1.25))
	equalTo(t, binary.LittleEndian.Uint64(raw[9:]), math.Float64bits(-2.5))
	n, err := out.ReadBinary(append(raw[1:], 0xaa))
	requireOK(t, err)
	equalTo(t, n, 16)
	equalTo(t, out, p)
	n, err = out.ReadBinary(raw[:15])
	equalTo(t, n, 0)
	equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
	n, err = out.ReadBinary(binary.LittleEndian.AppendUint64(raw[1:9], math.Float64bits(math.Inf(1))))
	equalTo(t, n, 0)
	requireError(t, err)
	equalTo(t, out, p)
	requireError(t, errOnly(bad.AppendBinary(nil)))
	badText, err := bad.AppendText([]byte{'x'})
	requireError(t, err)
	equalTo(t, string(badText), "x")
}

func TestQBit(t *testing.T) {
	input := []float64{1.0000000000000002, 0, 9}
	q := MustNewQBit(input)
	equalTo(t, q.Dim(), 3)
	equalTo(t, q.ElementBits(), 64)
	equalTo(t, q.IsZero(), false)
	input[0] = 50
	q.Values()[0] = 51
	equalTo(t, q.At(0), 1.0000000000000002)
	equalTo(t, q.String(), "[1.0000000000000002 0 9]")
	panics(t, func() { q.At(-1) })
	panics(t, func() { q.At(q.Dim()) })
	panics(t, func() { MustNewQBit([]float64{}) })
	equalTo(t, q.Equal(q), true)
	equalTo(t, q.Equal(MustNewQBit([]float64{1.0000000000000002, math.Copysign(0, -1), 9})), false)
	equalTo(t, q.Equal(MustNewQBit([]float64{1.0000000000000002})), false)
	nan := MustNewQBit([]float64{math.Float64frombits(0x7ff8000000000010)})
	equalTo(t, nan.Equal(nan), true)
	equalTo(t, nan.Equal(MustNewQBit([]float64{math.NaN()})), false)
	requireError(t, errOnly(nan.MarshalJSON()))
	requireError(t, errOnly(nan.SQLValue()))
	requireError(t, errOnly((QBit[float64]{}).MarshalJSON()))
	requireError(t, errOnly(NewQBit([]float32(nil))))
	raw, err := q.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "[1.0000000000000002,0,9]")
	v, err := q.SQLValue()
	requireOK(t, err)
	equalTo(t, v, any(string(raw)))
	var out QBit[float64]
	equalTo(t, out.IsZero(), true)
	requireOK(t, out.UnmarshalJSON(raw))
	equalTo(t, out.Equal(q), true)
	for _, src := range []any{q, &q, q.Values(), v, raw} {
		requireOK(t, out.Scan(src))
		equalTo(t, out.Equal(q), true)
	}
	for _, src := range []any{nil, (*QBit[float64])(nil), []float64{}, []float32{1}, "[]", "[null]", "null", `["2"]`, "[true]", "[1e999]", "[1] []"} {
		requireError(t, out.Scan(src))
		equalTo(t, out.Equal(q), true)
	}
	low := MustNewQBit([]float32{1.5})
	equalTo(t, low.ElementBits(), 32)
	equalTo(t, low.Equal(low), true)
	b := MustNewQBit([]BFloat16{BFloat16FromFloat32(1.5)})
	equalTo(t, b.ElementBits(), 16)
	equalTo(t, b.Equal(b), true)
	raw, err = b.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), "[1.5]")
	var b2 QBit[BFloat16]
	requireOK(t, b2.UnmarshalJSON(raw))
	equalTo(t, b2.Equal(b), true)
	requireError(t, b2.UnmarshalJSON([]byte("[null]")))
	requireError(t, b2.UnmarshalJSON([]byte("[3.4e38]")))
	equalTo(t, b2.Equal(b), true)

	// Scan from []any (coercing float64/float32/BFloat16 elements).
	requireOK(t, out.Scan([]any{float64(1.0000000000000002), float32(0), BFloat16FromFloat32(9)}))
	equalTo(t, out.Equal(q), true)
	var f32q QBit[float32]
	requireOK(t, f32q.Scan([]any{float64(1.5), BFloat16FromFloat32(-2.0)}))
	equalTo(t, f32q.Equal(MustNewQBit([]float32{1.5, -2.0})), true)
	var bfq QBit[BFloat16]
	requireOK(t, bfq.Scan([]any{float64(1.5), float32(-2.0)}))
	equalTo(t, bfq.Equal(MustNewQBit([]BFloat16{BFloat16FromFloat32(1.5), BFloat16FromFloat32(-2.0)})), true)
	requireError(t, f32q.Scan([]any{}))
	requireError(t, f32q.Scan([]any{"bad"}))
	requireError(t, f32q.Scan([]any{math.MaxFloat64}))
	requireError(t, bfq.Scan([]any{float64(3.4e38)}))
}

func TestCompositeConcurrentOwnership(t *testing.T) {
	src := []byte(`{"other":[],"name":{"id":1234}}`)
	d := MustParseJSONDoc(src)
	b := []byte{1, 2}
	v, err := NewVariant("String", b)
	requireOK(t, err)
	dynamic, err := NewDynamic("String", b)
	requireOK(t, err)
	a, err := NewAggState[int]("count()", b)
	requireOK(t, err)
	f := []float32{1, 2}
	q := MustNewQBit(f)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				d.Bytes()[0] = '!'
				raw, ok, err := d.Path("name", "id")
				if err != nil || !ok || string(raw) != "1234" {
					t.Errorf("corrupted JSON path: %s, %v", raw, err)
					return
				}
				raw[0] = '!'
				v.Value().([]byte)[0] = 0
				dynamic.Value().([]byte)[0] = 0
				a.Payload()[0] = 0
				q.Values()[0] = 0
				if !strings.HasPrefix(d.String(), "{") || v.Value().([]byte)[0] != 1 ||
					dynamic.Value().([]byte)[0] != 1 || a.Payload()[0] != 1 || q.At(0) != 1 {
					t.Error("shared value was modified through an owned copy")
					return
				}
			}
		})
	}
	src[0], b[0], f[0] = '!', 0, 0
	wg.Wait()
}

func TestOptionInsideComposite(t *testing.T) {
	d := MustParseJSONDoc([]byte(`{"explicit":null,"quantity":"12345678901234567890.001"}`))
	type record struct {
		Missing  Option[Decimal] `json:"missing,omitzero"`
		Explicit Option[Decimal] `json:"explicit,omitzero"`
		Quantity Option[Decimal] `json:"quantity,omitzero"`
	}
	out, err := JSONAs[record](d)
	requireOK(t, err)
	equalTo(t, out.Missing.IsUnset(), true)
	equalTo(t, out.Explicit.IsNull(), true)
	equalTo(t, optionValue(t, out.Quantity).String(), "12345678901234567890.001")
	raw, err := jsonv2.Marshal(out)
	requireOK(t, err)
	equalTo(t, string(raw), d.String())
}

func TestGeometryUnion(t *testing.T) {
	p := Point{1.5, -2.5}
	mp := MultiPoint{p, {3, 4}}
	r := Ring{p, {0, 0}, {1, 0}}
	ls := LineString{p, {2, 3}}
	mls := MultiLineString{ls}
	poly := Polygon{r}
	mpoly := MultiPolygon{poly}

	null := NullGeometry()
	equalTo(t, null.IsNull(), true)
	equalTo(t, null.Type(), "")
	equalTo(t, null.Value(), nil)
	equalTo(t, null.String(), "NULL")
	requireOK(t, null.Validate())
	rawNull, err := null.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(rawNull), "null")

	for _, val := range []any{p, mp, r, ls, mls, poly, mpoly} {
		g, err := NewGeometry(val)
		requireOK(t, err)
		equalTo(t, g.IsNull(), false)
		requireOK(t, g.Validate())
		raw, err := jsonv2.Marshal(g)
		requireOK(t, err)
		var decoded Geometry
		requireOK(t, jsonv2.Unmarshal(raw, &decoded))
		equalTo(t, decoded.Type(), g.Type())
		if !reflect.DeepEqual(decoded.Value(), g.Value()) {
			t.Fatalf("tagged roundtrip mismatch: got %#v, want %#v", decoded.Value(), g.Value())
		}
	}

	// Ownership: mutating source or Value() copy does not affect Geometry
	srcMP := MultiPoint{{1, 2}}
	gMP, err := NewGeometry(srcMP)
	requireOK(t, err)
	srcMP[0][0] = 99
	gMP.Value().(MultiPoint)[0][0] = 88
	gotMP, ok := GeometryAs[MultiPoint](gMP)
	equalTo(t, ok, true)
	equalTo(t, gotMP[0], Point{1, 2})
	_, ok = GeometryAs[Ring](gMP)
	equalTo(t, ok, false)

	// Raw JSON coordinate arrays (ClickHouse HTTP JSON)
	for _, tc := range []struct {
		raw      string
		wantType string
		check    func(Geometry) bool
	}{
		{"[1.5,-2.5]", "Point", func(g Geometry) bool {
			v, ok := GeometryAs[Point](g)
			return ok && v == p
		}},
		{"[[1.5,-2.5],[3,4]]", "LineString", func(g Geometry) bool {
			ls, ok1 := GeometryAs[LineString](g)
			rg, ok2 := GeometryAs[Ring](g)
			mp, ok3 := GeometryAs[MultiPoint](g)
			return ok1 && ok2 && ok3 && len(ls) == 2 && len(rg) == 2 && mp[1] == (Point{3, 4})
		}},
		{"[[[1.5,-2.5],[0,0],[1,0]]]", "Polygon", func(g Geometry) bool {
			poly, ok1 := GeometryAs[Polygon](g)
			mls, ok2 := GeometryAs[MultiLineString](g)
			return ok1 && ok2 && len(poly) == 1 && len(mls) == 1
		}},
		{"[[[[1.5,-2.5],[0,0],[1,0]]]]", "MultiPolygon", func(g Geometry) bool {
			v, ok := GeometryAs[MultiPolygon](g)
			return ok && len(v) == 1
		}},
		{"[[],[[[1,2]]]]", "MultiPolygon", func(g Geometry) bool {
			v, ok := GeometryAs[MultiPolygon](g)
			return ok && len(v) == 2
		}},
		{"[]", "LineString", func(g Geometry) bool {
			_, ok := GeometryAs[MultiPoint](g)
			return ok
		}},
	} {
		var g Geometry
		requireOK(t, g.UnmarshalJSON([]byte(tc.raw)))
		equalTo(t, g.Type(), tc.wantType)
		equalTo(t, tc.check(g), true)
	}

	// Null unmarshal resets
	var g Geometry
	requireOK(t, g.UnmarshalJSON([]byte(`{"type":"Point","value":[1,2]}`)))
	equalTo(t, g.IsNull(), false)
	requireOK(t, g.UnmarshalJSON([]byte("null")))
	equalTo(t, g.IsNull(), true)

	// Invalid constructions & JSON rejections preserve receiver
	for _, bad := range []any{nil, "Point", 123, Point{math.NaN(), 0}, MultiPoint{{math.Inf(1), 0}}, (*Point)(nil)} {
		requireError(t, errOnly(NewGeometry(bad)))
	}
	kept, _ := NewGeometry(p)
	for _, badJSON := range []string{
		`123`, `{}`, `{"type":"Unknown","value":[1,2]}`, `{"type":"Point","value":[1]}`,
		`{"type":"Point","value":[1,2],"extra":1}`, `["x"]`, `[[[[[1,2]]]]]`, `[1,null]`,
	} {
		g := kept
		requireError(t, g.UnmarshalJSON([]byte(badJSON)))
		equalTo(t, g.Type(), "Point")
	}
}
