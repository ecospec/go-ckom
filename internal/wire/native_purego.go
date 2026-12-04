//go:build purego

package wire

const littleEndian = false

// The scalar paths are selected at compile time in purego builds.
func uint64Bytes([]uint64) []byte { panic("wire: native byte view is disabled") }

func ownedString(b []byte) string { return string(b) }
