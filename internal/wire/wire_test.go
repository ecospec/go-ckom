package wire

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
)

func requireError(t *testing.T, got, want error) {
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

func TestScalarWireBytes(t *testing.T) {
	w := NewWriter(nil)
	for _, err := range []error{
		w.WriteBool(false), w.WriteBool(true), w.WriteUInt8(0x80),
		w.WriteUInt16(0xab01), w.WriteUInt32(0xab012345), w.WriteUInt64(0xab0123456789cdef),
		w.WriteInt8(-1), w.WriteInt16(-2), w.WriteInt32(-3), w.WriteInt64(-4),
		w.WriteFloat32(1.25), w.WriteFloat64(-0.5), w.WriteUVarInt(300), w.WriteLen(0),
	} {
		requireError(t, err, nil)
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
	const golden = "00018001ab452301abefcd8967452301ab" +
		"fffefffdfffffffcffffffffffffff" +
		"0000a03f000000000000e0bfac0200"
	want, err := hex.DecodeString(golden)
	if err != nil || !bytes.Equal(w.Bytes(), want) || !bytes.Equal(data, want) || w.Len() != len(data) {
		t.Fatalf("writer = %x, appends = %x, want %x, error %v", w.Bytes(), data, want, err)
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
	_, err = r.ReadByte()
	requireError(t, err, io.EOF)
}

func TestVarintBoundsAndExactRead(t *testing.T) {
	raw := bytes.NewReader(append(AppendUVarInt(nil, math.MaxUint64), '!'))
	r := NewReader(struct{ io.Reader }{raw})
	requireRead(t, r.ReadUVarInt, math.MaxUint64)
	if raw.Len() != 1 {
		t.Fatalf("underlying remainder = %d", raw.Len())
	}
	var b [1]byte
	if n, err := r.Read(b[:]); n != 1 || err != nil || b[0] != '!' {
		t.Fatalf("Read = %d, %v, %q", n, err, b)
	}

	for _, tc := range []struct {
		data []byte
		err  error
	}{
		{nil, io.EOF},
		{[]byte{0x80}, io.ErrUnexpectedEOF},
		{append(bytes.Repeat([]byte{0x80}, 9), 2, '!'), ErrVarintOverflow},
		{append(bytes.Repeat([]byte{0x80}, 10), '!'), ErrVarintOverflow},
	} {
		raw.Reset(tc.data)
		r.Reset(raw)
		_, err := r.ReadUVarInt()
		requireError(t, err, tc.err)
		if tc.err == ErrVarintOverflow && raw.Len() != 1 {
			t.Fatalf("overflow read %d bytes, want 10", len(tc.data)-raw.Len())
		}
	}
	raw.Reset([]byte{2})
	r.Reset(raw)
	_, err := r.ReadBool()
	requireError(t, err, ErrInvalidBool)
	_, err = r.ReadBool()
	requireError(t, err, io.EOF)
	_, err = r.ReadUInt16()
	requireError(t, err, io.EOF)
	raw.Reset([]byte{1, 2, 3})
	_, err = r.ReadUInt32()
	requireError(t, err, io.ErrUnexpectedEOF)
	raw.Reset([]byte{1, 2, 3, 4})
	_, err = r.ReadUInt64()
	requireError(t, err, io.ErrUnexpectedEOF)
	r.Reset(struct{ io.Reader }{raw})
	_, err = r.ReadByte()
	requireError(t, err, io.EOF)
}

func TestLengthPrefixedReadsAndOwnership(t *testing.T) {
	text := "你\x00"
	first := []byte{0, 0xff, 2, 3}
	second := []byte{4, 5, 6, 7}
	w := NewWriter(nil, WithMaxStringLen(4), WithMaxBytesLen(4))
	for _, err := range []error{w.WriteString(text), w.WriteBytes(first), w.WriteBytes(second), w.WriteBytes(nil), w.WriteRaw([]byte("last"))} {
		requireError(t, err, nil)
	}
	data := AppendString(nil, text)
	data = AppendBytes(data, first)
	data = AppendBytes(data, second)
	data = AppendBytes(data, nil)
	data = append(data, "last"...)
	if !bytes.Equal(w.Bytes(), data) {
		t.Fatalf("wire bytes = %x, want %x", w.Bytes(), data)
	}
	r := NewReader(bytes.NewReader(data), WithMaxStringLen(4), WithMaxBytesLen(4), WithMaxAllocLen(4))
	gotString, err := r.ReadString()
	requireError(t, err, nil)
	got, err := r.ReadBytes()
	requireError(t, err, nil)
	appended, err := r.ReadBytesAppend([]byte("prefix"))
	requireError(t, err, nil)
	if !bytes.Equal(appended, append([]byte("prefix"), second...)) || !bytes.Equal(got, first) {
		t.Fatalf("ReadBytes = %x, ReadBytesAppend = %x", got, appended)
	}
	empty, err := r.ReadBytes()
	requireError(t, err, nil)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty bytes = %#v", empty)
	}
	raw, err := r.ReadRaw(4)
	requireError(t, err, nil)
	if string(raw) != "last" || gotString != text || !bytes.Equal(got, first) {
		t.Fatalf("raw = %x, string = %q, bytes = %x", raw, gotString, got)
	}
	r.Reset(strings.NewReader("next"))
	next, err := r.ReadRaw(4)
	requireError(t, err, nil)
	if &next[0] != &raw[0] || string(next) != "next" {
		t.Fatalf("scratch reuse = %q", next)
	}
	_, err = r.ReadRaw(-1)
	requireError(t, err, ErrNegativeLength)
	_, err = r.ReadRaw(5)
	requireError(t, err, ErrSizeLimitExceeded)
}

func TestReadLengthLimitsAndTruncation(t *testing.T) {
	raw := new(bytes.Reader)
	r := NewReader(raw, WithMaxStringLen(2), WithMaxBytesLen(3), WithMaxAllocLen(4))
	raw.Reset([]byte{3, '!'})
	_, err := r.ReadString()
	requireError(t, err, ErrSizeLimitExceeded)
	if raw.Len() != 1 || cap(r.scratch) != 0 {
		t.Fatalf("oversize string consumed or allocated payload")
	}
	raw.Reset([]byte{4, '!'})
	dst := []byte("prefix")
	got, err := r.ReadBytesAppend(dst)
	requireError(t, err, ErrSizeLimitExceeded)
	if !bytes.Equal(got, dst) || raw.Len() != 1 || cap(r.scratch) != 0 {
		t.Fatalf("oversize bytes consumed or allocated payload")
	}
	raw.Reset([]byte{5, '!'})
	_, err = r.ReadLen()
	requireError(t, err, ErrSizeLimitExceeded)
	raw.Reset(AppendUVarInt(nil, uint64(math.MaxInt)+1))
	_, err = r.ReadLen()
	requireError(t, err, ErrSizeLimitExceeded)
	raw.Reset([]byte{2, '!'})
	_, err = r.ReadString()
	requireError(t, err, io.ErrUnexpectedEOF)
	raw.Reset([]byte{2, '!'})
	b, err := r.ReadBytes()
	requireError(t, err, io.ErrUnexpectedEOF)
	if b != nil {
		t.Fatalf("partial bytes = %x", b)
	}

	r = NewReader(raw, WithMaxAllocLen(-1), WithMaxStringLen(-1), WithMaxBytesLen(-1))
	raw.Reset([]byte{0, 0, 1})
	requireRead(t, r.ReadString, "")
	b, err = r.ReadBytes()
	requireError(t, err, nil)
	if len(b) != 0 {
		t.Fatalf("empty bytes = %x", b)
	}
	_, err = r.ReadLen()
	requireError(t, err, ErrSizeLimitExceeded)
}

func TestWriterLimitsAndReset(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*Writer) error
		want  error
	}{
		{"string field", func(w *Writer) error { return w.WriteString("abcd") }, ErrSizeLimitExceeded},
		{"bytes field", func(w *Writer) error { return w.WriteBytes([]byte("abcde")) }, ErrSizeLimitExceeded},
		{"string prefix", func(w *Writer) error { return w.WriteString("abc") }, ErrBufferLimitExceeded},
		{"bytes prefix", func(w *Writer) error { return w.WriteBytes([]byte("abcd")) }, ErrBufferLimitExceeded},
		{"negative length", func(w *Writer) error { return w.WriteLen(-1) }, ErrNegativeLength},
		{"varint", func(w *Writer) error { return w.WriteUVarInt(math.MaxUint64) }, ErrBufferLimitExceeded},
		{"uint8", func(w *Writer) error { return w.WriteUInt8(1) }, ErrBufferLimitExceeded},
		{"uint16", func(w *Writer) error { return w.WriteUInt16(1) }, ErrBufferLimitExceeded},
		{"uint32", func(w *Writer) error { return w.WriteUInt32(1) }, ErrBufferLimitExceeded},
		{"uint64", func(w *Writer) error { return w.WriteUInt64(1) }, ErrBufferLimitExceeded},
		{"raw", func(w *Writer) error { _, err := w.Write([]byte{1}); return err }, ErrBufferLimitExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			w := NewWriter(&out, WithMaxStringLen(3), WithMaxBytesLen(4), WithMaxBufferLen(4))
			for range 4 {
				requireError(t, w.WriteUInt8('x'), nil)
			}
			old := w.Bytes()
			requireError(t, tc.write(w), tc.want)
			requireError(t, w.WriteLen(-1), tc.want)
			if w.Len() != 4 || cap(w.buf) != 4 || string(w.Bytes()) != "xxxx" {
				t.Fatalf("failed write changed buffer: %q with cap %d", w.Bytes(), cap(w.buf))
			}
			requireError(t, w.Err(), tc.want)
			requireError(t, w.Flush(), tc.want)
			if out.Len() != 0 || w.Len() != 0 {
				t.Fatal("flush emitted a failed message or left pending data")
			}
			w.ResetBuffer()
			n, err := w.Write([]byte("ok"))
			requireError(t, err, nil)
			if n != 2 || &w.Bytes()[0] != &old[0] {
				t.Fatal("write count or scratch reuse mismatch")
			}
			requireError(t, w.Flush(), nil)
			if out.String() != "ok" {
				t.Fatalf("flushed %q", out.String())
			}
		})
	}

	w := NewWriter(nil, WithMaxBufferLen(1))
	requireError(t, w.WriteString("a"), ErrBufferLimitExceeded)
	w.ResetBuffer()
	requireError(t, w.WriteBytes([]byte("a")), ErrBufferLimitExceeded)
	w.ResetBuffer()
	requireError(t, w.WriteString(""), nil)
	requireError(t, w.Flush(), nil)
	if w.Len() != 0 {
		t.Fatal("in-memory flush left pending bytes")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func TestFlushWriteProgress(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(writerFunc(func(p []byte) (int, error) {
		return out.Write(p[:1])
	}))
	requireError(t, w.WriteRaw([]byte("abc")), nil)
	requireError(t, w.Flush(), nil)
	if out.String() != "abc" {
		t.Fatalf("short writes produced %q", out.String())
	}

	w.Reset(writerFunc(func(p []byte) (int, error) { return 1, io.ErrClosedPipe }))
	requireError(t, w.WriteRaw([]byte("abc")), nil)
	requireError(t, w.Flush(), io.ErrClosedPipe)
	requireError(t, w.Err(), io.ErrClosedPipe)
	if w.Len() != 0 {
		t.Fatal("flush failure left staged bytes")
	}

	w.Reset(writerFunc(func(p []byte) (int, error) { return 0, nil }))
	requireError(t, w.WriteRaw([]byte("abc")), nil)
	requireError(t, w.Flush(), io.ErrShortWrite)
	_, err := WriteFull(writerFunc(func(p []byte) (int, error) { return len(p) + 1, nil }), []byte("abc"))
	requireError(t, err, io.ErrShortWrite)
}
