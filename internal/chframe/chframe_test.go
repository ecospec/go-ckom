// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// testdata/*.raw are unmodified fixtures from github.com/ClickHouse/ch-go at
// d9ee203084e4e630b10e8fc2af1a6203e7be69ab, compress/_golden/.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package chframe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/internal/cityhash"
	"github.com/MunMunMiao/go-ckom/internal/lz4block"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

func golden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/data_" + name + ".raw")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requireError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func requireCompressed(t *testing.T, w *FrameWriter, src []byte) []byte {
	t.Helper()
	b, err := w.Compress(src)
	requireError(t, err, nil)
	return b
}

func requireFrame(t *testing.T, r *FrameReader, want []byte) {
	t.Helper()
	got, err := r.ReadFrame()
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("frame size = %d, want %d with equal contents, error %v", len(got), len(want), err)
	}
}

func TestGoldens(t *testing.T) {
	raw := golden(t, "raw")
	if !bytes.Equal(raw, bytes.Repeat([]byte("Hello!\n"), 25)) {
		t.Fatal("unexpected raw fixture")
	}
	for _, tc := range []struct {
		name string
		m    Method
	}{
		{"none", MethodNone},
		{"lz4", MethodLZ4},
		{"lz4hc", MethodLZ4},
		{"zstd", MethodZSTD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := golden(t, "compressed_"+tc.name)
			if Method(b[methodOffset]) != tc.m {
				t.Fatalf("method %x", b[methodOffset])
			}
			var ro []ReaderOption
			var wo []WriterOption
			if tc.m == MethodZSTD {
				mock := WithZSTD(
					func(dst, src []byte) ([]byte, error) {
						if len(dst) != 0 || !bytes.Equal(src, raw) {
							t.Fatal("ZSTD encoder received unexpected input")
						}
						return append(dst, b[HeaderSize:]...), nil
					},
					func(dst, src []byte, size int) ([]byte, error) {
						if len(dst) != 0 || cap(dst) < size || size != len(raw) || !bytes.Equal(src, b[HeaderSize:]) {
							t.Fatal("ZSTD decoder received unexpected input")
						}
						return append(dst, raw...), nil
					},
				)
				ro, wo = []ReaderOption{mock}, []WriterOption{mock}
			}
			r := NewFrameReader(bytes.NewReader(b), ro...)
			requireFrame(t, r, raw)
			_, err := r.ReadFrame()
			requireError(t, err, io.EOF)
			if tc.name != "lz4hc" {
				out := requireCompressed(t, NewFrameWriter(tc.m, wo...), raw)
				if !bytes.Equal(out, b) {
					t.Fatalf("golden mismatch\ngot  %x\nwant %x", out, b)
				}
			}
		})
	}
}

func TestChunkSizes(t *testing.T) {
	data := make([]byte, 2*DefaultMaxChunkSize+100)
	for i := range data {
		data[i] = byte(i*13+i>>16) ^ byte(i>>8)
	}
	for _, tc := range []struct {
		m    Method
		size int
		opts []WriterOption
	}{
		{MethodLZ4, DefaultMaxChunkSize, nil},
		{MethodNone, 1024, []WriterOption{WithMaxChunkSize(1024)}},
	} {
		t.Run(tc.m.String(), func(t *testing.T) {
			w := NewFrameWriter(tc.m, tc.opts...)
			size := tc.size
			prefix := []byte("prefix")
			encoded, err := w.AppendFrames(bytes.Clone(prefix), data)
			requireError(t, err, nil)
			if !bytes.Equal(encoded[:len(prefix)], prefix) {
				t.Fatal("append changed output prefix")
			}
			encoded = encoded[len(prefix):]
			checkChunks(t, encoded, data, size)
			if tc.m == MethodLZ4 {
				if count := (len(data) + size - 1) / size; count != 3 {
					t.Fatalf("default chunk count = %d", count)
				}
				var out bytes.Buffer
				n, err := w.WriteBlock(&out, data)
				requireError(t, err, nil)
				if n != int64(len(encoded)) || !bytes.Equal(encoded, out.Bytes()) {
					t.Fatalf("WriteBlock = %d, want %d with equal contents", n, len(encoded))
				}
				if cap(w.frame) >= 2*DefaultMaxChunkSize || cap(w.out) != 0 {
					t.Fatal("WriteBlock retained more than one frame of scratch")
				}
			}
		})
	}
}

func checkChunks(t *testing.T, encoded, data []byte, size int) {
	t.Helper()
	raw := bytes.NewReader(encoded)
	r := NewFrameReader(raw)
	for len(data) > 0 {
		n := min(size, len(data))
		frameStart := len(encoded) - raw.Len()
		if len(encoded)-frameStart < HeaderSize {
			t.Fatalf("missing frame for %d remaining uncompressed bytes", len(data))
		}
		got := binary.LittleEndian.Uint32(encoded[frameStart+uncompressedSizeOffset:])
		if got != uint32(n) {
			t.Fatalf("declared size %d, want %d", got, n)
		}
		requireFrame(t, r, data[:n])
		data = data[n:]
	}
	_, err := r.ReadFrame()
	requireError(t, err, io.EOF)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type trackingWriter struct {
	bytes.Buffer
	closed bool
}

func (w *trackingWriter) Close() error {
	w.closed = true
	return nil
}

func TestStreamingAndFlush(t *testing.T) {
	var out trackingWriter
	const chunk = 1024
	w := NewFrameWriter(MethodLZ4, WithMaxChunkSize(chunk), WithWriter(&out))
	data := bytes.Repeat([]byte("ABCDEFG"), 303)
	write := func(b []byte) {
		t.Helper()
		n, err := w.Write(b)
		requireError(t, err, nil)
		if n != len(b) {
			t.Fatalf("Write count %d, want %d", n, len(b))
		}
	}
	write(nil)
	write(data[:11])
	if out.Len() != 0 {
		t.Fatal("partial chunk emitted early")
	}
	write(data[11 : chunk+7])
	first := out.Len()
	if first == 0 {
		t.Fatal("full chunk was not emitted")
	}
	write(data[chunk+7:])
	requireError(t, w.Close(), nil)
	requireError(t, w.Flush(), nil)
	if out.closed {
		t.Fatal("closed underlying writer")
	}
	checkChunks(t, out.Bytes(), data, chunk)

	out.Reset()
	write([]byte("flush"))
	requireError(t, w.Flush(), nil)
	w.ResetWriter(&out)
	write([]byte("close"))
	requireError(t, w.Close(), nil)
	r := NewFrameReader(bytes.NewReader(out.Bytes()))
	requireFrame(t, r, []byte("flush"))
	requireFrame(t, r, []byte("close"))
	_, err := r.ReadFrame()
	requireError(t, err, io.EOF)
}

func TestEmptyFrames(t *testing.T) {
	for _, method := range []Method{MethodNone, MethodLZ4} {
		t.Run(method.String(), func(t *testing.T) {
			w := NewFrameWriter(method)
			b := bytes.Clone(requireCompressed(t, w, nil))
			if method == MethodLZ4 && !bytes.Equal(b[HeaderSize:], []byte{0}) {
				t.Fatalf("empty LZ4 payload %x", b[HeaderSize:])
			}
			r := NewFrameReader(bytes.NewReader(b))
			requireFrame(t, r, nil)
			_, err := r.ReadFrame()
			requireError(t, err, io.EOF)
			var out bytes.Buffer
			n, err := w.WriteBlock(&out, nil)
			requireError(t, err, nil)
			if n != int64(len(b)) || !bytes.Equal(out.Bytes(), b) {
				t.Fatalf("WriteBlock(empty) = %x, want %x", out.Bytes(), b)
			}
			message := requireCompressed(t, w, []byte("X"))
			sequence := append(bytes.Repeat(b, 2), message...)
			sequence = append(sequence, b...)
			r.Reset(bytes.NewReader(sequence))
			nread, err := r.Read(nil)
			requireError(t, err, nil)
			if nread != 0 {
				t.Fatalf("empty read consumed %d bytes", nread)
			}
			requireFrame(t, r, nil)
			c, err := r.ReadByte()
			if err != nil || c != 'X' {
				t.Fatalf("ReadByte = %q, %v", c, err)
			}
			_, err = r.ReadByte()
			requireError(t, err, io.EOF)

			r.Reset(bytes.NewReader(sequence))
			var p [4]byte
			nread, err = r.Read(p[:])
			if err != nil || nread != 1 || p[0] != 'X' {
				t.Fatalf("Read = %d, %q, %v", nread, p, err)
			}
			_, err = r.Read(p[:])
			requireError(t, err, io.EOF)
		})
	}
	requireFrame(t, NewFrameReader(bytes.NewReader(makeFrame(MethodLZ4, nil, 0))), nil)
}

func TestExactFrameBoundaries(t *testing.T) {
	payload := wire.AppendUVarInt(nil, 300)
	payload = wire.AppendUInt64(payload, 0xfedcba9876543210)
	payload = wire.AppendString(payload, "seven!!")
	w := NewFrameWriter(MethodLZ4, WithMaxChunkSize(5))
	frame := requireCompressed(t, w, payload)
	sentinel := []byte{0xff, 0xac, 0x02, 0x42}
	data := append(bytes.Clone(frame), sentinel...)
	raw := bytes.NewReader(data)
	fr := NewFrameReader(raw)
	p := make([]byte, len(payload)+10)
	n, err := fr.Read(p)
	if n != 5 || err != nil || !bytes.Equal(p[:n], payload[:5]) || fr.Buffered() != 0 {
		t.Fatalf("first Read = %d, %v, buffered %d", n, err, fr.Buffered())
	}
	if raw.Len() != len(data)-HeaderSize-int(binary.LittleEndian.Uint32(frame[compressedSizeOffset:])-SubHeaderSize) {
		t.Fatal("the first read crossed a frame boundary")
	}

	raw.Reset(data)
	fr.Reset(raw)
	r := wire.NewReader(fr)
	if n, err := r.ReadUVarInt(); n != 300 || err != nil || fr.Buffered() != 3 {
		t.Fatalf("varint = %d, %v, buffered %d", n, err, fr.Buffered())
	}
	if n, err := r.ReadUInt64(); n != 0xfedcba9876543210 || err != nil {
		t.Fatalf("uint64 = %x, %v", n, err)
	}
	if s, err := r.ReadString(); s != "seven!!" || err != nil {
		t.Fatalf("string = %q, %v", s, err)
	}
	if fr.Buffered() != 0 || raw.Len() != len(sentinel) {
		t.Fatalf("buffered %d, source remaining %d, want %d", fr.Buffered(), raw.Len(), len(sentinel))
	}
	r.Reset(raw)
	var rest [4]byte
	requireError(t, r.ReadFull(rest[:]), nil)
	if !bytes.Equal(rest[:], sentinel) {
		t.Fatalf("raw suffix = %x, want %x", rest, sentinel)
	}

	raw.Reset(data)
	fr.Reset(raw)
	b, err := fr.ReadByte()
	if err != nil || b != payload[0] {
		t.Fatalf("first byte %x, %v", b, err)
	}
	prefix := []byte("prefix")
	result, err := fr.ReadFrameAppend(bytes.Clone(prefix))
	requireError(t, err, nil)
	requireFrame(t, fr, payload[5:10])
	if !bytes.Equal(result, append(prefix, payload[1:5]...)) {
		t.Fatalf("appended frame remainder = %x", result)
	}
	fr.Reset(bytes.NewReader(nil))
	result, err = fr.ReadFrameAppend(result)
	requireError(t, err, io.EOF)
	if len(result) != len(prefix)+4 {
		t.Fatalf("failed append changed destination length: %d", len(result))
	}
}

func makeFrame(m Method, payload []byte, outputSize uint32) []byte {
	b := make([]byte, HeaderSize, HeaderSize+len(payload))
	b[methodOffset] = byte(m)
	binary.LittleEndian.PutUint32(b[compressedSizeOffset:], uint32(len(payload)+SubHeaderSize))
	binary.LittleEndian.PutUint32(b[uncompressedSizeOffset:], outputSize)
	b = append(b, payload...)
	cityhash.CH128(b[ChecksumSize:]).AppendLittleEndian(b[:0])
	return b
}

type xorCodec struct{ method Method }

func (c xorCodec) Method() Method { return c.method }

func (c xorCodec) Compress(dst, src []byte) ([]byte, error) {
	for _, b := range src {
		dst = append(dst, b^0xa4)
	}
	return dst, nil
}

func (c xorCodec) Decompress(dst, src []byte, _ int) ([]byte, error) {
	return c.Compress(dst, src)
}

func TestCodecRegistration(t *testing.T) {
	const extension Method = 0x84
	for _, tc := range []struct {
		method Method
		name   string
		valid  bool
	}{
		{MethodNone, "NONE", true},
		{MethodLZ4, "LZ4", true},
		{MethodZSTD, "ZSTD", true},
		{extension, "0x84", false},
	} {
		if tc.method.String() != tc.name || tc.method.Valid() != tc.valid {
			t.Fatalf("method %#02x = %s, %t", uint8(tc.method), tc.method, tc.method.Valid())
		}
	}
	for _, method := range []Method{MethodZSTD, extension} {
		noCodec := NewFrameWriter(method, WithCodec(nil))
		_, err := noCodec.Compress(nil)
		requireError(t, err, ErrUnsupportedCompressionMethod)
		_, err = noCodec.Write([]byte("abc"))
		requireError(t, err, ErrUnsupportedCompressionMethod)
		_, err = noCodec.WriteBlock(io.Discard, nil)
		requireError(t, err, ErrUnsupportedCompressionMethod)
		requireError(t, noCodec.Flush(), ErrUnsupportedCompressionMethod)
		r := NewFrameReader(bytes.NewReader(makeFrame(method, nil, 0)), WithCodec(nil))
		_, err = r.ReadFrame()
		requireError(t, err, ErrUnsupportedCompressionMethod)
	}
	_, err := NewFrameReader(bytes.NewReader(golden(t, "compressed_zstd"))).ReadFrame()
	requireError(t, err, ErrUnsupportedCompressionMethod)

	raw := []byte("a codec hook")
	option := WithCodec(xorCodec{extension})
	frame := requireCompressed(t, NewFrameWriter(extension, option), raw)
	if bytes.Equal(frame[HeaderSize:], raw) {
		t.Fatal("codec did not transform its payload")
	}
	requireFrame(t, NewFrameReader(bytes.NewReader(frame), option), raw)
	builtin := requireCompressed(t, NewFrameWriter(MethodNone, WithCodec(xorCodec{MethodNone})), raw)
	requireFrame(t, NewFrameReader(bytes.NewReader(builtin), WithCodec(xorCodec{MethodNone})), raw)

	c := xorCodec{MethodZSTD}
	encodeOnly := WithZSTD(c.Compress, nil)
	decodeOnly := WithZSTD(nil, c.Decompress)
	frame = requireCompressed(t, NewFrameWriter(MethodZSTD, encodeOnly), raw)
	requireFrame(t, NewFrameReader(bytes.NewReader(frame), decodeOnly), raw)
	_, err = NewFrameWriter(MethodZSTD, decodeOnly).Compress(raw)
	requireError(t, err, ErrUnsupportedCompressionMethod)
	_, err = NewFrameReader(bytes.NewReader(frame), encodeOnly).ReadFrame()
	requireError(t, err, ErrUnsupportedCompressionMethod)
}

func TestCodecFailures(t *testing.T) {
	encode := func(dst, src []byte) ([]byte, error) { return nil, io.ErrClosedPipe }
	decode := func(dst, src []byte, n int) ([]byte, error) { return nil, io.ErrClosedPipe }
	w := NewFrameWriter(MethodZSTD, WithZSTD(encode, decode), WithWriter(io.Discard))
	prefix := []byte("prefix")
	out, err := w.AppendFrames(prefix, []byte("x"))
	requireError(t, err, io.ErrClosedPipe)
	if !bytes.Equal(out, prefix) {
		t.Fatalf("failed encode modified destination: %x", out)
	}
	_, err = w.WriteBlock(io.Discard, []byte("x"))
	requireError(t, err, io.ErrClosedPipe)
	_, err = w.Write([]byte("x"))
	requireError(t, err, nil)
	requireError(t, w.Flush(), io.ErrClosedPipe)
	requireError(t, w.Close(), io.ErrClosedPipe)

	data := makeFrame(MethodZSTD, []byte{1}, 1)
	r := NewFrameReader(bytes.NewReader(data), WithZSTD(nil, decode))
	_, err = r.ReadFrame()
	requireError(t, err, io.ErrClosedPipe)
	wrongLen := WithZSTD(nil, func(dst, src []byte, n int) ([]byte, error) { return dst, nil })
	r = NewFrameReader(bytes.NewReader(data), wrongLen)
	_, err = r.ReadFrame()
	requireError(t, err, ErrInvalidFrameHeader)
}

func TestCodecReturningPayload(t *testing.T) {
	identity := WithZSTD(nil, func(_, src []byte, _ int) ([]byte, error) { return src, nil })
	// The first codec's output capacity would overlap the next frame's LZ4 payload
	// if the reader retained its returned slice as the decode buffer.
	input := bytes.Repeat([]byte("0123456789"), 20)
	frames := makeFrame(MethodZSTD, input, uint32(len(input)))
	lz4Frame := requireCompressed(t, NewFrameWriter(MethodLZ4), input)
	frames = append(frames, lz4Frame...)
	r := NewFrameReader(bytes.NewReader(frames), identity)
	requireFrame(t, r, input)
	requireFrame(t, r, input)
}

func TestTruncatedAndCorruptedFrames(t *testing.T) {
	frame := golden(t, "compressed_lz4")
	raw := new(bytes.Reader)
	r := NewFrameReader(raw, WithMaxCompressedSize(64))
	for i := range len(frame) {
		raw.Reset(frame[:i])
		r.Reset(raw)
		_, err := r.ReadFrame()
		want := io.ErrUnexpectedEOF
		if i == 0 {
			want = io.EOF
		}
		if !errors.Is(err, want) {
			t.Fatalf("truncated at %d: got %v, want %v", i, err, want)
		}
	}

	for i := range len(frame) {
		modified := bytes.Clone(frame)
		modified[i] ^= 1
		raw.Reset(modified)
		r.Reset(raw)
		_, err := r.ReadFrame()
		switch {
		case i == compressedSizeOffset:
			requireError(t, err, io.ErrUnexpectedEOF)
		case i > compressedSizeOffset && i < uncompressedSizeOffset:
			requireError(t, err, ErrSizeLimitExceeded)
		default:
			bad, ok := errors.AsType[*CorruptedDataError](err)
			if !ok {
				t.Fatalf("corruption at %d: got %v, want checksum mismatch", i, err)
			}
			if bad.Actual == bad.Reference || bad.CompressedSize != uint32(len(frame)-ChecksumSize) ||
				bad.UncompressedSize != binary.LittleEndian.Uint32(modified[uncompressedSizeOffset:]) ||
				!strings.Contains(bad.Error(), bad.Actual.String()) || !strings.Contains(bad.Error(), bad.Reference.String()) {
				t.Fatalf("corruption at %d: invalid error detail: %v", i, bad)
			}
		}
	}
	shorter := bytes.Clone(frame)
	shorter[compressedSizeOffset]--
	raw.Reset(shorter)
	r.Reset(raw)
	_, err := r.ReadFrame()
	if _, ok := errors.AsType[*CorruptedDataError](err); !ok {
		t.Fatalf("decreased compressed size: %v", err)
	}
}

func TestFrameSizeLimits(t *testing.T) {
	for _, tc := range []struct {
		name            string
		compressed, raw uint32
		options         []ReaderOption
		limit           bool
	}{
		{"size zero", 0, 0, nil, false},
		{"size one", 1, 0, nil, false},
		{"size eight", 8, 0, nil, false},
		{"huge compressed", math.MaxUint32, 0, nil, true},
		{"huge uncompressed", SubHeaderSize, math.MaxUint32, nil, true},
		{"default compressed limit", DefaultMaxCompressedSize + SubHeaderSize + 1, 0, nil, true},
		{"default uncompressed limit", SubHeaderSize, DefaultMaxUncompressedSize + 1, nil, true},
		{"configured compressed", SubHeaderSize + 3, 0, []ReaderOption{WithMaxCompressedSize(2)}, true},
		{"configured uncompressed", SubHeaderSize, 3, []ReaderOption{WithMaxUncompressedSize(2)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header [HeaderSize]byte
			binary.LittleEndian.PutUint32(header[compressedSizeOffset:], tc.compressed)
			binary.LittleEndian.PutUint32(header[uncompressedSizeOffset:], tc.raw)
			raw := bytes.NewReader(append(header[:], "sentinel"...))
			r := NewFrameReader(raw, tc.options...)
			_, err := r.ReadFrame()
			requireError(t, err, ErrInvalidFrameHeader)
			if tc.limit {
				requireError(t, err, ErrSizeLimitExceeded)
			}
			if cap(r.raw) != 0 || cap(r.data) != 0 || raw.Len() != len("sentinel") {
				t.Fatal("invalid header allocated or read payload")
			}
		})
	}
	b := makeFrame(MethodNone, []byte("ok"), 2)
	requireFrame(t, NewFrameReader(bytes.NewReader(b), WithMaxCompressedSize(2), WithMaxUncompressedSize(2)), []byte("ok"))
}

func TestInvalidDecodedSizeAndPayload(t *testing.T) {
	for _, tc := range []struct {
		method  Method
		payload []byte
		size    uint32
		badLZ4  bool
	}{
		{MethodNone, []byte("abc"), 2, false},
		{MethodNone, []byte("a"), 2, false},
		{MethodLZ4, []byte{0x10}, 2, true},
		{MethodLZ4, []byte{0}, 2, false},
		{MethodLZ4, nil, 2, false},
		{MethodLZ4, []byte{0x10, 'x'}, 0, true},
		{MethodLZ4, []byte{0x10, 'x'}, 2, false},
	} {
		r := NewFrameReader(bytes.NewReader(makeFrame(tc.method, tc.payload, tc.size)))
		_, err := r.ReadFrame()
		requireError(t, err, ErrInvalidFrameHeader)
		if tc.badLZ4 {
			requireError(t, err, lz4block.ErrInvalidSourceShortBuffer)
		}
		if r.Buffered() != 0 {
			t.Fatal("a failed decode exposed unverified data")
		}
	}
}

func TestLZ4ExpansionLimit(t *testing.T) {
	frame := makeFrame(MethodLZ4, []byte{0x10, 'x'}, 2*255+257)
	r := NewFrameReader(bytes.NewReader(frame))
	_, err := r.ReadFrame()
	requireError(t, err, ErrInvalidFrameHeader)
	requireError(t, err, ErrSizeLimitExceeded)
	if cap(r.data) != 0 {
		t.Fatal("reader allocated an output buffer for an impossible LZ4 size")
	}
}

func TestWriterErrorsAndReset(t *testing.T) {
	for _, limit := range []int{-1, 0} {
		w := NewFrameWriter(MethodNone, WithMaxChunkSize(limit))
		_, err := w.Compress(nil)
		requireError(t, err, ErrSizeLimitExceeded)
		_, err = w.Write([]byte("abc"))
		requireError(t, err, ErrSizeLimitExceeded)
		requireError(t, w.Flush(), ErrSizeLimitExceeded)
	}
	if strconv.IntSize > 32 {
		large := uint64(math.MaxUint32)
		_, err := NewFrameWriter(MethodNone, WithMaxChunkSize(int(large+1))).Compress(nil)
		requireError(t, err, ErrSizeLimitExceeded)
	}
	requireError(t, checkPayloadSize(math.MaxInt), ErrSizeLimitExceeded)
	w := NewFrameWriter(MethodNone, WithMaxChunkSize(4))
	_, err := w.Write([]byte("abcd"))
	requireError(t, err, errMissingWriter)
	_, err = w.WriteBlock(nil, nil)
	requireError(t, err, errMissingWriter)

	partial := writerFunc(func(p []byte) (int, error) { return 2, io.ErrClosedPipe })
	n, err := w.WriteBlock(partial, []byte("abcdefgh"))
	requireError(t, err, io.ErrClosedPipe)
	if n != 2 {
		t.Fatalf("written wire bytes = %d", n)
	}

	w.Reset(partial)
	accepted, err := w.Write([]byte("abcdef"))
	requireError(t, err, io.ErrClosedPipe)
	if accepted != 4 {
		t.Fatalf("accepted source bytes = %d", accepted)
	}
	accepted, err = w.Write([]byte("abc"))
	requireError(t, err, io.ErrClosedPipe)
	if accepted != 0 {
		t.Fatalf("accepted %d bytes after a stream error", accepted)
	}
	requireError(t, w.Flush(), io.ErrClosedPipe)

	var out bytes.Buffer
	short := writerFunc(func(p []byte) (int, error) { return out.Write(p[:min(2, len(p))]) })
	w.Reset(short)
	accepted, err = w.Write([]byte("abcdef"))
	requireError(t, err, nil)
	if accepted != 6 {
		t.Fatalf("accepted after reset = %d", accepted)
	}
	requireError(t, w.Close(), nil)
	checkChunks(t, out.Bytes(), []byte("abcdef"), 4)
	out.Reset()
	n, err = w.WriteBlock(short, []byte("abcdef"))
	requireError(t, err, nil)
	if n != int64(out.Len()) {
		t.Fatalf("WriteBlock short-write count = %d, want %d", n, out.Len())
	}
	checkChunks(t, out.Bytes(), []byte("abcdef"), 4)

	_, err = w.Write([]byte("old"))
	requireError(t, err, nil)
	w.Reset(short)
	out.Reset()
	requireError(t, w.Close(), nil)
	if out.Len() != 0 {
		t.Fatal("Reset did not discard staged data")
	}
}

func TestScratchReuse(t *testing.T) {
	rngLike := bytes.Repeat([]byte{0xf1, 0x22, 0xb3, 0x44, 0x55}, 300)
	var raw bytes.Reader
	r := NewFrameReader(&raw)
	w := NewFrameWriter(MethodLZ4, WithWriter(io.Discard))
	if allocs := testing.AllocsPerRun(100, func() {
		b, err := w.Compress(rngLike)
		if err != nil {
			t.Fatal(err)
		}
		raw.Reset(b)
		r.Reset(&raw)
		requireFrame(t, r, rngLike)
		if n, err := w.Write(rngLike); n != len(rngLike) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("steady state allocated %g times", allocs)
	}
}
