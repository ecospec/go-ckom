// Package ckhttp implements go-ckom's built-in zero-dependency ClickHouse HTTP(S)
// Layer 4 driver wrapping internal/httpch, internal/nativeblock, and internal/chframe.
package ckhttp

import (
	"cmp"
	"context"
	stdjson "encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/tlsutil"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/httpch"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

// AuthMode selects HTTP authentication mechanism.
type AuthMode uint8

const (
	AuthAuto AuthMode = iota
	AuthBasic
	AuthHeaders
	AuthBearer
	AuthMTLS
)

// Auth configures HTTP credentials (Basic, Headers, Bearer/JWT, or mTLS).
type Auth struct {
	Mode        AuthMode
	Username    string
	Password    string
	BearerToken string
	GetJWT      func(context.Context) (string, error)
}

// FailoverStrategy selects multi-endpoint routing strategy.
type FailoverStrategy uint8

const (
	FailoverInOrder FailoverStrategy = iota
	FailoverRoundRobin
	FailoverRandom
)

// Compression selects HTTP request/response compression.
type Compression uint8

const (
	CompressionNone Compression = iota
	CompressionGzip
	CompressionDeflate
	CompressionLZ4
	CompressionZSTD
)

// TLSConfig configures TLS/mTLS for ClickHouse HTTPS connections.
type TLSConfig = tlsutil.Config

// Config configures a ClickHouse HTTP(S) Client.
type Config struct {
	Endpoints                    []string
	Database                     string
	Auth                         Auth
	TLS                          TLSConfig
	ProxyURL                     *url.URL
	DisableProxy                 bool
	RoundTripper                 http.RoundTripper
	DialContext                  func(context.Context, string, string) (net.Conn, error)
	Failover                     FailoverStrategy
	Compression                  Compression
	RequestCompression           Compression
	ZSTDCompress                 func(dst, src []byte) ([]byte, error)
	ZSTDDecompress               func(dst, src []byte, uncompressedSize int) ([]byte, error)
	MaxIdleConns                 int
	MaxIdleConnsPerHost          int
	MaxConnsPerHost              int
	ConnMaxIdleTime              time.Duration
	DialTimeout                  time.Duration
	TLSHandshakeTimeout          time.Duration
	ResponseHeaderTimeout        time.Duration
	RequestTimeout               time.Duration
	Application                  string
	QuotaKey                     string
	DefaultFormat                string // "Native" (default), "JSON", "JSONEachRow", "RowBinaryWithNamesAndTypes"
	Roles                        []string
	Headers                      http.Header
	Settings                     []query.SettingKV
	SessionID                    string
	SessionMaxConcurrentRequests int
	Plugins                      []ckexec.QueryPlugin
	Logger                       *slog.Logger
}

// Option customizes Config when using OpenDSN.
type Option func(*Config)

func WithAuth(a Auth) Option                       { return func(c *Config) { c.Auth = a } }
func WithTLS(tlsCfg TLSConfig) Option              { return func(c *Config) { c.TLS = tlsCfg } }
func WithProxyURL(u *url.URL) Option               { return func(c *Config) { c.ProxyURL = u } }
func WithDisableProxy(disable bool) Option         { return func(c *Config) { c.DisableProxy = disable } }
func WithRoundTripper(rt http.RoundTripper) Option { return func(c *Config) { c.RoundTripper = rt } }
func WithFailover(f FailoverStrategy) Option       { return func(c *Config) { c.Failover = f } }
func WithCompression(comp Compression) Option      { return func(c *Config) { c.Compression = comp } }
func WithRequestCompression(comp Compression) Option {
	return func(c *Config) { c.RequestCompression = comp }
}
func WithDefaultFormat(format string) Option    { return func(c *Config) { c.DefaultFormat = format } }
func WithRequestTimeout(d time.Duration) Option { return func(c *Config) { c.RequestTimeout = d } }
func WithHeaders(h http.Header) Option          { return func(c *Config) { c.Headers = h.Clone() } }
func WithRoles(roles ...string) Option          { return func(c *Config) { c.Roles = slices.Clone(roles) } }
func WithQuotaKey(key string) Option            { return func(c *Config) { c.QuotaKey = key } }
func WithApplication(app string) Option         { return func(c *Config) { c.Application = app } }
func WithSettings(kvs ...query.SettingKV) Option {
	return func(c *Config) { c.Settings = append(c.Settings, kvs...) }
}
func WithSessionID(id string) Option { return func(c *Config) { c.SessionID = id } }
func WithSessionMaxConcurrentRequests(n int) Option {
	return func(c *Config) { c.SessionMaxConcurrentRequests = n }
}
func WithLogger(l *slog.Logger) Option { return func(c *Config) { c.Logger = l } }
func WithDialContext(fn func(context.Context, string, string) (net.Conn, error)) Option {
	return func(c *Config) { c.DialContext = fn }
}
func WithPlugins(plugins ...ckexec.QueryPlugin) Option {
	cloned := slices.Clone(plugins)
	return func(c *Config) { c.Plugins = append(c.Plugins, cloned...) }
}
func WithZSTDCodecs(compress func(dst, src []byte) ([]byte, error), decompress func(dst, src []byte, uncompressedSize int) ([]byte, error)) Option {
	return func(c *Config) { c.ZSTDCompress, c.ZSTDDecompress = compress, decompress }
}

const httpCapabilities = ckexec.CapHTTPParams | ckexec.CapTotals | ckexec.CapExtremes |
	ckexec.CapExternalTables | ckexec.CapSessions | ckexec.CapTransactions |
	ckexec.CapColumnarBatch | ckexec.CapJSON | ckexec.CapVariant | ckexec.CapDynamic |
	ckexec.CapQBit | ckexec.CapStreaming

// Client is a pooled zero-dependency ClickHouse HTTP(S) driver implementing
// ckexec.Executor, ckexec.BatchExecutor, and ckexec.SessionExecutor.
type Client struct {
	cfg      Config
	httpCfg  httpch.Config
	rt       http.RoundTripper
	tr       *httpch.Transport
	plugins  []ckexec.QueryPlugin
	slots    ckexec.SessionQueue
	nextAddr atomic.Uint64
	ctx      context.Context
	cancel   context.CancelFunc

	mu      sync.Mutex
	closed  bool
	wg      sync.WaitGroup
	closeFn func() error
}

var (
	_ ckexec.Executor           = (*Client)(nil)
	_ ckexec.BatchExecutor      = (*Client)(nil)
	_ ckexec.SessionExecutor    = (*Client)(nil)
	_ ckexec.JSONStreamExecutor = (*Client)(nil)
)

func valErr(msg string, cause error) error {
	return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, msg, cause)
}

// Open validates cfg and constructs a ClickHouse HTTP(S) Client.
func Open(cfg Config) (*Client, error) {
	norm, httpCfg, rtHolder, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	tr, err := httpch.New(httpCfg)
	httpCfg.TransportFunc = nil
	if err != nil {
		return nil, mapError(context.Background(), "", "", "", norm.RequestTimeout, ckexec.ExecutionStateNotSent, err)
	}
	plugins := slices.Clone(norm.Plugins)
	if norm.Logger != nil {
		plugins = slices.Insert(plugins, 0, ckexec.NewSlogPlugin(norm.Logger))
	}
	rootCtx, cancel := context.WithCancel(context.Background())
	c := &Client{cfg: norm, httpCfg: httpCfg, rt: *rtHolder, tr: tr, plugins: plugins, ctx: rootCtx, cancel: cancel}
	c.closeFn = sync.OnceValue(func() error {
		c.mu.Lock()
		c.closed = true
		cancel()
		c.mu.Unlock()
		err := tr.Close()
		c.wg.Wait()
		return err
	})
	return c, nil
}

// OpenDSN parses an http:// or https:// DSN, applies opts, and opens a Client.
func OpenDSN(dsn string, opts ...Option) (*Client, error) {
	cfg, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return Open(cfg)
}

func normalizeConfig(c Config) (Config, httpch.Config, *http.RoundTripper, error) {
	if c.Failover > FailoverRandom || c.Compression > CompressionZSTD || c.RequestCompression > CompressionZSTD {
		return c, httpch.Config{}, nil, valErr("invalid HTTP failover or compression option", nil)
	}
	if (c.Compression == CompressionZSTD || c.RequestCompression == CompressionZSTD) && (c.ZSTDCompress == nil || c.ZSTDDecompress == nil) {
		return c, httpch.Config{}, nil, valErr("ZSTD compression requires ZSTDCompress and ZSTDDecompress hooks", nil)
	}
	if min(c.RequestTimeout, c.DialTimeout, c.TLSHandshakeTimeout, c.ResponseHeaderTimeout, c.ConnMaxIdleTime) < 0 ||
		min(c.MaxIdleConns, c.MaxIdleConnsPerHost, c.MaxConnsPerHost, c.SessionMaxConcurrentRequests) < 0 {
		return c, httpch.Config{}, nil, valErr("negative pool or timeout option", nil)
	}
	if err := validateAuth(c.Auth); err != nil {
		return c, httpch.Config{}, nil, err
	}
	c.Database, c.DefaultFormat, c.SessionMaxConcurrentRequests = cmp.Or(c.Database, "default"), cmp.Or(c.DefaultFormat, "Native"), cmp.Or(c.SessionMaxConcurrentRequests, 1)
	if sqllex.ValidateIdentifier(c.Database) != nil || !sqllex.ValidPlainText(c.Application) || !sqllex.ValidPlainText(c.QuotaKey) ||
		(c.SessionID != "" && sqllex.ValidateSessionID(c.SessionID) != nil) || !validFormat(c.DefaultFormat) {
		return c, httpch.Config{}, nil, valErr("invalid HTTP client configuration", nil)
	}
	if err := query.ValidateSettings(c.Settings); err != nil {
		return c, httpch.Config{}, nil, valErr(err.Error(), err)
	}
	for _, r := range c.Roles {
		if err := sqllex.ValidateIdentifier(r); err != nil {
			return c, httpch.Config{}, nil, valErr("invalid role name", err)
		}
	}
	headers, err := httpch.MergeRequestHeaders(c.Headers)
	if err != nil {
		return c, httpch.Config{}, nil, valErr("invalid HTTP header", err)
	}
	c.Headers, c.Endpoints = headers, slices.Clone(c.Endpoints)
	if len(c.Endpoints) == 0 {
		c.Endpoints = []string{"http://localhost:8123"}
	}
	for i, ep := range c.Endpoints {
		u, err := url.Parse(ep)
		if err != nil || u.Opaque != "" || u.User != nil || !validURLHost(u) ||
			(u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.ForceQuery || strings.Contains(ep, "#") {
			return c, httpch.Config{}, nil, valErr(fmt.Sprintf("invalid HTTP endpoint %q", ep), err)
		}
		if c.TLS.Enabled {
			u.Scheme = "https"
		}
		c.Endpoints[i] = u.String()
	}
	tlsCfg, err := tlsutil.Build(c.TLS)
	if err != nil {
		return c, httpch.Config{}, nil, err
	}
	settingsMap := make(httpch.Settings, len(c.Settings))
	for _, kv := range c.Settings {
		settingsMap[kv.Key] = kv.Value
	}
	var rtHolder http.RoundTripper
	wrapRT := func(rt http.RoundTripper) http.RoundTripper {
		if c.ZSTDCompress == nil {
			return rt
		}
		return &zstdHTTP{RoundTripper: rt, encode: c.ZSTDCompress}
	}
	if c.RoundTripper != nil {
		rtHolder = wrapRT(c.RoundTripper)
	}
	comp := [5]httpch.Compression{httpch.CompressionNone, httpch.CompressionGzip, httpch.CompressionDeflate, httpch.CompressionLZ4, httpch.CompressionLZ4}
	httpCfg := httpch.Config{
		Endpoints: c.Endpoints, Database: c.Database, AuthMode: httpch.AuthMode(c.Auth.Mode),
		Username: c.Auth.Username, Password: c.Auth.Password, BearerToken: c.Auth.BearerToken,
		JWTProvider: c.Auth.GetJWT, Failover: httpch.Failover(c.Failover), TLSConfig: tlsCfg,
		Application: c.Application, Headers: c.Headers, ProxyURL: c.ProxyURL, DisableProxy: c.DisableProxy,
		RoundTripper: rtHolder, DialContext: c.DialContext, DialTimeout: c.DialTimeout,
		TLSHandshakeTimeout: c.TLSHandshakeTimeout, MaxIdleConns: c.MaxIdleConns,
		MaxIdleConnsPerHost: c.MaxIdleConnsPerHost, MaxConnsPerHost: c.MaxConnsPerHost,
		IdleConnTimeout: c.ConnMaxIdleTime, ResponseHeaderTimeout: c.ResponseHeaderTimeout,
		ZSTDDecoder: c.ZSTDDecompress, Compression: comp[c.Compression],
		RequestCompression: comp[c.RequestCompression], RequestTimeout: c.RequestTimeout,
		Roles: slices.Clone(c.Roles), QuotaKey: c.QuotaKey, Settings: settingsMap, SessionID: c.SessionID,
	}
	if rtHolder == nil {
		httpCfg.TransportFunc = func(rt *http.Transport) http.RoundTripper { rtHolder = wrapRT(rt); return rtHolder }
	}
	c.Roles, c.Settings = slices.Clone(c.Roles), slices.Clone(c.Settings)
	return c, httpCfg, &rtHolder, nil
}

func validateAuth(a Auth) error {
	if a.Mode > AuthMTLS || (a.Password != "" && a.Username == "") ||
		strings.ContainsFunc(a.Username+a.Password, unicode.IsControl) || !utf8.ValidString(a.Username+a.Password) ||
		(a.BearerToken != "" && (a.GetJWT != nil || strings.ContainsFunc(a.BearerToken, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }))) ||
		(a.Mode == AuthBearer && a.BearerToken == "" && a.GetJWT == nil) ||
		(strings.Contains(a.Username, ":") && (a.Mode == AuthBasic || a.Mode == AuthAuto)) {
		return valErr("invalid ClickHouse credentials", nil)
	}
	return nil
}

func validFormat(format string) bool {
	return format == "Native" || format == "JSON" || format == "JSONEachRow" || format == "RowBinary" || format == "RowBinaryWithNamesAndTypes"
}

// Capabilities reports the ClickHouse capabilities supported by ckhttp.
func (c *Client) Capabilities() ckexec.DriverCap { return httpCapabilities }

// CompileTarget returns the ClickHouse HTTP(S) compile target.
func (c *Client) CompileTarget() query.CompileTarget { return query.HTTPTarget() }

// Close cancels background contexts, closes idle HTTP connections, and drains
// any in-flight session recovery goroutines cleanly.
func (c *Client) Close() error {
	if c == nil || c.closeFn == nil {
		return nil
	}
	return c.closeFn()
}

// Ping verifies ClickHouse HTTP endpoint liveness via GET /ping.
func (c *Client) Ping(ctx context.Context) error {
	if err := c.checkReady(ctx, "PING", "", "", c.cfg.RequestTimeout); err != nil {
		return err
	}
	addr, port := endpointHostPort(singleEndpointStr(c.cfg.Endpoints))
	ctx, obs := ckexec.Observe(ctx, c.plugins, "", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "PING", Transport: "http", Mode: "ping", Database: c.cfg.Database, ServerAddress: addr, ServerPort: port}
	})
	_, err := c.tr.Endpoint(ctx, httpch.EndpointRequest{
		RequestOptions: httpch.RequestOptions{DisableSession: true, TraceContext: traceFromCtx(ctx), RequestTimeout: c.cfg.RequestTimeout},
		Path:           "/ping",
	})
	if err != nil {
		err = mapError(ctx, "PING", "", "", c.cfg.RequestTimeout, ckexec.ExecutionStateUnknown, err)
	}
	obs.Finish(0, 0, false, ckexec.QueryStats{}, err)
	return err
}

// QueryBlocks executes plan over HTTP(S) and returns a streaming BlockStream.
func (c *Client) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return c.queryBlocksOn(ctx, c.tr, sessionMeta{id: c.cfg.SessionID}, singleEndpointStr(c.cfg.Endpoints), plan, opts...)
}

// ExecPlan executes a command, DDL, DML, or ckadmin plan over HTTP(S).
func (c *Client) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return c.execPlanOn(ctx, c.tr, sessionMeta{id: c.cfg.SessionID}, singleEndpointStr(c.cfg.Endpoints), plan, opts...)
}

// OpenInsert opens a streaming io.Pipe-backpressured Native batch insert sink over HTTP(S).
func (c *Client) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return c.openInsertOn(ctx, c.tr, sessionMeta{id: c.cfg.SessionID}, singleEndpointStr(c.cfg.Endpoints), spec, opts...)
}

func (c *Client) addWork() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.wg.Add(1)
	return true
}

func (c *Client) pickEndpointIndex() int {
	n := len(c.cfg.Endpoints)
	if n <= 1 || c.cfg.Failover == FailoverInOrder {
		return 0
	}
	if c.cfg.Failover == FailoverRandom {
		return rand.IntN(n)
	}
	return int((c.nextAddr.Add(1) - 1) % uint64(n))
}

func (c *Client) withOpTimeout(ctx context.Context, execTimeout time.Duration) (context.Context, func(), time.Duration) {
	timeout := cmp.Or(execTimeout, c.cfg.RequestTimeout)
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	stop := context.AfterFunc(c.ctx, cancel)
	return ctx, func() { stop(); cancel() }, timeout
}

type sessionMeta struct {
	id       string
	timeout  int
	check    bool
	settings []query.SettingKV
}

func traceFromCtx(ctx context.Context) httpch.TraceContext {
	if trace, ok := ckexec.TraceFromContext(ctx); ok {
		return httpch.TraceContext{TraceParent: trace.Traceparent(), TraceState: trace.Tracestate()}
	}
	return httpch.TraceContext{}
}

func (c *Client) buildQueryRequest(ctx context.Context, plan query.CompiledPlan, sess sessionMeta, execCfg ckexec.ExecConfig) (httpch.QueryRequest, string, error) {
	stmt, err := sqllex.ValidateSingleStatement(plan.Statement)
	if err != nil {
		return httpch.QueryRequest{}, "", valErr(err.Error(), err)
	}
	queryID := execCfg.QueryID
	if queryID == "" {
		queryID = uuid.NewV4().String()
	} else if err := sqllex.ValidateQueryID(queryID); err != nil {
		return httpch.QueryRequest{}, "", valErr("invalid query ID", err)
	}
	var settings httpch.Settings
	if n := len(sess.settings) + len(plan.UserSettings) + len(execCfg.Settings); n > 0 {
		settings = make(httpch.Settings, n)
		for _, list := range [][]query.SettingKV{sess.settings, plan.UserSettings} {
			for _, kv := range list {
				settings[kv.Key] = kv.Value
			}
		}
		maps.Copy(settings, execCfg.Settings)
	}
	var forced httpch.Settings
	if len(plan.ForcedSettings) > 0 || c.cfg.Compression == CompressionZSTD {
		forced = make(httpch.Settings, len(plan.ForcedSettings)+1)
		maps.Copy(forced, plan.ForcedSettings)
		if c.cfg.Compression == CompressionZSTD {
			forced["network_compression_method"] = "ZSTD"
		}
	}
	var rawParams map[string]string
	var typedParams map[string]httpch.Param
	if len(plan.OrderedParams) > 0 {
		rawParams = make(map[string]string, len(plan.OrderedParams))
		for _, p := range plan.OrderedParams {
			if p.HTTPText != "" || !p.Type.Valid() {
				rawParams[p.Name] = p.HTTPText
				continue
			}
			if typedParams == nil {
				typedParams = make(map[string]httpch.Param)
			}
			typedParams[p.Name] = httpch.Param{Type: p.Type, Value: p.Value}
		}
	}
	reqOpts := httpch.RequestOptions{
		Settings: settings, ForcedSettings: forced, SessionID: sess.id, SessionTimeout: sess.timeout,
		SessionCheck: sess.check, ReplicaTag: sess.id, QueryID: queryID, Database: c.cfg.Database,
		QuotaKey: cmp.Or(execCfg.QuotaKey, c.cfg.QuotaKey), TraceContext: traceFromCtx(ctx),
		RequestTimeout: cmp.Or(execCfg.Timeout, c.cfg.RequestTimeout),
	}
	if execCfg.HasRoles {
		reqOpts.Roles = slices.Clone(execCfg.Roles)
	}
	var extTables []httpch.ExternalTable
	if len(plan.ExternalTables) > 0 {
		extTables = make([]httpch.ExternalTable, len(plan.ExternalTables))
		for i, ext := range plan.ExternalTables {
			if err := sqllex.ValidateIdentifier(ext.Name); err != nil {
				return httpch.QueryRequest{}, "", valErr(fmt.Sprintf("invalid external table name %q", ext.Name), err)
			}
			cols := make([]string, len(ext.Columns))
			for j, col := range ext.Columns {
				colType := col.TypeSQL
				if colType == "" && col.Type.Valid() {
					colType = col.Type.Format()
				}
				if sqllex.ValidateIdentifier(col.Name) != nil || strings.TrimSpace(colType) == "" {
					return httpch.QueryRequest{}, "", valErr(fmt.Sprintf("invalid external table %q column %q", ext.Name, col.Name), nil)
				}
				cols[j] = col.Name + " " + colType
			}
			extTables[i] = httpch.ExternalTable{Name: ext.Name, Structure: strings.Join(cols, ", "), Format: cmp.Or(ext.Format, "TabSeparated"), Data: ext.Data}
		}
	}
	return httpch.QueryRequest{
		RequestOptions: reqOpts, SQL: stmt, ValidatedSQL: true,
		RawParams: rawParams, Params: typedParams, ExternalTables: extTables,
	}, queryID, nil
}

type zstdCtxKey struct{}

func (c *Client) zstdContext(ctx context.Context) context.Context {
	if c.cfg.RequestCompression == CompressionZSTD {
		return context.WithValue(ctx, zstdCtxKey{}, true)
	}
	return ctx
}

type zstdHTTP struct {
	http.RoundTripper
	encode func([]byte, []byte) ([]byte, error)
}

func (t *zstdHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	if enabled, _ := r.Context().Value(zstdCtxKey{}).(bool); !enabled || r.Body == nil || r.URL.Query().Get("decompress") != "1" {
		return t.RoundTripper.RoundTrip(r)
	}
	r = r.Clone(r.Context())
	r.Body, r.ContentLength, r.GetBody = &zstdRequestBody{Closer: r.Body, frames: chframe.NewFrameReader(r.Body), writer: chframe.NewFrameWriter(chframe.MethodZSTD, chframe.WithZSTD(t.encode, nil))}, -1, nil
	r.Header.Del("Content-Length")
	return t.RoundTripper.RoundTrip(r)
}

func (t *zstdHTTP) CloseIdleConnections() {
	if rt, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		rt.CloseIdleConnections()
	}
}
func (t *zstdHTTP) Close() error {
	if rt, ok := t.RoundTripper.(io.Closer); ok {
		return rt.Close()
	}
	return nil
}

type zstdRequestBody struct {
	io.Closer
	frames  *chframe.FrameReader
	writer  *chframe.FrameWriter
	encoded []byte
}

func (b *zstdRequestBody) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if len(b.encoded) == 0 {
		frame, err := b.frames.ReadFrame()
		if err != nil {
			return 0, err
		}
		if b.encoded, err = b.writer.Compress(frame); err != nil {
			return 0, err
		}
	}
	n := copy(dst, b.encoded)
	b.encoded = b.encoded[n:]
	return n, nil
}

func parseSummaryHeader(h http.Header) (rr, rb, wr, wb uint64) {
	if len(h) == 0 {
		return 0, 0, 0, 0
	}
	s := h.Get("X-Clickhouse-Summary")
	if s == "" {
		return 0, 0, 0, 0
	}
	return parseSummaryJSON(s)
}

func parseSummaryJSON(s string) (rr, rb, wr, wb uint64) {
	var d struct {
		ReadRows     stdjson.Number `json:"read_rows"`
		ReadBytes    stdjson.Number `json:"read_bytes"`
		WrittenRows  stdjson.Number `json:"written_rows"`
		WrittenBytes stdjson.Number `json:"written_bytes"`
	}
	if jsonv2.Unmarshal([]byte(s), &d) != nil {
		return 0, 0, 0, 0
	}
	u := func(n stdjson.Number) uint64 { v, _ := strconv.ParseUint(n.String(), 10, 64); return v }
	return u(d.ReadRows), u(d.ReadBytes), u(d.WrittenRows), u(d.WrittenBytes)
}

func mapError(ctx context.Context, op, queryID, sessionID string, timeout time.Duration, fallbackState ckexec.ExecutionState, err error) error {
	if err == nil {
		return nil
	}
	if existing, ok := ckexec.AsDecodeError(err); ok {
		return existing
	}
	if existing, ok := ckexec.AsClickHouseError(err); ok {
		cp := *existing
		cp.Operation, cp.QueryID, cp.SessionID, cp.RequestTimeout = cmp.Or(cp.Operation, op), cmp.Or(cp.QueryID, queryID), cmp.Or(cp.SessionID, sessionID), cmp.Or(cp.RequestTimeout, timeout)
		return &cp
	}
	if h, ok := errors.AsType[*httpch.Error](err); ok {
		out := &ckexec.Error{
			Kind: ckexec.ErrorKind(h.Kind), ExecutionState: ckexec.ExecutionState(h.ExecutionState),
			Message: h.Message, Operation: op, QueryID: cmp.Or(h.QueryID, queryID),
			SessionID: cmp.Or(h.SessionID, sessionID), HTTPStatus: h.HTTPStatus,
			ClickHouseCode: h.ClickHouseCode, ClickHouseName: h.ClickHouseName,
			ResponseText: h.ResponseText, RequestTimeout: cmp.Or(h.RequestTimeout, timeout), Cause: h.Cause,
		}
		if out.ClickHouseCode != 0 {
			out.Exception = &ckexec.ServerException{Code: out.ClickHouseCode, Name: out.ClickHouseName, Message: cmp.Or(out.ResponseText, out.Message)}
		}
		if out.ClickHouseCode == 159 || out.ClickHouseName == "TIMEOUT_EXCEEDED" {
			out.Kind, out.ExecutionState = ckexec.ErrorKindTimeout, ckexec.ExecutionStateUnknown
		}
		if out.Kind == ckexec.ErrorKindDecode {
			return ckexec.NewDecodeError("", "", "", -1, nil, out)
		}
		return out
	}
	kind, msg := ckexec.ErrorKindRequestFailed, "ClickHouse HTTP request failed"
	var canceled, cause error
	if ctx != nil {
		canceled, cause = ctx.Err(), context.Cause(ctx)
		if at, ok := ctx.Deadline(); canceled == nil && ok && errors.Is(err, os.ErrDeadlineExceeded) && !time.Now().Before(at) {
			canceled = context.DeadlineExceeded
		}
	}
	if errors.Is(canceled, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		kind, msg = ckexec.ErrorKindTimeout, "request timed out"
	} else if errors.Is(canceled, context.Canceled) || errors.Is(err, context.Canceled) {
		kind, msg = ckexec.ErrorKindAborted, "request canceled"
	}
	if _, unsafe := errors.AsType[*url.Error](err); unsafe {
		err = nil
	}
	return &ckexec.Error{
		Kind: kind, ExecutionState: fallbackState, Message: msg, Operation: op,
		QueryID: queryID, SessionID: sessionID, RequestTimeout: timeout, Cause: cmp.Or(cause, err),
	}
}

func singleEndpointStr(endpoints []string) string {
	if len(endpoints) == 1 {
		return endpoints[0]
	}
	return ""
}

func endpointHostPort(raw string) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", 0
	}
	if p := u.Port(); p != "" {
		port, _ := strconv.Atoi(p)
		return u.Hostname(), port
	}
	if u.Scheme == "https" {
		return u.Hostname(), 443
	}
	return u.Hostname(), 80
}
