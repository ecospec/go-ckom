package ckom

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/errcodes"
	"github.com/ecospec/go-ckom/internal/httpch"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/tcp"
)

type Option func(*Config)

func WithTransport(v Transport) Option            { return func(c *Config) { c.Transport = v } }
func WithRoundTripper(v http.RoundTripper) Option { return func(c *Config) { c.RoundTripper = v } }
func WithPlugins(v ...QueryPlugin) Option         { return func(c *Config) { c.Plugins = slices.Clone(v) } }
func WithLogger(v Logger) Option                  { return func(c *Config) { c.Logger = v } }
func WithLogLevel(v slog.Level) Option            { return func(c *Config) { c.LogLevel = new(v) } }
func WithSettings(v Settings) Option              { return func(c *Config) { c.Settings = v.Clone() } }
func WithTLS(v TLSConfig) Option                  { return func(c *Config) { c.TLS = v } }
func WithRequestTimeout(v time.Duration) Option   { return func(c *Config) { c.RequestTimeout = v } }
func WithProtocol(v Protocol) Option              { return func(c *Config) { c.Protocol = v } }
func WithCompression(v Compression) Option        { return func(c *Config) { c.Compression = v } }
func WithRequestCompression(v Compression) Option {
	return func(c *Config) { c.RequestCompression = v }
}
func WithFailover(v FailoverStrategy) Option { return func(c *Config) { c.Failover = v } }
func WithAuth(v Auth) Option                 { return func(c *Config) { c.Auth = v } }
func WithPool(v PoolConfig) Option           { return func(c *Config) { c.Pool = v } }
func WithHeaders(v http.Header) Option       { return func(c *Config) { c.Headers = v.Clone() } }
func WithApplication(v string) Option        { return func(c *Config) { c.Application = v } }
func WithRoles(v ...string) Option           { return func(c *Config) { c.Roles = append([]string{}, v...) } }
func WithQuotaKey(v string) Option           { return func(c *Config) { c.QuotaKey = v } }
func WithSessionID(v string) Option          { return func(c *Config) { c.SessionID = v } }
func WithSessionMaxConcurrentRequests(v int) Option {
	return func(c *Config) { c.SessionMaxConcurrentRequests = v }
}
func WithDialContext(v func(context.Context, string, string) (net.Conn, error)) Option {
	return func(c *Config) { c.DialContext = v }
}
func WithDefaultHTTPFormat(v string) Option { return func(c *Config) { c.DefaultHTTPFormat = v } }

type ExecOption func(*execOptions)

type execOptions struct {
	request                                           TransportRequest
	typed                                             map[string]TypeInfo
	sessionSet, checkSet, sessionTimeoutSet, traceSet bool
	sourceCloser                                      io.Closer
}

func WithQueryID(v string) ExecOption        { return func(o *execOptions) { o.request.QueryID = v } }
func WithExecSettings(v Settings) ExecOption { return func(o *execOptions) { o.request.Settings = v } }
func WithExecParams(v map[string]any) ExecOption {
	return func(o *execOptions) {
		o.request.Params = maps.Clone(v)
		o.typed = nil
	}
}
func WithTypedExecParam(name string, typ TypeInfo, val any) ExecOption {
	return func(o *execOptions) {
		if o.typed == nil {
			o.typed = make(map[string]TypeInfo)
		}
		if o.request.Params == nil {
			o.request.Params = make(map[string]any)
		}
		o.request.Params[name], o.typed[name] = val, typ
	}
}
func WithExecSessionID(v string) ExecOption {
	return func(o *execOptions) { o.request.SessionID, o.sessionSet = v, true; o.request.DisableSession = v == "" }
}
func WithExecDisableSession(disable ...bool) ExecOption {
	return func(o *execOptions) { o.request.DisableSession = len(disable) == 0 || disable[0] }
}
func WithExecSessionCheck(v bool) ExecOption {
	return func(o *execOptions) { o.request.SessionCheck, o.checkSet = v, true }
}
func WithExecSessionTimeout(v int) ExecOption {
	return func(o *execOptions) { o.request.SessionTimeout, o.sessionTimeoutSet = v, true }
}
func WithExecRoles(v ...string) ExecOption {
	return func(o *execOptions) { o.request.Roles = append([]string{}, v...) }
}
func WithExecHeaders(v http.Header) ExecOption { return func(o *execOptions) { o.request.Headers = v } }
func WithExecAuth(v Auth) ExecOption           { return func(o *execOptions) { o.request.AuthOverride = new(v) } }
func WithExecTimeout(v time.Duration) ExecOption {
	return func(o *execOptions) { o.request.Timeout = v }
}
func WithExecCompression(v Compression) ExecOption {
	return func(o *execOptions) { o.request.Compression = new(v) }
}
func WithExecRequestCompression(v Compression) ExecOption {
	return func(o *execOptions) { o.request.RequestCompression = new(v) }
}
func WithExecReplicaTag(v string) ExecOption {
	return func(o *execOptions) { o.request.ReplicaTag = v }
}
func WithExecTrace(v TraceContext) ExecOption {
	return func(o *execOptions) { o.request.Trace, o.traceSet = v, true }
}
func WithExecFormat(v string) ExecOption { return func(o *execOptions) { o.request.Format = v } }
func WithIgnoreErrorResponse(ignore ...bool) ExecOption {
	return func(o *execOptions) { o.request.IgnoreErrorResponse = len(ignore) == 0 || ignore[0] }
}
func WithSourceCloser(v io.Closer) ExecOption { return func(o *execOptions) { o.sourceCloser = v } }

func executionOptions(opts []ExecOption) execOptions {
	var o execOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// Transport executes a normalized request. Implementations may implement io.Closer.
type Transport interface {
	Execute(context.Context, TransportRequest) (TransportResponse, error)
}

type TransportRequest struct {
	SQL, Body, Format, Operation, Mode                        string
	Params                                                    map[string]any
	ParamTypes                                                map[string]TypeInfo
	HTTPParams                                                map[string]string
	Settings                                                  Settings
	Headers                                                   http.Header
	Database, Table, QueryID, SessionID, ReplicaTag, QuotaKey string
	SessionTimeout                                            int
	SessionCheck, DisableSession, IgnoreErrorResponse         bool
	Roles                                                     []string
	AuthOverride                                              *Auth
	Auth                                                      Auth
	Timeout                                                   time.Duration
	Compression, RequestCompression                           *Compression
	Trace                                                     TraceContext
	ServerAddress                                             string
	ServerPort                                                int
	endpoint                                                  int
	endpointSet                                               bool
	typedRows                                                 bool
	Source                                                    io.Reader
}

type TransportColumn = ColumnMeta

type TransportResponse struct {
	Columns    []TransportColumn
	Rows       [][]any
	Totals     []any
	Extremes   [][]any
	Statistics QueryStatistics
	Body       []byte
	HTTPStatus int
	Headers    http.Header
	Stream     TransportStream
}

type TransportStream interface {
	Columns() []TransportColumn
	Next() bool
	Row() []any
	Err() error
	Close() error
}

// TransportBatch accepts successive columnar blocks for one insert.
type TransportBatch interface {
	Flush(context.Context, [][]any) error
	Send(context.Context) error
	Abort(context.Context) error
}

type RecordedRequest struct{ TransportRequest }

type RecordingTransport struct {
	inner    Transport
	mu       sync.Mutex
	requests []*RecordedRequest
}

func NewRecordingTransport(inner Transport) *RecordingTransport {
	return &RecordingTransport{inner: inner}
}

func (t *RecordingTransport) Requests() []RecordedRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RecordedRequest, len(t.requests))
	for i, r := range t.requests {
		out[i] = RecordedRequest{cloneRequest(r.TransportRequest)}
	}
	return out
}

func cloneRequest(r TransportRequest) TransportRequest {
	r.Params, r.ParamTypes, r.HTTPParams = maps.Clone(r.Params), maps.Clone(r.ParamTypes), maps.Clone(r.HTTPParams)
	for name, value := range r.Params {
		r.Params[name] = normalizeIRValue(r.ParamTypes[name].desc, value)
	}
	r.Settings, r.Headers, r.Roles = r.Settings.Clone(), r.Headers.Clone(), slices.Clone(r.Roles)
	if r.AuthOverride != nil {
		r.AuthOverride = new(*r.AuthOverride)
	}
	if r.Compression != nil {
		r.Compression = new(*r.Compression)
	}
	if r.RequestCompression != nil {
		r.RequestCompression = new(*r.RequestCompression)
	}
	return r
}

type recordReader struct {
	io.Reader
	t      *RecordingTransport
	record *RecordedRequest
	body   strings.Builder
}

func (r *recordReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.t.mu.Lock()
	r.body.Write(p[:n])
	r.record.Body = r.body.String()
	r.t.mu.Unlock()
	return n, err
}

func (r *recordReader) Close() error {
	if c, ok := r.Reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func (t *RecordingTransport) record(r TransportRequest) *RecordedRequest {
	record := &RecordedRequest{cloneRequest(r)}
	record.Source = nil
	t.mu.Lock()
	t.requests = append(t.requests, record)
	t.mu.Unlock()
	return record
}

func (t *RecordingTransport) Execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	record := t.record(r)
	if r.Source != nil {
		r.Source = &recordReader{Reader: r.Source, t: t, record: record}
	}
	if t.inner != nil {
		return t.inner.Execute(ctx, r)
	}
	if r.Source != nil {
		_, err := io.Copy(io.Discard, r.Source)
		return TransportResponse{}, err
	}
	return TransportResponse{}, nil
}

func (t *RecordingTransport) Close() error {
	if c, ok := t.inner.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// Runner executes statements. The methods that take a string send it verbatim as
// trusted SQL: never build it from request data. Prefer the Fragment methods
// with cksql.SQL, which takes a constant template and binds plain values.
type Runner interface {
	Exec(context.Context, string, ...ExecOption) error
	// Deprecated: Use Exec.
	Command(context.Context, string, ...ExecOption) error
	ExecRaw(context.Context, string, ...ExecOption) (ExecResult, error)
	QueryRaw(context.Context, string, ...ExecOption) (*RawRows, error)
	// Deprecated: Use QueryRaw.
	RawQuery(context.Context, string, ...ExecOption) (*RawRows, error)
	QueryColumnMetadata(context.Context, string, ...ExecOption) ([]ColumnMeta, error)
	ExecFragment(context.Context, Fragment, ...ExecOption) error
	// Deprecated: Use ExecFragment.
	CommandFragment(context.Context, Fragment, ...ExecOption) error
	RawQueryFragment(context.Context, Fragment, ...ExecOption) (*RawRows, error)
	CreateTable(context.Context, AnyTable, ...ExportOptions) error
	CreateMaterializedView(context.Context, MaterializedView, ...ExportOptions) error
	DropTable(context.Context, AnyTable, ...DropOptions) error
	DropTableRef(context.Context, TableRef, ...DropOptions) error
	Ping(context.Context) error
	// Deprecated: Use Ping.
	HealthCheck(context.Context) error
	runtimeState() runtimeAPI
}

type runtimeAPI struct {
	root      *clientRoot
	settings  Settings
	configErr error
	session   *sessionState
}

func (r runtimeAPI) runtimeState() runtimeAPI { return r }

type Client struct {
	runtimeAPI
	cfg     Config
	plugins []QueryPlugin
}

type clientRoot struct {
	client    *Client
	transport Transport
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	closed    bool
	work      int
	drained   chan struct{}
	shutdown  bool
	close     func() error
	slots     sessionQueue
	next      atomic.Uint64
}

var _ Runner = (*Client)(nil)
var _ Runner = (*Session)(nil)

func normalizeConfig(c Config) (Config, error) {
	if c.DatabaseURL != "" {
		parsed, err := ParseDSN(c.DatabaseURL)
		if err != nil {
			return Config{}, err
		}
		if len(c.Endpoints) != 0 || c.Host != "" || c.Pathname != "" || len(c.Addrs) != 0 || c.Database != "" || c.Auth.set() ||
			(c.Protocol != "" && c.Protocol != parsed.Protocol) {
			return Config{}, invalidConfig("database URL conflicts with explicit connection options")
		}
		c.Protocol, c.Endpoints, c.Addrs, c.Database, c.Auth = parsed.Protocol, parsed.Endpoints, parsed.Addrs, parsed.Database, parsed.Auth
		c.DatabaseURL, c.dsnAuth = "", parsed.dsnAuth
		var mergeErr error
		c.Settings, mergeErr = MergeSettings(parsed.Settings, c.Settings)
		if mergeErr != nil {
			return Config{}, mergeErr
		}
		c.TLS.Enabled = c.TLS.Enabled || parsed.TLS.Enabled
	}
	if c.Protocol == "" {
		c.Protocol = ProtocolHTTP
		if len(c.Addrs) != 0 && len(c.Endpoints) == 0 && c.Host == "" && c.RoundTripper == nil {
			c.Protocol = ProtocolNative
		}
	}
	if c.Protocol != ProtocolNative && c.Protocol != ProtocolHTTP ||
		c.Protocol == ProtocolHTTP && len(c.Addrs) != 0 ||
		c.Protocol == ProtocolNative && (c.Host != "" || len(c.Endpoints) != 0 || c.Pathname != "" || c.RoundTripper != nil) ||
		len(c.Endpoints) != 0 && (c.Host != "" || c.Pathname != "") {
		return Config{}, invalidConfig("invalid ClickHouse protocol or endpoints")
	}
	if c.Failover > FailoverRandom || c.RequestTimeout < 0 || c.SessionMaxConcurrentRequests < 0 ||
		c.Pool.MaxOpenConns < 0 || c.Pool.MaxIdleConns < 0 || c.Pool.MaxIdleConnsPerHost < 0 || c.Pool.MaxConnsPerHost < 0 ||
		c.Pool.ConnMaxIdleTime < 0 || c.Pool.ConnMaxLifetime < 0 || c.Pool.DialTimeout < 0 || c.Pool.ReadTimeout < 0 ||
		c.Pool.TLSHandshakeTimeout < 0 || c.Pool.ResponseHeaderTimeout < 0 {
		return Config{}, invalidConfig("invalid ClickHouse pool or timeout options")
	}
	if err := c.validateCompression(c.Compression, c.RequestCompression); err != nil {
		return Config{}, err
	}
	if err := c.Auth.validate(); err != nil {
		return Config{}, err
	}
	if c.Protocol == ProtocolNative && c.Auth.Mode == AuthHeaders {
		return Config{}, invalidConfig("header authentication requires HTTP")
	}
	if err := ValidateSettings(c.Settings); err != nil {
		return Config{}, err
	}
	if !sqllex.ValidPlainText(c.Application) || !sqllex.ValidPlainText(c.QuotaKey) {
		return Config{}, invalidConfig("invalid application or quota key")
	}
	if !validRoles(c.Roles) {
		return Config{}, invalidConfig("invalid role name")
	}
	if c.SessionID != "" && sqllex.ValidateSessionID(c.SessionID) != nil {
		return Config{}, invalidConfig("invalid session ID")
	}
	c.Database = cmp.Or(c.Database, "default")
	if ValidateIdentifier(c.Database) != nil {
		return Config{}, invalidConfig("invalid database name")
	}
	c.DefaultHTTPFormat = cmp.Or(c.DefaultHTTPFormat, "JSON")
	if !validQueryFormat(c.DefaultHTTPFormat) {
		return Config{}, invalidConfig("unsupported HTTP query format")
	}
	c.SessionMaxConcurrentRequests = cmp.Or(c.SessionMaxConcurrentRequests, 1)
	var err error
	c.Headers, err = mergeRequestHeaders(c.Headers)
	if err != nil {
		return Config{}, err
	}
	c.Settings, c.Roles = c.Settings.Clone(), slices.Clone(c.Roles)
	c.Addrs, c.Endpoints = slices.Clone(c.Addrs), slices.Clone(c.Endpoints)
	switch c.Protocol {
	case ProtocolHTTP:
		if len(c.Endpoints) == 0 {
			c.Endpoints = []string{cmp.Or(c.Host, "http://localhost:8123")}
		}
		for i, endpoint := range c.Endpoints {
			u, err := url.Parse(endpoint)
			if err != nil || u.Opaque != "" || u.User != nil || !validURLHost(u) ||
				(u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
				return Config{}, invalidConfig("invalid structured ClickHouse endpoint")
			}
			if c.TLS.Enabled {
				u.Scheme = "https"
			}
			if c.Pathname != "" {
				u.Path, u.RawPath = "/"+strings.TrimPrefix(c.Pathname, "/"), ""
			}
			if strings.ContainsAny(u.Path, "\\?#") || strings.ContainsFunc(u.Path, func(r rune) bool { return r < ' ' || r == 127 }) ||
				slices.ContainsFunc(strings.Split(u.Path, "/"), func(s string) bool { return s == "." || s == ".." }) {
				return Config{}, invalidConfig("invalid ClickHouse pathname")
			}
			c.Endpoints[i] = u.String()
		}
		c.Host, c.Pathname = "", ""
	case ProtocolNative:
		if len(c.Addrs) == 0 {
			c.Addrs = []string{"localhost:9000"}
		}
		for _, addr := range c.Addrs {
			host, port, err := net.SplitHostPort(addr)
			n, portErr := strconv.ParseUint(port, 10, 16)
			if err != nil || portErr != nil || n == 0 || host == "" || strings.ContainsAny(host, "/@?#,") ||
				strings.ContainsFunc(host, func(r rune) bool { return r <= ' ' || r == 127 }) {
				return Config{}, invalidConfig("invalid ClickHouse native address")
			}
		}
	}
	return c, nil
}

func (c Config) validateCompression(response, request Compression) error {
	if response > CompressionZSTD || request > CompressionZSTD ||
		(response == CompressionZSTD || request == CompressionZSTD) && (c.ZSTDCompress == nil || c.ZSTDDecompress == nil) {
		return invalidConfig("invalid compression or missing ZSTD codecs")
	}
	if c.Protocol == ProtocolNative && (response == CompressionGzip || response == CompressionDeflate ||
		request == CompressionGzip || request == CompressionDeflate || request != CompressionNone && response != CompressionNone && request != response) {
		return invalidConfig("invalid native compression combination")
	}
	return nil
}

func validQueryFormat(format string) bool {
	return format == "Native" || format == "JSON" || format == "JSONEachRow"
}

func Open(cfg Config) (*Client, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	transport := cfg.Transport
	if transport == nil {
		if cfg.Protocol == ProtocolNative {
			transport, err = newNativeTransport(cfg)
		} else {
			transport, err = newHTTPTransport(cfg)
		}
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	root := &clientRoot{transport: transport, ctx: ctx, cancel: cancel}
	client := &Client{runtimeAPI: runtimeAPI{root: root}, cfg: cfg, plugins: slices.Clone(cfg.Plugins)}
	root.client = client
	root.close = sync.OnceValue(func() error {
		root.mu.Lock()
		root.closed = true
		root.cancel()
		root.mu.Unlock()
		if c, ok := transport.(io.Closer); ok {
			err = c.Close()
		}
		root.waitForWork()
		return err
	})
	if cfg.Logger != nil {
		opts := []SlogOption{WithSlogUnsafeStatement(cfg.UnsafeIncludeStatement), WithSlogUnsafeErrorDiagnostics(cfg.UnsafeIncludeErrorDiagnostics)}
		if cfg.LogLevel != nil {
			opts = append(opts, WithSlogLevel(*cfg.LogLevel))
		}
		client.plugins = slices.Insert(client.plugins, 0, NewSlogPlugin(cfg.Logger, opts...))
	}
	return client, nil
}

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

func (c *Client) api() runtimeAPI {
	if c == nil {
		return runtimeAPI{}
	}
	return c.runtimeAPI
}

// Exec sends trusted SQL text. Use ExecFragment to bind values.
func (c *Client) Exec(ctx context.Context, sql string, opts ...ExecOption) error {
	return c.api().Exec(ctx, sql, opts...)
}

// Command sends trusted SQL text. Use ExecFragment to bind values.
//
// Deprecated: Command is an alias for Exec. Use Exec.
func (c *Client) Command(ctx context.Context, sql string, opts ...ExecOption) error {
	return c.api().Command(ctx, sql, opts...)
}

// ExecRaw sends trusted SQL text. Bind values with WithExecParams.
func (c *Client) ExecRaw(ctx context.Context, sql string, opts ...ExecOption) (ExecResult, error) {
	return c.api().ExecRaw(ctx, sql, opts...)
}

// QueryRaw sends trusted SQL text. Use RawQueryFragment to bind values.
func (c *Client) QueryRaw(ctx context.Context, sql string, opts ...ExecOption) (*RawRows, error) {
	return c.api().QueryRaw(ctx, sql, opts...)
}

// RawQuery sends trusted SQL text. Use RawQueryFragment to bind values.
//
// Deprecated: RawQuery is an alias for QueryRaw. Use QueryRaw.
func (c *Client) RawQuery(ctx context.Context, sql string, opts ...ExecOption) (*RawRows, error) {
	return c.api().RawQuery(ctx, sql, opts...)
}

// QueryColumnMetadata sends trusted SQL text. Bind values with WithExecParams.
func (c *Client) QueryColumnMetadata(ctx context.Context, sql string, opts ...ExecOption) ([]ColumnMeta, error) {
	return c.api().QueryColumnMetadata(ctx, sql, opts...)
}

func (c *Client) ExecFragment(ctx context.Context, sql Fragment, opts ...ExecOption) error {
	return c.api().ExecFragment(ctx, sql, opts...)
}

// Deprecated: CommandFragment is an alias for ExecFragment. Use ExecFragment.
func (c *Client) CommandFragment(ctx context.Context, sql Fragment, opts ...ExecOption) error {
	return c.api().CommandFragment(ctx, sql, opts...)
}

func (c *Client) RawQueryFragment(ctx context.Context, sql Fragment, opts ...ExecOption) (*RawRows, error) {
	return c.api().RawQueryFragment(ctx, sql, opts...)
}

func (c *Client) CreateTable(ctx context.Context, table AnyTable, opts ...ExportOptions) error {
	return c.api().CreateTable(ctx, table, opts...)
}

func (c *Client) CreateMaterializedView(ctx context.Context, mv MaterializedView, opts ...ExportOptions) error {
	return c.api().CreateMaterializedView(ctx, mv, opts...)
}

func (c *Client) DropTable(ctx context.Context, table AnyTable, opts ...DropOptions) error {
	return c.api().DropTable(ctx, table, opts...)
}

func (c *Client) DropTableRef(ctx context.Context, ref TableRef, opts ...DropOptions) error {
	return c.api().DropTableRef(ctx, ref, opts...)
}

func (c *Client) Ping(ctx context.Context) error {
	return c.api().Ping(ctx)
}

// Deprecated: HealthCheck is an alias for Ping. Use Ping.
func (c *Client) HealthCheck(ctx context.Context) error {
	return c.api().HealthCheck(ctx)
}

func (c *Client) runtimeState() runtimeAPI {
	return c.api()
}

func (c *Client) Close() error {
	if root := c.api().root; root != nil && root.close != nil {
		return root.close()
	}
	return nil
}

func (c *Client) WithSettings(settings Settings) *Client {
	if c == nil {
		return &Client{}
	}
	child := *c
	api := c.api()
	child.settings, child.configErr = mergeDefaults(api.settings, settings, api.configErr)
	return &child
}

// Called with root.mu held. Once shutdown drains, late cleanup runs inline.
func (r *clientRoot) addWork() bool {
	if r.shutdown {
		return false
	}
	if r.work == 0 {
		r.drained = make(chan struct{})
	}
	r.work++
	return true
}

func (r *clientRoot) finishWork() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.work--
	if r.work == 0 {
		close(r.drained)
	}
}

func (r *clientRoot) waitForWork() {
	r.mu.Lock()
	for r.work != 0 {
		drained := r.drained
		r.mu.Unlock()
		<-drained
		r.mu.Lock()
	}
	r.shutdown = true
	r.mu.Unlock()
}

func mergeDefaults(prior, next Settings, priorErr error) (Settings, error) {
	if priorErr != nil {
		return nil, priorErr
	}
	out, err := mergeSettingLayers(prior, next)
	return out, err
}

func mergeRequestHeaders(layers ...http.Header) (http.Header, error) {
	headers, err := httpch.MergeRequestHeaders(layers...)
	if err != nil {
		return nil, invalidConfig("invalid HTTP header")
	}
	return headers, nil
}

func (r runtimeAPI) transport() Transport {
	if r.session != nil {
		return r.session.transport
	}
	return r.root.transport
}

func (r runtimeAPI) preflight(ctx context.Context, o execOptions, mode string) (TransportRequest, error) {
	if ctx == nil {
		return TransportRequest{}, invalidConfig("missing context")
	}
	if r.root == nil {
		return TransportRequest{}, invalidConfig("missing ClickHouse client")
	}
	c := r.root.client.cfg
	req := o.request
	if r.configErr != nil {
		return req, r.configErr
	}
	if r.session != nil && !r.session.usable(ctx) {
		return req, sessionError("session is closed", nil)
	}
	if r.root.ctx.Err() != nil {
		return req, invalidConfig("ClickHouse client is closed")
	}
	if ctx.Err() != nil {
		return req, runtimeError(ctx, req, ctx.Err(), ExecutionStateNotSent)
	}
	if req.QueryID != "" && sqllex.ValidateQueryID(req.QueryID) != nil {
		return req, invalidConfig("invalid query ID")
	}
	if req.AuthOverride != nil {
		if c.dsnAuth {
			return req, invalidConfig("auth override is incompatible with DSN credentials")
		}
		if c.Protocol == ProtocolNative && req.AuthOverride.Mode == AuthHeaders {
			return req, invalidConfig("header authentication requires HTTP")
		}
		if err := req.AuthOverride.validate(); err != nil {
			return req, err
		}
	}
	req.Auth = c.Auth
	if req.AuthOverride != nil {
		req.Auth = *req.AuthOverride
	}
	req.Database, req.QuotaKey = c.Database, c.QuotaKey
	req.Timeout = cmp.Or(req.Timeout, c.RequestTimeout)
	if req.Timeout < 0 {
		return req, invalidConfig("invalid request timeout")
	}
	if req.Compression == nil || req.RequestCompression == nil {
		compression := struct{ response, request Compression }{c.Compression, c.RequestCompression}
		req.Compression = cmp.Or(req.Compression, &compression.response)
		req.RequestCompression = cmp.Or(req.RequestCompression, &compression.request)
	}
	if err := c.validateCompression(*req.Compression, *req.RequestCompression); err != nil {
		return req, err
	}
	if req.Roles == nil && (c.Protocol != ProtocolHTTP || mode != "endpoint" || len(c.Roles) != 0) {
		req.Roles = slices.Clone(c.Roles)
	}
	if c.Protocol == ProtocolHTTP && mode != "endpoint" && req.Roles != nil && len(req.Roles) == 0 {
		return req, invalidConfig(httpch.EmptyRoleSetMessage)
	}
	if !validRoles(req.Roles) {
		return req, invalidConfig("invalid role name")
	}
	if !sqllex.ValidPlainText(req.ReplicaTag) {
		return req, invalidConfig("invalid replica tag")
	}
	var headers http.Header
	if r.session != nil {
		s := r.session
		headers = s.headers
		if !o.sessionSet {
			req.SessionID = s.id
		}
		if !o.checkSet {
			req.SessionCheck = s.check
		}
		if !o.sessionTimeoutSet {
			req.SessionTimeout = s.timeout
		}
		req.ReplicaTag = s.id
	} else if !o.sessionSet {
		req.SessionID = c.SessionID
	}
	if o.sessionSet && req.SessionID == "" {
		req.DisableSession = true
	}
	if req.DisableSession || mode == "endpoint" {
		req.SessionID, req.SessionCheck, req.SessionTimeout = "", false, 0
	}
	if req.SessionID != "" && sqllex.ValidateSessionID(req.SessionID) != nil ||
		req.SessionID == "" && req.SessionCheck || req.SessionTimeout < 0 {
		return req, invalidConfig("invalid session options")
	}
	var err error
	req.Headers, err = mergeRequestHeaders(c.Headers, headers, req.Headers)
	if err != nil {
		return req, err
	}
	if req.ReplicaTag != "" {
		req.Headers, err = mergeRequestHeaders(req.Headers, http.Header{"X-Clickhouse-Replica-Tag": {req.ReplicaTag}})
		if err != nil {
			return req, err
		}
	}
	if !o.traceSet {
		req.Trace, _ = TraceContextFromContext(ctx)
	}
	if req.Trace != (TraceContext{}) && !req.Trace.Valid() {
		return req, invalidConfig("invalid request trace context")
	}
	req.Mode = mode
	query := mode == "query" || mode == "stream"
	if query {
		if c.Protocol == ProtocolNative {
			req.Format = cmp.Or(req.Format, "Native")
		} else if mode == "stream" && req.Format == "" && c.DefaultHTTPFormat == "JSON" {
			req.Format = "JSONEachRow"
		} else {
			req.Format = cmp.Or(req.Format, c.DefaultHTTPFormat)
		}
		if !validQueryFormat(req.Format) || c.Protocol == ProtocolNative && req.Format != "Native" {
			return req, invalidConfig("unsupported query format")
		}
	} else if req.Format != "" && ValidateIdentifier(req.Format) != nil {
		return req, invalidConfig("invalid request format")
	}
	if mode != "endpoint" && req.QueryID == "" {
		req.QueryID = uuid.NewV4().String()
	}
	r.destination(&req)
	return req, nil
}

func validRoles(roles []string) bool {
	return !slices.ContainsFunc(roles, func(role string) bool { return sqllex.ValidateIdentifier(role) != nil })
}

func (r runtimeAPI) destination(req *TransportRequest) {
	c := r.root.client.cfg
	if r.session != nil && r.session.address != "" {
		req.ServerAddress, req.ServerPort = destination(r.session.address)
		return
	}
	if t, ok := baseTransport(r.transport()).(*httpTransport); ok {
		if len(t.cfg.Endpoints) == 1 {
			req.ServerAddress, req.ServerPort = destination(t.cfg.Endpoints[0])
		} else if req.SessionID != "" {
			hash := fnv.New64a()
			_, _ = io.WriteString(hash, req.SessionID)
			req.endpoint, req.endpointSet = int(hash.Sum64()%uint64(len(t.cfg.Endpoints))), true
			req.ServerAddress, req.ServerPort = destination(t.cfg.Endpoints[req.endpoint])
		}
		return
	}
	if len(c.Endpoints) == 1 {
		req.ServerAddress, req.ServerPort = destination(c.Endpoints[0])
	} else if len(c.Addrs) == 1 {
		req.ServerAddress, req.ServerPort = destination(c.Addrs[0])
	}
}

func baseTransport(tr Transport) Transport {
	for {
		switch t := tr.(type) {
		case *RecordingTransport:
			if t.inner == nil {
				return tr
			}
			tr = t.inner
		case *recordingPin:
			tr = t.inner
		default:
			return tr
		}
	}
}

func destination(address string) (string, int) {
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		port := u.Port()
		if port == "" {
			port = "80"
			if u.Scheme == "https" {
				port = "443"
			}
		}
		number, _ := strconv.Atoi(port)
		return u.Hostname(), number
	}
	host, port, _ := net.SplitHostPort(address)
	number, _ := strconv.Atoi(port)
	return host, number
}

func (r runtimeAPI) request(ctx context.Context, o execOptions, q CompiledQuery, mode string) (TransportRequest, error) {
	req, err := r.preflight(ctx, o, mode)
	if err != nil {
		return req, err
	}
	var defaults Settings
	if r.session != nil {
		defaults = r.session.settings
	}
	req.Settings, err = MergeSettings(q.DefaultSettings, r.root.client.cfg.Settings, defaults, r.settings, req.Settings, q.ForcedSettings)
	if err != nil {
		return req, err
	}
	if r.root.client.cfg.Protocol == ProtocolHTTP && mode != "endpoint" {
		if err := enforceHTTPSettings(&req, mode); err != nil {
			return req, err
		}
	}
	req.SQL, req.Body, req.Table = q.Statement, q.Body, q.Metadata.TableName
	req.Params, req.ParamTypes, req.HTTPParams = q.Params, q.ParamTypes, q.HTTPParams
	req.Operation = sqllex.ClassifyOperation(req.SQL)
	if mode == "endpoint" {
		req.Operation = "PING"
	}
	return req, nil
}

func enforceHTTPSettings(req *TransportRequest, mode string) error {
	settings := req.Settings
	settings["http_write_exception_in_output_format"] = "0"
	settings["output_format_json_quote_64bit_integers"] = "1"
	settings["output_format_json_quote_decimals"] = "1"
	settings["date_time_output_format"] = "iso"
	stream := mode == "stream" || mode == "query" && (req.Format == "Native" || req.Format == "JSONEachRow")
	if !stream && settings["wait_end_of_query"] == nil && settings["http_wait_end_of_query"] == nil {
		settings["wait_end_of_query"] = "1"
	}
	enabled, set := settingFlag(settings["enable_http_compression"])
	switch *req.Compression {
	case CompressionGzip, CompressionDeflate:
		if set && !enabled {
			return invalidConfig("HTTP response compression is disabled by a setting")
		}
		settings["enable_http_compression"] = "1"
	case CompressionNone:
		if enabled {
			return invalidConfig("HTTP response compression requires gzip or deflate")
		}
		if stream && !set {
			settings["enable_http_compression"] = "0"
		}
	case CompressionLZ4:
		settings["network_compression_method"] = "LZ4"
	case CompressionZSTD:
		settings["network_compression_method"] = "ZSTD"
	}
	return nil
}

func (r runtimeAPI) begin(ctx context.Context, req *TransportRequest) (context.Context, func(), *observation, error) {
	release := func() {}
	if req.SessionID == "" {
		if err := ctx.Err(); err != nil {
			return ctx, nil, nil, runtimeError(ctx, *req, err, ExecutionStateNotSent)
		}
	} else {
		queueCtx, cancelQueue := context.WithCancel(ctx)
		stopQueue := context.AfterFunc(r.root.ctx, cancelQueue)
		var err error
		release, err = r.root.slots.acquire(queueCtx, req.SessionID, r.root.client.cfg.SessionMaxConcurrentRequests)
		stopQueue()
		cancelQueue()
		if err != nil {
			return ctx, nil, nil, runtimeError(ctx, *req, err, ExecutionStateNotSent)
		}
	}
	if r.root.ctx.Err() != nil {
		release()
		return ctx, nil, nil, runtimeError(r.root.ctx, *req, r.root.ctx.Err(), ExecutionStateNotSent)
	}
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	stop := context.AfterFunc(r.root.ctx, cancel)
	ctx, obs := r.root.client.observe(ctx, req)
	return ctx, func() { stop(); cancel(); release() }, obs, nil
}

func runtimeError(ctx context.Context, req TransportRequest, err error, state ExecutionState) error {
	if err == nil || err == ErrNoRows || err == ErrMultipleRows {
		return err
	}
	switch e := err.(type) {
	case *DecodeError:
		if e == nil {
			return nil
		}
		copy := *e
		fillRequestError(&copy.decodeBase, req)
		return &copy
	case *Error:
		if e == nil {
			return nil
		}
		copy := *e
		fillRequestError(&copy, req)
		return &copy
	}
	if _, ok := AsClickHouseError(err); ok {
		return err
	}
	var out *Error
	if h, ok := errors.AsType[*httpch.Error](err); ok {
		out = &Error{Kind: ErrorKind(h.Kind), ExecutionState: ExecutionState(h.ExecutionState), Message: h.Message,
			HTTPStatus: h.HTTPStatus, ClickHouseCode: h.ClickHouseCode, ClickHouseName: h.ClickHouseName, ResponseText: h.ResponseText, Cause: h.Cause}
	} else if e, ok := errors.AsType[*tcp.Exception](err); ok {
		exception := serverException(e)
		out = &Error{Kind: ErrorKindRequestFailed, ExecutionState: ExecutionStateRejected, ClickHouseCode: exception.Code,
			ClickHouseName: exception.Name, Exception: exception, Cause: err}
	} else {
		kind, message := ErrorKindRequestFailed, "ClickHouse request failed"
		var canceled, cause error
		if ctx != nil {
			canceled, cause = ctx.Err(), context.Cause(ctx)
			if canceled == nil && errors.Is(err, os.ErrDeadlineExceeded) {
				if at, ok := ctx.Deadline(); ok && !time.Now().Before(at) {
					canceled = context.DeadlineExceeded
					if cause == nil && !errors.Is(err, context.DeadlineExceeded) {
						cause = context.DeadlineExceeded
					}
				}
			}
		}
		switch {
		case errors.Is(canceled, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
			kind, message = ErrorKindTimeout, "request timed out"
		case errors.Is(canceled, context.Canceled) || errors.Is(err, context.Canceled):
			kind, message = ErrorKindAborted, "request canceled"
		}
		if _, unsafe := errors.AsType[*url.Error](err); unsafe {
			err = nil
		}
		out = newError(kind, state, message, cmp.Or(cause, err))
	}
	fillRequestError(out, req)
	if out.Kind == ErrorKindDecode {
		return &DecodeError{decodeBase: *out, RowIndex: -1}
	}
	return out
}

func fillRequestError(e *Error, req TransportRequest) {
	e.QueryID, e.SessionID = cmp.Or(e.QueryID, req.QueryID), cmp.Or(e.SessionID, req.SessionID)
	e.Operation, e.RequestTimeout = cmp.Or(e.Operation, req.Operation), cmp.Or(e.RequestTimeout, req.Timeout)
}

var trailingExceptionName = regexp.MustCompile(`\(([A-Z][A-Z0-9_]+)\)\.?\s*$`)

func serverException(e *tcp.Exception) *ServerException {
	if e == nil {
		return nil
	}
	name := e.Name
	if name == "" || name == "DB::Exception" {
		if canonical, ok := errcodes.LookupClickHouseError(int(e.Code)); ok {
			name = canonical
		} else if match := trailingExceptionName.FindStringSubmatch(e.Message); match != nil {
			name = match[1]
		}
	}
	out := &ServerException{Code: int(e.Code), Name: name, Message: e.Message, Stack: e.Stack}
	for _, nested := range e.Nested {
		out.Nested = append(out.Nested, serverException(nested))
	}
	return out
}

func (r runtimeAPI) rawCompiled(raw any, o execOptions) (CompiledQuery, error) {
	if sql, ok := raw.(string); ok && (!utf8.ValidString(sql) || strings.ContainsRune(sql, 0)) {
		return CompiledQuery{}, invalidConfig("invalid SQL text")
	}
	values := make(map[string]any)
	if r.session != nil {
		maps.Copy(values, r.session.params)
	}
	maps.Copy(values, o.request.Params)
	for key, typ := range o.typed {
		if !typ.Valid() {
			return CompiledQuery{}, invalidConfig("invalid typed parameter")
		}
		values[key] = ir.RawParam{Type: typ.desc, Value: normalizeIRValue(typ.desc, values[key])}
	}
	if f, ok := raw.(Fragment); ok {
		if f.err != nil {
			return CompiledQuery{}, validationError("fragment", f.err)
		}
		raw = f.node
	}
	q, err := ir.NewCompiler(ir.CompilerConfig{}).CompileRaw(raw, values)
	if err != nil {
		return CompiledQuery{}, validationError("SQL", err)
	}
	if !utf8.ValidString(q.Statement) || strings.ContainsRune(q.Statement, 0) {
		return CompiledQuery{}, invalidConfig("invalid SQL text")
	}
	return wrapCompiledQuery(q), nil
}

type ExecResult struct {
	QueryID    string
	Body       []byte
	HTTPStatus int
	Headers    http.Header
	Statistics QueryStatistics
}

func (r runtimeAPI) executeCommand(ctx context.Context, req TransportRequest) (ExecResult, error) {
	ctx, done, obs, err := r.begin(ctx, &req)
	if err != nil {
		return ExecResult{}, err
	}
	defer done()
	res, err := r.transport().Execute(ctx, req)
	if res.Stream != nil {
		for err == nil && res.Stream.Next() {
		}
		err = cmp.Or(err, res.Stream.Err(), res.Stream.Close())
	}
	err = runtimeError(ctx, req, err, ExecutionStateUnknown)
	obs.end(0, false, res.Statistics, err)
	return ExecResult{req.QueryID, res.Body, res.HTTPStatus, res.Headers, res.Statistics}, err
}

func (r runtimeAPI) ExecRaw(ctx context.Context, sql string, opts ...ExecOption) (ExecResult, error) {
	return r.execStatement(ctx, sql, opts)
}

func (r runtimeAPI) execStatement(ctx context.Context, raw any, opts []ExecOption) (ExecResult, error) {
	o := executionOptions(opts)
	q, err := r.rawCompiled(raw, o)
	if err != nil {
		return ExecResult{}, err
	}
	req, err := r.request(ctx, o, q, "command")
	if err != nil {
		return ExecResult{}, err
	}
	return r.executeCommand(ctx, req)
}

func (r runtimeAPI) Exec(ctx context.Context, sql string, opts ...ExecOption) error {
	_, err := r.ExecRaw(ctx, sql, opts...)
	return err
}
func (r runtimeAPI) Command(ctx context.Context, sql string, opts ...ExecOption) error {
	return r.Exec(ctx, sql, opts...)
}
func (r runtimeAPI) ExecFragment(ctx context.Context, sql Fragment, opts ...ExecOption) error {
	_, err := r.execStatement(ctx, sql, opts)
	return err
}
func (r runtimeAPI) CommandFragment(ctx context.Context, sql Fragment, opts ...ExecOption) error {
	return r.ExecFragment(ctx, sql, opts...)
}
func (r runtimeAPI) QueryRaw(ctx context.Context, sql string, opts ...ExecOption) (*RawRows, error) {
	return r.queryStatement(ctx, sql, opts)
}
func (r runtimeAPI) RawQuery(ctx context.Context, sql string, opts ...ExecOption) (*RawRows, error) {
	return r.QueryRaw(ctx, sql, opts...)
}
func (r runtimeAPI) RawQueryFragment(ctx context.Context, sql Fragment, opts ...ExecOption) (*RawRows, error) {
	return r.queryStatement(ctx, sql, opts)
}

func (r runtimeAPI) queryStatement(ctx context.Context, raw any, opts []ExecOption) (*RawRows, error) {
	o := executionOptions(opts)
	q, err := r.rawCompiled(raw, o)
	if err != nil {
		return nil, err
	}
	return r.openRows(ctx, o, q, "query", false)
}

func (r runtimeAPI) QueryColumnMetadata(ctx context.Context, sql string, opts ...ExecOption) ([]ColumnMeta, error) {
	rows, err := r.QueryRaw(ctx, sql, opts...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Columns(), rows.Err()
}

func (r runtimeAPI) Ping(ctx context.Context) error {
	req, err := r.request(ctx, execOptions{}, CompiledQuery{}, "endpoint")
	if err != nil {
		return err
	}
	_, err = r.executeCommand(ctx, req)
	return err
}
func (r runtimeAPI) HealthCheck(ctx context.Context) error { return r.Ping(ctx) }

func (r runtimeAPI) runDDL(ctx context.Context, q CompiledDDL, err error) error {
	if err != nil {
		return err
	}
	req, err := r.request(ctx, execOptions{}, CompiledQuery{Statement: q.Statement, Metadata: QueryMetadata{TableName: q.TableName}}, "command")
	if err != nil {
		return err
	}
	return r.commandRequest(ctx, req)
}

func (r runtimeAPI) commandRequest(ctx context.Context, req TransportRequest) error {
	_, err := r.executeCommand(ctx, req)
	return err
}

func (r runtimeAPI) CreateTable(ctx context.Context, table AnyTable, opts ...ExportOptions) error {
	d, err := tableDefinition(table)
	if err != nil {
		return validationError("create table", err)
	}
	q, err := ddlCompiler.CompileCreateTable(d, exportOptions(opts)...)
	ddl, err := createDDL(q, err, "create table")
	return r.runDDL(ctx, ddl, err)
}

func tableDefinition(table AnyTable) (ir.TableDef, error) {
	if isNil(table) {
		return ir.TableDef{}, errors.New("missing table definition")
	}
	return table.irTable()
}

func (r runtimeAPI) CreateMaterializedView(ctx context.Context, mv MaterializedView, opts ...ExportOptions) error {
	q, err := CompileCreateMaterializedView(mv, opts...)
	return r.runDDL(ctx, q, err)
}
func (r runtimeAPI) DropTable(ctx context.Context, table AnyTable, opts ...DropOptions) error {
	d, err := tableDefinition(table)
	if err != nil {
		return validationError("drop table", err)
	}
	if len(opts) == 0 && d.Temporary {
		opts = []DropOptions{{Temporary: true}}
	}
	return r.DropTableRef(ctx, TableRef{Database: d.Database, Name: d.Name}, opts...)
}
func (r runtimeAPI) DropTableRef(ctx context.Context, ref TableRef, opts ...DropOptions) error {
	q, err := CompileDropTableName(ref.Database, ref.Name, opts...)
	return r.runDDL(ctx, q, err)
}

// NewHTTPTransport creates a standalone HTTP transport.
func NewHTTPTransport(cfg Config) (Transport, error) {
	cfg.Protocol = ProtocolHTTP
	c, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newHTTPTransport(c)
}

// NewNativeTransport creates a standalone Native TCP transport.
func NewNativeTransport(cfg Config) (Transport, error) {
	cfg.Protocol = ProtocolNative
	c, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newNativeTransport(c)
}

type httpTransport struct {
	tr                                      *httpch.Transport
	cfg                                     httpch.Config
	rt                                      http.RoundTripper
	dsnAuth                                 bool
	encodeZSTD                              func([]byte, []byte) ([]byte, error)
	defaultZSTDRequest, defaultZSTDResponse bool
	sawLiveServer                           *atomic.Bool
	rawDateTimeState                        *atomic.Int32
}

func httpCompression(c Compression) httpch.Compression {
	switch c {
	case CompressionGzip:
		return httpch.CompressionGzip
	case CompressionDeflate:
		return httpch.CompressionDeflate
	case CompressionLZ4, CompressionZSTD:
		return httpch.CompressionLZ4
	default:
		return httpch.CompressionNone
	}
}

func newHTTPTransport(c Config) (*httpTransport, error) {
	tlsConfig, err := c.TLS.build()
	if err != nil {
		return nil, err
	}
	t := &httpTransport{
		dsnAuth:             c.dsnAuth,
		encodeZSTD:          c.ZSTDCompress,
		defaultZSTDRequest:  c.RequestCompression == CompressionZSTD,
		defaultZSTDResponse: c.Compression == CompressionZSTD,
		sawLiveServer:       new(atomic.Bool),
		rawDateTimeState:    new(atomic.Int32),
	}
	wrap := func(rt http.RoundTripper) http.RoundTripper {
		if t.encodeZSTD == nil {
			return rt
		}
		return &zstdHTTP{RoundTripper: rt, encode: t.encodeZSTD}
	}
	if c.RoundTripper != nil {
		t.rt = wrap(c.RoundTripper)
	}
	p := c.Pool
	t.cfg = httpch.Config{
		Endpoints: c.Endpoints, Database: c.Database, AuthMode: httpch.AuthMode(c.Auth.Mode),
		Username: c.Auth.Username, Password: c.Auth.Password, BearerToken: c.Auth.BearerToken, JWTProvider: c.Auth.GetJWT,
		Failover: httpch.Failover(c.Failover), TLSConfig: tlsConfig, Application: c.Application, Headers: c.Headers,
		ProxyURL: c.ProxyURL, DisableProxy: c.DisableProxy, RoundTripper: t.rt,
		DialContext: c.DialContext, DialTimeout: p.DialTimeout, TLSHandshakeTimeout: p.TLSHandshakeTimeout,
		MaxIdleConns: p.MaxIdleConns, MaxIdleConnsPerHost: p.MaxIdleConnsPerHost, MaxConnsPerHost: p.MaxConnsPerHost,
		IdleConnTimeout: p.ConnMaxIdleTime, ResponseHeaderTimeout: p.ResponseHeaderTimeout, ZSTDDecoder: c.ZSTDDecompress,
		Compression: httpCompression(c.Compression), RequestCompression: httpCompression(c.RequestCompression),
		RequestTimeout: c.RequestTimeout, Roles: c.Roles, QuotaKey: c.QuotaKey, Settings: httpch.Settings(c.Settings),
		Session: httpch.SessionOptions{ID: c.SessionID},
	}
	if t.rt == nil {
		t.cfg.TransportFunc = func(rt *http.Transport) http.RoundTripper { t.rt = wrap(rt); return t.rt }
	}
	t.tr, err = httpch.New(t.cfg)
	t.cfg.TransportFunc = nil
	if err != nil {
		return nil, runtimeError(context.Background(), TransportRequest{}, err, ExecutionStateNotSent)
	}
	return t, nil
}

func (t *httpTransport) Close() error { return t.tr.Close() }

func (t *httpTransport) pin(index int) (*httpTransport, string, error) {
	cfg := t.cfg
	address := cfg.Endpoints[index]
	cfg.Endpoints, cfg.RoundTripper = []string{address}, t.rt
	tr, err := httpch.New(cfg)
	return &httpTransport{
		tr:                  tr,
		cfg:                 cfg,
		rt:                  t.rt,
		dsnAuth:             t.dsnAuth,
		encodeZSTD:          t.encodeZSTD,
		defaultZSTDRequest:  t.defaultZSTDRequest,
		defaultZSTDResponse: t.defaultZSTDResponse,
		sawLiveServer:       t.sawLiveServer,
		rawDateTimeState:    t.rawDateTimeState,
	}, address, err
}

func (t *httpTransport) request(r TransportRequest) httpch.QueryRequest {
	if r.Compression == nil && t.defaultZSTDResponse || r.Compression != nil && *r.Compression == CompressionZSTD {
		r.Settings = r.Settings.Clone()
		if r.Settings == nil {
			r.Settings = make(Settings)
		}
		r.Settings["network_compression_method"] = "ZSTD"
	}
	opts := httpch.RequestOptions{
		Headers: r.Headers, ForcedSettings: httpch.Settings(r.Settings),
		SessionID: r.SessionID, DisableSession: r.DisableSession, SessionCheck: r.SessionCheck, SessionTimeout: r.SessionTimeout,
		ReplicaTag: r.ReplicaTag, QueryID: r.QueryID, Database: r.Database, Roles: r.Roles, QuotaKey: r.QuotaKey,
		TraceContext:   httpch.TraceContext{TraceParent: r.Trace.Traceparent(), TraceState: r.Trace.Tracestate()},
		RequestTimeout: r.Timeout,
	}
	if r.Compression != nil {
		opts.Compression = new(httpCompression(*r.Compression))
	}
	if r.RequestCompression != nil {
		opts.RequestCompression = new(httpCompression(*r.RequestCompression))
	}
	if a := r.AuthOverride; a != nil {
		opts.AuthOverride = &httpch.Auth{Mode: httpch.AuthMode(a.Mode), Username: a.Username, Password: a.Password, BearerToken: a.BearerToken, JWTProvider: a.GetJWT}
	}
	internalParams := make(map[string]httpch.Param)
	raw := maps.Clone(r.HTTPParams)
	for key := range raw {
		if strings.HasPrefix(strings.ToLower(key), "orm_param") {
			internalParams[key] = httpch.Param{Type: r.ParamTypes[key].desc, Value: r.Params[key]}
			delete(raw, key)
		}
	}
	return httpch.QueryRequest{RequestOptions: opts, SQL: r.SQL, RawParams: raw, InternalParams: internalParams}
}

func (t *httpTransport) Execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	if r.AuthOverride != nil && t.dsnAuth {
		return TransportResponse{}, invalidConfig("auth override is incompatible with DSN credentials")
	}
	if r.endpointSet && len(t.cfg.Endpoints) > 1 {
		pinned, _, err := t.pin(r.endpoint)
		if err != nil {
			return TransportResponse{}, err
		}
		t = pinned
	}
	return t.execute(t.compressionContext(ctx, r), r)
}

type zstdContextKey struct{}

func (t *httpTransport) compressionContext(ctx context.Context, r TransportRequest) context.Context {
	if r.RequestCompression != nil && *r.RequestCompression == CompressionZSTD ||
		r.RequestCompression == nil && t.defaultZSTDRequest {
		return context.WithValue(ctx, zstdContextKey{}, true)
	}
	return ctx
}

type zstdHTTP struct {
	http.RoundTripper
	encode func([]byte, []byte) ([]byte, error)
}

func (t *zstdHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	enabled, _ := r.Context().Value(zstdContextKey{}).(bool)
	if !enabled || r.Body == nil || r.URL.Query().Get("decompress") != "1" {
		return t.RoundTripper.RoundTrip(r)
	}
	// The HTTP transport owns the body and failover. Reframe its input as it
	// is read so retries still observe when the first request byte is consumed.
	r = r.Clone(r.Context())
	r.Body = &zstdRequestBody{Closer: r.Body, frames: chframe.NewFrameReader(r.Body),
		writer: chframe.NewFrameWriter(chframe.MethodZSTD, chframe.WithZSTD(t.encode, nil))}
	r.ContentLength, r.GetBody = -1, nil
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
		b.encoded, err = b.writer.Compress(frame)
		if err != nil {
			return 0, err
		}
	}
	n := copy(dst, b.encoded)
	b.encoded = b.encoded[n:]
	return n, nil
}

type nativeTransport struct {
	tr           *tcp.Client
	cfg          tcp.Config
	lost         *atomic.Bool
	recoveryDial func(context.Context, string, string) (net.Conn, error)
}

func newNativeTransport(c Config) (*nativeTransport, error) {
	tlsConfig, err := c.TLS.build()
	if err != nil {
		return nil, err
	}
	if c.Auth.Mode == AuthMTLS && tlsConfig == nil {
		return nil, invalidConfig("certificate authentication requires TLS")
	}
	p := c.Pool
	cfg := tcp.Config{
		Addrs: c.Addrs, DialStrategy: pool.DialStrategy(c.Failover), DialContext: c.DialContext, TLSConfig: tlsConfig,
		MaxOpenConns: p.MaxOpenConns, MaxIdleConns: p.MaxIdleConns, ConnMaxIdleTime: p.ConnMaxIdleTime, ConnMaxLifetime: p.ConnMaxLifetime,
		DialTimeout: p.DialTimeout, ReadTimeout: p.ReadTimeout, Database: c.Database, Username: c.Auth.Username, Password: c.Auth.Password,
		JWT: c.Auth.BearerToken, GetJWT: c.Auth.GetJWT, QuotaKey: c.QuotaKey, ClientName: c.Application,
	}
	cfg.Compression = nativeCompression(cmp.Or(c.Compression, c.RequestCompression))
	if c.ZSTDCompress != nil && c.ZSTDDecompress != nil {
		codec := chframe.WithZSTD(c.ZSTDCompress, c.ZSTDDecompress)
		cfg.ReaderOptions, cfg.WriterOptions = []chframe.ReaderOption{codec}, []chframe.WriterOption{codec}
	}
	tr, err := tcp.New(cfg)
	if err != nil {
		return nil, invalidConfig("invalid native transport configuration")
	}
	return &nativeTransport{tr: tr, cfg: cfg}, nil
}

func nativeCompression(compression Compression) chframe.Method {
	switch compression {
	case CompressionLZ4:
		return chframe.MethodLZ4
	case CompressionZSTD:
		return chframe.MethodZSTD
	default:
		return chframe.MethodNone
	}
}

func (t *nativeTransport) forRequest(r TransportRequest) (*nativeTransport, error) {
	if r.Compression == nil && r.RequestCompression == nil && r.AuthOverride == nil {
		return t, nil
	}
	var method Compression
	if r.Compression != nil {
		method = *r.Compression
	}
	if method == CompressionNone && r.RequestCompression != nil {
		method = *r.RequestCompression
	}
	switch method {
	case CompressionGzip, CompressionDeflate:
		return nil, invalidConfig("unsupported Native TCP compression")
	case CompressionZSTD:
		if len(t.cfg.ReaderOptions) == 0 || len(t.cfg.WriterOptions) == 0 {
			return nil, invalidConfig("missing Native TCP ZSTD codec")
		}
	}
	config := t.cfg
	if r.Compression != nil || r.RequestCompression != nil {
		config.Compression = nativeCompression(method)
	}
	if a := r.AuthOverride; a != nil {
		if err := a.validate(); err != nil {
			return nil, err
		}
		if a.Mode == AuthHeaders || a.Mode == AuthMTLS && config.TLSConfig == nil {
			return nil, invalidConfig("unsupported Native TCP authentication")
		}
		config.Username, config.Password, config.JWT, config.GetJWT = a.Username, a.Password, a.BearerToken, a.GetJWT
	}
	if config.Compression == t.cfg.Compression && r.AuthOverride == nil {
		return t, nil
	}
	if t.lost != nil {
		return nil, sessionError("cannot change compression or authentication on a pinned native connection", nil)
	}
	tr, err := tcp.New(config)
	if err != nil {
		return nil, err
	}
	return &nativeTransport{tr: tr, cfg: config}, nil
}

func (t *nativeTransport) Close() error { return t.tr.Close() }

var errPinnedConnectionLost = errors.New("pinned native connection was lost")

type pinnedConn struct {
	net.Conn
	lost *atomic.Bool
}

func (c *pinnedConn) Close() error {
	c.lost.Store(true)
	return c.Conn.Close()
}

func (t *nativeTransport) pin(index int) (*nativeTransport, string, error) {
	cfg := t.cfg
	cfg.Pinned = true
	address := cfg.Addrs[index]
	cfg.Addrs, cfg.MaxOpenConns, cfg.MaxIdleConns = []string{address}, 1, 1
	cfg.ConnMaxLifetime, cfg.ConnMaxIdleTime = 0, 0
	dial := cfg.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	used := new(atomic.Bool)
	lost := new(atomic.Bool)
	cfg.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		if used.Load() {
			return nil, errPinnedConnectionLost
		}
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if conn == nil {
			return nil, errors.New("native dialer returned no connection")
		}
		used.Store(true)
		return &pinnedConn{Conn: conn, lost: lost}, nil
	}
	tr, err := tcp.New(cfg)
	return &nativeTransport{tr: tr, cfg: cfg, lost: lost, recoveryDial: dial}, address, err
}

func (t *nativeTransport) recoveryTransport() (*nativeTransport, error) {
	cfg := t.cfg
	cfg.Pinned = false
	cfg.DialContext = t.recoveryDial
	tr, err := tcp.New(cfg)
	return &nativeTransport{tr: tr, cfg: cfg}, err
}

func nativeRequest(r TransportRequest) tcp.QueryRequest {
	req := tcp.QueryRequest{SQL: r.SQL, Body: r.Body, QueryID: r.QueryID, Info: tcp.ClientInfo{QuotaKey: r.QuotaKey, Trace: tcp.TraceContext{
		TraceID: r.Trace.TraceID, SpanID: r.Trace.SpanID, TraceFlags: r.Trace.Flags, TraceState: r.Trace.State,
	}}}
	req.Roles, req.HasRoles = slices.Clone(r.Roles), r.Roles != nil
	for _, key := range slices.Sorted(maps.Keys(r.Settings)) {
		value, _ := settingText(r.Settings[key])
		req.Settings = append(req.Settings, tcp.Setting{Name: key, Value: value})
	}
	req.Params = make(map[string]tcp.Param, len(r.Params))
	for name, value := range r.Params {
		req.Params[name] = tcp.Param{Type: r.ParamTypes[name].desc, Value: value}
	}
	return req
}

func (t *nativeTransport) Execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	if ctx == nil {
		return TransportResponse{}, invalidConfig("missing context")
	}
	if t.lost != nil && t.lost.Load() {
		return TransportResponse{}, sessionError(errPinnedConnectionLost.Error(), errPinnedConnectionLost)
	}
	if r.Mode == "endpoint" {
		return TransportResponse{}, t.transportError(t.tr.Ping(ctx))
	}
	active, err := t.forRequest(r)
	if err != nil {
		return TransportResponse{}, err
	}
	res, err := active.execute(ctx, r)
	if active == t {
		return res, err
	}
	if stream, ok := res.Stream.(*blockRows); ok {
		closeStream := stream.close
		stream.close = sync.OnceValue(func() error { return errors.Join(closeStream(), active.Close()) })
	} else {
		err = cmp.Or(err, active.Close())
	}
	return res, err
}

func (t *nativeTransport) execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	if r.Source != nil {
		if source, ok := r.Source.(io.Closer); ok {
			stop := context.AfterFunc(ctx, func() { _ = source.Close() })
			defer stop()
		}
		body, err := io.ReadAll(r.Source)
		if err != nil {
			return TransportResponse{}, err
		}
		r.Body = string(body)
	}
	if r.Mode != "query" && r.Mode != "stream" {
		return TransportResponse{}, t.transportError(t.tr.Exec(ctx, nativeRequest(r)))
	}
	return t.query(ctx, r)
}

func (t *nativeTransport) transportError(err error) error {
	if err != nil && t.lost != nil && t.lost.Load() {
		if _, server := errors.AsType[*tcp.Exception](err); !server && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			if errors.Is(err, errPinnedConnectionLost) {
				return sessionError(errPinnedConnectionLost.Error(), err)
			}
			return newError(ErrorKindSession, ExecutionStateUnknown, errPinnedConnectionLost.Error(), err)
		}
	}
	return err
}

func (r *clientRoot) endpointIndex(strategy FailoverStrategy, count int) int {
	switch strategy {
	case FailoverRoundRobin:
		return int((r.next.Add(1) - 1) % uint64(count))
	case FailoverRandom:
		return rand.IntN(count)
	default:
		return 0
	}
}

func combinePin(root *clientRoot, tr Transport) (Transport, string, func() error, error) {
	switch t := tr.(type) {
	case *httpTransport:
		if len(t.cfg.Endpoints) == 1 {
			return t, t.cfg.Endpoints[0], nil, nil
		}
		pinned, addr, err := t.pin(root.endpointIndex(root.client.cfg.Failover, len(t.cfg.Endpoints)))
		return pinned, addr, nil, err
	case *nativeTransport:
		pinned, addr, err := t.pin(root.endpointIndex(root.client.cfg.Failover, len(t.cfg.Addrs)))
		return pinned, addr, pinned.Close, err
	case *RecordingTransport:
		if t.inner != nil {
			pinned, addr, closePin, err := combinePin(root, t.inner)
			return &recordingPin{parent: t, inner: pinned}, addr, closePin, err
		}
	}
	return tr, "", nil, nil
}

type recordingPin struct {
	parent *RecordingTransport
	inner  Transport
}

func (p *recordingPin) Execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	record := p.parent.record(r)
	if r.Source != nil {
		r.Source = &recordReader{Reader: r.Source, t: p.parent, record: record}
	}
	return p.inner.Execute(ctx, r)
}
