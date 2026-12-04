package chframe

import (
	"bytes"
	"testing"
)

func TestReaderAlternatesNoneAndLZ4Buffers(t *testing.T) {
	plain := NewFrameWriter(MethodNone)
	compressed := NewFrameWriter(MethodLZ4)
	var encoded []byte
	want := [][]byte{[]byte("first"), bytes.Repeat([]byte("abcd"), 2500), []byte("third"), []byte("fourth")}
	for i, data := range want {
		w := plain
		if i%2 != 0 {
			w = compressed
		}
		var err error
		encoded, err = w.AppendFrames(encoded, data)
		if err != nil {
			t.Fatal(err)
		}
	}
	r := NewFrameReader(bytes.NewReader(encoded))
	for i, expected := range want {
		data, err := r.ReadFrame()
		if err != nil || !bytes.Equal(data, expected) {
			t.Fatalf("frame %d: length %d, error %v", i, len(data), err)
		}
		if cap(data) != len(data) {
			t.Fatalf("frame %d exposes spare capacity", i)
		}
	}
}

func TestRecycleClearsReaderConfigurationAndBuffers(t *testing.T) {
	payload := bytes.Repeat([]byte("secret"), 128)
	frame, err := NewFrameWriter(MethodLZ4).Compress(payload)
	if err != nil {
		t.Fatal(err)
	}
	r := NewFrameReader(bytes.NewReader(frame),
		WithMaxCompressedSize(512), WithMaxUncompressedSize(1024),
		WithZSTD(nil, func(dst, src []byte, _ int) ([]byte, error) {
			return append(dst, src...), nil
		}),
	)
	if _, err := r.ReadByte(); err != nil {
		t.Fatal(err)
	}
	if r.Buffered() == 0 {
		t.Fatal("expected unread data before return")
	}

	r.Recycle(1024)
	if r.src != nil || r.Buffered() != 0 || len(r.codecs) != 0 ||
		r.maxCompressedSize != DefaultMaxCompressedSize || r.maxUncompressedSize != DefaultMaxUncompressedSize {
		t.Fatal("recycled reader retained request state")
	}
	for _, buf := range [][]byte{r.raw, r.decoded} {
		for _, b := range buf[:cap(buf)] {
			if b != 0 {
				t.Fatal("recycled reader retained payload")
			}
		}
	}

	r.Reset(bytes.NewReader(frame))
	got, err := r.ReadFrame()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("recycled reader returned %d bytes, error %v", len(got), err)
	}
	r.Recycle(1)
	if r.raw != nil || r.decoded != nil {
		t.Fatal("recycled reader retained oversized buffers")
	}
}
