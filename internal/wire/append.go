package wire

import (
	"encoding/binary"
	"math"
)

type wireInt interface {
	int8 | uint8 | int16 | uint16 | int32 | uint32 | int64 | uint64
}

// AppendVarint appends a ClickHouse unsigned wire varint.
func AppendVarint(dst []byte, v uint64) []byte {
	if v < 0x80 {
		return append(dst, byte(v))
	}
	return binary.AppendUvarint(dst, v)
}

func AppendUVarInt(dst []byte, v uint64) []byte { return AppendVarint(dst, v) }

func AppendString(dst []byte, s string) []byte {
	return append(AppendUVarInt(dst, uint64(len(s))), s...)
}

func AppendBytes(dst []byte, b []byte) []byte {
	return append(AppendUVarInt(dst, uint64(len(b))), b...)
}

func AppendBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func AppendUInt8(dst []byte, v uint8) []byte   { return append(dst, v) }
func AppendUInt16(dst []byte, v uint16) []byte { return binary.LittleEndian.AppendUint16(dst, v) }
func AppendUInt32(dst []byte, v uint32) []byte { return binary.LittleEndian.AppendUint32(dst, v) }
func AppendUInt64(dst []byte, v uint64) []byte { return binary.LittleEndian.AppendUint64(dst, v) }
func AppendInt8(dst []byte, v int8) []byte     { return AppendUInt8(dst, uint8(v)) }
func AppendInt16(dst []byte, v int16) []byte   { return AppendUInt16(dst, uint16(v)) }
func AppendInt32(dst []byte, v int32) []byte   { return AppendUInt32(dst, uint32(v)) }
func AppendInt64(dst []byte, v int64) []byte   { return AppendUInt64(dst, uint64(v)) }

func AppendFloat32(dst []byte, v float32) []byte {
	return AppendUInt32(dst, math.Float32bits(v))
}

func AppendFloat64(dst []byte, v float64) []byte {
	return AppendUInt64(dst, math.Float64bits(v))
}
