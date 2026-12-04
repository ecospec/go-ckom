package pool

import (
	"bufio"
	"bytes"
	"io"

	"github.com/MunMunMiao/go-ckom/internal/wire"
)

// Bounded retains at most size idle objects. A miss constructs an object
// immediately, so exhaustion never blocks an exchange.
type Bounded[T any] struct {
	idle chan T
	new  func() T
}

func NewBounded[T any](size int, create func() T) *Bounded[T] {
	return &Bounded[T]{idle: make(chan T, size), new: create}
}

func (p *Bounded[T]) Get() T {
	select {
	case v := <-p.idle:
		return v
	default:
		return p.new()
	}
}

func (p *Bounded[T]) Put(v T) {
	select {
	case p.idle <- v:
	default:
	}
}

const retainBytes = 64 << 10

var (
	buffers     = NewBounded(8, func() *bytes.Buffer { return new(bytes.Buffer) })
	wireReaders = NewBounded(8, func() *wire.Reader { return wire.NewReader(nil) })
	readers     = NewBounded(8, func() *bufio.Reader { return bufio.NewReaderSize(nil, 16<<10) })
	writers     = NewBounded(8, func() *wire.Writer { return wire.NewWriter(nil) })
)

func Buffer() *bytes.Buffer { return buffers.Get() }
func PutBuffer(b *bytes.Buffer) {
	if b.Cap() <= retainBytes {
		b.Reset()
		clear(b.AvailableBuffer()[:b.Cap()])
		buffers.Put(b)
	}
}

func BufferedReader(src io.Reader) *bufio.Reader {
	r := readers.Get()
	r.Reset(src)
	return r
}
func PutBufferedReader(r *bufio.Reader) {
	r.Reset(nil)
	readers.Put(r)
}

func WireWriter(dst io.Writer) *wire.Writer {
	w := writers.Get()
	w.Reset(dst)
	return w
}
func PutWireWriter(w *wire.Writer) {
	if buf := w.Bytes(); cap(buf) <= retainBytes {
		clear(buf[:cap(buf)])
		w.Reset(nil)
		writers.Put(w)
	}
}

func WireReader(src io.Reader) *wire.Reader {
	r := wireReaders.Get()
	r.Reset(src)
	return r
}
func PutWireReader(r *wire.Reader) {
	r.Recycle(retainBytes)
	wireReaders.Put(r)
}
