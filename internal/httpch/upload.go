package httpch

import (
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/pool"
)

type plainWriter struct{ io.Writer }

func (plainWriter) Close() error { return nil }

var lz4Writers = pool.NewBounded(4, func() *chframe.FrameWriter {
	return chframe.NewFrameWriter(chframe.MethodLZ4)
})

type lz4Writer struct {
	*chframe.FrameWriter
}

func (w *lz4Writer) Close() error {
	if w.FrameWriter == nil {
		return nil
	}
	frame := w.FrameWriter
	w.FrameWriter = nil
	err := frame.Close()
	frame.Reset(nil)
	lz4Writers.Put(frame)
	return err
}

func compressionWriter(dst io.Writer, compression Compression) io.WriteCloser {
	switch compression {
	case CompressionGzip:
		return gzip.NewWriter(dst)
	case CompressionDeflate:
		return zlib.NewWriter(dst)
	case CompressionLZ4:
		w := lz4Writers.Get()
		w.Reset(dst)
		return &lz4Writer{FrameWriter: w}
	default:
		return plainWriter{dst}
	}
}

var errIncompleteUpload = errors.New("response completed before the request body was sent")

type upload struct {
	reader    *io.PipeReader
	start     func()
	abort     func()
	close     func() error
	done      chan error
	completed atomic.Bool
	readEOF   atomic.Bool
}

func newUpload(ctx context.Context, compression Compression, produce func(context.Context, io.Writer) error, source io.Closer) *upload {
	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	u := &upload{reader: pr, done: make(chan error, 1)}
	u.start = sync.OnceFunc(func() {
		go func() {
			if ctx.Err() != nil {
				_ = pw.Close()
				return
			}
			w := compressionWriter(pw, compression)
			if compression != CompressionNone {
				encoder := &uploadEncoder{writer: w}
				stop := context.AfterFunc(ctx, func() { _ = encoder.Close() })
				defer stop()
				w = encoder
			}
			err := produce(ctx, w)
			if err != nil {
				u.result(ctx, err)
				_ = pw.CloseWithError(err)
				_ = w.Close()
				return
			}
			err = w.Close()
			u.result(ctx, err)
			_ = pw.CloseWithError(err)
		}()
	})
	u.abort = sync.OnceFunc(func() {
		cancel()
		_ = pr.Close()
	})
	stop := context.AfterFunc(ctx, u.abort)
	u.close = sync.OnceValue(func() error {
		u.abort()
		stop()
		if source != nil {
			return source.Close()
		}
		return nil
	})
	return u
}

func (u *upload) Read(p []byte) (int, error) {
	u.start()
	n, err := u.reader.Read(p)
	if err == io.ErrClosedPipe {
		return n, io.EOF
	}
	if errors.Is(err, io.EOF) && u.completed.Load() {
		u.readEOF.Store(true)
	}
	return n, err
}

func (u *upload) result(ctx context.Context, err error) {
	if err == nil {
		u.completed.Store(true)
		return
	}
	// Closing a failed exchange's pipe can itself fail the producer or encoder.
	if canceled := ctx.Err(); canceled == nil || !errors.Is(err, canceled) && !errors.Is(err, io.ErrClosedPipe) {
		u.done <- err
	}
}

func (u *upload) failure() error {
	select {
	case err := <-u.done:
		return err
	default:
		return nil
	}
}

func (u *upload) complete() error {
	if u.readEOF.Load() {
		return nil
	}
	return cmp.Or(u.failure(), errIncompleteUpload)
}

// An aborted request can close its encoder while the producer is outside Write.
type uploadEncoder struct {
	mu     sync.Mutex
	writer io.WriteCloser
	closed bool
	err    error
}

func (w *uploadEncoder) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.writer.Write(p)
}

func (w *uploadEncoder) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		w.closed = true
		w.err = w.writer.Close()
		w.writer = nil
	}
	return w.err
}

// net/http can wait for its write loop after the peer disconnects. Interrupt
// the pipe when the connection closes so a stalled producer cannot hold it up.
type watchedConn struct {
	net.Conn
	lifetime context.Context
	stop     context.CancelFunc
}

func watchDial(dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if conn == nil {
			return nil, errors.New("HTTP dialer returned no connection")
		}
		lifetime, stop := context.WithCancel(context.Background())
		return &watchedConn{Conn: conn, lifetime: lifetime, stop: stop}, nil
	}
}

func (c *watchedConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func watchUpload(ctx context.Context, conn net.Conn, up *upload) {
	for {
		switch c := conn.(type) {
		case *watchedConn:
			stop := context.AfterFunc(c.lifetime, up.abort)
			context.AfterFunc(ctx, func() { stop() })
			return
		case interface{ NetConn() net.Conn }:
			conn = c.NetConn()
		default:
			return
		}
	}
}
