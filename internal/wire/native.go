//go:build !purego

package wire

import (
	"encoding/binary"
	"unsafe"
)

var littleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

func uint64Bytes(v []uint64) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(v))), len(v)*8)
}

func ownedString(b []byte) string { return unsafe.String(unsafe.SliceData(b), len(b)) }
