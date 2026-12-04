// Package httpch implements the ClickHouse HTTP transport and its streaming formats.
package httpch

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type Failover uint8

const (
	FailoverInOrder Failover = iota
	FailoverRoundRobin
	FailoverRandom
)

type Compression uint8

const (
	CompressionNone Compression = iota
	CompressionGzip
	CompressionDeflate
	CompressionLZ4
)

type AuthMode uint8

const (
	AuthAuto AuthMode = iota
	AuthBasic
	AuthHeaders
	AuthBearer
	AuthMTLS
)

type Auth struct {
	Mode        AuthMode
	Username    string
	Password    string
	BearerToken string
	JWTProvider func(context.Context) (string, error)
}

type Config struct {
	Endpoints     []string
	Host          string
	Pathname      string
	DatabaseURL   string
	Database      string
	AuthMode      AuthMode
	Username      string
	Password      string
	BearerToken   string
	JWTProvider   func(context.Context) (string, error)
	Failover      Failover
	Application   string
	Headers       http.Header
	PluginHeaders http.Header
	Settings      Settings
	Session       SessionOptions
	Roles         []string
	QuotaKey      string

	Compression        Compression // Response compression.
	RequestCompression Compression
	ZSTDDecoder        func(dst, src []byte, uncompressedSize int) ([]byte, error)

	ProxyURL              *url.URL
	DisableProxy          bool
	TLSConfig             *tls.Config
	TLSHandshakeTimeout   time.Duration
	DialTimeout           time.Duration
	DialContext           func(context.Context, string, string) (net.Conn, error)
	MaxIdleConns          int
	MaxIdleConnsPerHost   int
	MaxConnsPerHost       int
	IdleConnTimeout       time.Duration
	ResponseHeaderTimeout time.Duration
	RequestTimeout        time.Duration
	RoundTripper          http.RoundTripper
	TransportFunc         func(*http.Transport) http.RoundTripper
}

type Transport struct {
	cfg       Config
	endpoints []*url.URL
	auth      Auth
	dsnAuth   bool
	base      *http.Transport
	rt        http.RoundTripper
	next      atomic.Uint64
}

func New(cfg Config) (*Transport, error) {
	if cfg.Failover > FailoverRandom || cfg.Compression > CompressionLZ4 || cfg.RequestCompression > CompressionLZ4 ||
		cfg.RequestTimeout < 0 {
		return nil, validation("invalid transport options")
	}
	if err := validateRequestMetadata(cfg.Application, cfg.QuotaKey, cfg.Roles); err != nil {
		return nil, err
	}
	t := &Transport{
		cfg: cfg,
		auth: Auth{
			Mode: cfg.AuthMode, Username: cfg.Username, Password: cfg.Password,
			BearerToken: cfg.BearerToken, JWTProvider: cfg.JWTProvider,
		},
	}
	if err := t.configureEndpoints(cfg); err != nil {
		return nil, err
	}
	if err := t.validateAuth(t.auth); err != nil {
		return nil, err
	}
	var err error
	t.cfg.Settings, err = mergeSettings(cfg.Settings)
	if err != nil {
		return nil, err
	}
	t.cfg.Session.Settings, err = mergeSettings(cfg.Session.Settings)
	if err != nil {
		return nil, err
	}
	for _, pair := range []struct {
		out *http.Header
		in  http.Header
	}{
		{&t.cfg.PluginHeaders, cfg.PluginHeaders},
		{&t.cfg.Headers, cfg.Headers},
		{&t.cfg.Session.Headers, cfg.Session.Headers},
	} {
		*pair.out, err = mergeHeaders(pair.in)
		if err != nil {
			return nil, err
		}
	}
	t.cfg.Roles = slices.Clone(cfg.Roles)

	if cfg.RoundTripper != nil && cfg.TransportFunc != nil {
		return nil, validation("round tripper and transport wrapper are mutually exclusive")
	}
	t.rt = cfg.RoundTripper
	if t.rt == nil {
		t.base, err = makeHTTPTransport(cfg)
		if err != nil {
			return nil, err
		}
		t.rt = t.base
		if cfg.TransportFunc != nil {
			t.rt = cfg.TransportFunc(t.base)
			if t.rt == nil {
				return nil, validation("transport wrapper returned no round tripper")
			}
		}
	}
	// The normalized endpoints and auth own credentials and routing from here on.
	t.cfg.DatabaseURL, t.cfg.Host, t.cfg.Pathname, t.cfg.Endpoints = "", "", "", nil
	t.cfg.Username, t.cfg.Password, t.cfg.BearerToken, t.cfg.JWTProvider = "", "", "", nil
	return t, nil
}

func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, validation("invalid ClickHouse endpoint or database URL")
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, validation("invalid ClickHouse endpoint or database URL")
		}
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	return u, nil
}

func (t *Transport) configureEndpoints(cfg Config) error {
	if cfg.DatabaseURL != "" {
		if len(cfg.Endpoints) != 0 || cfg.Host != "" || cfg.Pathname != "" || cfg.Database != "" ||
			cfg.AuthMode != AuthAuto || cfg.Username != "" || cfg.Password != "" || cfg.BearerToken != "" || cfg.JWTProvider != nil {
			return validation("database URL cannot be combined with endpoint, database, or auth options")
		}
		u, err := parseEndpoint(cfg.DatabaseURL)
		if err != nil {
			return err
		}
		if u.User != nil {
			t.dsnAuth = true
			t.auth.Username = u.User.Username()
			t.auth.Password, _ = u.User.Password()
			u.User = nil
			if t.auth.Username == "" {
				return validation("invalid ClickHouse credentials")
			}
		}
		t.cfg.Database = cmp.Or(strings.TrimPrefix(u.Path, "/"), "default")
		u.Path, u.RawPath = "/", ""
		t.endpoints = []*url.URL{u}
		return nil
	}
	if len(cfg.Endpoints) != 0 && (cfg.Host != "" || cfg.Pathname != "") {
		return validation("endpoints cannot be combined with host or pathname")
	}
	endpoints := cfg.Endpoints
	if len(endpoints) == 0 {
		endpoints = []string{cmp.Or(cfg.Host, "http://localhost:8123")}
	}
	for _, raw := range endpoints {
		u, err := parseEndpoint(raw)
		if err != nil {
			return err
		}
		if u.User != nil {
			return validation("structured ClickHouse endpoints cannot contain userinfo")
		}
		if cfg.Pathname != "" {
			path := "/" + strings.TrimPrefix(cfg.Pathname, "/")
			if !validPath(path) {
				return validation("invalid ClickHouse pathname")
			}
			u.Path, u.RawPath = path, ""
		}
		if u.Path == "" {
			u.Path = "/"
		}
		t.endpoints = append(t.endpoints, u)
	}
	return nil
}

func makeHTTPTransport(cfg Config) (*http.Transport, error) {
	dialer := &net.Dialer{Timeout: cmp.Or(cfg.DialTimeout, 30*time.Second), KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConns:          cmp.Or(cfg.MaxIdleConns, 100),
		MaxIdleConnsPerHost:   cfg.MaxIdleConnsPerHost,
		MaxConnsPerHost:       cfg.MaxConnsPerHost,
		IdleConnTimeout:       cmp.Or(cfg.IdleConnTimeout, 90*time.Second),
		TLSHandshakeTimeout:   cmp.Or(cfg.TLSHandshakeTimeout, 10*time.Second),
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
	}
	switch {
	case cfg.DisableProxy:
		tr.Proxy = nil
	case cfg.ProxyURL != nil:
		proxy := cfg.ProxyURL.Clone()
		if proxy.Hostname() == "" || proxy.Opaque != "" ||
			!slices.Contains([]string{"http", "https", "socks5", "socks5h"}, proxy.Scheme) {
			return nil, validation("invalid HTTP proxy URL")
		}
		tr.Proxy = http.ProxyURL(proxy)
	}
	if cfg.TLSConfig != nil {
		tr.TLSClientConfig = cfg.TLSConfig.Clone()
	}
	if cfg.DialContext != nil {
		tr.DialContext = cfg.DialContext
	}
	tr.DialContext = watchDial(tr.DialContext)
	return tr, nil
}

func (t *Transport) CloseIdleConnections() {
	if t.base != nil {
		t.base.CloseIdleConnections()
	}
	if t.base == nil || t.rt != t.base {
		if c, ok := t.rt.(interface{ CloseIdleConnections() }); ok {
			c.CloseIdleConnections()
		}
	}
}

func (t *Transport) Close() error {
	t.CloseIdleConnections()
	if c, ok := t.rt.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func (t *Transport) startEndpoint() int {
	n := len(t.endpoints)
	switch t.cfg.Failover {
	case FailoverRoundRobin:
		return int((t.next.Add(1) - 1) % uint64(n))
	case FailoverRandom:
		return rand.IntN(n)
	default:
		return 0
	}
}

type attempt struct {
	reader       io.Reader
	upload       *upload
	bodyRead     atomic.Bool
	wroteHeaders atomic.Bool
	gettingConn  atomic.Bool
	gotConn      atomic.Bool
	connectError atomic.Bool
}

func (a *attempt) Read(p []byte) (int, error) {
	if a.reader == nil {
		return 0, io.EOF
	}
	a.bodyRead.Store(true)
	return a.reader.Read(p)
}

func (a *attempt) Close() error {
	if a.upload != nil && (a.bodyRead.Load() || a.gotConn.Load() || a.wroteHeaders.Load()) {
		a.upload.abort()
	}
	return nil
}

func (a *attempt) trace(ctx context.Context) context.Context {
	markHeaders := func() { a.wroteHeaders.Store(true) }
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { a.gettingConn.Store(true) },
		GotConn: func(info httptrace.GotConnInfo) {
			a.gotConn.Store(true)
			if a.upload != nil {
				watchUpload(ctx, info.Conn, a.upload)
			}
		},
		WroteHeaderField: func(string, []string) { markHeaders() },
		WroteHeaders:     markHeaders,
		WroteRequest:     func(httptrace.WroteRequestInfo) { markHeaders() },
		ConnectDone: func(_, _ string, err error) {
			if err != nil {
				a.connectError.Store(true)
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				a.connectError.Store(true)
			}
		},
	})
}

func (a *attempt) mayFailOver(err error) bool {
	if a.bodyRead.Load() || a.wroteHeaders.Load() || a.gotConn.Load() {
		return false
	}
	op, ok := errors.AsType[*net.OpError](err)
	_, tlsError := errors.AsType[*tls.CertificateVerificationError](err)
	return a.gettingConn.Load() || a.connectError.Load() || tlsError || ok && (op.Op == "dial" || op.Op == "connect")
}

func (t *Transport) send(ctx context.Context, p *requestPlan) (*response, error) {
	var cancel context.CancelFunc
	if p.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, p.timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	var up *upload
	if p.produce != nil {
		up = newUpload(ctx, p.requestCompression, p.produce, p.source)
	}
	release := sync.OnceValue(func() error {
		cancel()
		if up != nil {
			return up.close()
		}
		return nil
	})
	if err := ctx.Err(); err != nil {
		_ = release()
		return nil, exchangeError(ctx, p.meta, StateNotSent, err)
	}
	start, query := t.startEndpoint(), p.query.Encode()
	for offset := range len(t.endpoints) {
		u := t.endpoints[(start+offset)%len(t.endpoints)].Clone()
		if p.useTLS {
			u.Scheme = "https"
		}
		if p.path != nil {
			u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/" + strings.TrimLeft(p.path.EscapedPath(), "/")
			u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimLeft(p.path.Path, "/")
		}
		u.RawQuery = query
		a := &attempt{upload: up}
		req := &http.Request{
			Method: p.method, URL: u, Header: p.headers.Clone(), Body: a,
			Host: u.Host, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		}
		switch {
		case up != nil:
			a.reader = up
		case len(p.payload) != 0:
			a.reader = strings.NewReader(p.payload)
			req.ContentLength = int64(len(p.payload))
		}
		// A non-rewindable body prevents automatic replay by net/http, including GETs.
		res, err := t.rt.RoundTrip(req.WithContext(a.trace(ctx)))
		if err == nil && res != nil {
			return t.openResponse(ctx, p, res, up, cancel, release)
		}
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		if err == nil {
			err = errMissingResponse
		}
		state := StateUnknown
		if a.mayFailOver(err) {
			state = StateNotSent
			if ctx.Err() == nil && offset+1 < len(t.endpoints) {
				continue
			}
		}
		if up != nil {
			err = cmp.Or(up.failure(), err)
		}
		result := exchangeError(ctx, p.meta, state, err)
		_ = release()
		return nil, result
	}
	panic("httpch: no endpoints")
}

func responseQueryID(h http.Header, fallback string) string {
	if id := h.Get("X-ClickHouse-Query-Id"); sqllex.ValidateQueryID(id) == nil {
		return id
	}
	return fallback
}
