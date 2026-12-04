// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// compress/compress.go:24-31,43-72. Exposed wire method bytes and frame sizes,
// separated size and integrity errors, and added opt-in per-direction codecs.
// The configurable chunk limit defaults to 1 MiB, as in ch-go PR #1259,
// 48d67fac213676e22336274759429711d51c6a9e, compress/compress.go:55-58.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

// Package chframe implements ClickHouse's checksummed compression frames.
package chframe

import (
	"errors"
	"fmt"
	"sync"

	"github.com/MunMunMiao/go-ckom/internal/cityhash"
)

// Method is the compression identifier on the wire.
type Method uint8

const (
	MethodNone Method = 0x02
	MethodLZ4  Method = 0x82
	MethodZSTD Method = 0x90
)

func (m Method) String() string {
	switch m {
	case MethodNone:
		return "NONE"
	case MethodLZ4:
		return "LZ4"
	case MethodZSTD:
		return "ZSTD"
	default:
		return fmt.Sprintf("0x%02x", uint8(m))
	}
}

// Valid reports whether m is one of the known ClickHouse wire methods.
func (m Method) Valid() bool {
	return m == MethodNone || m == MethodLZ4 || m == MethodZSTD
}

const (
	ChecksumSize  = 16
	SubHeaderSize = 9
	HeaderSize    = ChecksumSize + SubHeaderSize

	DefaultMaxChunkSize        = 1 << 20
	DefaultMaxCompressedSize   = 128 << 20
	DefaultMaxUncompressedSize = 128 << 20

	methodOffset           = ChecksumSize
	compressedSizeOffset   = methodOffset + 1
	uncompressedSizeOffset = compressedSizeOffset + 4
)

var (
	ErrUnsupportedCompressionMethod = errors.New("chframe: unsupported compression method")
	ErrInvalidFrameHeader           = errors.New("chframe: invalid frame header")
	ErrSizeLimitExceeded            = errors.New("chframe: size limit exceeded")
	errMissingWriter                = errors.New("chframe: no destination writer")
)

// CorruptedDataError reports a checksum mismatch. CompressedSize includes the subheader.
type CorruptedDataError struct {
	Actual, Reference                cityhash.U128
	CompressedSize, UncompressedSize uint32
}

func (e *CorruptedDataError) Error() string {
	return fmt.Sprintf("chframe: checksum mismatch (actual %s, reference %s, compressed size %d, uncompressed size %d)",
		e.Actual, e.Reference, e.CompressedSize, e.UncompressedSize)
}

// Codec handles one frame payload. Each call receives a zero-length dst with
// reusable capacity and returns the resulting bytes, which may reuse dst.
type Codec interface {
	Method() Method
	Compress(dst, src []byte) ([]byte, error)
	Decompress(dst, src []byte, uncompressedSize int) ([]byte, error)
}

type codecs map[Method]Codec

func (c *codecs) add(codec Codec) {
	if codec == nil {
		return
	}
	if *c == nil {
		*c = make(codecs)
	}
	(*c)[codec.Method()] = codec
}

type codecOption struct{ codec Codec }

func (o codecOption) applyReader(r *FrameReader) { r.codecs.add(o.codec) }
func (o codecOption) applyWriter(w *FrameWriter) { w.codecs.add(o.codec) }

// WithCodec registers a codec on either a reader or a writer.
// The built-in None and LZ4 methods always use their native implementation.
func WithCodec(c Codec) codecOption { return codecOption{c} }

type zstdOption struct {
	encode func(dst, src []byte) ([]byte, error)
	decode func(dst, src []byte, uncompressedSize int) ([]byte, error)
}

type zstdCodec zstdOption

func (c zstdCodec) Method() Method { return MethodZSTD }
func (c zstdCodec) Compress(dst, src []byte) ([]byte, error) {
	return c.encode(dst, src)
}

func (c zstdCodec) Decompress(dst, src []byte, n int) ([]byte, error) {
	return c.decode(dst, src, n)
}

func (o zstdOption) applyReader(r *FrameReader) {
	if o.decode != nil {
		r.codecs.add(zstdCodec(o))
	}
}

func (o zstdOption) applyWriter(w *FrameWriter) {
	if o.encode != nil {
		w.codecs.add(zstdCodec(o))
	}
}

// WithZSTD registers Zstandard hooks. A nil callback leaves that direction unregistered.
func WithZSTD(encode func(dst, src []byte) ([]byte, error), decode func(dst, src []byte, uncompressedSize int) ([]byte, error)) zstdOption {
	return zstdOption{encode, decode}
}

var frameBuffers sync.Pool

// resizeBuiltin reuses a private frame buffer in steady state. It exchanges
// buffers only when growing, so correctness never depends on pool retention.
func resizeBuiltin(buf []byte, size int) []byte {
	if cap(buf) >= size {
		return buf[:size]
	}
	if size <= 2*DefaultMaxChunkSize {
		if pooled, ok := frameBuffers.Get().(*[]byte); ok && cap(*pooled) >= size {
			buf, *pooled = *pooled, buf
			if cap(*pooled) != 0 {
				frameBuffers.Put(pooled)
			}
			return buf[:size]
		}
	}
	if cap(buf) != 0 && cap(buf) <= 2*DefaultMaxChunkSize {
		frameBuffers.Put(new(buf))
	}
	return make([]byte, size)
}

func resize(buf []byte, size int) []byte {
	if cap(buf) < size {
		return make([]byte, size)
	}
	return buf[:size]
}
