package cktype

import (
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"uuid"
)

func TestUUID(t *testing.T) {
	const text = "00112233-4455-6677-8899-aabbccddeeff"
	u := MustParseUUID(text)
	equalTo(t, u.String(), text)
	equalTo(t, MustParseUUID(strings.ToUpper(text)), u)
	equalTo(t, (UUID{}).IsZero(), true)
	equalTo(t, u.IsZero(), false)
	equalTo(t, u.Compare(UUID{}), 1)
	equalTo(t, u.Compare(u), 0)
	equalTo(t, NewUUID()[6]>>4, uint8(4))
	equalTo(t, NewUUIDv7()[6]>>4, uint8(7))
	rfc := u.Bytes()
	from, err := UUIDFromBytes(rfc[:])
	requireOK(t, err)
	equalTo(t, from, u)
	rfc[0] = 0xff
	equalTo(t, from, u)
	requireError(t, errOnly(UUIDFromBytes(rfc[:15])))
	requireError(t, errOnly(UUIDFromBytes(make([]byte, 17))))
	panics(t, func() { MustParseUUID("bad") })
	wire := u.AppendClickHouseBinary([]byte{0x12})
	equalTo(t, hex.EncodeToString(wire), "127766554433221100ffeeddccbbaa9988")
	v, n, err := ReadUUIDClickHouseBinary(append(wire[1:], 1))
	requireOK(t, err)
	equalTo(t, n, 16)
	equalTo(t, v, u)
	n, err = v.ReadClickHouseBinary(wire[1:])
	requireOK(t, err)
	equalTo(t, n, 16)
	n, err = v.ReadClickHouseBinary(wire[:15])
	equalTo(t, n, 0)
	equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
	equalTo(t, v, u)
	raw, err := u.AppendText([]byte{'x'})
	requireOK(t, err)
	equalTo(t, string(raw), "x"+text)
	raw, err = u.MarshalText()
	requireOK(t, err)
	equalTo(t, string(raw), text)
	requireOK(t, v.UnmarshalText(raw))
	requireError(t, v.UnmarshalText([]byte("bad")))
	equalTo(t, v, u)
	raw, err = u.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `"`+text+`"`)
	requireOK(t, v.UnmarshalJSON(raw))
	for _, bad := range []string{"null", "1234", "[]", `"bad"`, `"00112233-4455-6677-8899-aabbccddeeff" a`} {
		requireError(t, v.UnmarshalJSON([]byte(bad)))
		equalTo(t, v, u)
	}
	val, err := u.SQLValue()
	requireOK(t, err)
	equalTo(t, val, any(text))
	rfc = u.Bytes()
	for _, src := range []any{u, &u, uuid.UUID(u), text, []byte(text), rfc[:]} {
		v = UUID{}
		requireOK(t, v.Scan(src))
		equalTo(t, v, u)
	}
	for _, src := range []any{nil, (*UUID)(nil), []byte("123456789012345"), 5, "bad"} {
		requireError(t, v.Scan(src))
		equalTo(t, v, u)
	}
}
