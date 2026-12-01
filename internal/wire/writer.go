package wire

import (
	"io"
	"math"
	"math/bits"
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

func (w *Writer) WriteString(s string) error {
	if len(s) > w.limits.maxStringLen {
		return w.fail(ErrSizeLimitExceeded)
	}
	if err := w.reserve(len(s), varintSize(uint64(len(s)))); err != nil {
		return err
	}
	w.buf = AppendString(w.buf, s)
	return nil
}

func (w *Writer) WriteBytes(b []byte) error {
	if len(b) > w.limits.maxBytesLen {
		return w.fail(ErrSizeLimitExceeded)
	}
	if err := w.reserve(len(b), varintSize(uint64(len(b)))); err != nil {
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

func (w *Writer) WriteBool(v bool) error {
	if v {
		return w.WriteUInt8(1)
	}
	return w.WriteUInt8(0)
}

func (w *Writer) WriteUInt8(v uint8) error {
	if err := w.reserve(1, 0); err != nil {
		return err
	}
	w.buf = AppendUInt8(w.buf, v)
	return nil
}

func (w *Writer) WriteUInt16(v uint16) error {
	if err := w.reserve(2, 0); err != nil {
		return err
	}
	w.buf = AppendUInt16(w.buf, v)
	return nil
}

func (w *Writer) WriteUInt32(v uint32) error {
	if err := w.reserve(4, 0); err != nil {
		return err
	}
	w.buf = AppendUInt32(w.buf, v)
	return nil
}

func (w *Writer) WriteUInt64(v uint64) error {
	if err := w.reserve(8, 0); err != nil {
		return err
	}
	w.buf = AppendUInt64(w.buf, v)
	return nil
}

func (w *Writer) WriteInt8(v int8) error       { return w.WriteUInt8(uint8(v)) }
func (w *Writer) WriteInt16(v int16) error     { return w.WriteUInt16(uint16(v)) }
func (w *Writer) WriteInt32(v int32) error     { return w.WriteUInt32(uint32(v)) }
func (w *Writer) WriteInt64(v int64) error     { return w.WriteUInt64(uint64(v)) }
func (w *Writer) WriteFloat32(v float32) error { return w.WriteUInt32(math.Float32bits(v)) }
func (w *Writer) WriteFloat64(v float64) error { return w.WriteUInt64(math.Float64bits(v)) }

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
