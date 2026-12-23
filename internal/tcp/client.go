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
	Addrs                      []string
	DialStrategy               pool.DialStrategy
	MaxOpenConns, MaxIdleConns int
	ConnMaxLifetime            time.Duration
	ConnMaxIdleTime            time.Duration
	DialTimeout                time.Duration
	ReadTimeout                time.Duration // Bounds explicit and idle-validation pings.
	DialContext                func(context.Context, string, string) (net.Conn, error)
	TLSConfig                  *tls.Config
	Pinned                     bool

	Database, Username, Password, QuotaKey string
	JWT                                    string
	GetJWT                                 func(context.Context) (string, error)
	ClientName, OSUser, ClientHostname     string
	Major, Minor, Patch                    uint64

	Compression   chframe.Method // Zero and MethodNone both mean plain TCP.
	ReaderOptions []chframe.ReaderOption
	WriterOptions []chframe.WriterOption
}

type Client struct {
	cfg  Config
	pool *pool.ConnPool
}

func New(cfg Config) (*Client, error) {
	if !sqllex.ValidPlainText(cfg.ClientName) || !sqllex.ValidPlainText(cfg.QuotaKey) {
		return nil, errors.New("tcp: invalid client name or quota key")
	}
	switch cfg.Compression {
	case 0, chframe.MethodNone, chframe.MethodLZ4, chframe.MethodZSTD:
	default:
		return nil, fmt.Errorf("tcp: unsupported compression %s", cfg.Compression)
	}
	cfg.Database = cmp.Or(cfg.Database, "default")
	cfg.Username = cmp.Or(cfg.Username, "default")
	cfg.ClientName = cmp.Or(cfg.ClientName, "go-ckom")
	if cfg.ClientHostname == "" {
		cfg.ClientHostname, _ = os.Hostname()
	}
	cfg.ReaderOptions = slices.Clone(cfg.ReaderOptions)
	cfg.WriterOptions = slices.Clone(cfg.WriterOptions)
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
			conn, err := connect(ctx, raw, cfg, hello)
			if err != nil {
				return nil, err
			}
			return conn, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return &Client{cfg: cfg, pool: p}, nil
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
)

// Conn is a handshaken socket. The pool grants exclusive access to it.
type Conn struct {
	raw    net.Conn
	r      *wire.Reader
	fr     *chframe.FrameReader
	frWire *wire.Reader
	fw     *chframe.FrameWriter
	server ServerHello

	rolesApplied bool
	activeRoles  []string
	tainted      bool
}

func connect(ctx context.Context, raw net.Conn, cfg Config, hello func() ([]byte, error)) (*Conn, error) {
	input := bufio.NewReader(raw)
	c := &Conn{raw: raw, r: wire.NewReader(input)}
	if err := c.handshake(ctx, cfg, hello); err != nil {
		return nil, err
	}
	if cfg.Compression != 0 && cfg.Compression != chframe.MethodNone {
		c.fr = chframe.NewFrameReader(input, cfg.ReaderOptions...)
		c.frWire = wire.NewReader(c.fr)
		opts := append(slices.Clone(cfg.WriterOptions), chframe.WithMaxChunkSize(chframe.DefaultMaxChunkSize))
		c.fw = chframe.NewFrameWriter(cfg.Compression, opts...)
	}
	return c, nil
}

func (c *Conn) Close() error            { return c.raw.Close() }
func (c *Conn) ServerInfo() ServerHello { return c.server }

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
	return c.Query(ctx, req, nil)
}

func (c *Client) Query(ctx context.Context, req QueryRequest, onBlock func(*nativeblock.Block) error) error {
	rows, err := c.QueryRows(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next(ctx) {
		if onBlock != nil {
			if err := onBlock(rows.Block()); err != nil {
				return rows.x.finish(err, true)
			}
		}
	}
	return rows.Err()
}

// QueryRows starts a stream. Its context governs the lease until exhaustion or Close.
func (c *Client) QueryRows(ctx context.Context, req QueryRequest) (*Rows, error) {
	x, err := c.start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &Rows{x: x}, nil
}

// Rows streams Data blocks, including zero-row blocks that carry the schema.
// Close may interrupt a pending Next. A single caller owns iteration and access
// to the result blocks.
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
	unwatch := r.x.watch(ctx)
	defer unwatch()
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

var errAbandoned = errors.New("tcp: exchange closed before EndOfStream")

func (r *Rows) Close() error { return r.x.abandon() }

func (x *exchange) abandon() error {
	err := x.finish(errAbandoned, true)
	if errors.Is(err, errAbandoned) {
		return nil
	}
	return err
}
