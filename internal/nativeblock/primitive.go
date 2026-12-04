package nativeblock

import (
	"encoding/binary"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
	"time"
)

type ColInt8 struct{ fixed[int8] }

func (*ColInt8) Type() string { return "Int8" }

type ColInt16 struct{ fixed[int16] }

func (*ColInt16) Type() string { return "Int16" }

type ColInt32 struct{ fixed[int32] }

func (*ColInt32) Type() string { return "Int32" }

type ColInt64 struct{ fixed[int64] }

func (*ColInt64) Type() string { return "Int64" }

type ColUInt8 struct{ fixed[uint8] }

func (*ColUInt8) Type() string { return "UInt8" }

type ColUInt16 struct{ fixed[uint16] }

func (*ColUInt16) Type() string { return "UInt16" }

type ColUInt32 struct{ fixed[uint32] }

func (*ColUInt32) Type() string { return "UInt32" }

type ColUInt64 struct{ fixed[uint64] }

func (*ColUInt64) Type() string { return "UInt64" }

type ColFloat32 struct{ fixed[float32] }

func (*ColFloat32) Type() string { return "Float32" }

type ColFloat64 struct{ fixed[float64] }

func (*ColFloat64) Type() string { return "Float64" }

type ColInt128 struct{ fixed[cktype.Int128] }

func (*ColInt128) Type() string { return "Int128" }

type ColInt256 struct{ fixed[cktype.Int256] }

func (*ColInt256) Type() string { return "Int256" }

type ColUInt128 struct{ fixed[cktype.UInt128] }

func (*ColUInt128) Type() string { return "UInt128" }

type ColUInt256 struct{ fixed[cktype.UInt256] }

func (*ColUInt256) Type() string { return "UInt256" }

type ColBFloat16 struct{ fixed[cktype.BFloat16] }

func (*ColBFloat16) Type() string { return "BFloat16" }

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
