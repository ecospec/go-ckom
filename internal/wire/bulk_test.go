package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
)

func TestBulkUint64WireOrderAndLimits(t *testing.T) {
	input := []uint64{0, 1, 0x123456789abcdef0, ^uint64(0)}
	var encoded []byte
	for _, n := range input {
		encoded = binary.LittleEndian.AppendUint64(encoded, n)
	}
	w := NewWriter(nil, WithMaxBufferLen(len(encoded)))
	if err := w.WriteUint64s(input); err != nil || !bytes.Equal(w.Bytes(), encoded) {
		t.Fatalf("WriteUint64s = %x, %v; want %x", w.Bytes(), err, encoded)
	}
	if err := w.WriteUint64s(input); !errors.Is(err, ErrBufferLimitExceeded) || w.Len() != len(encoded) {
		t.Fatalf("oversized write: %d, %v", w.Len(), err)
	}
	out := make([]uint64, len(input))
	r := NewReader(bytes.NewReader(encoded), WithMaxAllocLen(len(encoded)))
	if err := r.ReadUint64s(out); err != nil || !slices.Equal(out, input) {
		t.Fatalf("ReadUint64s = %x, %v; want %x", out, err, input)
	}
	for _, truncated := range []int{1, 8} {
		r.Reset(bytes.NewReader(encoded[:len(encoded)-truncated]))
		if err := r.ReadUint64s(out); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("short vector read: %v", err)
		}
	}
	r = NewReader(bytes.NewReader(encoded), WithMaxAllocLen(len(encoded)-1))
	if err := r.ReadUint64s(out); !errors.Is(err, ErrSizeLimitExceeded) {
		t.Fatalf("oversized vector read: %v", err)
	}
}
