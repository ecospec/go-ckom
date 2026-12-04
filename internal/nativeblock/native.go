//go:build !purego

package nativeblock

import (
	"encoding/binary"
	"unsafe"
)

var littleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

func fixedWidth[T fixedValue]() int {
	var zero T
	return int(unsafe.Sizeof(zero))
}

// Only fixed-width types with no pointers and no padding may be viewed as bytes.
func fixedBytes[T fixedValue](data []T) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(data))), len(data)*fixedWidth[T]())
}

func arenaString(data []byte) string {
	return unsafe.String(unsafe.SliceData(data), len(data))
}

// ImmutableString views data that will never be modified.
func ImmutableString(data []byte) string { return arenaString(data) }
