// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// compress/reader.go:14-22,32-135. Validates unsigned sizes before allocation,
// verifies None and codec output sizes, and provides exact frame and byte reads.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package chframe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/MunMunMiao/go-ckom/internal/cityhash"
	"github.com/MunMunMiao/go-ckom/internal/lz4block"
)

type ReaderOption interface{ applyReader(*FrameReader) }

type readerOption func(*FrameReader)

func (o readerOption) applyReader(r *FrameReader) { o(r) }

// WithMaxCompressedSize limits the compressed payload, excluding the header.
func WithMaxCompressedSize(n uint32) ReaderOption {
	return readerOption(func(r *FrameReader) { r.maxCompressedSize = n })
}

func WithMaxUncompressedSize(n uint32) ReaderOption {
	return readerOption(func(r *FrameReader) { r.maxUncompressedSize = n })
}

// FrameReader reads exact frames without reading ahead to the next frame.
type FrameReader struct {
	src                 io.Reader
	header              [HeaderSize]byte
	raw, data, decoded  []byte
	codecScratch        []byte
	pos                 int
	maxCompressedSize   uint32
	maxUncompressedSize uint32
	codecs              codecs
}

func NewFrameReader(r io.Reader, opts ...ReaderOption) *FrameReader {
	out := &FrameReader{
		maxCompressedSize:   DefaultMaxCompressedSize,
		maxUncompressedSize: DefaultMaxUncompressedSize,
	}
	out.ResetWithOptions(r, opts...)
	return out
}

// Reset discards buffered data and switches the source, keeping limits and codecs.
func (r *FrameReader) Reset(src io.Reader) {
	r.src = src
	r.pos = 0
	r.data = nil
}

// ResetWithOptions switches the source and applies options to the reader.
func (r *FrameReader) ResetWithOptions(src io.Reader, opts ...ReaderOption) {
	r.Reset(src)
	for _, opt := range opts {
		opt.applyReader(r)
	}
}

// Recycle clears the previous source, configuration and payload before reuse.
func (r *FrameReader) Recycle(retain int) {
	r.Reset(nil)
	clear(r.header[:])
	clear(r.codecs)
	r.maxCompressedSize = DefaultMaxCompressedSize
	r.maxUncompressedSize = DefaultMaxUncompressedSize
	for _, buf := range []*[]byte{&r.raw, &r.decoded, &r.codecScratch} {
		if cap(*buf) > retain {
			*buf = nil
		} else {
			clear((*buf)[:cap(*buf)])
			*buf = (*buf)[:0]
		}
	}
}

// Buffered returns the unread bytes in the current frame.
func (r *FrameReader) Buffered() int { return len(r.data) - r.pos }

func (r *FrameReader) readFrame() error {
	r.pos = 0
	r.data = nil
	if _, err := io.ReadFull(r.src, r.header[:]); err != nil {
		return err
	}

	method := Method(r.header[methodOffset])
	compressed := binary.LittleEndian.Uint32(r.header[compressedSizeOffset:])
	uncompressed := binary.LittleEndian.Uint32(r.header[uncompressedSizeOffset:])
	if compressed < SubHeaderSize {
		return fmt.Errorf("%w: compressed size %d is smaller than %d", ErrInvalidFrameHeader, compressed, SubHeaderSize)
	}
	payloadSize := compressed - SubHeaderSize
	if payloadSize > r.maxCompressedSize || uncompressed > r.maxUncompressedSize ||
		uint64(payloadSize) > uint64(math.MaxInt-HeaderSize) || uint64(uncompressed) > uint64(math.MaxInt) {
		return fmt.Errorf("%w: %w (compressed payload %d, uncompressed size %d)",
			ErrInvalidFrameHeader, ErrSizeLimitExceeded, payloadSize, uncompressed)
	}

	r.raw = resize(r.raw, HeaderSize+int(payloadSize))
	copy(r.raw, r.header[:])
	payload := r.raw[HeaderSize:]
	if _, err := io.ReadFull(r.src, payload); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	reference := cityhash.U128{
		Low:  binary.LittleEndian.Uint64(r.header[:8]),
		High: binary.LittleEndian.Uint64(r.header[8:16]),
	}
	if actual := cityhash.CH128(r.raw[ChecksumSize:]); actual != reference {
		return &CorruptedDataError{Actual: actual, Reference: reference, CompressedSize: compressed, UncompressedSize: uncompressed}
	}

	n := int(uncompressed)
	data := payload
	switch method {
	case MethodNone:
	case MethodLZ4:
		if uint64(uncompressed) > uint64(len(payload))*255+256 {
			return fmt.Errorf("%w: %w (LZ4 payload %d cannot expand to %d bytes)",
				ErrInvalidFrameHeader, ErrSizeLimitExceeded, len(payload), uncompressed)
		}
		r.decoded = resizeBuiltin(r.decoded, n)
		size, err := lz4block.UncompressBlock(payload, r.decoded)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidFrameHeader, err)
		}
		data = r.decoded[:size]
	default:
		codec := r.codecs[method]
		if codec == nil {
			return fmt.Errorf("%w: %s", ErrUnsupportedCompressionMethod, method)
		}
		r.codecScratch = resize(r.codecScratch, n)
		var err error
		data, err = codec.Decompress(r.codecScratch[:0], payload, n)
		if err != nil {
			return fmt.Errorf("chframe: decompress %s: %w", method, err)
		}
	}
	if len(data) != n {
		return decodedSizeError(len(data), n)
	}
	if method != MethodNone && method != MethodLZ4 {
		copy(r.codecScratch, data)
		data = r.codecScratch
	}
	r.data = data
	return nil
}

func decodedSizeError(actual, expected int) error {
	return fmt.Errorf("%w: decoded %d bytes, header declares %d", ErrInvalidFrameHeader, actual, expected)
}

func (r *FrameReader) bufferData() error {
	for r.Buffered() == 0 {
		if err := r.readFrame(); err != nil {
			return err
		}
	}
	return nil
}

func (r *FrameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.bufferData(); err != nil {
		return 0, err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *FrameReader) ReadByte() (byte, error) {
	if err := r.bufferData(); err != nil {
		return 0, err
	}
	b := r.data[r.pos]
	r.pos++
	return b, nil
}

// ReadFrame consumes one frame, including empty frames. If stream reads
// partially consumed a frame, it returns that frame's remainder. The slice
// aliases reusable storage and is valid until the next read or reset.
func (r *FrameReader) ReadFrame() ([]byte, error) {
	if r.Buffered() == 0 {
		if err := r.readFrame(); err != nil {
			return nil, err
		}
	}
	data := r.data[r.pos:len(r.data):len(r.data)]
	r.pos = len(r.data)
	return data, nil
}

func (r *FrameReader) ReadFrameAppend(dst []byte) ([]byte, error) {
	data, err := r.ReadFrame()
	if err != nil {
		return dst, err
	}
	return append(dst, data...), nil
}
