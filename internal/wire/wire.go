// Package wire reads and writes bounded ClickHouse binary protocol values.
package wire

import (
	"errors"
	"io"
)

const (
	DefaultMaxStringLen = 128 << 20
	DefaultMaxBytesLen  = 128 << 20
	DefaultMaxBufferLen = 256 << 20
)

type wireError string

func (e wireError) Error() string { return string(e) }

const (
	ErrSizeLimitExceeded   wireError = "wire: size limit exceeded"
	ErrInvalidBool         wireError = "wire: invalid boolean byte"
	ErrVarintOverflow      wireError = "wire: unsigned varint overflows uint64"
	ErrNegativeLength      wireError = "wire: negative length"
	ErrBufferLimitExceeded wireError = "wire: buffer limit exceeded"
)

type lengthLimits struct {
	maxStringLen int
	maxBytesLen  int
}

type ReaderOption interface{ applyReader(*Reader) }
type WriterOption interface{ applyWriter(*Writer) }

type lengthOption func(*lengthLimits)

func (o lengthOption) applyReader(r *Reader) { o(&r.limits) }
func (o lengthOption) applyWriter(w *Writer) { o(&w.limits) }

// WithMaxStringLen limits the byte length of a string. Zero allows empty strings only.
func WithMaxStringLen(n int) lengthOption {
	return func(l *lengthLimits) { l.maxStringLen = max(n, 0) }
}

// WithMaxBytesLen limits the byte length of a length-prefixed byte slice.
func WithMaxBytesLen(n int) lengthOption {
	return func(l *lengthLimits) { l.maxBytesLen = max(n, 0) }
}

type allocLimit int

func (n allocLimit) applyReader(r *Reader) { r.maxAllocLen = int(n) }

// WithMaxAllocLen limits ReadLen and the size of any single allocated read.
func WithMaxAllocLen(n int) ReaderOption { return allocLimit(max(n, 0)) }

type bufferLimit int

func (n bufferLimit) applyWriter(w *Writer) { w.maxBufferLen = int(n) }

// WithMaxBufferLen limits the total buffered output, including length prefixes.
func WithMaxBufferLen(n int) WriterOption { return bufferLimit(max(n, 0)) }

// WriteFull writes all of p or returns the bytes written and the first error.
func WriteFull(w io.Writer, p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n, err := w.Write(p)
		if n < 0 || n > len(p) {
			return written, errors.Join(io.ErrShortWrite, err)
		}
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		p = p[n:]
	}
	return written, nil
}
