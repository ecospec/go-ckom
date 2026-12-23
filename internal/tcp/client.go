package tcp

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

type Config struct {
	Addrs                                  []string
	DialStrategy                           pool.DialStrategy
	MaxOpenConns, MaxIdleConns             int
	ConnMaxLifetime, ConnMaxIdleTime       time.Duration
	DialTimeout, ReadTimeout               time.Duration
	DialContext                            func(context.Context, string, string) (net.Conn, error)
	TLSConfig                              *tls.Config
	Pinned                                 bool
	Database, Username, Password, QuotaKey string
	JWT, ClientName                        string
	GetJWT                                 func(context.Context) (string, error)
	Compression                            chframe.Method
	ReaderOptions                          []chframe.ReaderOption
	WriterOptions                          []chframe.WriterOption
}

type Client struct {
	cfg      Config
	hostname string
	pool     *pool.ConnPool
}

func New(cfg Config) (*Client, error) {
	if !sqllex.ValidPlainText(cfg.ClientName) || !sqllex.ValidPlainText(cfg.QuotaKey) {
		return nil, errors.New("tcp: invalid client name or quota key")
	}
	if cfg.Compression != 0 && cfg.Compression != chframe.MethodNone && cfg.Compression != chframe.MethodLZ4 && cfg.Compression != chframe.MethodZSTD {
		return nil, fmt.Errorf("tcp: unsupported compression %s", cfg.Compression)
	}
	cfg.Database, cfg.Username, cfg.ClientName = cmp.Or(cfg.Database, "default"), cmp.Or(cfg.Username, "default"), cmp.Or(cfg.ClientName, "go-ckom")
	hostname, _ := os.Hostname()
	cfg.ReaderOptions, cfg.WriterOptions = slices.Clone(cfg.ReaderOptions), slices.Clone(cfg.WriterOptions)
	if cfg.TLSConfig != nil {
		cfg.TLSConfig = cfg.TLSConfig.Clone()
	}

	hello := sync.OnceValues(func() ([]byte, error) { return clientHello(cfg) })
	p, err := pool.New(pool.Config{
		Addrs: cfg.Addrs, DialStrategy: cfg.DialStrategy, DialContext: cfg.DialContext,
		TLSConfig: cfg.TLSConfig, DialTimeout: cfg.DialTimeout, ReadTimeout: cfg.ReadTimeout,
		MaxOpenConns: cfg.MaxOpenConns, MaxIdleConns: cfg.MaxIdleConns,
		ConnMaxLifetime: cfg.ConnMaxLifetime, ConnMaxIdleTime: cfg.ConnMaxIdleTime,
		Handshake: func(ctx context.Context, raw net.Conn, _ string) (pool.Conn, error) {
			return connect(ctx, raw, cfg, hello)
		},
	})
	if err != nil {
		return nil, err
	}
	return &Client{cfg: cfg, hostname: hostname, pool: p}, nil
}

func (c *Client) Close() error {
	if c == nil || c.pool == nil {
		return nil
	}
	return c.pool.Close()
}

var (
	errMissingContext = errors.New("tcp: missing context")
	errMissingClient  = errors.New("tcp: missing client")
	errAbandoned      = errors.New("tcp: exchange closed before EndOfStream")
	errBatchDone      = errors.New("tcp: batch is finished")
)

type Conn struct {
	raw          net.Conn
	r, frWire    *wire.Reader
	fr           *chframe.FrameReader
	fw           *chframe.FrameWriter
	server       ServerHello
	rolesApplied bool
	activeRoles  []string
	tainted      bool
}

func connect(ctx context.Context, raw net.Conn, cfg Config, hello func() ([]byte, error)) (pool.Conn, error) {
	input := bufio.NewReader(raw)
	c := &Conn{raw: raw, r: wire.NewReader(input)}
	if err := c.handshake(ctx, cfg, hello); err != nil {
		return nil, err
	}
	if cfg.Compression != 0 && cfg.Compression != chframe.MethodNone {
		c.fr = chframe.NewFrameReader(input, cfg.ReaderOptions...)
		c.frWire = wire.NewReader(c.fr)
		c.fw = chframe.NewFrameWriter(cfg.Compression, append(slices.Clone(cfg.WriterOptions), chframe.WithMaxChunkSize(chframe.DefaultMaxChunkSize))...)
	}
	return c, nil
}

func (c *Conn) Close() error { return c.raw.Close() }

func (c *Conn) Ping(ctx context.Context) error {
	if ctx == nil {
		return errMissingContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	unwatch := pool.AfterFuncWait(ctx, func() { _ = c.raw.SetDeadline(time.Now()) })
	_, err := wire.WriteFull(c.raw, []byte{ClientCodePing})
	if err == nil {
		err = expectPacket(c.r, ServerCodePong, "Pong")
	}
	unwatch()
	return pool.ContextError(ctx, err)
}

func (c *Client) Ping(ctx context.Context) error {
	lease, err := c.acquire(ctx)
	if err != nil {
		return err
	}
	if c.cfg.ReadTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.ReadTimeout)
		defer cancel()
	}
	if err := lease.Conn().Ping(ctx); err != nil {
		return lease.Retire(err)
	}
	lease.Release()
	return nil
}

func (c *Client) acquire(ctx context.Context) (*pool.Lease, error) {
	if ctx == nil {
		return nil, errMissingContext
	}
	if c == nil || c.pool == nil {
		return nil, errMissingClient
	}
	return c.pool.Acquire(ctx)
}

func (c *Client) Exec(ctx context.Context, req QueryRequest) error {
	rows, err := c.QueryRows(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next(ctx) {
	}
	return rows.Err()
}

func (c *Client) QueryRows(ctx context.Context, req QueryRequest) (*Rows, error) {
	x, err := c.start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &Rows{x: x}, nil
}

type Rows struct {
	x     *exchange
	block *nativeblock.Block
}

func (r *Rows) Next(ctx context.Context) bool {
	r.block = nil
	if ctx == nil {
		_ = r.x.finish(errMissingContext, true)
		return false
	}
	defer r.x.watch(ctx)()
	block, err := r.x.next(ctx)
	if err != nil || block == nil {
		_ = r.x.finishOperation(ctx, err)
		return false
	}
	if err := ctx.Err(); err != nil {
		_ = r.x.finishOperation(ctx, err)
		return false
	}
	if done, _ := r.x.status(); done {
		return false
	}
	r.block = block
	return true
}

func (r *Rows) Block() *nativeblock.Block    { return r.block }
func (r *Rows) Totals() *nativeblock.Block   { return r.x.totals }
func (r *Rows) Extremes() *nativeblock.Block { return r.x.extremes }
func (r *Rows) Err() error                   { _, err := r.x.status(); return err }
func (r *Rows) Close() error                 { return r.x.abandon() }

type Batch struct {
	x     *exchange
	mu    sync.Mutex
	tuple nativeblock.ColTuple
}

func (c *Client) PrepareBatch(ctx context.Context, req QueryRequest) (*Batch, error) {
	req.SQL = sqllex.NativeBatchSQL(req.SQL)
	x, err := c.start(ctx, req)
	if err != nil {
		return nil, err
	}
	sample, err := x.next(ctx)
	if err = cmp.Or(err, ctx.Err()); err == nil && (sample == nil || sample.Rows != 0) {
		err = errors.New("tcp: expected an empty INSERT sample schema")
	}
	if err != nil {
		return nil, x.finishOperation(ctx, err)
	}
	return &Batch{x: x, tuple: nativeblock.ColTuple{Fields: sample.Columns}}, nil
}

func (b *Batch) Columns() []nativeblock.NamedColumn { return slices.Clone(b.tuple.Fields) }
func (b *Batch) Abort() error                       { return b.x.abandon() }

func (b *Batch) Column(idx int) nativeblock.Column {
	if idx < 0 || idx >= len(b.tuple.Fields) {
		return nil
	}
	return b.tuple.Fields[idx].Column
}

func (b *Batch) Flush(ctx context.Context) error {
	if ctx == nil {
		return errMissingContext
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.x.watch(ctx)()
	return b.flush(ctx)
}

func (b *Batch) flush(ctx context.Context) error {
	if done, err := b.x.status(); done {
		return cmp.Or(err, errBatchDone)
	}
	if ctx.Err() != nil {
		return b.x.finishOperation(ctx, ctx.Err())
	}
	block, err := nativeblock.NewBlock(b.tuple.Fields...)
	if err != nil || block.Rows == 0 {
		return err
	}
	if err := b.x.sendData("", block); err != nil {
		return b.x.finishOperation(ctx, fmt.Errorf("tcp: flush batch: %w", err))
	}
	b.tuple.Reset()
	_, err = b.x.status()
	return err
}

func (b *Batch) Send(ctx context.Context) error {
	if ctx == nil {
		return errMissingContext
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if done, err := b.x.status(); done {
		return err
	}
	defer b.x.watch(ctx)()
	if err := b.flush(ctx); err != nil {
		return b.x.finish(err, true)
	}
	if err := b.x.sendData("", &nativeblock.Block{}); err != nil {
		return b.x.finishOperation(ctx, fmt.Errorf("tcp: end batch: %w", err))
	}
	return b.x.drain(ctx)
}
