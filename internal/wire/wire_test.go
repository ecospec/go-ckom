package wire

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
)

func requireErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func requireRead[T comparable](t *testing.T, read func() (T, error), want T) {
	t.Helper()
	got, err := read()
	if err != nil || got != want {
		t.Fatalf("read = %v, %v, want %v", got, err, want)
	}
}

func TestScalarAndVarintWireBytes(t *testing.T) {
	w := NewWriter(nil)
	for _, err := range []error{
		w.WriteBool(false), w.WriteBool(true), w.WriteUInt8(0x80),
		w.WriteUInt16(0xab01), w.WriteUInt32(0xab012345), w.WriteUInt64(0xab0123456789cdef),
		w.WriteInt8(-1), w.WriteInt16(-2), w.WriteInt32(-3), w.WriteInt64(-4),
		w.WriteFloat32(1.25), w.WriteFloat64(-0.5), w.WriteUVarInt(300), w.WriteLen(0),
	} {
		requireErr(t, err, nil)
	}
	data := AppendBool(nil, false)
	data = AppendBool(data, true)
	data = AppendUInt8(data, 0x80)
	data = AppendUInt16(data, 0xab01)
	data = AppendUInt32(data, 0xab012345)
	data = AppendUInt64(data, 0xab0123456789cdef)
	data = AppendInt8(data, -1)
	data = AppendInt16(data, -2)
	data = AppendInt32(data, -3)
	data = AppendInt64(data, -4)
	data = AppendFloat32(data, 1.25)
	data = AppendFloat64(data, -0.5)
	data = AppendUVarInt(data, 300)
	data = AppendUVarInt(data, 0)
	const golden = "00018001ab452301abefcd8967452301abfffefffdfffffffcffffffffffffff0000a03f000000000000e0bfac0200"
	want, _ := hex.DecodeString(golden)
	if !bytes.Equal(w.Bytes(), want) || !bytes.Equal(data, want) || w.Len() != len(data) {
		t.Fatalf("wire mismatch: %x vs %x", w.Bytes(), want)
	}

	r := NewReader(bytes.NewReader(data))
	requireRead(t, r.ReadBool, false)
	requireRead(t, r.ReadBool, true)
	requireRead(t, r.ReadUInt8, 0x80)
	requireRead(t, r.ReadUInt16, 0xab01)
	requireRead(t, r.ReadUInt32, 0xab012345)
	requireRead(t, r.ReadUInt64, 0xab0123456789cdef)
	requireRead(t, r.ReadInt8, -1)
	requireRead(t, r.ReadInt16, -2)
	requireRead(t, r.ReadInt32, -3)
	requireRead(t, r.ReadInt64, -4)
	requireRead(t, r.ReadFloat32, 1.25)
	requireRead(t, r.ReadFloat64, -0.5)
	requireRead(t, r.ReadUVarInt, 300)
	requireRead(t, r.ReadLen, 0)
	_, err := r.ReadByte()
	requireErr(t, err, io.EOF)

	raw := bytes.NewReader(append(AppendUVarInt(nil, math.MaxUint64), '!'))
	r = NewReader(struct{ io.Reader }{raw})
	requireRead(t, r.ReadUVarInt, math.MaxUint64)
	if raw.Len() != 1 {
		t.Fatalf("remainder = %d", raw.Len())
	}
	for _, tc := range []struct {
		in  []byte
		err error
	}{
		{nil, io.EOF},
		{[]byte{0x80}, io.ErrUnexpectedEOF},
		{append(bytes.Repeat([]byte{0x80}, 9), 2, '!'), ErrVarintOverflow},
		{append(bytes.Repeat([]byte{0x80}, 10), '!'), ErrVarintOverflow},
	} {
		raw.Reset(tc.in)
		r.Reset(raw)
		_, err := r.ReadUVarInt()
		requireErr(t, err, tc.err)
	}
	raw.Reset([]byte{2})
	r.Reset(raw)
	_, err = r.ReadBool()
	requireErr(t, err, ErrInvalidBool)
}

func TestLengthPrefixedBulkAndLimits(t *testing.T) {
	w := NewWriter(nil, WithMaxStringLen(4), WithMaxBytesLen(4))
	for _, err := range []error{w.WriteString("你\x00"), w.WriteBytes([]byte{0, 0xff, 2, 3}), w.WriteBytes([]byte{4, 5}), w.WriteRaw([]byte("last"))} {
		requireErr(t, err, nil)
	}
	r := NewReader(bytes.NewReader(w.Bytes()), WithMaxStringLen(4), WithMaxBytesLen(4), WithMaxAllocLen(4))
	requireRead(t, r.ReadString, "你\x00")
	b, err := r.ReadBytes()
	requireErr(t, err, nil)
	app, err := r.ReadBytesAppend([]byte("p"))
	requireErr(t, err, nil)
	raw, err := r.ReadRaw(4)
	requireErr(t, err, nil)
	if !bytes.Equal(b, []byte{0, 0xff, 2, 3}) || !bytes.Equal(app, []byte{'p', 4, 5}) || string(raw) != "last" {
		t.Fatalf("got %x %x %q", b, app, raw)
	}
	r.Reset(strings.NewReader("next"))
	next, err := r.ReadRaw(4)
	requireErr(t, err, nil)
	if &next[0] != &raw[0] || string(next) != "next" {
		t.Fatalf("scratch reuse = %q", next)
	}
	_, err = r.ReadRaw(-1)
	requireErr(t, err, ErrNegativeLength)
	_, err = r.ReadRaw(5)
	requireErr(t, err, ErrSizeLimitExceeded)

	// Reader limits & truncation
	br := bytes.NewReader([]byte{3, '!'})
	r = NewReader(br, WithMaxStringLen(2), WithMaxBytesLen(3), WithMaxAllocLen(4))
	_, err = r.ReadString()
	requireErr(t, err, ErrSizeLimitExceeded)
	br.Reset([]byte{2, '!'})
	_, err = r.ReadString()
	requireErr(t, err, io.ErrUnexpectedEOF)
	r.Recycle(2)
	if cap(r.scratch) != 0 {
		t.Fatal("oversize scratch retained")
	}

	// Bulk uint64s
	vals := []uint64{0, 1, 0x0102030405060708, math.MaxUint64}
	bw := NewWriter(nil)
	requireErr(t, bw.WriteUint64s(vals), nil)
	got := make([]uint64, len(vals))
	requireErr(t, NewReader(bytes.NewReader(bw.Bytes())).ReadUint64s(got), nil)
	if !slices.Equal(got, vals) {
		t.Fatalf("uint64s = %v, want %v", got, vals)
	}
	requireErr(t, NewWriter(nil, WithMaxBufferLen(15)).WriteUint64s(vals[:2]), ErrBufferLimitExceeded)
	requireErr(t, NewReader(bytes.NewReader(bw.Bytes()), WithMaxAllocLen(15)).ReadUint64s(make([]uint64, 2)), ErrSizeLimitExceeded)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func TestWriterLimitsAndFlush(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out, WithMaxStringLen(3), WithMaxBytesLen(4), WithMaxBufferLen(4))
	requireErr(t, w.WriteRaw([]byte("xxxx")), nil)
	requireErr(t, w.WriteString("abcd"), ErrSizeLimitExceeded)
	requireErr(t, w.Err(), ErrSizeLimitExceeded)
	requireErr(t, w.Flush(), ErrSizeLimitExceeded)
	if out.Len() != 0 || w.Len() != 0 {
		t.Fatal("failed flush emitted bytes")
	}
	w.ResetBuffer()
	requireErr(t, w.WriteStrings([]string{"a", "b"}), nil)
	requireErr(t, w.Flush(), nil)
	if out.String() != "\x01a\x01b" {
		t.Fatalf("flushed %q", out.String())
	}

	out.Reset()
	w.Reset(writerFunc(func(p []byte) (int, error) { return out.Write(p[:1]) }))
	requireErr(t, w.WriteRaw([]byte("abc")), nil)
	requireErr(t, w.Flush(), nil)
	if out.String() != "abc" {
		t.Fatalf("short writes = %q", out.String())
	}
	w.Reset(writerFunc(func(p []byte) (int, error) { return 0, nil }))
	requireErr(t, w.WriteRaw([]byte("abc")), nil)
	requireErr(t, w.Flush(), io.ErrShortWrite)
	_, err := WriteFull(writerFunc(func(p []byte) (int, error) { return len(p) + 1, nil }), []byte("abc"))
	requireErr(t, err, io.ErrShortWrite)
}
