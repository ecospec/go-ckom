package tcp

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

const cancelWriteTimeout = time.Second

type exchange struct {
	ctx   context.Context
	lease *pool.Lease
	conn  *Conn
	stop  func() bool

	mu   sync.Mutex
	done bool
	err  error

	writer     sync.Mutex
	atBoundary bool
	started    bool

	handlers         Handlers
	totals, extremes *nativeblock.Block
}

func (c *Client) start(ctx context.Context, req QueryRequest) (*exchange, error) {
	lease, err := c.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	conn := lease.Conn().(*Conn)
	header, err := c.encodeQuery(conn, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, lease.Retire(ctx.Err())
		}
		lease.Release()
		return nil, err
	}
	x := &exchange{ctx: ctx, lease: lease, conn: conn, handlers: req.Handlers}
	x.mu.Lock()
	x.stop = context.AfterFunc(ctx, func() { x.finish(ctx.Err(), true) })
	x.mu.Unlock()

	err = x.write(func() error {
		_, err := wire.WriteFull(conn.raw, header)
		x.started = err == nil
		return err
	})
	if err == nil {
		for _, table := range req.ExternalTables {
			err = x.sendData(table.Name, table.Block)
			if err != nil {
				break
			}
		}
	}
	if err == nil {
		err = x.sendData("", &nativeblock.Block{})
	}
	if err != nil {
		return nil, x.finishOperation(ctx, fmt.Errorf("tcp: send query: %w", err))
	}
	if done, err := x.status(); done {
		return nil, err
	}
	return x, nil
}

func (x *exchange) status() (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.done, x.err
}

func (x *exchange) write(packet func() error) error {
	x.writer.Lock()
	defer x.writer.Unlock()
	if done, err := x.status(); done {
		return err
	}
	if err := x.ctx.Err(); err != nil {
		return err
	}
	x.atBoundary = false
	err := packet()
	x.atBoundary = err == nil
	return err
}

func (x *exchange) sendData(name string, block *nativeblock.Block) error {
	return x.write(func() error {
		w := wire.NewWriter(nil)
		w.WriteUVarInt(ClientCodeData)
		w.WriteString(name)
		if err := w.Err(); err != nil {
			return err
		}
		dst := &dataWriter{Writer: x.conn.raw, prefix: w.Bytes()}
		if x.conn.fw != nil {
			x.conn.fw.Reset(dst)
			return block.EncodeFramed(x.conn.fw, nativeblock.RevisionTCP)
		}
		return block.EncodeTo(dst, nativeblock.RevisionTCP)
	})
}

// Delay the envelope until the block encoder has preflighted its contents.
type dataWriter struct {
	io.Writer
	prefix []byte
}

func (w *dataWriter) Write(p []byte) (int, error) {
	if len(w.prefix) > 0 {
		if _, err := wire.WriteFull(w.Writer, w.prefix); err != nil {
			return 0, err
		}
		w.prefix = nil
	}
	return w.Writer.Write(p)
}

// watch interrupts I/O for an operation context as well as for the exchange's
// original context. Wait for a fired callback before returning from the call.
func (x *exchange) watch(ctx context.Context) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		x.finish(ctx.Err(), true)
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (x *exchange) finishOperation(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return x.finish(ctx.Err(), true)
	}
	return x.finish(err, false)
}

func (x *exchange) finish(err error, cancel bool) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.done {
		return x.err
	}
	if x.ctx.Err() != nil {
		err, cancel = x.ctx.Err(), true
	}
	x.done, x.err = true, err
	x.stop()
	if err == nil {
		x.lease.Release()
		return nil
	}
	if cancel {
		// A partial packet cannot be followed by Cancel. Interrupt its writer
		// and close the socket instead of waiting for the writer lock.
		raw := x.conn.raw
		if x.writer.TryLock() {
			if x.started && x.atBoundary && raw.SetWriteDeadline(time.Now().Add(cancelWriteTimeout)) == nil {
				_, _ = wire.WriteFull(raw, []byte{ClientCodeCancel})
			}
			x.writer.Unlock()
		}
		raw.SetDeadline(time.Now())
	}
	return x.lease.Retire(err)
}
