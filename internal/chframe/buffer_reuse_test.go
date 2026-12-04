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
