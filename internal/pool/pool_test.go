package pool

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testConn struct {
	raw           net.Conn
	ping          func(context.Context) error
	closeErr      error
	pings, closes atomic.Int32
}

func (c *testConn) Ping(ctx context.Context) error {
	c.pings.Add(1)
	if c.ping != nil {
		return c.ping(ctx)
	}
	return nil
}
func (c *testConn) Close() error {
	c.closes.Add(1)
	c.raw.Close()
	return c.closeErr
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func requireError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
func testPool(t *testing.T, mod func(*Config)) *ConnPool {
	t.Helper()
	cfg := Config{
		Addrs:        []string{"db:9000"},
		MaxOpenConns: 1, MaxIdleConns: 1,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			raw, peer := net.Pipe()
			t.Cleanup(func() { peer.Close() })
			return raw, nil
		},
		Handshake: func(_ context.Context, raw net.Conn, _ string) (Conn, error) { return &testConn{raw: raw}, nil },
	}
	if mod != nil {
		mod(&cfg)
	}
	p, err := New(cfg)
	check(t, err)
	t.Cleanup(func() { p.Close() })
	return p
}
func acquire(t *testing.T, p *ConnPool) *Lease {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	l, err := p.Acquire(ctx)
	check(t, err)
	return l
}
func state(t *testing.T, p *ConnPool, open, idle int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open != open || len(p.idle) != idle {
		t.Fatalf("open/idle %d/%d, want %d/%d", p.open, len(p.idle), open, idle)
	}
}
func TestPoolLimitsAndReuse(t *testing.T) {
	p := testPool(t, nil)
	l := acquire(t, p)
	c := l.Conn().(*testConn)
	if l.Addr() != "db:9000" || c.pings.Load() != 0 {
		t.Fatal(l.Addr())
	}
	state(t, p, 1, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err := p.Acquire(ctx)
	requireError(t, err, context.DeadlineExceeded)
	state(t, p, 1, 0)
	result := make(chan *Lease, 1)
	errs := make(chan error, 1)
	go func() {
		got, err := p.Acquire(t.Context())
		if err != nil {
			errs <- err
			return
		}
		result <- got
	}()
	l.Release()
	l.Release()
	select {
	case got := <-result:
		if got.Conn() != c || c.pings.Load() != 1 {
			t.Fatal("connection was not pinged and reused")
		}
		reason := errors.New("query interrupted")
		if got.Retire(reason) != reason || got.Retire(reason) != reason {
			t.Fatal("retire changed query error")
		}
		got.Release()
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("release did not wake waiter")
	}
	if c.closes.Load() != 1 {
		t.Fatal("closed more than once")
	}
	state(t, p, 0, 0)
	acquire(t, p).Release()
	state(t, p, 1, 1)
}

func TestIdleLimitAndEviction(t *testing.T) {
	for _, mode := range []string{"idle timeout", "lifetime on acquire", "lifetime on release", "idle limit", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			p := testPool(t, func(c *Config) {
				c.MaxOpenConns = 0
				switch mode {
				case "idle timeout":
					c.ConnMaxIdleTime = time.Minute
				case "lifetime on acquire", "lifetime on release":
					c.ConnMaxLifetime = time.Minute
				case "disabled":
					c.MaxIdleConns = 0
				}
			})
			l := acquire(t, p)
			c := l.Conn().(*testConn)
			switch mode {
			case "idle timeout":
				l.Release()
				l.socket.idleSince = time.Now().Add(-2 * time.Minute)
			case "lifetime on acquire":
				l.Release()
				l.socket.born = time.Now().Add(-2 * time.Minute)
			case "lifetime on release":
				l.socket.born = time.Now().Add(-2 * time.Minute)
				l.Release()
			case "idle limit":
				second := acquire(t, p)
				second.Release()
				l.Release()
			case "disabled":
				l.Release()
			}
			next := acquire(t, p)
			if next.Conn() == c || c.closes.Load() != 1 || c.pings.Load() != 0 {
				t.Fatal("expired/overflow connection reused")
			}
			next.Release()
			check(t, p.Close())
			state(t, p, 0, 0)
		})
	}
}

func TestPingFailureAndDeadline(t *testing.T) {
	for _, mode := range []string{"failure", "read timeout", "caller cancel"} {
		t.Run(mode, func(t *testing.T) {
			var dials atomic.Int32
			var peers []net.Conn
			t.Cleanup(func() {
				for _, c := range peers {
					c.Close()
				}
			})
			p := testPool(t, func(cfg *Config) {
				if mode == "read timeout" {
					cfg.ReadTimeout = 20 * time.Millisecond
				}
				cfg.DialContext = func(context.Context, string, string) (net.Conn, error) {
					dials.Add(1)
					raw, peer := net.Pipe()
					peers = append(peers, peer)
					return raw, nil
				}
			})
			l := acquire(t, p)
			c := l.Conn().(*testConn)
			c.ping = func(ctx context.Context) error {
				if mode == "failure" {
					return errors.New("bad pong")
				}
				if mode == "read timeout" {
					if _, ok := ctx.Deadline(); !ok {
						t.Error("Ping has no deadline")
					}
				}
				var b [1]byte
				_, err := c.raw.Read(b[:])
				return err
			}
			l.Release()
			if mode == "caller cancel" {
				ctx, cancel := context.WithCancel(t.Context())
				failure := make(chan error, 1)
				start := make(chan struct{})
				ping := c.ping
				c.ping = func(ctx context.Context) error { close(start); return ping(ctx) }
				go func() { _, err := p.Acquire(ctx); failure <- err }()
				<-start
				cancel()
				select {
				case err := <-failure:
					requireError(t, err, context.Canceled)
				case <-time.After(time.Second):
					t.Fatal("cancellation did not interrupt the read")
				}
				if dials.Load() != 1 {
					t.Fatal("dialed after cancellation")
				}
				state(t, p, 0, 0)
				return
			}
			next := acquire(t, p)
			if next.Conn() == c || c.pings.Load() != 1 || c.closes.Load() != 1 || dials.Load() != 2 {
				t.Fatal("did not replace faulty socket")
			}
			next.Release()
		})
	}
}

func TestDialStrategiesAndFailures(t *testing.T) {
	addrs := []string{"a:1", "b:2", "c:3"}
	refused := errors.New("refused")
	for _, strategy := range []DialStrategy{DialInOrder, DialRoundRobin, DialRandom} {
		t.Run(fmt.Sprint(strategy), func(t *testing.T) {
			var order []string
			p := testPool(t, func(c *Config) {
				c.Addrs = addrs
				c.DialStrategy = strategy
				c.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					if network != "tcp" {
						t.Fatal(network)
					}
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("no dial budget")
					}
					order = append(order, addr)
					return nil, refused
				}
			})
			for i := range len(addrs) + 1 {
				order = nil
				_, err := p.Acquire(t.Context())
				requireError(t, err, refused)
				start := slices.Index(addrs, order[0])
				if strategy == DialInOrder && start != 0 || strategy == DialRoundRobin && start != i%len(addrs) {
					t.Fatal(order)
				}
				for j, a := range order {
					if a != addrs[(start+j)%len(addrs)] {
						t.Fatal(order)
					}
				}
				if len(order) != 3 {
					t.Fatal(order)
				}
				state(t, p, 0, 0)
			}
		})
	}
	var seen []string
	p := testPool(t, func(c *Config) {
		c.Addrs = addrs
		c.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			seen = append(seen, addr)
			switch addr {
			case "a:1":
				return nil, nil
			case "b:2":
				return nil, refused
			default:
				raw, peer := net.Pipe()
				t.Cleanup(func() { peer.Close() })
				return raw, nil
			}
		}
	})
	l := acquire(t, p)
	if l.Addr() != "c:3" || !reflect.DeepEqual(seen, addrs) {
		t.Fatal(seen)
	}
	l.Release()
}

func TestHandshakeAndDialTimeout(t *testing.T) {
	blocked := func(raw net.Conn) error { var b [1]byte; _, err := raw.Read(b[:]); return err }
	for _, mode := range []string{"dial", "handshake", "nil handshake", "failed handshake with connection", "failed dial with raw", "TLS handshake"} {
		t.Run(mode, func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()
			defer raw.Close()
			dialErr := errors.New("dial failed")
			wrapped := &testConn{raw: raw}
			p := testPool(t, func(c *Config) {
				c.DialTimeout = 20 * time.Millisecond
				c.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					switch mode {
					case "dial":
						<-ctx.Done()
						return nil, ctx.Err()
					case "failed dial with raw":
						return raw, dialErr
					default:
						return raw, nil
					}
				}
				if mode == "TLS handshake" {
					c.TLSConfig = &tls.Config{InsecureSkipVerify: true}
				}
				c.Handshake = func(_ context.Context, raw net.Conn, _ string) (Conn, error) {
					switch mode {
					case "handshake":
						return nil, blocked(raw)
					case "failed handshake with connection":
						return wrapped, dialErr
					default:
						return nil, nil
					}
				}
			})
			_, err := p.Acquire(t.Context())
			if err == nil {
				t.Fatal("unexpected successful connection")
			}
			switch mode {
			case "dial":
				requireError(t, err, context.DeadlineExceeded)
			case "failed dial with raw", "failed handshake with connection":
				requireError(t, err, dialErr)
			}
			if mode != "dial" {
				requireError(t, blocked(peer), io.EOF)
			}
			if mode == "failed handshake with connection" && wrapped.closes.Load() != 1 {
				t.Fatal("leaked handshake connection")
			}
			state(t, p, 0, 0)
		})
	}
}

func newCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	c := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"localhost", "one.test", "two.test", "pinned.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	check(t, err)
	cert, err := x509.ParseCertificate(der)
	check(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

func TestTLSClonesPerEndpoint(t *testing.T) {
	cert, roots := newCertificate(t)
	for _, pinned := range []string{"", "pinned.test"} {
		t.Run(pinned, func(t *testing.T) {
			userTLS := &tls.Config{ServerName: pinned, RootCAs: roots, MinVersion: tls.VersionTLS12}
			names := make(chan string, 2)
			errs := make(chan error, 2)
			serverCfg := &tls.Config{
				Certificates:       []tls.Certificate{cert},
				GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) { names <- hello.ServerName; return nil, nil },
			}
			p := testPool(t, func(c *Config) {
				c.Addrs = []string{"one.test:9000", "two.test:9000"}
				c.DialStrategy = DialRoundRobin
				c.MaxIdleConns = 0
				c.TLSConfig = userTLS
				c.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
					raw, peer := net.Pipe()
					go func() {
						defer peer.Close()
						s := tls.Server(peer, serverCfg)
						serverCtx, cancel := context.WithTimeout(t.Context(), time.Second)
						err := s.HandshakeContext(serverCtx)
						cancel()
						errs <- err
						if err == nil {
							_, _ = io.Copy(io.Discard, s)
						}
					}()
					return raw, nil
				}
				c.Handshake = func(_ context.Context, raw net.Conn, _ string) (Conn, error) {
					if s, ok := raw.(*tls.Conn); !ok || !s.ConnectionState().HandshakeComplete {
						t.Error("protocol handshake before TLS")
					}
					return &testConn{raw: raw}, nil
				}
			})
			for _, want := range []string{"one.test", "two.test"} {
				l := acquire(t, p)
				check(t, <-errs)
				if pinned != "" {
					want = pinned
				}
				if got := <-names; got != want {
					t.Fatalf("SNI %q want %q", got, want)
				}
				if userTLS.ServerName != pinned {
					t.Fatal("mutated caller TLS config")
				}
				l.Release()
			}
		})
	}
	t.Run("bad TLS endpoint", func(t *testing.T) {
		p := testPool(t, func(c *Config) { c.Addrs = []string{"missing-port"}; c.TLSConfig = &tls.Config{RootCAs: roots} })
		_, err := p.Acquire(t.Context())
		if err == nil {
			t.Fatal("expected SNI parsing error")
		}
	})
}

func TestDefaultDialAndCloseErrors(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.Close()
		}
		done <- err
	}()
	closeErr := errors.New("close error")
	p := testPool(t, func(c *Config) {
		c.Addrs = []string{listener.Addr().String()}
		c.DialContext = nil
		c.Handshake = func(_ context.Context, raw net.Conn, _ string) (Conn, error) {
			return &testConn{raw: raw, closeErr: closeErr}, nil
		}
	})
	acquire(t, p).Release()
	check(t, <-done)
	requireError(t, p.Close(), closeErr)
	check(t, p.Close())
}

func TestCloseWaitersAndInFlight(t *testing.T) {
	t.Run("waiter and active lease", func(t *testing.T) {
		p := testPool(t, nil)
		l := acquire(t, p)
		started := make(chan struct{})
		done := make(chan error, 1)
		go func() { close(started); _, err := p.Acquire(t.Context()); done <- err }()
		<-started
		check(t, p.Close())
		requireError(t, <-done, ErrPoolClosed)
		_, err := p.Acquire(t.Context())
		requireError(t, err, ErrPoolClosed)
		state(t, p, 1, 0)
		l.Release()
		l.Retire(nil)
		state(t, p, 0, 0)
	})
	t.Run("dialing", func(t *testing.T) {
		started := make(chan struct{})
		p := testPool(t, func(c *Config) {
			c.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			}
		})
		done := make(chan error, 1)
		go func() { _, err := p.Acquire(t.Context()); done <- err }()
		<-started
		check(t, p.Close())
		requireError(t, <-done, ErrPoolClosed)
		state(t, p, 0, 0)
	})
}

func TestConcurrentLeases(t *testing.T) {
	p := testPool(t, func(c *Config) { c.MaxOpenConns = 5; c.MaxIdleConns = 3 })
	var active, peak atomic.Int32
	var wg sync.WaitGroup
	var owners sync.Map
	for worker := range 24 {
		wg.Go(func() {
			for i := range 64 {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				l, err := p.Acquire(ctx)
				cancel()
				if err != nil {
					t.Error(err)
					return
				}
				c := l.Conn()
				if _, loaded := owners.LoadOrStore(c, struct{}{}); loaded {
					t.Error("same socket leased twice")
				}
				n := active.Add(1)
				old := peak.Load()
				for n > old && !peak.CompareAndSwap(old, n) {
					old = peak.Load()
				}
				active.Add(-1)
				owners.Delete(c)
				if (i+worker)%5 == 0 {
					var terminal sync.WaitGroup
					terminal.Go(l.Release)
					terminal.Go(func() { l.Retire(nil) })
					terminal.Wait()
				} else {
					l.Release()
				}
			}
		})
	}
	wg.Wait()
	if n := peak.Load(); n < 1 || n > 5 {
		t.Fatal(n)
	}
	p.mu.Lock()
	if p.open != len(p.idle) || len(p.idle) > 3 {
		t.Error("pool leaked slots")
	}
	p.mu.Unlock()
	check(t, p.Close())
	state(t, p, 0, 0)
}

func TestConfigValidation(t *testing.T) {
	for _, cfg := range []Config{
		{},
		{Addrs: []string{"a"}},
		{DialStrategy: 99},
		{MaxOpenConns: -1},
		{MaxIdleConns: -1},
		{DialTimeout: -1},
		{ReadTimeout: -1},
		{ConnMaxLifetime: -1},
		{ConnMaxIdleTime: -1},
	} {
		if cfg.DialStrategy != 0 || cfg.MaxOpenConns != 0 || cfg.MaxIdleConns != 0 || cfg.DialTimeout != 0 || cfg.ReadTimeout != 0 || cfg.ConnMaxLifetime != 0 || cfg.ConnMaxIdleTime != 0 {
			cfg.Addrs = []string{"a"}
			cfg.Handshake = func(context.Context, net.Conn, string) (Conn, error) { return nil, nil }
		}
		if _, err := New(cfg); err == nil {
			t.Fatal("invalid config accepted")
		}
	}
	p := testPool(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.Acquire(ctx)
	requireError(t, err, context.Canceled)
	state(t, p, 0, 0)
}

type deadlineFailureConn struct {
	net.Conn
	err error
}

func (c deadlineFailureConn) SetDeadline(time.Time) error { return c.err }

func TestSocketDeadlineAndInFlightCleanup(t *testing.T) {
	boom := errors.New("deadline failed")
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	run := func() error { t.Error("ran callback after deadline failure"); return nil }
	requireError(t, onSocket(cancelled, raw, run), context.Canceled)
	timed, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	requireError(t, onSocket(timed, deadlineFailureConn{raw, boom}, run), boom)

	for _, closed := range []bool{false, true} {
		p := testPool(t, nil)
		l := acquire(t, p)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if closed {
			check(t, p.Close())
		}
		// Complete a dial or borrow after cancellation/close but before
		// handing the socket to the caller.
		_, err := p.lease(ctx, l.socket)
		requireError(t, err, context.Canceled)
		state(t, p, 0, 0)
		if closed {
			_, err = p.dial(t.Context())
			requireError(t, err, ErrPoolClosed)
			ctx, cancel := p.operation(t.Context(), time.Second)
			defer cancel()
			requireError(t, ctx.Err(), context.Canceled)
		}
	}

	t.Run("caller cancels during failed attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := testPool(t, func(cfg *Config) {
			cfg.Addrs = []string{"a:1", "b:2"}
			cfg.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
				if addr != "a:1" {
					t.Error("dial attempted after cancel")
				}
				cancel()
				return nil, boom
			}
		})
		_, err := p.Acquire(ctx)
		requireError(t, err, context.Canceled)
		state(t, p, 0, 0)
	})
}

type deadlineOnlyContext struct {
	context.Context
	at time.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) { return c.at, true }

func TestSocketDeadlineBeforeContextTimer(t *testing.T) {
	t.Run("socket", func(t *testing.T) {
		raw, peer := net.Pipe()
		defer raw.Close()
		defer peer.Close()
		ctx := deadlineOnlyContext{t.Context(), time.Now().Add(25 * time.Millisecond)}
		err := onSocket(ctx, raw, func() error {
			var b [1]byte
			_, err := raw.Read(b[:])
			return err
		})
		check(t, ctx.Err())
		requireError(t, err, context.DeadlineExceeded)
	})
	t.Run("dial", func(t *testing.T) {
		ctx := deadlineOnlyContext{t.Context(), time.Now().Add(100 * time.Millisecond)}
		attempts := 0
		p := testPool(t, func(cfg *Config) {
			cfg.Addrs = []string{"a:1", "b:2"}
			cfg.DialContext = func(context.Context, string, string) (net.Conn, error) {
				attempts++
				<-time.After(time.Until(ctx.at))
				return nil, os.ErrDeadlineExceeded
			}
		})
		_, err := p.Acquire(ctx)
		check(t, ctx.Err())
		requireError(t, err, context.DeadlineExceeded)
		if attempts != 1 {
			t.Fatalf("dial attempts = %d, want 1", attempts)
		}
		state(t, p, 0, 0)
	})
}

func TestIdlePingClearsPreviousDeadline(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	p := testPool(t, func(c *Config) {
		c.DialContext = func(context.Context, string, string) (net.Conn, error) { return raw, nil }
	})
	l := acquire(t, p)
	conn := l.Conn().(*testConn)
	check(t, raw.SetDeadline(time.Now().Add(-time.Second)))
	conn.ping = func(context.Context) error {
		var reply [1]byte
		_, err := raw.Read(reply[:])
		return err
	}
	l.Release()
	sent := make(chan error, 1)
	go func() { _, err := peer.Write([]byte{1}); sent <- err }()
	// Supply cancellation without a deadline so no new timeout masks the stale one.
	ctx, cancel := context.WithCancel(t.Context())
	timer := time.AfterFunc(time.Second, cancel)
	defer timer.Stop()
	defer cancel()
	next, err := p.Acquire(ctx)
	check(t, err)
	check(t, <-sent)
	if next.Conn() != conn {
		t.Fatal("connection was discarded")
	}
	next.Release()
}
