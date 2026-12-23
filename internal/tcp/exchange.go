package tcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

const (
	cancelWriteTimeout       = time.Second
	pinnedCancelDrainTimeout = 2 * time.Second
	pooledCancelDrainTimeout = 250 * time.Millisecond
)

type exchange struct {
	ctx               context.Context
	lease             *pool.Lease
	conn              *Conn
	stop              func() bool
	keepLease, pinned bool

	mu             sync.Mutex
	done           bool
	err            error
	reader, writer sync.Mutex
	atBoundary     bool
	started        bool

	handlers         Handlers
	totals, extremes *nativeblock.Block
}

func (c *Client) start(ctx context.Context, req QueryRequest) (*exchange, error) {
	lease, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	conn := lease.Conn().(*Conn)
	header := pool.WireWriter(nil)
	defer pool.PutWireWriter(header)
	if err := c.writeQuery(header, conn, req); err != nil {
		lease.Release()
		return nil, pool.ContextError(ctx, err)
	}
	hasRoles := req.HasRoles || req.Roles != nil
	if hasRoles != conn.rolesApplied || hasRoles && !slices.Equal(req.Roles, conn.activeRoles) {
		if err := c.applyRoles(ctx, lease, conn, req.Roles, hasRoles); err != nil {
			return nil, err
		}
		conn.rolesApplied, conn.activeRoles = hasRoles, slices.Clone(req.Roles)
	}
	if sqllex.HasLeadingWords(req.SQL, "SET", "ROLE") || sqllex.HasLeadingWords(req.SQL, "SET", "DEFAULT", "ROLE") {
		conn.rolesApplied, conn.activeRoles = false, nil
		if !c.cfg.Pinned {
			conn.tainted = true
		}
	}
	x := &exchange{ctx: ctx, lease: lease, conn: conn, handlers: req.Handlers, pinned: c.cfg.Pinned}
	x.mu.Lock()
	x.stop = context.AfterFunc(ctx, func() { _ = x.finish(ctx.Err(), true) })
	x.mu.Unlock()
	if err := x.sendQuery(header.Bytes(), req.ExternalTables); err != nil {
		return nil, x.finishOperation(ctx, err)
	}
	if done, err := x.status(); done {
		return nil, err
	}
	return x, nil
}

func (c *Client) applyRoles(ctx context.Context, lease *pool.Lease, conn *Conn, roles []string, hasRoles bool) error {
	sql := "SET ROLE DEFAULT"
	if hasRoles {
		sql = "SET ROLE NONE"
		if len(roles) > 0 {
			quoted := make([]string, len(roles))
			for i, role := range roles {
				var err error
				if quoted[i], err = sqllex.QuoteIdentifier(role); err != nil {
					return lease.Retire(err)
				}
			}
			sql = "SET ROLE " + strings.Join(quoted, ", ")
		}
	}
	header := pool.WireWriter(nil)
	defer pool.PutWireWriter(header)
	if err := c.writeQuery(header, conn, QueryRequest{SQL: sql}); err != nil {
		return lease.Retire(err)
	}
	x := &exchange{ctx: ctx, lease: lease, conn: conn, keepLease: true}
	defer x.watch(ctx)()
	if err := x.sendQuery(header.Bytes(), nil); err != nil {
		return x.finishOperation(ctx, err)
	}
	return x.drain(ctx)
}

func (x *exchange) drain(ctx context.Context) error {
	for {
		if block, err := x.next(ctx); err != nil || block == nil {
			return x.finishOperation(ctx, err)
		}
	}
}

func (x *exchange) sendQuery(header []byte, tables []ExternalTable) error {
	err := x.write(func() error {
		_, err := wire.WriteFull(x.conn.raw, header)
		x.started = err == nil
		return err
	})
	for _, table := range tables {
		if err == nil {
			err = x.sendData(table.Name, table.Block)
		}
	}
	if err == nil {
		err = x.sendData("", &nativeblock.Block{})
	}
	if err != nil {
		return fmt.Errorf("tcp: send query: %w", err)
	}
	return nil
}

func (x *exchange) status() (bool, error) { x.mu.Lock(); defer x.mu.Unlock(); return x.done, x.err }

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
		w := pool.WireWriter(nil)
		defer pool.PutWireWriter(w)
		_ = w.WriteUVarInt(ClientCodeData)
		_ = w.WriteString(name)
		if err := w.Err(); err != nil {
			return err
		}
		dst := &dataWriter{Writer: x.conn.raw, prefix: w.Bytes()}
		if x.conn.fw != nil {
			x.conn.fw.Reset(dst)
			defer x.conn.fw.Reset(nil)
			return block.EncodeFramed(x.conn.fw, nativeblock.RevisionTCP)
		}
		return block.EncodeTo(dst, nativeblock.RevisionTCP)
	})
}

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

func (x *exchange) watch(ctx context.Context) func() {
	return pool.AfterFuncWait(ctx, func() { _ = x.finish(ctx.Err(), true) })
}

func (x *exchange) abandon() error {
	if err := x.finish(errAbandoned, true); !errors.Is(err, errAbandoned) {
		return err
	}
	return nil
}

func (x *exchange) finishOperation(ctx context.Context, err error) error {
	err = pool.ContextError(ctx, err)
	return x.finish(err, errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

func (x *exchange) finish(err error, cancel bool) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.done {
		return x.err
	}
	err = pool.ContextError(x.ctx, err)
	cancel = cancel || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	x.done, x.err = true, err
	if x.stop != nil {
		x.stop()
	}
	if err == nil {
		if !x.keepLease {
			if x.conn.tainted {
				return x.lease.Retire(nil)
			}
			x.lease.Release()
		}
		return nil
	}
	cancelSent := false
	if !x.keepLease && errors.Is(err, errAbandoned) && x.ctx.Err() == nil && !x.conn.tainted {
		timeout := pooledCancelDrainTimeout
		if x.pinned {
			timeout = pinnedCancelDrainTimeout
		}
		var released bool
		if released, cancelSent = x.tryCancelDrain(timeout); released {
			x.lease.Release()
			return err
		}
	}
	if cancel {
		raw := x.conn.raw
		if !cancelSent && x.writer.TryLock() {
			if x.started && x.atBoundary && raw.SetWriteDeadline(time.Now().Add(cancelWriteTimeout)) == nil {
				_, _ = wire.WriteFull(raw, []byte{ClientCodeCancel})
			}
			x.writer.Unlock()
		}
		_ = raw.SetDeadline(time.Now())
	}
	if !cancel && x.pinned && !x.keepLease && !x.conn.tainted && (x.conn.fr == nil || x.conn.fr.Buffered() == 0) {
		if _, ok := errors.AsType[*Exception](err); ok {
			x.lease.Release()
			return err
		}
	}
	return x.lease.Retire(err)
}

func (x *exchange) tryCancelDrain(timeout time.Duration) (released, cancelSent bool) {
	if !x.writer.TryLock() {
		return false, false
	}
	defer x.writer.Unlock()
	if !x.reader.TryLock() {
		return false, false
	}
	defer x.reader.Unlock()
	raw := x.conn.raw
	if !x.started || !x.atBoundary || raw.SetDeadline(time.Now().Add(timeout)) != nil {
		return false, false
	}
	defer pool.AfterFuncWait(x.ctx, func() { _ = raw.SetDeadline(time.Now()) })()
	if _, err := wire.WriteFull(raw, []byte{ClientCodeCancel}); err != nil {
		return false, false
	}
	cancelSent = true
	for x.ctx.Err() == nil {
		_, eos, err := x.readPacket(false)
		if eos {
			break
		}
		if err != nil {
			if _, ok := errors.AsType[*Exception](err); ok && (x.conn.fr == nil || x.conn.fr.Buffered() == 0) {
				break
			}
			return false, cancelSent
		}
	}
	if x.ctx.Err() != nil || x.conn.tainted || (x.conn.fr != nil && x.conn.fr.Buffered() != 0) {
		return false, cancelSent
	}
	return raw.SetDeadline(time.Time{}) == nil, cancelSent
}
