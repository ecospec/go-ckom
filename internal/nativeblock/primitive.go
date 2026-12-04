package nativeblock

import (
	"encoding/binary"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type ColInt8 = primitiveColumn[int8]
type ColInt16 = primitiveColumn[int16]
type ColInt32 = primitiveColumn[int32]
type ColInt64 = primitiveColumn[int64]
type ColUInt8 = primitiveColumn[uint8]
type ColUInt16 = primitiveColumn[uint16]
type ColUInt32 = primitiveColumn[uint32]
type ColUInt64 = primitiveColumn[uint64]
type ColFloat32 = primitiveColumn[float32]
type ColFloat64 = primitiveColumn[float64]
type ColInt128 = primitiveColumn[cktype.Int128]
type ColInt256 = primitiveColumn[cktype.Int256]
type ColUInt128 = primitiveColumn[cktype.UInt128]
type ColUInt256 = primitiveColumn[cktype.UInt256]
type ColBFloat16 = primitiveColumn[cktype.BFloat16]

type primitiveColumn[T fixedValue] struct{ fixed[T] }

func (*primitiveColumn[T]) Type() string { return chtype.GoScalarKind[T]().String() }

type ColDate struct{ fixed[cktype.Date] }

func (*ColDate) Type() string { return "Date" }

type ColDate32 struct{ fixed[cktype.Date32] }

func (*ColDate32) Type() string { return "Date32" }

type ColBool struct{ fieldColumn[bool, boolCodec] }

func (c *ColBool) AppendSlice(src []bool) { c.Data = append(c.Data, src...) }

type boolCodec struct{}

func (boolCodec) name() string { return "Bool" }
func (boolCodec) width() int   { return 1 }
func (boolCodec) readField(b []byte) (bool, int, error) {
	if b[0] > 1 {
		return false, 0, wire.ErrInvalidBool
	}
	return b[0] == 1, 1, nil
}
func (boolCodec) appendField(b []byte, v bool) ([]byte, error) {
	return wire.AppendBool(b, v), nil
}

type ColTime struct {
	fieldColumn[cktype.Time, timeCodec]
}
type timeCodec struct{}

func (timeCodec) name() string { return "Time" }
func (timeCodec) width() int   { return 4 }
func (timeCodec) readField(b []byte) (cktype.Time, int, error) {
	v, err := cktype.NewTime(int32(binary.LittleEndian.Uint32(b)))
	return v, 4, err
}
func (timeCodec) appendField(b []byte, v cktype.Time) ([]byte, error) {
	return v.AppendBinary(b)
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

func (c *ColDate) AppendTimes(times []time.Time) error {
	return appendDates(&c.values, times, cktype.DateFromTime)
}

func (c *ColDate32) AppendTimes(times []time.Time) error {
	return appendDates(&c.values, times, func(t time.Time) (cktype.Date32, error) {
		return cktype.Date32FromTime(t, cktype.WithWideDateRange())
	})
}

func appendDates[T any](dst *values[T], times []time.Time, fromTime func(time.Time) (T, error)) error {
	return appendTimes(dst, times, func(t time.Time) error {
		date, err := fromTime(t)
		if err == nil {
			dst.Data = append(dst.Data, date)
		}
		return err
	})
}
