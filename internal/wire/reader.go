package wire

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
)

// Reader decodes protocol values without reading ahead from its source.
type Reader struct {
	src         io.Reader
	byteSrc     io.ByteReader
	limits      lengthLimits
	maxAllocLen int
	scratch     []byte
	scalar      [8]byte
}

func NewReader(r io.Reader, opts ...ReaderOption) *Reader {
	out := &Reader{
		limits:      lengthLimits{DefaultMaxStringLen, DefaultMaxBytesLen},
		maxAllocLen: DefaultMaxBufferLen,
	}
	for _, opt := range opts {
		opt.applyReader(out)
	}
	out.Reset(r)
	return out
}

// Reset switches the source and keeps the configured limits and scratch space.
func (r *Reader) Reset(src io.Reader) {
	r.src = src
	r.byteSrc, _ = src.(io.ByteReader)
}

func (r *Reader) Read(p []byte) (int, error) { return r.src.Read(p) }

func (r *Reader) ReadFull(p []byte) error {
	_, err := io.ReadFull(r.src, p)
	return err
}

func (r *Reader) ReadByte() (byte, error) {
	if r.byteSrc != nil {
		return r.byteSrc.ReadByte()
	}
	if err := r.ReadFull(r.scalar[:1]); err != nil {
		return 0, err
	}
	return r.scalar[0], nil
}

func (r *Reader) ReadUVarInt() (uint64, error) {
	var v uint64
	for i := range binary.MaxVarintLen64 {
		b, err := r.ReadByte()
		if err != nil {
			if i > 0 && errors.Is(err, io.EOF) {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if b < 0x80 {
			if i == binary.MaxVarintLen64-1 && b > 1 {
				return 0, ErrVarintOverflow
			}
			return v | uint64(b)<<(7*i), nil
		}
		v |= uint64(b&0x7f) << (7 * i)
	}
	return 0, ErrVarintOverflow
}

func (r *Reader) readLen(limit int) (int, error) {
	v, err := r.ReadUVarInt()
	if err != nil {
		return 0, err
	}
	if v > uint64(math.MaxInt) || v > uint64(limit) {
		return 0, ErrSizeLimitExceeded
	}
	return int(v), nil
}

func (r *Reader) ReadLen() (int, error) { return r.readLen(r.maxAllocLen) }

func (r *Reader) ReadString() (string, error) {
	n, err := r.readLen(min(r.limits.maxStringLen, r.maxAllocLen))
	if err != nil {
		return "", err
	}
	b, err := r.ReadRaw(n)
	return string(b), err
}

// ReadBytes returns a caller-owned slice.
func (r *Reader) ReadBytes() ([]byte, error) {
	b, err := r.ReadBytesAppend([]byte{})
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (r *Reader) ReadBytesAppend(dst []byte) ([]byte, error) {
	n, err := r.readLen(min(r.limits.maxBytesLen, r.maxAllocLen, math.MaxInt-len(dst)))
	if err != nil {
		return dst, err
	}
	b, err := r.ReadRaw(n)
	if err != nil {
		return dst, err
	}
	return append(dst, b...), nil
}

// ReadRaw reads into scratch space valid until the next string, bytes, or raw read.
func (r *Reader) ReadRaw(n int) ([]byte, error) {
	if n < 0 {
		return nil, ErrNegativeLength
	}
	if n > r.maxAllocLen {
		return nil, ErrSizeLimitExceeded
	}
	if cap(r.scratch) < n {
		r.scratch = make([]byte, n)
	}
	r.scratch = r.scratch[:n]
	if err := r.ReadFull(r.scratch); err != nil {
		return nil, err
	}
	return r.scratch, nil
}

func (r *Reader) ReadBool() (bool, error) {
	b, err := r.ReadByte()
	if err != nil {
		return false, err
	}
	if b > 1 {
		return false, ErrInvalidBool
	}
	return b == 1, nil
}

func (r *Reader) ReadUInt8() (uint8, error) { return r.ReadByte() }

func (r *Reader) ReadUInt16() (uint16, error) {
	if err := r.ReadFull(r.scalar[:2]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint16(r.scalar[:2]), nil
}

func (r *Reader) ReadUInt32() (uint32, error) {
	if err := r.ReadFull(r.scalar[:4]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(r.scalar[:4]), nil
}

func (r *Reader) ReadUInt64() (uint64, error) {
	if err := r.ReadFull(r.scalar[:8]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(r.scalar[:8]), nil
}

func (r *Reader) ReadInt8() (int8, error) {
	v, err := r.ReadUInt8()
	return int8(v), err
}

func (r *Reader) ReadInt16() (int16, error) {
	v, err := r.ReadUInt16()
	return int16(v), err
}

func (r *Reader) ReadInt32() (int32, error) {
	v, err := r.ReadUInt32()
	return int32(v), err
}

func (r *Reader) ReadInt64() (int64, error) {
	v, err := r.ReadUInt64()
	return int64(v), err
}

func (r *Reader) ReadFloat32() (float32, error) {
	v, err := r.ReadUInt32()
	return math.Float32frombits(v), err
}

func (r *Reader) ReadFloat64() (float64, error) {
	v, err := r.ReadUInt64()
	return math.Float64frombits(v), err
}
