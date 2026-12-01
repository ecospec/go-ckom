package httpch

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPTransportProxyAndPool(t *testing.T) {
	var dials atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.URL.Host != "example.invalid:8123" || r.URL.Path != "/base/ping" || r.Method != "GET" {
			t.Errorf("proxy request: %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, "Ok.\n")
	}))
	defer proxy.Close()

	proxyURL, _ := url.Parse(proxy.URL)
	tlsConfig := &tls.Config{ServerName: "example.invalid"}
	var inner *http.Transport
	tr := testTransport(t, Config{
		Host: "http://example.invalid:8123", Pathname: "/base", ProxyURL: proxyURL, TLSConfig: tlsConfig,
		MaxIdleConns: 12, MaxIdleConnsPerHost: 3, MaxConnsPerHost: 5, IdleConnTimeout: 11 * time.Second,
		TLSHandshakeTimeout: 7 * time.Second, ResponseHeaderTimeout: 8 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			dials.Add(1)
			if address != proxyURL.Host {
				t.Errorf("dial address = %s", address)
			}
			return new(net.Dialer).DialContext(ctx, network, address)
		},
		TransportFunc: func(base *http.Transport) http.RoundTripper {
			inner = base
			return roundTripFunc(base.RoundTrip)
		},
	})
	if inner == nil || !inner.DisableCompression || !inner.ForceAttemptHTTP2 || inner.Proxy == nil ||
		inner.MaxIdleConns != 12 || inner.MaxIdleConnsPerHost != 3 || inner.MaxConnsPerHost != 5 ||
		inner.IdleConnTimeout != 11*time.Second || inner.TLSHandshakeTimeout != 7*time.Second ||
		inner.ResponseHeaderTimeout != 8*time.Second || inner.TLSClientConfig == tlsConfig ||
		inner.TLSClientConfig.ServerName != tlsConfig.ServerName {
		t.Fatalf("inner transport = %+v", inner)
	}
	for range 2 {
		if err := tr.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("pooled requests used %d connections", got)
	}
	tr.CloseIdleConnections()
	if err := tr.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 2 {
		t.Errorf("idle pool eviction used %d connections", got)
	}

	direct := testTransport(t, Config{DisableProxy: true, ProxyURL: proxyURL, DialTimeout: time.Second})
	if direct.base.Proxy != nil {
		t.Error("proxy should be disabled")
	}
	env := testTransport(t, Config{})
	if reflect.ValueOf(env.base.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() ||
		env.endpoints[0].String() != "http://localhost:8123/" {
		t.Errorf("default options: %s", env.endpoints[0])
	}
}

type closingRT struct {
	closeCount atomic.Int64
	idleCount  atomic.Int64
}

func (*closingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = r.Body.Close()
	return &http.Response{StatusCode: 204}, nil
}

func (r *closingRT) Close() error {
	r.closeCount.Add(1)
	return io.ErrClosedPipe
}

func (r *closingRT) CloseIdleConnections() { r.idleCount.Add(1) }

func TestCustomRoundTripperAndClose(t *testing.T) {
	rt := new(closingRT)
	tr, err := New(Config{RoundTripper: rt})
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	tr.CloseIdleConnections()
	if err := tr.Close(); !errors.Is(err, io.ErrClosedPipe) || rt.closeCount.Load() != 1 || rt.idleCount.Load() != 2 {
		t.Fatalf("close = %v, calls = %d/%d", err, rt.closeCount.Load(), rt.idleCount.Load())
	}

	broken := testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, nil
	})})
	err = broken.Ping(t.Context())
	mustError(t, err, KindRequestFailed, StateUnknown)
	if !errors.Is(err, errMissingResponse) {
		t.Errorf("missing response cause = %v", err)
	}
}

func TestTLSAndMTLS(t *testing.T) {
	clientPub, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientCert := &x509.Certificate{
		SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "httpch-client"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, clientCert, clientCert, clientPub, clientKey)
	if err != nil {
		t.Fatal(err)
	}
	parsedCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	clientRoots := x509.NewCertPool()
	clientRoots.AddCert(parsedCert)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 || r.TLS.PeerCertificates[0].Subject.CommonName != "httpch-client" ||
			r.Header.Get(certHeader) != "on" || r.Header.Get(userHeader) != "certificate-user" ||
			r.Header.Get(keyHeader) != "" || r.Header.Get("Authorization") != "" || r.ProtoMajor != 2 {
			t.Errorf("mTLS auth or HTTP protocol mismatch")
		}
		fmt.Fprint(w, "ok")
	}))
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientRoots}
	s.StartTLS()
	defer s.Close()
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	tr := testTransport(t, Config{
		Host: strings.Replace(s.URL, "https:", "http:", 1), AuthMode: AuthMTLS, Username: "certificate-user",
		TLSConfig: &tls.Config{RootCAs: roots, ServerName: "example.com",
			Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: clientKey}}},
	})
	if _, err := tr.Endpoint(t.Context(), EndpointRequest{Path: "ping",
		Headers: http.Header{"x-clickhouse-key": {"bypass"}, "AuTHorization": {"bypass"}, "X-Clickhouse-User": {"bypass"}},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{AuthMode: AuthMTLS})
	mustError(t, err, KindClientValidation, StateNotSent)

	passwordServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "default" || p != "secret" || r.Header.Get(certHeader) == "on" {
			t.Error("wrong HTTPS password authentication")
		}
		fmt.Fprint(w, "ok")
	}))
	defer passwordServer.Close()
	tr = testTransport(t, Config{Host: passwordServer.URL, Password: "secret",
		TLSConfig: &tls.Config{InsecureSkipVerify: true}})
	if err := tr.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointSelection(t *testing.T) {
	server := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, name)
		}))
	}
	a, b := server("a"), server("b")
	defer a.Close()
	defer b.Close()

	dead := "127.0.0.1:7890"
	dialErr := errors.New("test dial failure")
	var deadDials atomic.Int64
	cfg := Config{Endpoints: []string{"http://" + dead, a.URL, b.URL}, DisableProxy: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == dead {
				deadDials.Add(1)
				return nil, &net.OpError{Op: "dial", Net: network, Err: dialErr}
			}
			return new(net.Dialer).DialContext(ctx, network, addr)
		},
	}
	ping := func(tr *Transport) string {
		t.Helper()
		res, err := tr.Endpoint(t.Context(), EndpointRequest{Path: "ping"})
		if err != nil {
			t.Fatal(err)
		}
		return string(res.Body)
	}
	tr := testTransport(t, cfg)
	for range 2 {
		if got := ping(tr); got != "a" {
			t.Errorf("in-order = %q", got)
		}
	}
	if got := deadDials.Load(); got != 2 {
		t.Errorf("in-order tried dead endpoint %d times", got)
	}

	cfg.Failover = FailoverRoundRobin
	tr = testTransport(t, cfg)
	for _, want := range []string{"a", "a", "b", "a"} {
		if got := ping(tr); got != want {
			t.Errorf("round-robin = %q, want %q", got, want)
		}
	}
	cfg.Failover = FailoverRandom
	tr = testTransport(t, cfg)
	for range 8 {
		if got := ping(tr); got != "a" && got != "b" {
			t.Errorf("random = %q", got)
		}
	}
	// An exhaustively failing custom transport exposes the chosen cyclic order.
	var attempts []string
	tr = testTransport(t, Config{Endpoints: []string{a.URL, b.URL, "http://" + dead},
		Failover: FailoverRandom, RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			attempts = append(attempts, r.URL.Host)
			return nil, &net.OpError{Op: "dial", Err: dialErr}
		}),
	})
	err := tr.Ping(t.Context())
	mustError(t, err, KindRequestFailed, StateNotSent)
	if !errors.Is(err, dialErr) || len(attempts) != 3 ||
		attempts[0] == attempts[1] || attempts[0] == attempts[2] || attempts[1] == attempts[2] {
		t.Errorf("failed attempts = %v, error = %v", attempts, err)
	}
	first := 0
	for i, endpoint := range tr.endpoints {
		if attempts[0] == endpoint.Host {
			first = i
		}
	}
	for i, addr := range attempts {
		if addr != tr.endpoints[(first+i)%len(tr.endpoints)].Host {
			t.Errorf("failover order = %v", attempts)
		}
	}

	tr = testTransport(t, Config{Endpoints: []string{strings.Replace(a.URL, "http:", "https:", 1), b.URL}})
	if got := ping(tr); got != "b" {
		t.Errorf("TLS establishment did not fail over: %q", got)
	}
}

func TestNoReplayAfterTransmission(t *testing.T) {
	dialErr := &net.OpError{Op: "connect", Err: io.ErrUnexpectedEOF}
	for _, wrote := range []string{"header", "write", "body", "unknown"} {
		t.Run(wrote, func(t *testing.T) {
			var calls int
			tr := testTransport(t, Config{Endpoints: []string{"http://one", "http://two"},
				RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					trace := httptrace.ContextClientTrace(r.Context())
					switch wrote {
					case "header":
						trace.WroteHeaders()
					case "write":
						trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrUnexpectedEOF})
					case "body":
						_, _ = io.ReadFull(r.Body, make([]byte, 1))
					case "unknown":
						return nil, errors.New("custom transport failure without dial evidence")
					}
					_ = r.Body.Close()
					return nil, dialErr
				}),
			})
			err := tr.InsertJSONEachRow(t.Context(), InsertRequest{Table: "table1"}, [][]byte{[]byte(`{"i":1}`)})
			mustError(t, err, KindRequestFailed, StateUnknown)
			if calls != 1 {
				t.Errorf("request replayed %d times", calls)
			}
		})
	}
}

func TestNoRedirectAndRequestTimeout(t *testing.T) {
	var redirects atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		fmt.Fprint(w, "redirected")
	}))
	defer target.Close()

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		case "/blocked":
			<-r.Context().Done()
		}
	}))
	defer s.Close()

	tr := testTransport(t, Config{Host: s.URL})
	_, err := tr.Endpoint(t.Context(), EndpointRequest{Path: "redirect"})
	if e := mustError(t, err, KindRequestFailed, StateRejected); e.HTTPStatus != 307 || redirects.Load() != 0 {
		t.Errorf("redirect result = %+v, followed %d", e, redirects.Load())
	}
	_, err = tr.Endpoint(t.Context(), EndpointRequest{Path: "blocked", RequestTimeout: 90 * time.Millisecond})
	if e := mustError(t, err, KindTimeout, StateUnknown); e.RequestTimeout != 90*time.Millisecond || !errors.Is(e, context.DeadlineExceeded) {
		t.Errorf("timeout = %+v", e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mustError(t, tr.Ping(ctx), KindAborted, StateNotSent)

	tr = testTransport(t, Config{Host: s.URL, ResponseHeaderTimeout: 60 * time.Millisecond})
	_, err = tr.Endpoint(t.Context(), EndpointRequest{Path: "blocked"})
	mustError(t, err, KindTimeout, StateUnknown)

	const secret = "SECRET_PASSWORD"
	tr = testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: "https://user:" + secret + "@localhost", Err: io.ErrUnexpectedEOF}
	})})
	e := mustError(t, tr.Ping(t.Context()), KindRequestFailed, StateUnknown)
	if e.Unwrap() != nil || strings.Contains(fmt.Sprintf("%#v", e), secret) {
		t.Error("unsafe URL error escaped")
	}
}

func TestUploadDisconnectWithStalledProducer(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var replay atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		replay.Add(1)
		fmt.Fprint(w, "replayed")
	}))
	defer target.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, err := bufio.NewReader(r.Body).ReadString('\n'); err != nil || got != "{\"i\":1}\n" {
			t.Errorf("first upload row = %q, %v", got, err)
		}
		<-started
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer s.Close()

	tr := testTransport(t, Config{Endpoints: []string{s.URL, target.URL}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- tr.InsertJSONEachRowStream(ctx, InsertRequest{Table: "events"}, func(_ context.Context, emit func([]byte) error) error {
			if err := emit([]byte(`{"i":1}`)); err != nil {
				return err
			}
			close(started)
			<-release
			return nil
		})
	}()
	select {
	case err := <-done:
		mustError(t, err, KindRequestFailed, StateUnknown)
	case <-time.After(2 * time.Second):
		t.Error("network disconnect waited for the stalled producer")
	}
	if replay.Load() != 0 {
		t.Errorf("upload replayed %d times", replay.Load())
	}
}
