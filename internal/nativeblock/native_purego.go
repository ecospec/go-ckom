//go:build purego

package nativeblock

import "encoding/binary"

const littleEndian = false

func fixedWidth[T fixedValue]() int {
	var zero T
	return binary.Size(zero)
}

func fixedBytes[T fixedValue]([]T) []byte { panic("nativeblock: native byte view is disabled") }

func arenaString(data []byte) string { return string(data) }

// ImmutableString views data that will never be modified.
func ImmutableString(data []byte) string { return arenaString(data) }
