package cktype

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
	"testing"
)

func TestJSONDoc(t *testing.T) {
	empty, err := ParseJSONDoc([]byte("{}"), nil)
	requireOK(t, err)
	equalTo(t, empty.String(), "{}")

	const original = ` { "other": [5,{}], "nest":{"null":null,"a.b":1e+03,"x":-0.00,"b":"text"}, "big":9007199254740993 } `
	raw := []byte(original)
	d := MustParseJSONDoc(raw)
	raw[0] = '!'
	equalTo(t, d.IsZero(), false)
	equalTo(t, d.String(), original)
	copy := d.Bytes()
	copy[0] = '!'
	equalTo(t, d.String(), original)
	equalTo(t, string(d.AppendJSON([]byte("x"))), "x"+original)
	for _, tc := range []struct {
		keys []string
		want string
		ok   bool
	}{
		{nil, original, true},
		{[]string{"nest", "a.b"}, "1e+03", true},
		{[]string{"nest", "x"}, "-0.00", true},
		{[]string{"nest", "null"}, "null", true},
		{[]string{"nest", "b"}, `"text"`, true},
		{[]string{"big"}, "9007199254740993", true},
		{[]string{"nest", "missing"}, "", false},
		{[]string{"absent"}, "", false},
		{[]string{"other", "0"}, "", false},
		{[]string{"nest", "null", "x"}, "", false},
	} {
		got, ok, err := d.Path(tc.keys...)
		requireOK(t, err)
		equalTo(t, string(got), tc.want)
		equalTo(t, ok, tc.ok)
		if ok {
			got[0] = '!'
		}
	}
	zero := JSONDoc{}
	equalTo(t, zero.IsZero(), true)
	equalTo(t, zero.String(), "{}")
	equalTo(t, string(zero.Bytes()), "{}")
	v, ok, err := zero.Path()
	requireOK(t, err)
	equalTo(t, ok, true)
	equalTo(t, v.Kind(), jsontext.Kind('{'))

	type record struct {
		Big uint64 `json:"big"`
	}
	out, err := JSONAs[record](d)
	requireOK(t, err)
	equalTo(t, out.Big, 9007199254740993)
	out, err = JSONAs[record](JSONDoc{})
	requireOK(t, err)
	equalTo(t, out, record{})
	requireError(t, errOnly(JSONAs[record](d, jsonv2.RejectUnknownMembers(true))))
	requireError(t, errOnly(JSONAs[bool](d)))

	data, err := d.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(data), original)
	data, err = d.MarshalText()
	requireOK(t, err)
	equalTo(t, string(data), original)
	data, err = d.AppendText([]byte{'x'})
	requireOK(t, err)
	equalTo(t, string(data), "x"+original)
	sqlValue, err := d.SQLValue()
	requireOK(t, err)
	equalTo(t, sqlValue, any(original))
	var got JSONDoc
	requireOK(t, got.UnmarshalJSON([]byte(original)))
	requireOK(t, got.UnmarshalText([]byte(original)))
	for _, src := range []any{d, &d, sqlValue, []byte(original)} {
		requireOK(t, got.Scan(src))
		equalTo(t, got.String(), original)
	}
	for _, src := range []any{nil, (*JSONDoc)(nil), 42, "null", []byte(`{"x":}`)} {
		requireError(t, got.Scan(src))
		equalTo(t, got.String(), original)
	}
}

func TestJSONDocStrictLimits(t *testing.T) {
	for _, raw := range []string{
		"", "null", "true", "1", `"a"`, "[]",
		`{"x":1,"x":2}`, `{"a":[{"x":1,"\u0078":2}]}`, `{"a":1,}`,
		`{"a":1} {}`, `{} true`, `{} :`, `{} trailing`,
		"{\"\xff\":0}", "{\"x\":\"\xff\"}", `{"x":"\ud800"}`, "{",
	} {
		_, err := ParseJSONDoc([]byte(raw))
		if err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, opt := range []JSONDocOption{WithMaxJSONBytes(1), WithMaxJSONBytes(0), WithMaxJSONDepth(0), WithMaxJSONDepth(-1)} {
		requireError(t, errOnly(ParseJSONDoc([]byte("{}"), opt)))
	}
	requireOK(t, errOnly(ParseJSONDoc([]byte("{}"), WithMaxJSONBytes(2), WithMaxJSONDepth(1))))
	requireError(t, errOnly(ParseJSONDoc([]byte(" { } "), WithMaxJSONBytes(4))))
	requireError(t, errOnly(ParseJSONDoc([]byte(`{"x":[0]}`), WithMaxJSONDepth(1))))
	requireOK(t, errOnly(ParseJSONDoc([]byte(`{"x":[0]}`), WithMaxJSONDepth(2))))
	nested := func(level int) []byte {
		return []byte(`{"nested":` + strings.Repeat("[", level-1) + "0" + strings.Repeat("]", level-1) + "}")
	}
	requireOK(t, errOnly(ParseJSONDoc(nested(DefaultMaxJSONDocDepth))))
	requireError(t, errOnly(ParseJSONDoc(nested(DefaultMaxJSONDocDepth+1))))
	requireOK(t, errOnly(ParseJSONDoc(nested(DefaultMaxJSONDocDepth+1), WithMaxJSONDepth(DefaultMaxJSONDocDepth+1))))
	panics(t, func() { MustParseJSONDoc([]byte("[]")) })
}

func TestJSONObjectMemberDecoderErrors(t *testing.T) {
	for _, malformed := range []string{`{"`, `{"skip":}`} {
		_, err := jsonObjectMember(jsontext.Value(malformed), "key")
		requireError(t, err)
	}
}
