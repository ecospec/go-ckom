// Package native implements go-ckom's built-in zero-dependency ClickHouse Native TCP
// Layer 4 driver wrapping internal/tcp, internal/nativeblock, internal/chframe, and internal/pool.
package native

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/nbconv"
	"github.com/ecospec/go-ckom/ckexec/internal/tlsutil"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/errcodes"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/tcp"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
)

// FailoverStrategy selects how multi-endpoint dials pick an address.
type FailoverStrategy uint8

const (
	FailoverInOrder FailoverStrategy = iota
	FailoverRoundRobin
	FailoverRandom
)

// Compression selects Native TCP block compression.
type Compression uint8

const (
	CompressionNone Compression = iota
	CompressionLZ4
	CompressionZSTD
)

// TLSConfig configures TLS/mTLS for ClickHouse Native TCP connections.
type TLSConfig = tlsutil.Config

// Config configures a Native TCP Client.
type Config struct {
	Addrs           []string
	Database        string
	Username        string
	Password        string
	JWT             string
	GetJWT          func(context.Context) (string, error)
	TLS             TLSConfig
	Failover        FailoverStrategy
	Compression     Compression
	ZSTDCompress    func(dst, src []byte) ([]byte, error)
	ZSTDDecompress  func(dst, src []byte, uncompressedSize int) ([]byte, error)
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	DialTimeout     time.Duration
	ReadTimeout     time.Duration
	RequestTimeout  time.Duration
	DialContext     func(context.Context, string, string) (net.Conn, error)
	ClientName      string
	QuotaKey        string
	Roles           []string
	Settings        []query.SettingKV
	Plugins         []ckexec.QueryPlugin
	Logger          *slog.Logger
}

// Option customizes Config when using OpenDSN.
type Option func(*Config)

func WithTLS(tlsCfg TLSConfig) Option         { return func(c *Config) { c.TLS = tlsCfg } }
func WithCompression(comp Compression) Option { return func(c *Config) { c.Compression = comp } }
func WithFailover(f FailoverStrategy) Option  { return func(c *Config) { c.Failover = f } }
func WithDialContext(fn func(context.Context, string, string) (net.Conn, error)) Option {
	return func(c *Config) { c.DialContext = fn }
}
func WithPlugins(plugins ...ckexec.QueryPlugin) Option {
	cloned := slices.Clone(plugins)
	return func(c *Config) { c.Plugins = append(c.Plugins, cloned...) }
}
func WithLogger(l *slog.Logger) Option            { return func(c *Config) { c.Logger = l } }
func WithRequestTimeout(d time.Duration) Option   { return func(c *Config) { c.RequestTimeout = d } }
func WithRoles(roles ...string) Option            { return func(c *Config) { c.Roles = slices.Clone(roles) } }
func WithQuotaKey(key string) Option              { return func(c *Config) { c.QuotaKey = key } }
func WithClientName(name string) Option           { return func(c *Config) { c.ClientName = name } }
func WithSettings(kvs ...query.SettingKV) Option  { return func(c *Config) { c.Settings = append(c.Settings, kvs...) } }
func WithPoolLimits(maxOpen, maxIdle int) Option {
	return func(c *Config) { c.MaxOpenConns, c.MaxIdleConns = maxOpen, maxIdle }
}
func WithZSTDCodecs(compress func(dst, src []byte) ([]byte, error), decompress func(dst, src []byte, uncompressedSize int) ([]byte, error)) Option {
	return func(c *Config) { c.ZSTDCompress, c.ZSTDDecompress = compress, decompress }
}

const nativeCapabilities = ckexec.CapNativeParams |
	ckexec.CapTotals |
	ckexec.CapExtremes |
	ckexec.CapProgress |
	ckexec.CapExternalTables |
	ckexec.CapSessions |
	ckexec.CapTransactions |
	ckexec.CapColumnarBatch |
	ckexec.CapJSON |
	ckexec.CapVariant |
	ckexec.CapDynamic |
	ckexec.CapQBit |
	ckexec.CapStreaming

// Client is a pooled zero-dependency ClickHouse Native TCP driver implementing
// ckexec.Executor, ckexec.BatchExecutor, and ckexec.SessionExecutor.
type Client struct {
	cfg      Config
	tcpCfg   tcp.Config
	tr       *tcp.Client
	plugins  []ckexec.QueryPlugin
	ctx      context.Context
	cancel   context.CancelFunc
	closeFn  func() error
	nextAddr atomic.Uint64
}

var (
	_ ckexec.Executor           = (*Client)(nil)
	_ ckexec.BatchExecutor      = (*Client)(nil)
	_ ckexec.JSONStreamExecutor = (*Client)(nil)
	_ ckexec.SessionExecutor    = (*Client)(nil)
)

// Open validates cfg and constructs a pooled ClickHouse Native TCP Client.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, "", "", "", cfg.RequestTimeout, ckexec.ExecutionStateNotSent, err)
	}
	norm, tcpCfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	tr, err := tcp.New(tcpCfg)
	if err != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	plugins := slices.Clone(norm.Plugins)
	if norm.Logger != nil {
		plugins = slices.Insert(plugins, 0, ckexec.NewSlogPlugin(norm.Logger))
	}
	rootCtx, cancel := context.WithCancel(context.Background())
	c := &Client{
		cfg:     norm,
		tcpCfg:  tcpCfg,
		tr:      tr,
		plugins: plugins,
		ctx:     rootCtx,
		cancel:  cancel,
	}
	c.closeFn = sync.OnceValue(func() error {
		cancel()
		return tr.Close()
	})
	return c, nil
}

// OpenDSN parses a clickhouse:// or clickhouses:// DSN, applies opts, and opens a Client.
func OpenDSN(ctx context.Context, dsn string, opts ...Option) (*Client, error) {
	cfg, err := ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return Open(ctx, cfg)
}

func normalizeConfig(c Config) (Config, tcp.Config, error) {
	if c.Failover > FailoverRandom {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid failover strategy", nil)
	}
	if c.Compression > CompressionZSTD {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid compression", nil)
	}
	if c.Compression == CompressionZSTD && (c.ZSTDCompress == nil || c.ZSTDDecompress == nil) {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "ZSTD compression requires ZSTDCompress and ZSTDDecompress hooks", nil)
	}
	if c.MaxOpenConns < 0 || c.MaxIdleConns < 0 || c.ConnMaxLifetime < 0 || c.ConnMaxIdleTime < 0 ||
		c.DialTimeout < 0 || c.ReadTimeout < 0 || c.RequestTimeout < 0 {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "negative pool or timeout duration", nil)
	}
	c.Database = cmp.Or(c.Database, "default")
	if err := sqllex.ValidateIdentifier(c.Database); err != nil {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid database name", err)
	}
	if !sqllex.ValidPlainText(c.ClientName) || !sqllex.ValidPlainText(c.QuotaKey) {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid client name or quota key", nil)
	}
	for _, role := range c.Roles {
		if err := sqllex.ValidateIdentifier(role); err != nil {
			return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid role name", err)
		}
	}
	if err := query.ValidateSettings(c.Settings); err != nil {
		return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	c.Addrs = slices.Clone(c.Addrs)
	if len(c.Addrs) == 0 {
		c.Addrs = []string{"localhost:9000"}
	}
	for _, addr := range c.Addrs {
		host, port, err := net.SplitHostPort(addr)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || portErr != nil || n == 0 || host == "" {
			return c, tcp.Config{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("invalid native address %q", addr), err)
		}
	}
	var tlsCfg *tls.Config
	tlsCfg, err := tlsutil.Build(c.TLS)
	if err != nil {
		return c, tcp.Config{}, err
	}
	tcpCfg := tcp.Config{
		Addrs:           c.Addrs,
		DialStrategy:    pool.DialStrategy(c.Failover),
		MaxOpenConns:    c.MaxOpenConns,
		MaxIdleConns:    c.MaxIdleConns,
		ConnMaxLifetime: c.ConnMaxLifetime,
		ConnMaxIdleTime: c.ConnMaxIdleTime,
		DialTimeout:     c.DialTimeout,
		ReadTimeout:     c.ReadTimeout,
		DialContext:     c.DialContext,
		TLSConfig:       tlsCfg,
		Database:        c.Database,
		Username:        c.Username,
		Password:        c.Password,
		JWT:             c.JWT,
		GetJWT:          c.GetJWT,
		QuotaKey:        c.QuotaKey,
		ClientName:      c.ClientName,
		Compression:     nativeCompression(c.Compression),
	}
	if c.ZSTDCompress != nil && c.ZSTDDecompress != nil {
		codec := chframe.WithZSTD(c.ZSTDCompress, c.ZSTDDecompress)
		tcpCfg.ReaderOptions = []chframe.ReaderOption{codec}
		tcpCfg.WriterOptions = []chframe.WriterOption{codec}
	}
	c.Roles = slices.Clone(c.Roles)
	c.Settings = slices.Clone(c.Settings)
	return c, tcpCfg, nil
}

func nativeCompression(c Compression) chframe.Method {
	switch c {
	case CompressionLZ4:
		return chframe.MethodLZ4
	case CompressionZSTD:
		return chframe.MethodZSTD
	default:
		return chframe.MethodNone
	}
}

// Capabilities reports the ClickHouse features supported by this Native TCP driver.
func (c *Client) Capabilities() ckexec.DriverCap { return nativeCapabilities }

// CompileTarget returns the ClickHouse Native TCP compile target.
func (c *Client) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

// Close closes the underlying connection pool and cancels active root operations.
func (c *Client) Close() error {
	if c == nil || c.closeFn == nil {
		return nil
	}
	return c.closeFn()
}

// Ping verifies Native TCP connectivity with a ClickHouse Ping/Pong roundtrip.
func (c *Client) Ping(ctx context.Context) error {
	if ctx == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	if err := ctx.Err(); err != nil {
		return mapError(ctx, "PING", "", "", c.cfg.RequestTimeout, ckexec.ExecutionStateNotSent, err)
	}
	addr, port := singleAddress(c.cfg.Addrs)
	ctx, obs := ckexec.Observe(ctx, c.plugins, "", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:     "PING",
			Transport:     "native",
			Mode:          "ping",
			Database:      c.cfg.Database,
			ServerAddress: addr,
			ServerPort:    port,
		}
	})
	err := c.tr.Ping(ctx)
	if err != nil {
		err = mapError(ctx, "PING", "", "", c.cfg.ReadTimeout, ckexec.ExecutionStateUnknown, err)
	}
	obs.Finish(0, 0, false, ckexec.QueryStats{}, err)
	return err
}

// QueryBlocks executes plan and returns a streaming BlockStream over Native TCP.
func (c *Client) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return c.queryBlocksOn(ctx, c.tr, "", singleAddrStr(c.cfg.Addrs), nil, plan, opts...)
}

// ExecPlan executes a command, DDL, DML, or ckadmin plan over Native TCP.
func (c *Client) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return c.execPlanOn(ctx, c.tr, "", singleAddrStr(c.cfg.Addrs), nil, plan, opts...)
}

// OpenInsert opens a streaming Native TCP columnar batch insert sink.
func (c *Client) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return c.openInsertOn(ctx, c.tr, "", singleAddrStr(c.cfg.Addrs), nil, spec, opts...)
}

func (c *Client) pickEndpointIndex() int {
	n := len(c.cfg.Addrs)
	if n <= 1 {
		return 0
	}
	switch c.cfg.Failover {
	case FailoverRoundRobin:
		return int((c.nextAddr.Add(1) - 1) % uint64(n))
	case FailoverRandom:
		return rand.IntN(n)
	default:
		return 0
	}
}

func (c *Client) buildQueryRequest(
	ctx context.Context,
	plan query.CompiledPlan,
	extraSettings []query.SettingKV,
	execCfg ckexec.ExecConfig,
) (tcp.QueryRequest, string, error) {
	stmt, err := sqllex.ValidateSingleStatement(plan.Statement)
	if err != nil {
		return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	queryID := execCfg.QueryID
	if queryID == "" {
		queryID = uuid.NewV4().String()
	} else if err := sqllex.ValidateQueryID(queryID); err != nil {
		return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid query ID", err)
	}
	merged := make(map[string]any, len(c.cfg.Settings)+len(extraSettings)+len(plan.UserSettings)+len(execCfg.Settings)+len(plan.ForcedSettings))
	for _, kv := range c.cfg.Settings {
		merged[kv.Key] = kv.Value
	}
	for _, kv := range extraSettings {
		merged[kv.Key] = kv.Value
	}
	for _, kv := range plan.UserSettings {
		merged[kv.Key] = kv.Value
	}
	maps.Copy(merged, execCfg.Settings)
	maps.Copy(merged, plan.ForcedSettings)

	settings := make([]tcp.Setting, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		if err := sqllex.ValidateIdentifier(k); err != nil || sqllex.ReservedSettingKey(strings.ToLower(k)) {
			return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("invalid or reserved setting %q", k), err)
		}
		txt, ok := sqllex.SettingText(merged[k], true)
		if !ok || !sqllex.ValidPlainText(txt) {
			return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("invalid setting value for %q", k), nil)
		}
		settings = append(settings, tcp.Setting{Name: k, Value: txt})
	}

	params := make(map[string]tcp.Param, len(plan.OrderedParams))
	for _, p := range plan.OrderedParams {
		td := p.Type
		if !td.Valid() && p.TypeSQL != "" {
			var err error
			td, err = chtype.Parse(p.TypeSQL)
			if err != nil {
				return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("invalid parameter %q type", p.Name), err)
			}
		}
		params[p.Name] = tcp.Param{Type: td, Value: p.Value}
	}

	var extTables []tcp.ExternalTable
	if len(plan.ExternalTables) > 0 {
		extTables = make([]tcp.ExternalTable, len(plan.ExternalTables))
		for i, ext := range plan.ExternalTables {
			blk, err := nbconv.ExternalTableBlock(ext)
			if err != nil {
				return tcp.QueryRequest{}, "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
			}
			extTables[i] = tcp.ExternalTable{Name: ext.Name, Block: blk}
		}
	}

	roles, hasRoles := slices.Clone(c.cfg.Roles), len(c.cfg.Roles) > 0
	if execCfg.HasRoles {
		roles, hasRoles = slices.Clone(execCfg.Roles), true
	}

	var tc tcp.TraceContext
	if trace, ok := ckexec.TraceFromContext(ctx); ok {
		tc = tcp.TraceContext{
			TraceID:    trace.TraceID,
			SpanID:     trace.SpanID,
			TraceFlags: trace.TraceFlags,
			TraceState: trace.TraceState,
		}
	}

	req := tcp.QueryRequest{
		SQL:            stmt,
		QueryID:        queryID,
		Settings:       settings,
		Params:         params,
		ExternalTables: extTables,
		Roles:          roles,
		HasRoles:       hasRoles,
		Info: tcp.ClientInfo{
			QuotaKey: cmp.Or(execCfg.QuotaKey, c.cfg.QuotaKey),
			Trace:    tc,
		},
	}
	return req, queryID, nil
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

var trailingExceptionNameRe = regexp.MustCompile(`\(([A-Z][A-Z0-9_]+)\)\.?\s*$`)

func serverException(e *tcp.Exception) *ckexec.ServerException {
	if e == nil {
		return nil
	}
	name := e.Name
	if name == "" || name == "DB::Exception" {
		if canonical, ok := errcodes.LookupClickHouseError(int(e.Code)); ok {
			name = canonical
		} else if match := trailingExceptionNameRe.FindStringSubmatch(e.Message); match != nil {
			name = match[1]
		}
	}
	out := &ckexec.ServerException{Code: int(e.Code), Name: name, Message: e.Message, Stack: e.Stack}
	for _, nested := range e.Nested {
		out.Nested = append(out.Nested, serverException(nested))
	}
	return out
}

func mapError(ctx context.Context, op, queryID, sessionID string, timeout time.Duration, fallbackState ckexec.ExecutionState, err error) error {
	if err == nil {
		return nil
	}
	if existing, ok := ckexec.AsClickHouseError(err); ok {
		cp := *existing
		cp.Operation = cmp.Or(cp.Operation, op)
		cp.QueryID = cmp.Or(cp.QueryID, queryID)
		cp.SessionID = cmp.Or(cp.SessionID, sessionID)
		cp.RequestTimeout = cmp.Or(cp.RequestTimeout, timeout)
		return &cp
	}
	if exc, ok := errors.AsType[*tcp.Exception](err); ok {
		se := serverException(exc)
		kind := ckexec.ErrorKindRequestFailed
		state := ckexec.ExecutionStateRejected
		if se.Code == 159 || strings.EqualFold(se.Name, "TIMEOUT_EXCEEDED") {
			kind = ckexec.ErrorKindTimeout
			state = ckexec.ExecutionStateUnknown
		}
		return &ckexec.Error{
			Kind:           kind,
			ExecutionState: state,
			Operation:      op,
			QueryID:        queryID,
			SessionID:      sessionID,
			RequestTimeout: timeout,
			ClickHouseCode: se.Code,
			ClickHouseName: se.Name,
			Exception:      se,
			Cause:          err,
		}
	}
	if isWireDecodeError(err) {
		out := &ckexec.Error{
			Kind:           ckexec.ErrorKindDecode,
			ExecutionState: fallbackState,
			Message:        err.Error(),
			Operation:      op,
			QueryID:        queryID,
			SessionID:      sessionID,
			RequestTimeout: timeout,
			Cause:          err,
		}
		return ckexec.NewDecodeError("", "", "", -1, nil, out)
	}
	kind := ckexec.ErrorKindRequestFailed
	msg := "ClickHouse Native TCP request failed"
	var canceled, cause error
	if ctx != nil {
		canceled, cause = ctx.Err(), context.Cause(ctx)
		if canceled == nil && errors.Is(err, os.ErrDeadlineExceeded) {
			if at, ok := ctx.Deadline(); ok && !time.Now().Before(at) {
				canceled = context.DeadlineExceeded
			}
		}
	}
	switch {
	case errors.Is(canceled, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		kind, msg = ckexec.ErrorKindTimeout, "request timed out"
	case errors.Is(canceled, context.Canceled) || errors.Is(err, context.Canceled):
		kind, msg = ckexec.ErrorKindAborted, "request canceled"
	}
	return &ckexec.Error{
		Kind:           kind,
		ExecutionState: fallbackState,
		Message:        msg,
		Operation:      op,
		QueryID:        queryID,
		SessionID:      sessionID,
		RequestTimeout: timeout,
		Cause:          cmp.Or(cause, err),
	}
}

func isWireDecodeError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return false
	}
	if errors.Is(err, wire.ErrSizeLimitExceeded) {
		return true
	}
	msg := err.Error()
	if strings.Contains(msg, "tcp: decode server block") && !errors.Is(err, errors.New("EOF")) {
		// Distinguish corrupt block framing from sudden socket truncation.
		return !strings.Contains(msg, "unexpected EOF") && !strings.HasSuffix(msg, ": EOF")
	}
	return strings.Contains(msg, "nativeblock:") ||
		strings.Contains(msg, "chframe:") ||
		strings.Contains(msg, "chtype:") ||
		strings.Contains(msg, "cktype:")
}

func singleAddrStr(addrs []string) string {
	if len(addrs) == 1 {
		return addrs[0]
	}
	return ""
}

func singleAddress(addrs []string) (string, int) {
	if len(addrs) != 1 {
		return "", 0
	}
	return splitHostPortInt(addrs[0])
}

func splitHostPortInt(addr string) (string, int) {
	if addr == "" {
		return "", 0
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return addr, 0
	}
	port, _ := strconv.Atoi(portStr)
	return host, port
}
