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
	"os"
	"runtime"
	"testing"

	"github.com/ecospec/go-ckom/internal/cityhash"
	"github.com/ecospec/go-ckom/internal/lz4block"
	"github.com/ecospec/go-ckom/internal/wire"
)

func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/data_" + name + ".raw")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func requireErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func requireFrame(t *testing.T, r *FrameReader, want []byte) {
	t.Helper()
	got, err := r.ReadFrame()
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("frame len=%d want=%d err=%v", len(got), len(want), err)
	}
	if cap(got) != len(got) {
		t.Fatal("ReadFrame exposed spare capacity")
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

func TestGoldensAndCodecs(t *testing.T) {
	raw := golden(t, "raw")
	for _, tc := range []struct {
		name string
		m    Method
	}{{"none", MethodNone}, {"lz4", MethodLZ4}, {"lz4hc", MethodLZ4}, {"zstd", MethodZSTD}} {
		t.Run(tc.name, func(t *testing.T) {
			b := golden(t, "compressed_"+tc.name)
			var ro []ReaderOption
			var wo []WriterOption
			if tc.m == MethodZSTD {
				hook := WithZSTD(
					func(dst, src []byte) ([]byte, error) { return append(dst, b[HeaderSize:]...), nil },
					func(dst, src []byte, size int) ([]byte, error) { return append(dst, raw...), nil },
				)
				ro, wo = []ReaderOption{hook}, []WriterOption{hook}
			}
			r := NewFrameReader(bytes.NewReader(b), ro...)
			requireFrame(t, r, raw)
			_, err := r.ReadFrame()
			requireErr(t, err, io.EOF)
			if tc.name != "lz4hc" {
				out, err := NewFrameWriter(tc.m, wo...).Compress(raw)
				requireErr(t, err, nil)
				if !bytes.Equal(out, b) {
					t.Fatalf("golden mismatch\ngot  %x\nwant %x", out, b)
				}
			}
		})
	}

	_, err := NewFrameReader(bytes.NewReader(golden(t, "compressed_zstd"))).ReadFrame()
	requireErr(t, err, ErrUnsupportedCompressionMethod)
	_, err = NewFrameWriter(MethodZSTD).Compress(raw)
	requireErr(t, err, ErrUnsupportedCompressionMethod)
	if MethodNone.String() != "NONE" || MethodLZ4.String() != "LZ4" || MethodZSTD.String() != "ZSTD" || !MethodLZ4.Valid() || Method(0x84).Valid() {
		t.Fatal("method metadata mismatch")
	}

	// Codec returning src slice must not alias subsequent LZ4 frame decode buffer.
	identity := WithZSTD(nil, func(_, src []byte, _ int) ([]byte, error) { return src, nil })
	sample := bytes.Repeat([]byte("0123456789"), 20)
	lz4Frame, err := NewFrameWriter(MethodLZ4).Compress(sample)
	requireErr(t, err, nil)
	both := append(makeFrame(MethodZSTD, sample, uint32(len(sample))), lz4Frame...)
	r := NewFrameReader(bytes.NewReader(both), identity)
	requireFrame(t, r, sample)
	requireFrame(t, r, sample)
}

func TestChunkingStreamingAndBoundaries(t *testing.T) {
	data := make([]byte, 2*DefaultMaxChunkSize+100)
	for i := range data {
		data[i] = byte(i*13 + i>>8)
	}
	var out bytes.Buffer
	w := NewFrameWriter(MethodLZ4, WithWriter(&out))
	n, err := w.Write(data)
	requireErr(t, err, nil)
	requireErr(t, w.Close(), nil)
	if n != len(data) {
		t.Fatalf("wrote %d want %d", n, len(data))
	}
	r := NewFrameReader(bytes.NewReader(out.Bytes()))
	var decoded bytes.Buffer
	_, err = io.Copy(&decoded, r)
	requireErr(t, err, nil)
	if !bytes.Equal(decoded.Bytes(), data) {
		t.Fatal("chunked stream mismatch")
	}

	// WriteString & exact boundaries
	out.Reset()
	w = NewFrameWriter(MethodLZ4, WithMaxChunkSize(5), WithWriter(&out))
	ns, err := io.WriteString(w, "hello world!")
	requireErr(t, err, nil)
	requireErr(t, w.Close(), nil)
	if ns != 12 {
		t.Fatalf("WriteString = %d", ns)
	}
	sentinel := []byte{0xff, 0x42}
	raw := bytes.NewReader(append(out.Bytes(), sentinel...))
	fr := NewFrameReader(raw)
	got := make([]byte, 12)
	_, err = io.ReadFull(fr, got)
	requireErr(t, err, nil)
	if string(got) != "hello world!" || fr.Buffered() != 0 || raw.Len() != 2 {
		t.Fatalf("got %q buffered %d rem %d", got, fr.Buffered(), raw.Len())
	}

	// Empty frames + wire.Reader over FrameReader
	emptyFrame, err := NewFrameWriter(MethodLZ4).Compress(nil)
	requireErr(t, err, nil)
	requireFrame(t, NewFrameReader(bytes.NewReader(emptyFrame)), nil)
	payload := wire.AppendString(wire.AppendUVarInt(nil, 300), "ok")
	framed, err := NewFrameWriter(MethodNone, WithMaxChunkSize(4)).Compress(payload)
	requireErr(t, err, nil)
	wr := wire.NewReader(NewFrameReader(bytes.NewReader(framed)))
	if v, err := wr.ReadUVarInt(); err != nil || v != 300 {
		t.Fatalf("varint = %d, %v", v, err)
	}
	if s, err := wr.ReadString(); err != nil || s != "ok" {
		t.Fatalf("string = %q, %v", s, err)
	}
}

func TestLimitsCorruptionAndRecycle(t *testing.T) {
	frame := golden(t, "compressed_lz4")
	for i := range len(frame) {
		r := NewFrameReader(bytes.NewReader(frame[:i]))
		_, err := r.ReadFrame()
		want := io.ErrUnexpectedEOF
		if i == 0 {
			want = io.EOF
		}
		requireErr(t, err, want)
	}
	for i := range len(frame) {
		bad := bytes.Clone(frame)
		bad[i] ^= 1
		_, err := NewFrameReader(bytes.NewReader(bad), WithMaxCompressedSize(64)).ReadFrame()
		if err == nil {
			t.Fatalf("bit flip at %d went undetected", i)
		}
	}
	badChecksum := bytes.Clone(frame)
	badChecksum[0] ^= 1
	_, err := NewFrameReader(bytes.NewReader(badChecksum)).ReadFrame()
	if _, ok := errors.AsType[*CorruptedDataError](err); !ok {
		t.Fatalf("want CorruptedDataError, got %v", err)
	}

	// Pre-allocation bombs (2 GiB header & 128 MiB LZ4 expansion bomb)
	for _, rawSize := range []uint32{2 << 30, DefaultMaxUncompressedSize} {
		bomb := makeFrame(MethodLZ4, []byte{0x10, 'A'}, rawSize)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := NewFrameReader(bytes.NewReader(bomb)).ReadFrame()
		runtime.ReadMemStats(&after)
		requireErr(t, err, ErrSizeLimitExceeded)
		if after.TotalAlloc-before.TotalAlloc >= 32<<20 {
			t.Fatalf("allocated %d bytes for bomb size %d", after.TotalAlloc-before.TotalAlloc, rawSize)
		}
	}

	// Bad LZ4 / wrong decoded size
	for _, tc := range []struct {
		m       Method
		payload []byte
		size    uint32
		badLZ4  bool
	}{
		{MethodNone, []byte("abc"), 2, false},
		{MethodLZ4, []byte{0x10}, 2, true},
		{MethodLZ4, []byte{0x10, 'x'}, 2, false},
	} {
		_, err := NewFrameReader(bytes.NewReader(makeFrame(tc.m, tc.payload, tc.size))).ReadFrame()
		requireErr(t, err, ErrInvalidFrameHeader)
		if tc.badLZ4 {
			requireErr(t, err, lz4block.ErrInvalidSourceShortBuffer)
		}
	}

	// Writer errors & Recycle + 0-alloc steady state
	_, err = NewFrameWriter(MethodNone, WithMaxChunkSize(0)).Compress(nil)
	requireErr(t, err, ErrSizeLimitExceeded)
	_, err = NewFrameWriter(MethodNone).Write([]byte("a"))
	requireErr(t, err, errMissingWriter)

	r := NewFrameReader(bytes.NewReader(frame), WithMaxCompressedSize(512), WithMaxUncompressedSize(1024))
	_, err = r.ReadByte()
	requireErr(t, err, nil)
	r.Recycle(1024)
	if r.src != nil || r.Buffered() != 0 || r.maxCompressedSize != DefaultMaxCompressedSize {
		t.Fatal("Recycle retained request state")
	}
	r.Reset(bytes.NewReader(frame))
	requireFrame(t, r, golden(t, "raw"))
	r.Recycle(1)
	if r.raw != nil || r.decoded != nil {
		t.Fatal("Recycle retained oversized buffers")
	}

	sample := bytes.Repeat([]byte{0xf1, 0x22, 0xb3, 0x44, 0x55}, 300)
	var br bytes.Reader
	fr := NewFrameReader(&br)
	fw := NewFrameWriter(MethodLZ4, WithWriter(io.Discard))
	if allocs := testing.AllocsPerRun(100, func() {
		b, err := fw.Compress(sample)
		if err != nil {
			t.Fatal(err)
		}
		br.Reset(b)
		fr.Reset(&br)
		requireFrame(t, fr, sample)
		if _, err := fw.Write(sample); err != nil {
			t.Fatal(err)
		}
		if err := fw.Flush(); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("steady state allocated %g times", allocs)
	}
}

func FuzzFrameDecode(f *testing.F) {
	f.Add(makeFrame(MethodNone, []byte("hello clickhouse"), 16), uint32(16), true)
	f.Add([]byte{0x10, 'A'}, uint32(1), false)
	f.Fuzz(func(t *testing.T, data []byte, outSize uint32, rawWire bool) {
		const capLimit = 64 << 10
		if rawWire {
			_, _ = NewFrameReader(bytes.NewReader(data), WithMaxCompressedSize(capLimit), WithMaxUncompressedSize(capLimit)).ReadFrame()
			return
		}
		if len(data) > capLimit {
			data = data[:capLimit]
		}
		clamped := outSize % capLimit
		out, err := NewFrameReader(bytes.NewReader(makeFrame(MethodLZ4, data, clamped)), WithMaxCompressedSize(capLimit+SubHeaderSize), WithMaxUncompressedSize(capLimit)).ReadFrame()
		if err == nil && uint32(len(out)) != clamped {
			t.Fatalf("decoded len %d != %d", len(out), clamped)
		}
	})
}
