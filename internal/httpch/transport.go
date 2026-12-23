// Package httpch implements the ClickHouse HTTP transport and its streaming formats.
package httpch

import (
	"bytes"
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
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/internal/sqllex"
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

type Config struct {
	Endpoints                              []string
	Database                               string
	AuthMode                               AuthMode
	Username, Password, BearerToken        string
	JWTProvider                            func(context.Context) (string, error)
	Failover                               Failover
	Application                            string
	Headers                                http.Header
	Settings                               Settings
	SessionID, QuotaKey                    string
	Roles                                  []string
	Compression, RequestCompression        Compression
	ZSTDDecoder                            func(dst, src []byte, uncompressedSize int) ([]byte, error)
	ProxyURL                               *url.URL
	DisableProxy                           bool
	TLSConfig                              *tls.Config
	TLSHandshakeTimeout, DialTimeout       time.Duration
	DialContext                            func(context.Context, string, string) (net.Conn, error)
	MaxIdleConns, MaxIdleConnsPerHost      int
	MaxConnsPerHost                        int
	IdleConnTimeout, ResponseHeaderTimeout time.Duration
	RequestTimeout                         time.Duration
	RoundTripper                           http.RoundTripper
	TransportFunc                          func(*http.Transport) http.RoundTripper
}

type Transport struct {
	cfg                             Config
	endpoints                       []*url.URL
	authMode                        AuthMode
	username, password, bearerToken string
	jwtProvider                     func(context.Context) (string, error)
	base                            *http.Transport
	rt                              http.RoundTripper
	baseHeaders                     http.Header
	baseSettings                    Settings
	next                            atomic.Uint64
}

func New(cfg Config) (*Transport, error) {
	if cfg.Failover > FailoverRandom || cfg.Compression > CompressionLZ4 || cfg.RequestCompression > CompressionLZ4 || cfg.RequestTimeout < 0 {
		return nil, validation("invalid transport options")
	}
	if err := validateRequestMetadata(cfg.Application, cfg.QuotaKey, cfg.Roles); err != nil {
		return nil, err
	}
	t := &Transport{
		cfg: cfg, authMode: cfg.AuthMode, username: cfg.Username, password: cfg.Password,
		bearerToken: cfg.BearerToken, jwtProvider: cfg.JWTProvider, baseSettings: make(Settings),
	}
	raws := cfg.Endpoints
	if len(raws) == 0 {
		raws = []string{"http://localhost:8123"}
	}
	for _, raw := range raws {
		u, err := url.Parse(raw)
		if err != nil || u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return nil, validation("invalid ClickHouse endpoint")
		}
		if port := u.Port(); port != "" {
			if _, err := strconv.ParseUint(port, 10, 16); err != nil {
				return nil, validation("invalid ClickHouse endpoint")
			}
		}
		u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery, u.Path = "", "", "", false, cmp.Or(u.Path, "/")
		t.endpoints = append(t.endpoints, u)
	}
	if err := t.validateAuth(); err != nil {
		return nil, err
	}
	if err := mergeSettingsInto(t.baseSettings, cfg.Settings); err != nil {
		return nil, err
	}
	var err error
	if t.cfg.Headers, err = mergeHeaders(cfg.Headers); err != nil {
		return nil, err
	}
	t.cfg.Roles = slices.Clone(cfg.Roles)
	if t.baseHeaders, err = mergeHeaders(http.Header{"User-Agent": {cmp.Or(t.cfg.Application, "go-ckom")}}, t.cfg.Headers); err != nil {
		return nil, err
	}
	for _, key := range []string{"Content-Type", "Content-Encoding", "Accept-Encoding"} {
		t.baseHeaders.Del(key)
	}
	if cfg.RoundTripper != nil && cfg.TransportFunc != nil {
		return nil, validation("round tripper and transport wrapper are mutually exclusive")
	}
	if t.rt = cfg.RoundTripper; t.rt == nil {
		if t.base, err = makeHTTPTransport(cfg); err != nil {
			return nil, err
		}
		t.rt = t.base
		if cfg.TransportFunc != nil {
			if t.rt = cfg.TransportFunc(t.base); t.rt == nil {
				return nil, validation("transport wrapper returned no round tripper")
			}
		}
	}
	t.cfg.Endpoints, t.cfg.Username, t.cfg.Password, t.cfg.BearerToken, t.cfg.JWTProvider = nil, "", "", "", nil
	return t, nil
}

func makeHTTPTransport(cfg Config) (*http.Transport, error) {
	dialer := &net.Dialer{Timeout: cmp.Or(cfg.DialTimeout, 30*time.Second), KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment, DialContext: dialer.DialContext, ForceAttemptHTTP2: true, DisableCompression: true,
		MaxIdleConns: cmp.Or(cfg.MaxIdleConns, 100), MaxIdleConnsPerHost: cfg.MaxIdleConnsPerHost, MaxConnsPerHost: cfg.MaxConnsPerHost,
		IdleConnTimeout: cmp.Or(cfg.IdleConnTimeout, 90*time.Second), TLSHandshakeTimeout: cmp.Or(cfg.TLSHandshakeTimeout, 10*time.Second),
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
	}
	if cfg.DisableProxy {
		tr.Proxy = nil
	} else if cfg.ProxyURL != nil {
		proxy := cfg.ProxyURL.Clone()
		if proxy.Hostname() == "" || proxy.Opaque != "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, proxy.Scheme) {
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
	switch t.cfg.Failover {
	case FailoverRoundRobin:
		return int((t.next.Add(1) - 1) % uint64(len(t.endpoints)))
	case FailoverRandom:
		return rand.IntN(len(t.endpoints))
	default:
		return 0
	}
}

type attempt struct {
	reader                                                io.Reader
	upload                                                *upload
	bodyRead, wroteHeaders, gettingConn, gotConn, connErr atomic.Bool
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
				a.connErr.Store(true)
			}
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				a.connErr.Store(true)
			}
		},
	})
}

func (a *attempt) mayFailOver(err error) bool {
	if a.bodyRead.Load() || a.wroteHeaders.Load() || a.gotConn.Load() {
		return false
	}
	op, ok := errors.AsType[*net.OpError](err)
	_, tlsErr := errors.AsType[*tls.CertificateVerificationError](err)
	return a.gettingConn.Load() || a.connErr.Load() || tlsErr || ok && (op.Op == "dial" || op.Op == "connect")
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
		up = newUpload(ctx, p.requestCompression, p.produce)
	}
	release := func() {
		cancel()
		p.releasePayload()
		if up != nil {
			up.close()
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, exchangeError(ctx, p.meta, StateNotSent, err)
	}
	start, query, multiEP := t.startEndpoint(), p.query.Encode(), len(t.endpoints) > 1
	for offset := range len(t.endpoints) {
		uVal := *t.endpoints[(start+offset)%len(t.endpoints)]
		u := &uVal
		if p.useTLS {
			u.Scheme = "https"
		}
		if p.path != nil {
			u.RawPath = strings.TrimRight(u.EscapedPath(), "/") + "/" + strings.TrimLeft(p.path.EscapedPath(), "/")
			u.Path = strings.TrimRight(u.Path, "/") + "/" + strings.TrimLeft(p.path.Path, "/")
		}
		u.RawQuery = query
		hdr := p.headers
		if multiEP {
			hdr = p.headers.Clone()
		}
		a := &attempt{upload: up}
		req := &http.Request{Method: p.method, URL: u, Header: hdr, Body: a, Host: u.Host, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
		switch {
		case up != nil:
			a.reader = up
		case len(p.payloadBytes) != 0:
			a.reader, req.ContentLength = bytes.NewReader(p.payloadBytes), int64(len(p.payloadBytes))
		case len(p.payload) != 0:
			a.reader, req.ContentLength = strings.NewReader(p.payload), int64(len(p.payload))
		}
		res, err := t.rt.RoundTrip(req.WithContext(a.trace(ctx)))
		if err == nil && res != nil {
			return t.openResponse(ctx, p, res, up, cancel)
		}
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		err, state := cmp.Or(err, errMissingResponse), StateUnknown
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
		release()
		return nil, result
	}
	panic("httpch: no endpoints")
}

func responseQueryID(h http.Header, fallback string) string {
	if len(h) == 0 {
		return fallback
	}
	if id := h.Get("X-Clickhouse-Query-Id"); sqllex.ValidateQueryID(id) == nil {
		return id
	}
	return fallback
}
