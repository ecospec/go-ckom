package wire

import (
	"io"
	"math"
	"math/bits"
	"unsafe"
)

// Writer buffers protocol values and retains the first error until reset.
type Writer struct {
	dst          io.Writer
	buf          []byte
	err          error
	limits       lengthLimits
	maxBufferLen int
}

func NewWriter(w io.Writer, opts ...WriterOption) *Writer {
	out := &Writer{
		dst:          w,
		limits:       lengthLimits{DefaultMaxStringLen, DefaultMaxBytesLen},
		maxBufferLen: DefaultMaxBufferLen,
	}
	for _, opt := range opts {
		opt.applyWriter(out)
	}
	return out
}

func (w *Writer) Reset(dst io.Writer) {
	w.dst = dst
	w.ResetBuffer()
}

func (w *Writer) ResetBuffer() {
	w.buf = w.buf[:0]
	w.err = nil
}

// Bytes returns the buffered bytes, which may be overwritten by the next write.
func (w *Writer) Bytes() []byte { return w.buf }
func (w *Writer) Len() int      { return len(w.buf) }
func (w *Writer) Err() error    { return w.err }

func (w *Writer) fail(err error) error {
	if w.err == nil {
		w.err = err
	}
	return w.err
}

func (w *Writer) reserve(n, prefix int) error {
	if w.err != nil {
		return w.err
	}
	free := w.maxBufferLen - len(w.buf)
	if prefix > free || n > free-prefix {
		return w.fail(ErrBufferLimitExceeded)
	}
	if size := len(w.buf) + n + prefix; size > cap(w.buf) {
		grown := cap(w.buf) + min(cap(w.buf), w.maxBufferLen-cap(w.buf))
		buf := make([]byte, len(w.buf), max(size, grown))
		copy(buf, w.buf)
		w.buf = buf
	}
	return nil
}

// Grow reserves room for the next append without changing the buffered length.
func (w *Writer) Grow(n int) error {
	if n < 0 {
		return w.fail(ErrNegativeLength)
	}
	return w.reserve(n, 0)
}

func varintSize(v uint64) int { return max(1, (bits.Len64(v)+6)/7) }

func (w *Writer) WriteUVarInt(v uint64) error {
	if err := w.reserve(varintSize(v), 0); err != nil {
		return err
	}
	w.buf = AppendUVarInt(w.buf, v)
	return nil
}

func (w *Writer) WriteLen(n int) error {
	if n < 0 {
		return w.fail(ErrNegativeLength)
	}
	return w.WriteUVarInt(uint64(n))
}

func (w *Writer) reserveField(n, limit int) error {
	if n > limit {
		return w.fail(ErrSizeLimitExceeded)
	}
	return w.reserve(n, varintSize(uint64(n)))
}

func (w *Writer) WriteString(s string) error {
	if err := w.reserveField(len(s), w.limits.maxStringLen); err != nil {
		return err
	}
	w.buf = AppendString(w.buf, s)
	return nil
}

// WriteStrings buffers length-prefixed strings after validating the whole slice.
func (w *Writer) WriteStrings(values []string) error {
	free := w.maxBufferLen - len(w.buf)
	size := 0
	for _, s := range values {
		if len(s) > w.limits.maxStringLen {
			return w.fail(ErrSizeLimitExceeded)
		}
		prefix := varintSize(uint64(len(s)))
		if prefix > free-size || len(s) > free-size-prefix {
			return w.fail(ErrBufferLimitExceeded)
		}
		size += prefix + len(s)
	}
	if err := w.reserve(size, 0); err != nil {
		return err
	}
	buf := w.buf
	for _, s := range values {
		buf = AppendString(buf, s)
	}
	w.buf = buf
	return nil
}

func (w *Writer) WriteBytes(b []byte) error {
	if err := w.reserveField(len(b), w.limits.maxBytesLen); err != nil {
		return err
	}
	w.buf = AppendBytes(w.buf, b)
	return nil
}

func (w *Writer) WriteRaw(b []byte) error {
	if err := w.reserve(len(b), 0); err != nil {
		return err
	}
	w.buf = append(w.buf, b...)
	return nil
}

// WriteRawString buffers string bytes without a length prefix.
func (w *Writer) WriteRawString(s string) error {
	if err := w.reserve(len(s), 0); err != nil {
		return err
	}
	w.buf = append(w.buf, s...)
	return nil
}

func (w *Writer) WriteBool(v bool) error {
	if v {
		return w.WriteUInt8(1)
	}
	return w.WriteUInt8(0)
}

func writeInt[T wireInt](w *Writer, v T) error {
	width := int(unsafe.Sizeof(v))
	if err := w.reserve(width, 0); err != nil {
		return err
	}
	switch width {
	case 1:
		w.buf = AppendUInt8(w.buf, uint8(v))
	case 2:
		w.buf = AppendUInt16(w.buf, uint16(v))
	case 4:
		w.buf = AppendUInt32(w.buf, uint32(v))
	default:
		w.buf = AppendUInt64(w.buf, uint64(v))
	}
	return nil
}

func (w *Writer) WriteUInt8(v uint8) error     { return writeInt(w, v) }
func (w *Writer) WriteUInt16(v uint16) error   { return writeInt(w, v) }
func (w *Writer) WriteUInt32(v uint32) error   { return writeInt(w, v) }
func (w *Writer) WriteUInt64(v uint64) error   { return writeInt(w, v) }
func (w *Writer) WriteInt8(v int8) error       { return writeInt(w, v) }
func (w *Writer) WriteInt16(v int16) error     { return writeInt(w, v) }
func (w *Writer) WriteInt32(v int32) error     { return writeInt(w, v) }
func (w *Writer) WriteInt64(v int64) error     { return writeInt(w, v) }
func (w *Writer) WriteFloat32(v float32) error { return w.WriteUInt32(math.Float32bits(v)) }
func (w *Writer) WriteFloat64(v float64) error { return w.WriteUInt64(math.Float64bits(v)) }

// AppendDirect reserves n bytes and passes the internal buffer to fn for in-place encoding.
func (w *Writer) AppendDirect(n int, fn func(dst []byte) ([]byte, error)) error {
	if err := w.reserve(n, 0); err != nil {
		return err
	}
	buf, err := fn(w.buf)
	if err != nil {
		return w.fail(err)
	}
	w.buf = buf
	return nil
}

// WriteUint64s appends a vector of little-endian words without a length prefix.
func (w *Writer) WriteUint64s(src []uint64) error {
	if len(src) > (w.maxBufferLen-len(w.buf))/8 {
		return w.fail(ErrBufferLimitExceeded)
	}
	if littleEndian {
		return w.WriteRaw(uint64Bytes(src))
	}
	if err := w.reserve(len(src)*8, 0); err != nil {
		return err
	}
	for _, v := range src {
		w.buf = AppendUInt64(w.buf, v)
	}
	return nil
}

func (w *Writer) Write(p []byte) (int, error) {
	if err := w.WriteRaw(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush writes the buffer to the destination when present and clears its length.
// A sticky error prevents pending data from being written.
func (w *Writer) Flush() error {
	if w.err == nil && w.dst != nil {
		_, w.err = WriteFull(w.dst, w.buf)
	}
	w.buf = w.buf[:0]
	return w.err
}
