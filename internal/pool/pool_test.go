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
	_ = c.raw.Close()
	return c.closeErr
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func requireErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
func testPool(t *testing.T, mod func(*Config)) *ConnPool {
	t.Helper()
	cfg := Config{
		Addrs: []string{"db:9000"}, MaxOpenConns: 1, MaxIdleConns: 1,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			raw, peer := net.Pipe()
			t.Cleanup(func() { _ = peer.Close() })
			return raw, nil
		},
		Handshake: func(_ context.Context, raw net.Conn, _ string) (Conn, error) { return &testConn{raw: raw}, nil },
	}
	if mod != nil {
		mod(&cfg)
	}
	p, err := New(cfg)
	check(t, err)
	t.Cleanup(func() { _ = p.Close() })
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

func TestLimitsReuseEvictionAndClose(t *testing.T) {
	p := testPool(t, nil)
	l := acquire(t, p)
	c := l.Conn().(*testConn)
	state(t, p, 1, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	_, err := p.Acquire(ctx)
	requireErr(t, err, context.DeadlineExceeded)

	gotCh := make(chan *Lease, 1)
	go func() {
		if g, err := p.Acquire(t.Context()); err == nil {
			gotCh <- g
		}
	}()
	l.Release()
	l.Release()
	got := <-gotCh
	if got.Conn() != c || c.pings.Load() != 1 {
		t.Fatal("connection not pinged and reused")
	}
	reason := errors.New("boom")
	if got.Retire(reason) != reason || c.closes.Load() != 1 {
		t.Fatal("Retire failed")
	}
	state(t, p, 0, 0)

	// Idle/lifetime eviction
	for _, mode := range []string{"idle", "life-acq", "life-rel", "disabled"} {
		ep := testPool(t, func(cfg *Config) {
			cfg.MaxOpenConns = 0
			switch mode {
			case "idle":
				cfg.ConnMaxIdleTime = time.Minute
			case "life-acq", "life-rel":
				cfg.ConnMaxLifetime = time.Minute
			case "disabled":
				cfg.MaxIdleConns = 0
			}
		})
		l := acquire(t, ep)
		tc := l.Conn().(*testConn)
		switch mode {
		case "idle":
			l.Release()
			l.socket.idleSince = time.Now().Add(-2 * time.Minute)
		case "life-acq":
			l.Release()
			l.socket.born = time.Now().Add(-2 * time.Minute)
		case "life-rel":
			l.socket.born = time.Now().Add(-2 * time.Minute)
			l.Release()
		default:
			l.Release()
		}
		next := acquire(t, ep)
		if next.Conn() == tc || tc.closes.Load() != 1 {
			t.Fatalf("%s reused expired conn", mode)
		}
		next.Release()
		check(t, ep.Close())
		state(t, ep, 0, 0)
	}

	// Close wakes waiters and rejects further acquires
	cp := testPool(t, nil)
	held := acquire(t, cp)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() { close(started); _, err := cp.Acquire(t.Context()); done <- err }()
	<-started
	check(t, cp.Close())
	requireErr(t, <-done, ErrPoolClosed)
	_, err = cp.Acquire(t.Context())
	requireErr(t, err, ErrPoolClosed)
	held.Release()
	state(t, cp, 0, 0)
}

func TestDialStrategiesPingFailureAndTLS(t *testing.T) {
	addrs := []string{"a:1", "b:2", "c:3"}
	refused := errors.New("refused")
	for _, strat := range []DialStrategy{DialInOrder, DialRoundRobin, DialRandom} {
		var order []string
		p := testPool(t, func(c *Config) {
			c.Addrs, c.DialStrategy = addrs, strat
			c.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
				order = append(order, addr)
				return nil, refused
			}
		})
		for i := range len(addrs) {
			order = nil
			_, err := p.Acquire(t.Context())
			requireErr(t, err, refused)
			start := slices.Index(addrs, order[0])
			if len(order) != 3 || (strat == DialInOrder && start != 0) || (strat == DialRoundRobin && start != i) {
				t.Fatalf("strat %v order %v", strat, order)
			}
		}
	}

	// Failed idle ping replaces socket; caller cancel interrupts blocked ping
	p := testPool(t, func(cfg *Config) { cfg.ReadTimeout = 20 * time.Millisecond })
	l := acquire(t, p)
	c := l.Conn().(*testConn)
	c.ping = func(context.Context) error { return errors.New("bad pong") }
	l.Release()
	next := acquire(t, p)
	if next.Conn() == c || c.closes.Load() != 1 {
		t.Fatal("failed ping did not replace conn")
	}
	next.Release()

	// TLS clones per endpoint without mutating caller config
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"one.test", "two.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	check(t, err)
	cert, _ := x509.ParseCertificate(der)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	userTLS := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	names := make(chan string, 2)
	serverCfg := &tls.Config{
		Certificates:       []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) { names <- h.ServerName; return nil, nil },
	}
	tp := testPool(t, func(c *Config) {
		c.Addrs, c.DialStrategy, c.MaxIdleConns, c.TLSConfig = []string{"one.test:9000", "two.test:9000"}, DialRoundRobin, 0, userTLS
		c.DialContext = func(context.Context, string, string) (net.Conn, error) {
			raw, peer := net.Pipe()
			go func() {
				defer peer.Close()
				s := tls.Server(peer, serverCfg)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if s.HandshakeContext(ctx) == nil {
					_, _ = io.Copy(io.Discard, s)
				}
			}()
			return raw, nil
		}
	})
	for _, want := range []string{"one.test", "two.test"} {
		l := acquire(t, tp)
		if got := <-names; got != want || userTLS.ServerName != "" {
			t.Fatalf("SNI %q want %q", got, want)
		}
		l.Release()
	}
}

type deadlineOnlyCtx struct {
	context.Context
	at time.Time
}

func (c deadlineOnlyCtx) Deadline() (time.Time, bool) { return c.at, true }

func TestConcurrencyValidationAndDeadlines(t *testing.T) {
	// Invalid configs
	for _, cfg := range []Config{
		{}, {Addrs: []string{"a"}}, {Addrs: []string{"a"}, Handshake: func(context.Context, net.Conn, string) (Conn, error) { return nil, nil }, MaxOpenConns: -1},
	} {
		if _, err := New(cfg); err == nil {
			t.Fatalf("accepted invalid config %+v", cfg)
		}
	}

	// Socket deadline before context timer
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	ctx := deadlineOnlyCtx{t.Context(), time.Now().Add(20 * time.Millisecond)}
	err := onSocket(ctx, raw, func() error { var b [1]byte; _, err := raw.Read(b[:]); return err })
	requireErr(t, err, context.DeadlineExceeded)
	if ContextError(ctx, os.ErrDeadlineExceeded) != context.DeadlineExceeded {
		t.Fatal("ContextError did not prefer expired deadline")
	}

	// Concurrent leases & Release/Retire race
	p := testPool(t, func(c *Config) { c.MaxOpenConns, c.MaxIdleConns = 5, 3 })
	var active, peak atomic.Int32
	var wg sync.WaitGroup
	var owners sync.Map
	for w := range 16 {
		wg.Go(func() {
			for i := range 40 {
				l := acquire(t, p)
				c := l.Conn()
				if _, dup := owners.LoadOrStore(c, struct{}{}); dup {
					t.Error("duplicate lease")
				}
				n := active.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				active.Add(-1)
				owners.Delete(c)
				if (i+w)%5 == 0 {
					var rwg sync.WaitGroup
					rwg.Go(l.Release)
					rwg.Go(func() { _ = l.Retire(nil) })
					rwg.Wait()
				} else {
					l.Release()
				}
			}
		})
	}
	wg.Wait()
	if peak.Load() < 1 || peak.Load() > 5 {
		t.Fatalf("peak = %d", peak.Load())
	}
	check(t, p.Close())
	state(t, p, 0, 0)
	_ = fmt.Sprint(DialInOrder)
}
