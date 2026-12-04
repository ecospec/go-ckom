// Package pool leases Native TCP connections to one borrower at a time.
package pool

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var ErrPoolClosed = errors.New("pool: closed")

type DialStrategy uint8

const (
	DialInOrder DialStrategy = iota
	DialRoundRobin
	DialRandom
)

type Conn interface {
	Ping(context.Context) error
	Close() error
}

type Config struct {
	Addrs           []string
	DialStrategy    DialStrategy
	MaxOpenConns    int // Zero means unlimited.
	MaxIdleConns    int // Zero disables reuse.
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	DialTimeout     time.Duration // Per endpoint. Zero uses five seconds.
	ReadTimeout     time.Duration // Bounds idle Ping in addition to the caller context.
	TLSConfig       *tls.Config
	DialContext     func(context.Context, string, string) (net.Conn, error)
	// Handshake takes ownership of raw on success. On failure the pool closes raw.
	Handshake func(ctx context.Context, raw net.Conn, addr string) (Conn, error)
}

type socket struct {
	conn            Conn
	raw             net.Conn
	addr            string
	born, idleSince time.Time
}

type Pool struct {
	cfg      Config
	stop     context.Context
	cancel   context.CancelFunc
	rotation atomic.Uint64
	mu       sync.Mutex
	changed  chan struct{}
	idle     []*socket
	open     int // Includes connections being established or retired.
}

func New(cfg Config) (*Pool, error) {
	if len(cfg.Addrs) == 0 || cfg.Handshake == nil {
		return nil, errors.New("pool: addresses and handshake are required")
	}
	if cfg.DialStrategy > DialRandom || cfg.MaxOpenConns < 0 || cfg.MaxIdleConns < 0 ||
		cfg.DialTimeout < 0 || cfg.ReadTimeout < 0 || cfg.ConnMaxLifetime < 0 || cfg.ConnMaxIdleTime < 0 {
		return nil, errors.New("pool: invalid strategy, connection limit or timeout")
	}
	cfg.Addrs = slices.Clone(cfg.Addrs)
	if cfg.DialContext == nil {
		cfg.DialContext = (&net.Dialer{}).DialContext
	}
	if cfg.DialTimeout == 0 {
		cfg.DialTimeout = 5 * time.Second
	}
	stop, cancel := context.WithCancel(context.Background())
	return &Pool{cfg: cfg, stop: stop, cancel: cancel, changed: make(chan struct{})}, nil
}

func (p *Pool) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func expired(at time.Time, limit time.Duration) bool {
	return limit > 0 && time.Since(at) >= limit
}

// ContextError prefers caller cancellation over a socket error. The socket
// deadline can fire before the context timer has published its error.
func ContextError(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		if at, ok := ctx.Deadline(); ok && !time.Now().Before(at) {
			return context.DeadlineExceeded
		}
	}
	return err
}

func contextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if at, ok := ctx.Deadline(); ok && !time.Now().Before(at) {
		return context.DeadlineExceeded
	}
	return nil
}

func (p *Pool) Acquire(ctx context.Context) (*Lease, error) {
	if ctx == nil {
		return nil, errors.New("pool: missing context")
	}
	for {
		p.mu.Lock()
		if err := contextErr(ctx); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if p.stop.Err() != nil {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		n := len(p.idle)
		if n > 0 {
			s := p.idle[n-1]
			p.idle[n-1] = nil
			p.idle = p.idle[:n-1]
			p.mu.Unlock()
			if expired(s.born, p.cfg.ConnMaxLifetime) || expired(s.idleSince, p.cfg.ConnMaxIdleTime) {
				p.discard(s)
				continue
			}
			borrow, cancel := p.operation(ctx, p.cfg.ReadTimeout)
			err := onSocket(borrow, s.raw, func() error { return s.conn.Ping(borrow) })
			cancel()
			if err != nil || expired(s.born, p.cfg.ConnMaxLifetime) {
				p.discard(s)
				continue
			}
			return p.lease(ctx, s)
		}
		if p.cfg.MaxOpenConns == 0 || p.open < p.cfg.MaxOpenConns {
			p.open++
			p.mu.Unlock()
			s, err := p.dial(ctx)
			if err != nil {
				p.free()
				if canceled := contextErr(ctx); canceled != nil {
					return nil, canceled
				}
				if p.stop.Err() != nil {
					return nil, ErrPoolClosed
				}
				return nil, err
			}
			return p.lease(ctx, s)
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-p.stop.Done():
			if err := contextErr(ctx); err != nil {
				return nil, err
			}
			return nil, ErrPoolClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Pool) lease(ctx context.Context, s *socket) (*Lease, error) {
	if err := contextErr(ctx); err != nil {
		p.discard(s)
		return nil, err
	}
	if p.stop.Err() != nil {
		p.discard(s)
		return nil, ErrPoolClosed
	}
	return &Lease{pool: p, socket: s}, nil
}

func (p *Pool) operation(ctx context.Context, timeout time.Duration) (context.Context, func()) {
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	stop := context.AfterFunc(p.stop, cancel)
	if p.stop.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

// Force socket I/O to wake on cancellation even if the protocol callback is
// already blocked in a read. Wait for the deadline callback before clearing it.
func onSocket(ctx context.Context, raw net.Conn, run func() error) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	at, _ := ctx.Deadline()
	if err := raw.SetDeadline(at); err != nil {
		return ContextError(ctx, err)
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		raw.SetDeadline(time.Now())
		close(done)
	})
	err := run()
	if !stop() {
		<-done
	}
	err = ContextError(ctx, err)
	if err != nil {
		return err
	}
	return ContextError(ctx, raw.SetDeadline(time.Time{}))
}

func (p *Pool) dial(ctx context.Context) (*socket, error) {
	n := len(p.cfg.Addrs)
	start := 0
	switch p.cfg.DialStrategy {
	case DialRoundRobin:
		start = int((p.rotation.Add(1) - 1) % uint64(n))
	case DialRandom:
		start = rand.IntN(n)
	}
	var errs []error
	for i := range n {
		if err := contextErr(ctx); err != nil {
			return nil, err
		}
		if p.stop.Err() != nil {
			return nil, ErrPoolClosed
		}
		addr := p.cfg.Addrs[(start+i)%n]
		attempt, cancel := p.operation(ctx, p.cfg.DialTimeout)
		s, err := p.connect(attempt, addr)
		cancel()
		if err == nil {
			if canceled := contextErr(ctx); canceled != nil {
				s.conn.Close()
				return nil, canceled
			}
			return s, nil
		}
		errs = append(errs, fmt.Errorf("pool: %s: %w", addr, err))
	}
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	return nil, errors.Join(errs...)
}

func (p *Pool) connect(ctx context.Context, addr string) (*socket, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	raw, err := p.cfg.DialContext(ctx, "tcp", addr)
	err = ContextError(ctx, err)
	if err != nil {
		if raw != nil {
			raw.Close()
		}
		return nil, ContextError(ctx, err)
	}
	if raw == nil {
		return nil, ContextError(ctx, errors.New("dial returned no connection"))
	}
	var conn Conn
	err = onSocket(ctx, raw, func() error {
		if p.cfg.TLSConfig != nil {
			cfg := p.cfg.TLSConfig.Clone()
			if cfg.ServerName == "" {
				host, _, err := net.SplitHostPort(addr)
				if err != nil {
					return err
				}
				cfg.ServerName = host
			}
			secured := tls.Client(raw, cfg)
			if err := secured.HandshakeContext(ctx); err != nil {
				return err
			}
			raw = secured
		}
		var err error
		conn, err = p.cfg.Handshake(ctx, raw, addr)
		if err == nil && conn == nil {
			return errors.New("handshake returned no connection")
		}
		return err
	})
	if err != nil {
		if conn != nil {
			conn.Close()
		} else {
			raw.Close()
		}
		return nil, ContextError(ctx, err)
	}
	return &socket{conn: conn, raw: raw, addr: addr, born: time.Now()}, nil
}

func (p *Pool) free() {
	p.mu.Lock()
	p.open--
	p.signal()
	p.mu.Unlock()
}

func (p *Pool) discard(s *socket) {
	s.conn.Close()
	p.free()
}

func (p *Pool) release(s *socket) {
	p.mu.Lock()
	if p.stop.Err() == nil && len(p.idle) < p.cfg.MaxIdleConns && !expired(s.born, p.cfg.ConnMaxLifetime) {
		s.idleSince = time.Now()
		p.idle = append(p.idle, s)
		p.signal()
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	p.discard(s)
}

func (p *Pool) Close() error {
	p.mu.Lock()
	p.cancel()
	idle := p.idle
	p.idle = nil
	p.open -= len(idle)
	p.mu.Unlock()
	var err error
	for _, s := range idle {
		err = errors.Join(err, s.conn.Close())
	}
	return err
}

// Lease has a single terminal action. Concurrent duplicate Release and Retire
// calls are safe. Callers must finish using Conn before returning the lease.
type Lease struct {
	pool   *Pool
	socket *socket
	once   sync.Once
}

func (l *Lease) Conn() Conn   { return l.socket.conn }
func (l *Lease) Addr() string { return l.socket.addr }
func (l *Lease) Release()     { l.once.Do(func() { l.pool.release(l.socket) }) }
func (l *Lease) Retire(err error) error {
	l.once.Do(func() { l.pool.discard(l.socket) })
	return err
}
