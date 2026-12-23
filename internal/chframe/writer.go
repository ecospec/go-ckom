// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// compress/writer.go:19-72. Extracted the frame layout, removed direct external
// dependencies, and added size validation and streaming output. Adapted the
// chunk loop from ch-go PR #1259, 48d67fac213676e22336274759429711d51c6a9e,
// compress/writer.go:34-46, to use a configurable limit and per-frame output.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package chframe

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/ecospec/go-ckom/internal/cityhash"
	"github.com/ecospec/go-ckom/internal/lz4block"
	"github.com/ecospec/go-ckom/internal/wire"
)

type WriterOption interface{ applyWriter(*FrameWriter) }

type writerOption func(*FrameWriter)

func (o writerOption) applyWriter(w *FrameWriter) { o(w) }

func WithMaxChunkSize(n int) WriterOption {
	return writerOption(func(w *FrameWriter) { w.maxChunkSize = n })
}

func WithWriter(dst io.Writer) WriterOption {
	return writerOption(func(w *FrameWriter) { w.dst = dst })
}

// FrameWriter encodes ClickHouse frames and reuses its backing buffers.
type FrameWriter struct {
	method               Method
	maxChunkSize         int
	codecs               codecs
	lz4                  *lz4block.Compressor
	dst                  io.Writer
	configErr, streamErr error
	frame, out, staged   []byte
}

// NewFrameWriter constructs a writer. Encoding and streaming methods report
// invalid configuration or a missing codec as an error.
func NewFrameWriter(method Method, opts ...WriterOption) *FrameWriter {
	w := &FrameWriter{method: method, maxChunkSize: DefaultMaxChunkSize}
	for _, opt := range opts {
		opt.applyWriter(w)
	}
	switch {
	case w.maxChunkSize <= 0 || uint64(w.maxChunkSize) > math.MaxUint32:
		w.configErr = fmt.Errorf("%w: invalid chunk size %d", ErrSizeLimitExceeded, w.maxChunkSize)
	case method == MethodLZ4:
		w.lz4 = new(lz4block.Compressor)
	case method != MethodNone && w.codecs[method] == nil:
		w.configErr = fmt.Errorf("%w: %s", ErrUnsupportedCompressionMethod, method)
	}
	return w
}

// Reset discards pending streaming bytes and rebinds the writer.
func (w *FrameWriter) Reset(dst io.Writer) {
	w.dst = dst
	w.staged = w.staged[:0]
	w.streamErr = nil
}

// AppendFrames appends one or more frames. Empty input emits one empty frame.
// dst's writable capacity must not overlap src.
func (w *FrameWriter) AppendFrames(dst, src []byte) ([]byte, error) {
	out := dst
	err := w.forEachFrame(src, func(frame []byte) error {
		if len(frame) > math.MaxInt-len(out) {
			return ErrSizeLimitExceeded
		}
		out = append(out, frame...)
		return nil
	})
	if err != nil {
		return dst, err
	}
	return out, nil
}

// Compress returns a slice valid until the next Compress call. src must not
// alias the result of an earlier Compress call on the same writer.
func (w *FrameWriter) Compress(src []byte) ([]byte, error) {
	var err error
	w.out, err = w.AppendFrames(w.out[:0], src)
	return w.out, err
}

// WriteBlock writes frames directly to dst and returns the wire bytes written.
func (w *FrameWriter) WriteBlock(dst io.Writer, src []byte) (int64, error) {
	if w.configErr != nil {
		return 0, w.configErr
	}
	if dst == nil {
		return 0, errMissingWriter
	}
	var written int64
	err := w.forEachFrame(src, func(frame []byte) error {
		n, err := wire.WriteFull(dst, frame)
		written += int64(n)
		return err
	})
	return written, err
}

func (w *FrameWriter) forEachFrame(src []byte, emit func([]byte) error) error {
	if w.configErr != nil {
		return w.configErr
	}
	for {
		n := min(len(src), w.maxChunkSize)
		frame, err := w.encodeFrame(src[:n])
		if err != nil {
			return err
		}
		if err := emit(frame); err != nil {
			return err
		}
		src = src[n:]
		if len(src) == 0 {
			return nil
		}
	}
}

func (w *FrameWriter) encodeFrame(src []byte) ([]byte, error) {
	var n int
	switch w.method {
	case MethodNone:
		n = len(src)
		if err := checkPayloadSize(n); err != nil {
			return nil, err
		}
		w.frame = resizeBuiltin(w.frame, HeaderSize+n)
		copy(w.frame[HeaderSize:], src)
	case MethodLZ4:
		bound := lz4block.CompressBlockBound(len(src))
		if bound < 0 || bound > math.MaxInt-HeaderSize {
			return nil, ErrSizeLimitExceeded
		}
		w.frame = resizeBuiltin(w.frame, HeaderSize+bound)
		var err error
		n, err = w.lz4.CompressBlock(src, w.frame[HeaderSize:])
		if err != nil {
			return nil, err
		}
		if err := checkPayloadSize(n); err != nil {
			return nil, err
		}
	default:
		w.frame = resize(w.frame, HeaderSize)
		payload, err := w.codecs[w.method].Compress(w.frame[HeaderSize:], src)
		if err != nil {
			return nil, fmt.Errorf("chframe: compress %s: %w", w.method, err)
		}
		n = len(payload)
		if err := checkPayloadSize(n); err != nil {
			return nil, err
		}
		w.frame = resize(w.frame, HeaderSize+n)
		copy(w.frame[HeaderSize:], payload)
	}

	size := HeaderSize + n
	frame := w.frame[:size:size]
	frame[methodOffset] = byte(w.method)
	binary.LittleEndian.PutUint32(frame[compressedSizeOffset:], uint32(n+SubHeaderSize))
	binary.LittleEndian.PutUint32(frame[uncompressedSizeOffset:], uint32(len(src)))
	cityhash.CH128(frame[ChecksumSize:]).AppendLittleEndian(frame[:0])
	return frame, nil
}

func checkPayloadSize(n int) error {
	if n > math.MaxInt-HeaderSize || uint64(n) > math.MaxUint32-SubHeaderSize {
		return ErrSizeLimitExceeded
	}
	return nil
}

// Write stages bytes and emits each full chunk immediately.
func (w *FrameWriter) Write(p []byte) (int, error) {
	if err := w.writeError(); err != nil {
		return 0, err
	}
	if w.dst == nil {
		return 0, errMissingWriter
	}
	var written int
	for len(p) > 0 {
		if len(w.staged) == 0 && len(p) >= w.maxChunkSize {
			if _, err := w.WriteBlock(w.dst, p[:w.maxChunkSize]); err != nil {
				w.streamErr = err
				return written, err
			}
			written += w.maxChunkSize
			p = p[w.maxChunkSize:]
			continue
		}
		n := min(len(p), w.maxChunkSize-len(w.staged))
		w.staged = append(w.staged, p[:n]...)
		written += n
		p = p[n:]
		if len(w.staged) == w.maxChunkSize {
			if err := w.Flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// WriteString stages string bytes without allocating an intermediate byte copy.
func (w *FrameWriter) WriteString(s string) (int, error) {
	if err := w.writeError(); err != nil {
		return 0, err
	}
	if w.dst == nil {
		return 0, errMissingWriter
	}
	var written int
	for len(s) > 0 {
		n := min(len(s), w.maxChunkSize-len(w.staged))
		w.staged = append(w.staged, s[:n]...)
		written += n
		s = s[n:]
		if len(w.staged) == w.maxChunkSize {
			if err := w.Flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *FrameWriter) writeError() error { return cmp.Or(w.configErr, w.streamErr) }

// Flush emits the pending partial chunk. Stream errors are sticky until Reset.
func (w *FrameWriter) Flush() error {
	if err := w.writeError(); err != nil {
		return err
	}
	if len(w.staged) == 0 {
		return nil
	}
	_, err := w.WriteBlock(w.dst, w.staged)
	w.staged = w.staged[:0]
	w.streamErr = err
	return err
}

// Close flushes pending data while leaving the underlying writer open.
func (w *FrameWriter) Close() error { return w.Flush() }
