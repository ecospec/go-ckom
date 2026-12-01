package nativeblock

import (
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type ColInt8 struct{ scalar[int8, int8Codec] }
type int8Codec struct{}

func (int8Codec) name() string                      { return "Int8" }
func (int8Codec) read(r *wire.Reader) (int8, error) { return r.ReadInt8() }
func (int8Codec) write(w output, v int8) error      { return w.WriteInt8(v) }

type ColInt16 struct{ scalar[int16, int16Codec] }
type int16Codec struct{}

func (int16Codec) name() string                       { return "Int16" }
func (int16Codec) read(r *wire.Reader) (int16, error) { return r.ReadInt16() }
func (int16Codec) write(w output, v int16) error      { return w.WriteInt16(v) }

type ColInt32 struct{ scalar[int32, int32Codec] }
type int32Codec struct{}

func (int32Codec) name() string                       { return "Int32" }
func (int32Codec) read(r *wire.Reader) (int32, error) { return r.ReadInt32() }
func (int32Codec) write(w output, v int32) error      { return w.WriteInt32(v) }

type ColInt64 struct{ scalar[int64, int64Codec] }
type int64Codec struct{}

func (int64Codec) name() string                       { return "Int64" }
func (int64Codec) read(r *wire.Reader) (int64, error) { return r.ReadInt64() }
func (int64Codec) write(w output, v int64) error      { return w.WriteInt64(v) }

type ColUInt8 struct{ scalar[uint8, uInt8Codec] }
type uInt8Codec struct{}

func (uInt8Codec) name() string                       { return "UInt8" }
func (uInt8Codec) read(r *wire.Reader) (uint8, error) { return r.ReadUInt8() }
func (uInt8Codec) write(w output, v uint8) error      { return w.WriteUInt8(v) }

type ColUInt16 struct{ scalar[uint16, uInt16Codec] }
type uInt16Codec struct{}

func (uInt16Codec) name() string                        { return "UInt16" }
func (uInt16Codec) read(r *wire.Reader) (uint16, error) { return r.ReadUInt16() }
func (uInt16Codec) write(w output, v uint16) error      { return w.WriteUInt16(v) }

type ColUInt32 struct{ scalar[uint32, uInt32Codec] }
type uInt32Codec struct{}

func (uInt32Codec) name() string                        { return "UInt32" }
func (uInt32Codec) read(r *wire.Reader) (uint32, error) { return r.ReadUInt32() }
func (uInt32Codec) write(w output, v uint32) error      { return w.WriteUInt32(v) }

type ColUInt64 struct{ scalar[uint64, uInt64Codec] }
type uInt64Codec struct{}

func (uInt64Codec) name() string                        { return "UInt64" }
func (uInt64Codec) read(r *wire.Reader) (uint64, error) { return r.ReadUInt64() }
func (uInt64Codec) write(w output, v uint64) error      { return w.WriteUInt64(v) }

type ColFloat32 struct{ scalar[float32, float32Codec] }
type float32Codec struct{}

func (float32Codec) name() string                         { return "Float32" }
func (float32Codec) read(r *wire.Reader) (float32, error) { return r.ReadFloat32() }
func (float32Codec) write(w output, v float32) error      { return w.WriteFloat32(v) }

type ColFloat64 struct{ scalar[float64, float64Codec] }
type float64Codec struct{}

func (float64Codec) name() string                         { return "Float64" }
func (float64Codec) read(r *wire.Reader) (float64, error) { return r.ReadFloat64() }
func (float64Codec) write(w output, v float64) error      { return w.WriteFloat64(v) }

type ColBool struct{ scalar[bool, boolCodec] }
type boolCodec struct{}

func (boolCodec) name() string                      { return "Bool" }
func (boolCodec) read(r *wire.Reader) (bool, error) { return r.ReadBool() }
func (boolCodec) write(w output, v bool) error      { return w.WriteBool(v) }

type ColInt128 struct {
	scalar[cktype.Int128, int128Codec]
}
type int128Codec struct{}

func (int128Codec) name() string { return "Int128" }
func (int128Codec) read(r *wire.Reader) (cktype.Int128, error) {
	return binaryRead(r, 16, cktype.ReadInt128Binary)
}
func (int128Codec) write(w output, v cktype.Int128) error {
	return binaryWrite(w, v, cktype.Int128.AppendBinary)
}

type ColInt256 struct {
	scalar[cktype.Int256, int256Codec]
}
type int256Codec struct{}

func (int256Codec) name() string { return "Int256" }
func (int256Codec) read(r *wire.Reader) (cktype.Int256, error) {
	return binaryRead(r, 32, cktype.ReadInt256Binary)
}
func (int256Codec) write(w output, v cktype.Int256) error {
	return binaryWrite(w, v, cktype.Int256.AppendBinary)
}

type ColUInt128 struct {
	scalar[cktype.UInt128, uInt128Codec]
}
type uInt128Codec struct{}

func (uInt128Codec) name() string { return "UInt128" }
func (uInt128Codec) read(r *wire.Reader) (cktype.UInt128, error) {
	return binaryRead(r, 16, cktype.ReadUInt128Binary)
}
func (uInt128Codec) write(w output, v cktype.UInt128) error {
	return binaryWrite(w, v, cktype.UInt128.AppendBinary)
}

type ColUInt256 struct {
	scalar[cktype.UInt256, uInt256Codec]
}
type uInt256Codec struct{}

func (uInt256Codec) name() string { return "UInt256" }
func (uInt256Codec) read(r *wire.Reader) (cktype.UInt256, error) {
	return binaryRead(r, 32, cktype.ReadUInt256Binary)
}
func (uInt256Codec) write(w output, v cktype.UInt256) error {
	return binaryWrite(w, v, cktype.UInt256.AppendBinary)
}

type ColBFloat16 struct {
	scalar[cktype.BFloat16, bFloat16Codec]
}
type bFloat16Codec struct{}

func (bFloat16Codec) name() string { return "BFloat16" }
func (bFloat16Codec) read(r *wire.Reader) (cktype.BFloat16, error) {
	v, err := r.ReadUInt16()
	return cktype.BFloat16FromBits(v), err
}
func (bFloat16Codec) write(w output, v cktype.BFloat16) error { return w.WriteUInt16(v.Bits()) }

type ColDate struct{ scalar[cktype.Date, dateCodec] }
type dateCodec struct{}

func (dateCodec) name() string { return "Date" }
func (dateCodec) read(r *wire.Reader) (cktype.Date, error) {
	v, err := r.ReadUInt16()
	return cktype.Date(v), err
}
func (dateCodec) write(w output, v cktype.Date) error { return w.WriteUInt16(uint16(v)) }

type ColDate32 struct {
	scalar[cktype.Date32, date32Codec]
}
type date32Codec struct{}

func (date32Codec) name() string { return "Date32" }
func (date32Codec) read(r *wire.Reader) (cktype.Date32, error) {
	v, err := r.ReadInt32()
	return cktype.Date32(v), err
}
func (date32Codec) write(w output, v cktype.Date32) error { return w.WriteInt32(v.Days()) }

type ColTime struct{ scalar[cktype.Time, timeCodec] }
type timeCodec struct{}

func (timeCodec) name() string { return "Time" }
func (timeCodec) read(r *wire.Reader) (cktype.Time, error) {
	v, err := r.ReadInt32()
	if err != nil {
		return 0, err
	}
	return cktype.NewTime(v)
}
func (timeCodec) write(w output, v cktype.Time) error {
	return binaryWrite(w, v, cktype.Time.AppendBinary)
}

type ColPoint struct {
	scalar[cktype.Point, pointCodec]
}
type pointCodec struct{}

func (pointCodec) name() string { return "Point" }
func (pointCodec) read(r *wire.Reader) (cktype.Point, error) {
	return binaryRead(r, 16, func(b []byte) (cktype.Point, int, error) {
		var v cktype.Point
		n, err := v.ReadBinary(b)
		return v, n, err
	})
}
func (pointCodec) write(w output, v cktype.Point) error {
	return binaryWrite(w, v, cktype.Point.AppendBinary)
}

func (c *ColTime) AppendAny(v any) error {
	t, ok := v.(cktype.Time)
	if !ok {
		return badValue(c.Type(), v)
	}
	if _, err := cktype.NewTime(t.Seconds()); err != nil {
		return err
	}
	return c.values.AppendAny(t)
}
func (c *ColPoint) AppendAny(v any) error {
	p, ok := v.(cktype.Point)
	if !ok {
		return badValue(c.Type(), v)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	return c.values.AppendAny(p)
}
