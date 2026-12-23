// Package bufpool provides zero-transport reusable byte and wire buffers.
package bufpool

import (
	"bufio"
	"bytes"
	"io"

	"github.com/ecospec/go-ckom/internal/wire"
)

// Pool is a bounded channel-backed reusable object pool.
type Pool[T any] struct {
	idle chan T
	new  func() T
}

// New creates a bounded pool holding up to size idle values.
func New[T any](size int, create func() T) *Pool[T] {
	return &Pool[T]{idle: make(chan T, size), new: create}
}

// Get borrows a value from p or constructs a fresh one.
func (p *Pool[T]) Get() T {
	select {
	case v := <-p.idle:
		return v
	default:
		return p.new()
	}
}

// Put returns v to p if capacity permits.
func (p *Pool[T]) Put(v T) {
	select {
	case p.idle <- v:
	default:
	}
}

// PutClean resets v before returning it to p.
func (p *Pool[T]) PutClean(v T, clean func(T)) {
	clean(v)
	p.Put(v)
}

const retainBytes = 64 << 10

var (
	buffers     = New(8, func() *bytes.Buffer { return new(bytes.Buffer) })
	readers     = New(8, func() *bufio.Reader { return bufio.NewReaderSize(nil, 16<<10) })
	writers     = New(8, func() *wire.Writer { return wire.NewWriter(nil) })
	wireReaders = New(8, func() *wire.Reader { return wire.NewReader(nil) })
)

// Buffer borrows a reusable bytes.Buffer.
func Buffer() *bytes.Buffer { return buffers.Get() }

// PutBuffer clears and returns b when within the retention cap.
func PutBuffer(b *bytes.Buffer) {
	if b.Cap() <= retainBytes {
		buffers.PutClean(b, func(b *bytes.Buffer) {
			b.Reset()
			clear(b.AvailableBuffer()[:b.Cap()])
		})
	}
}

// BufferedReader borrows a reusable bufio.Reader bound to src.
func BufferedReader(src io.Reader) *bufio.Reader {
	r := readers.Get()
	r.Reset(src)
	return r
}

// PutBufferedReader clears and returns r.
func PutBufferedReader(r *bufio.Reader) {
	readers.PutClean(r, func(r *bufio.Reader) { r.Reset(nil) })
}

// WireWriter borrows a reusable wire.Writer bound to dst.
func WireWriter(dst io.Writer) *wire.Writer {
	w := writers.Get()
	w.Reset(dst)
	return w
}

// PutWireWriter clears and returns w when within the retention cap.
func PutWireWriter(w *wire.Writer) {
	if cap(w.Bytes()) <= retainBytes {
		writers.PutClean(w, func(w *wire.Writer) {
			buf := w.Bytes()
			clear(buf[:cap(buf)])
			w.Reset(nil)
		})
	}
}

// WireReader borrows a reusable wire.Reader bound to src.
func WireReader(src io.Reader) *wire.Reader {
	r := wireReaders.Get()
	r.Reset(src)
	return r
}

// PutWireReader recycles and returns r.
func PutWireReader(r *wire.Reader) {
	wireReaders.PutClean(r, func(r *wire.Reader) { r.Recycle(retainBytes) })
}
