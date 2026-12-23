// Package clickhousev2 adapts github.com/ClickHouse/clickhouse-go/v2 (driver.Conn)
// to go-ckom's Layer 4 ckexec.Executor and ckexec.BatchExecutor contracts while
// injecting pre-formatted Layer 3 CompiledPlan parameters directly via
// clickhouse.WithParameters to avoid placeholder-lexer and Named/big.Int issues.
package clickhousev2

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.opentelemetry.io/otel/trace"
)

const (
	driverCapabilities = ckexec.CapNativeParams |
		ckexec.CapTotals |
		ckexec.CapStreaming |
		ckexec.CapColumnarBatch |
		ckexec.CapJSON |
		ckexec.CapVariant |
		ckexec.CapDynamic |
		ckexec.CapQBit
	defaultBlockSize = 1024
)

// WireCall holds the driver-agnostic SQL statement paired with validated
// clickhouse-go/v2 wire parameters and settings ready for ctx binding.
type WireCall struct {
	Statement string
	Params    clickhouse.Parameters
	Settings  clickhouse.Settings
}

// Context applies WireCall's pre-formatted parameters and settings onto ctx
// using clickhouse.Context so clickhouse-go/v2 sends parameters out-of-band on the wire.
func (w WireCall) Context(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var opts []clickhouse.QueryOption
	if len(w.Params) > 0 {
		opts = append(opts, clickhouse.WithParameters(maps.Clone(w.Params)))
	}
	if len(w.Settings) > 0 {
		opts = append(opts, clickhouse.WithSettings(maps.Clone(w.Settings)))
	}
	if len(opts) == 0 {
		return ctx
	}
	return clickhouse.Context(ctx, opts...)
}

// BuildWireCall converts plan's pre-formatted BoundParams and EffectiveSettings into
// clickhouse.Parameters and clickhouse.Settings, validating parameter framing to prevent
// injection and bypassing clickhouse-go/v2 placeholder lexing / Named / big.Int conversions.
func BuildWireCall(plan query.CompiledPlan) (WireCall, error) {
	if strings.TrimSpace(plan.Statement) == "" {
		return WireCall{}, validationErr("build_wire_call", "clickhousev2.BuildWireCall: empty statement", nil)
	}
	params, err := buildParameters(plan.OrderedParams)
	if err != nil {
		return WireCall{}, err
	}
	settings, err := buildSettings(plan.EffectiveSettings())
	if err != nil {
		return WireCall{}, err
	}
	return WireCall{
		Statement: plan.Statement,
		Params:    params,
		Settings:  settings,
	}, nil
}

func buildParameters(ordered []query.BoundParam) (clickhouse.Parameters, error) {
	if len(ordered) == 0 {
		return nil, nil
	}
	params := make(clickhouse.Parameters, len(ordered))
	for _, p := range ordered {
		if !validKeyName(p.Name) {
			return nil, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: invalid parameter name %q", p.Name), nil)
		}
		val, err := encodeParamValue(p)
		if err != nil {
			return nil, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: parameter %q: %v", p.Name, err), err)
		}
		if prev, dup := params[p.Name]; dup && prev != val {
			return nil, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: conflicting duplicate parameter %q", p.Name), nil)
		}
		params[p.Name] = val
	}
	return params, nil
}

func encodeParamValue(p query.BoundParam) (string, error) {
	if strings.EqualFold(p.TypeSQL, "Identifier") {
		ident := cmp.Or(p.NativeText, p.HTTPText)
		if !validIdentifierParam(ident) {
			return "", fmt.Errorf("invalid Identifier parameter %q", ident)
		}
		return ident, nil
	}
	if p.NativeText != "" {
		return unframeFieldDump(p.NativeText)
	}
	if p.HTTPText != "" {
		if hasControlBytes(p.HTTPText) {
			return "", errors.New("raw control characters in HTTPText parameter")
		}
		return p.HTTPText, nil
	}
	if s, ok := p.Value.(string); ok && s == "" {
		return "", nil
	}
	return "", errors.New("missing encoded NativeText/HTTPText parameter text")
}

// unframeFieldDump decodes a single-quoted ClickHouse FieldDump literal produced by
// FormatNativeParam back into unquoted Escaped/HTTP parameter text. clickhouse-go/v2's
// Parameter.encode re-applies encodeFieldDump on Native TCP and forwards the string on HTTP.
func unframeFieldDump(s string) (string, error) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", fmt.Errorf("malformed native parameter framing %q", s)
	}
	inner := s[1 : len(s)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\'' {
			return "", errors.New("unescaped single quote inside native parameter")
		}
		if c == '\\' {
			if i+1 >= len(inner) {
				return "", errors.New("trailing backslash inside native parameter")
			}
			i++
			switch inner[i] {
			case '\\':
				b.WriteByte('\\')
			case '\'':
				b.WriteByte('\'')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '0':
				b.WriteByte(0)
			default:
				return "", fmt.Errorf("unsupported escape sequence \\%c in native parameter", inner[i])
			}
			continue
		}
		if hasControlByte(c) {
			return "", fmt.Errorf("unescaped control byte 0x%02x in native parameter", c)
		}
		b.WriteByte(c)
	}
	return b.String(), nil
}

func buildSettings(raw map[string]any) (clickhouse.Settings, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(clickhouse.Settings, len(raw))
	for k, v := range raw {
		if !validKeyName(k) {
			return nil, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: invalid setting key %q", k), nil)
		}
		out[k] = v
	}
	return out, nil
}

func validKeyName(k string) bool {
	if k == "" {
		return false
	}
	for i := range len(k) {
		c := k[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.'
		if !isValid {
			return false
		}
	}
	return true
}

func validIdentifierParam(s string) bool {
	if s == "" || hasControlBytes(s) {
		return false
	}
	return !strings.ContainsAny(s, "'`\";\\")
}

func hasControlBytes(s string) bool {
	for i := range len(s) {
		if hasControlByte(s[i]) {
			return true
		}
	}
	return false
}

func hasControlByte(c byte) bool {
	return c == 0 || c == '\n' || c == '\r' || c == '\t'
}

// Option configures a wrapped clickhousev2.Driver.
type Option func(*config)

type config struct {
	database         string
	serverAddr       string
	serverPort       int
	settings         map[string]any
	blockSize        int
	timeout          time.Duration
	plugins          []ckexec.QueryPlugin
	prepareBatchOpts []driver.PrepareBatchOption
}

// WithDatabase sets the default database reported in QueryPlugin telemetry.
func WithDatabase(db string) Option {
	return func(c *config) { c.database = db }
}

// WithServerAddress sets the network peer address and port reported in QueryPlugin telemetry.
func WithServerAddress(host string, port int) Option {
	return func(c *config) {
		c.serverAddr = host
		c.serverPort = port
	}
}

// WithSettings attaches default ClickHouse settings merged onto every query, command, and insert.
func WithSettings(kvs ...query.SettingKV) Option {
	cloned := slices.Clone(kvs)
	return func(c *config) {
		if len(cloned) == 0 {
			return
		}
		if c.settings == nil {
			c.settings = make(map[string]any, len(cloned))
		}
		for _, kv := range cloned {
			c.settings[kv.Key] = kv.Value
		}
	}
}

// WithBlockSize configures the maximum number of rows grouped into each MemBlock emitted by QueryBlocks.
func WithBlockSize(rows int) Option {
	return func(c *config) {
		if rows > 0 {
			c.blockSize = rows
		}
	}
}

// WithTimeout sets the default per-operation timeout unless overridden by ckexec.WithTimeout.
func WithTimeout(d time.Duration) Option {
	return func(c *config) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithPlugins registers Layer 4 QueryPlugins (e.g., contrib/otel or ckexec.NewSlogPlugin).
func WithPlugins(plugins ...ckexec.QueryPlugin) Option {
	cloned := slices.Clone(plugins)
	return func(c *config) {
		for _, p := range cloned {
			if p != nil {
				c.plugins = append(c.plugins, p)
			}
		}
	}
}

// WithLogger enables safe structured slog telemetry as the first registered plugin.
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) {
		if logger != nil {
			c.plugins = append(c.plugins, ckexec.NewSlogPlugin(logger))
		}
	}
}

// WithPrepareBatchOptions configures driver.PrepareBatchOption flags passed to conn.PrepareBatch.
func WithPrepareBatchOptions(opts ...driver.PrepareBatchOption) Option {
	cloned := slices.Clone(opts)
	return func(c *config) {
		c.prepareBatchOpts = append(c.prepareBatchOpts, cloned...)
	}
}

// Driver wraps a clickhouse-go/v2 driver.Conn and implements ckexec.Executor and ckexec.BatchExecutor.
type Driver struct {
	conn driver.Conn
	cfg  config
}

var (
	_ ckexec.Executor      = (*Driver)(nil)
	_ ckexec.BatchExecutor = (*Driver)(nil)
)

// Wrap adapts conn into a Layer 4 ckexec.Executor and ckexec.BatchExecutor.
func Wrap(conn driver.Conn, opts ...Option) *Driver {
	cfg := config{blockSize: defaultBlockSize}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Driver{conn: conn, cfg: cfg}
}

// Conn returns the underlying clickhouse-go/v2 driver.Conn.
func (d *Driver) Conn() driver.Conn {
	if d == nil {
		return nil
	}
	return d.conn
}

// Capabilities reports the ClickHouse capabilities exposed by the wrapped driver.Conn.
func (*Driver) Capabilities() ckexec.DriverCap { return driverCapabilities }

// CompileTarget returns the ClickHouse Native TCP compile target with out-of-band settings.
func (*Driver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

// QueryBlocks executes plan via conn.Query and streams columnar MemBlocks.
func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if err := d.ready(ctx, "query"); err != nil {
		return nil, err
	}
	if err := ckexec.CheckCapabilities(plan.RequiredCaps, d.Capabilities()); err != nil {
		return nil, err
	}
	wc, err := BuildWireCall(plan)
	if err != nil {
		return nil, err
	}

	execCfg := ckexec.ResolveExecOptions(opts...)
	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)

	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, wc.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      statementOp(wc.Statement, "SELECT"),
			Transport:      "clickhousev2",
			Mode:           "query",
			QueryID:        execCfg.QueryID,
			Database:       d.cfg.database,
			ServerAddress:  d.cfg.serverAddr,
			ServerPort:     d.cfg.serverPort,
			Format:         "Native",
			RequestTimeout: cmp.Or(execCfg.Timeout, d.cfg.timeout),
		}
	})

	wireCtx, err := d.applyWireOptions(obsCtx, wc.Params, wc.Settings, execCfg, tracker)
	if err != nil {
		obs.Finish(0, 0, false, ckexec.QueryStats{}, err)
		cancel()
		return nil, err
	}

	rows, err := d.conn.Query(wireCtx, wc.Statement)
	if err != nil {
		mapped := mapDriverError("query", execCfg.QueryID, ckexec.ExecutionStateUnknown, err)
		obs.Finish(0, 0, false, tracker.snapshot(), mapped)
		cancel()
		return nil, mapped
	}

	return &rowsBlockStream{
		rows:        rows,
		projections: plan.Projections,
		withTotals:  plan.WithTotals,
		blockSize:   d.cfg.blockSize,
		queryID:     execCfg.QueryID,
		obs:         obs,
		tracker:     tracker,
		cancel:      cancel,
	}, nil
}

// ExecPlan executes a non-row-returning plan via conn.Exec.
func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	if err := d.ready(ctx, "exec"); err != nil {
		return ckexec.ExecSummary{}, err
	}
	if err := ckexec.CheckCapabilities(plan.RequiredCaps, d.Capabilities()); err != nil {
		return ckexec.ExecSummary{}, err
	}
	wc, err := BuildWireCall(plan)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}

	execCfg := ckexec.ResolveExecOptions(opts...)
	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	defer cancel()
	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)

	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, wc.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      statementOp(wc.Statement, "EXEC"),
			Transport:      "clickhousev2",
			Mode:           "exec",
			QueryID:        execCfg.QueryID,
			Database:       d.cfg.database,
			ServerAddress:  d.cfg.serverAddr,
			ServerPort:     d.cfg.serverPort,
			RequestTimeout: cmp.Or(execCfg.Timeout, d.cfg.timeout),
		}
	})

	wireCtx, err := d.applyWireOptions(obsCtx, wc.Params, wc.Settings, execCfg, tracker)
	if err != nil {
		obs.Finish(0, 0, false, ckexec.QueryStats{}, err)
		return ckexec.ExecSummary{}, err
	}

	if err := d.conn.Exec(wireCtx, wc.Statement); err != nil {
		mapped := mapDriverError("exec", execCfg.QueryID, ckexec.ExecutionStateUnknown, err)
		obs.Finish(0, 0, false, tracker.snapshot(), mapped)
		return ckexec.ExecSummary{}, mapped
	}
	stats := tracker.snapshot()
	obs.Finish(0, 0, false, stats, nil)
	return ckexec.ExecSummary{
		QueryID: execCfg.QueryID,
		Stats:   stats,
	}, nil
}

// OpenInsert prepares a streaming columnar batch insert via conn.PrepareBatch.
func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if err := d.ready(ctx, "insert"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, validationErr("insert", "clickhousev2.OpenInsert: empty InsertSpec statement", nil)
	}
	if err := ckexec.CheckCapabilities(spec.RequiredCaps, d.Capabilities()); err != nil {
		return nil, err
	}

	specSettings := make(map[string]any, len(spec.Settings))
	for _, kv := range spec.Settings {
		specSettings[kv.Key] = kv.Value
	}
	baseSettings, err := buildSettings(specSettings)
	if err != nil {
		return nil, err
	}

	execCfg := ckexec.ResolveExecOptions(opts...)
	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)
	db := cmp.Or(spec.Database, d.cfg.database)

	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, spec.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      "INSERT",
			Transport:      "clickhousev2",
			Mode:           "insert",
			QueryID:        execCfg.QueryID,
			Database:       db,
			Table:          spec.Table,
			ServerAddress:  d.cfg.serverAddr,
			ServerPort:     d.cfg.serverPort,
			Format:         "Native",
			RequestTimeout: cmp.Or(execCfg.Timeout, d.cfg.timeout),
		}
	})

	wireCtx, err := d.applyWireOptions(obsCtx, nil, baseSettings, execCfg, tracker)
	if err != nil {
		obs.Finish(0, 0, false, ckexec.QueryStats{}, err)
		cancel()
		return nil, err
	}

	batch, err := d.conn.PrepareBatch(wireCtx, spec.Statement, d.cfg.prepareBatchOpts...)
	if err != nil {
		mapped := mapDriverError("insert", execCfg.QueryID, ckexec.ExecutionStateUnknown, err)
		obs.Finish(0, 0, false, tracker.snapshot(), mapped)
		cancel()
		return nil, mapped
	}

	parsers := make([]tickParser, len(spec.Columns))
	for i, c := range spec.Columns {
		parsers[i] = parseTickMeta(c.TypeSQL)
	}

	return &batchSink{
		batch:       batch,
		cols:        slices.Clone(spec.Columns),
		tickParsers: parsers,
		queryID:     execCfg.QueryID,
		obs:         obs,
		tracker:     tracker,
		cancel:      cancel,
		staged:      make([]stagedCol, len(spec.Columns)),
	}, nil
}

func (d *Driver) ready(ctx context.Context, op string) error {
	if ctx == nil {
		return validationErr(op, "clickhousev2: nil context", nil)
	}
	if d == nil || d.conn == nil {
		return validationErr(op, "clickhousev2: nil wrapped driver.Conn", nil)
	}
	if err := ctx.Err(); err != nil {
		return mapDriverError(op, "", ckexec.ExecutionStateNotSent, err)
	}
	return nil
}

func (d *Driver) withTimeout(ctx context.Context, callTimeout time.Duration) (context.Context, context.CancelFunc) {
	timeout := cmp.Or(callTimeout, d.cfg.timeout)
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}

func (d *Driver) applyWireOptions(
	ctx context.Context,
	params clickhouse.Parameters,
	planSettings clickhouse.Settings,
	execCfg ckexec.ExecConfig,
	tracker *statsTracker,
) (context.Context, error) {
	var opts []clickhouse.QueryOption
	if len(params) > 0 {
		opts = append(opts, clickhouse.WithParameters(maps.Clone(params)))
	}
	merged := make(clickhouse.Settings, len(d.cfg.settings)+len(planSettings)+len(execCfg.Settings))
	maps.Copy(merged, d.cfg.settings)
	maps.Copy(merged, planSettings)
	for k, v := range execCfg.Settings {
		if !validKeyName(k) {
			return nil, validationErr("settings", fmt.Sprintf("clickhousev2: invalid setting key %q", k), nil)
		}
		merged[k] = v
	}
	if len(merged) > 0 {
		opts = append(opts, clickhouse.WithSettings(merged))
	}
	if execCfg.QueryID != "" {
		opts = append(opts, clickhouse.WithQueryID(execCfg.QueryID))
	}
	if execCfg.QuotaKey != "" {
		opts = append(opts, clickhouse.WithQuotaKey(execCfg.QuotaKey))
	}
	opts = append(opts,
		clickhouse.WithProgress(tracker.onProgress),
		clickhouse.WithProfileInfo(tracker.onProfileInfo),
	)
	if tc, ok := ckexec.TraceFromContext(ctx); ok {
		if sc, ok := toSpanContext(tc); ok {
			opts = append(opts, clickhouse.WithSpan(sc))
		}
	}
	return clickhouse.Context(ctx, opts...), nil
}

func toSpanContext(tc ckexec.TraceContext) (trace.SpanContext, bool) {
	var cfg trace.SpanContextConfig
	cfg.TraceID = trace.TraceID(tc.TraceID)
	cfg.SpanID = trace.SpanID(tc.SpanID)
	cfg.TraceFlags = trace.TraceFlags(tc.TraceFlags)
	if tc.TraceState != "" {
		ts, err := trace.ParseTraceState(tc.TraceState)
		if err != nil {
			return trace.SpanContext{}, false
		}
		cfg.TraceState = ts
	}
	sc := trace.NewSpanContext(cfg)
	return sc, sc.IsValid()
}

type statsTracker struct {
	mu            sync.Mutex
	stats         ckexec.QueryStats
	userProgress  func(ckexec.Progress)
	userProfile   func(ckexec.ProfileInfo)
}

func newStatsTracker(onProg func(ckexec.Progress), onProf func(ckexec.ProfileInfo)) *statsTracker {
	return &statsTracker{userProgress: onProg, userProfile: onProf}
}

func (s *statsTracker) onProgress(p *clickhouse.Progress) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.stats.ReadRows += p.Rows
	s.stats.ReadBytes += p.Bytes
	if p.Elapsed > s.stats.Elapsed {
		s.stats.Elapsed = p.Elapsed
	}
	s.mu.Unlock()
	if s.userProgress != nil {
		s.userProgress(ckexec.Progress{
			Rows:       p.Rows,
			Bytes:      p.Bytes,
			TotalRows:  p.TotalRows,
			WroteRows:  p.WroteRows,
			WroteBytes: p.WroteBytes,
			Elapsed:    p.Elapsed,
		})
	}
}

func (s *statsTracker) onProfileInfo(p *clickhouse.ProfileInfo) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.stats.BlocksRead += p.Blocks
	if p.Rows > s.stats.Rows {
		s.stats.Rows = p.Rows
	}
	if p.CalculatedRowsBeforeLimit {
		s.stats.HasRowsBeforeLimit = true
		s.stats.RowsBeforeLimitAtLeast = p.RowsBeforeLimit
	}
	s.mu.Unlock()
	if s.userProfile != nil {
		s.userProfile(ckexec.ProfileInfo{
			Rows:                      p.Rows,
			Blocks:                    p.Blocks,
			Bytes:                     p.Bytes,
			AppliedLimit:              p.AppliedLimit,
			RowsBeforeLimit:           p.RowsBeforeLimit,
			CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit,
		})
	}
}

func (s *statsTracker) addRows(rows uint64) {
	s.mu.Lock()
	s.stats.Rows += rows
	s.mu.Unlock()
}

func (s *statsTracker) snapshot() ckexec.QueryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

type rowsBlockStream struct {
	rows        driver.Rows
	projections []query.ProjectionMeta
	withTotals  bool
	blockSize   int
	queryID     string
	obs         *ckexec.Observation
	tracker     *statsTracker
	cancel      context.CancelFunc

	colNames   []string
	colTypes   []driver.ColumnType
	schemaInit bool
	eof        bool
	totals     ckexec.ColumnBlock
	totalRows  uint64
	totalBytes uint64
	termErr    error
	closeOnce  sync.Once
}

func (s *rowsBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
		return nil, s.termErr
	}

	s.initSchema()
	numCols := len(s.colNames)
	colBuffers := make([][]any, numCols)
	rowCount := 0
	var bytesAccum uint64

	for rowCount < s.blockSize {
		if ctx != nil && ctx.Err() != nil {
			s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
			return nil, s.termErr
		}
		if !s.rows.Next() {
			s.eof = true
			if err := s.rows.Err(); err != nil {
				s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, err)
				return nil, s.termErr
			}
			if err := s.captureTotals(); err != nil {
				s.termErr = err
				return nil, err
			}
			break
		}
		s.initSchema()
		if len(colBuffers) != len(s.colNames) {
			numCols = len(s.colNames)
			colBuffers = make([][]any, numCols)
		}
		dests := allocScanDests(s.colTypes, numCols)
		if err := s.rows.Scan(dests...); err != nil {
			s.termErr = mapDriverError("decode", s.queryID, ckexec.ExecutionStateRejected, err)
			return nil, s.termErr
		}
		for i, dest := range dests {
			val := derefScanDest(dest)
			colBuffers[i] = append(colBuffers[i], val)
			bytesAccum += estimateValueBytes(val)
		}
		rowCount++
	}

	if rowCount == 0 {
		return nil, io.EOF
	}

	s.totalRows += uint64(rowCount)
	s.totalBytes += bytesAccum
	s.tracker.addRows(uint64(rowCount))
	return buildMemBlock(s.colNames, s.colTypes, s.projections, colBuffers, rowCount)
}

func (s *rowsBlockStream) initSchema() {
	if s.schemaInit {
		return
	}
	s.colTypes = s.rows.ColumnTypes()
	s.colNames = s.rows.Columns()
	if len(s.colNames) == 0 && len(s.colTypes) > 0 {
		s.colNames = make([]string, len(s.colTypes))
		for i, ct := range s.colTypes {
			s.colNames[i] = ct.Name()
		}
	}
	if len(s.colNames) > 0 {
		s.schemaInit = true
	}
}

func (s *rowsBlockStream) captureTotals() error {
	if s.totals != nil || len(s.colNames) == 0 {
		return nil
	}
	dests := allocScanDests(s.colTypes, len(s.colNames))
	err := s.rows.Totals(dests...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if s.withTotals {
			return mapDriverError("totals", s.queryID, ckexec.ExecutionStateUnknown, err)
		}
		return nil
	}
	cols := make([][]any, len(s.colNames))
	for i, d := range dests {
		cols[i] = []any{derefScanDest(d)}
	}
	blk, err := buildMemBlock(s.colNames, s.colTypes, s.projections, cols, 1)
	if err != nil {
		return err
	}
	s.totals = blk
	return nil
}

func (s *rowsBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}

func (*rowsBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }

func (s *rowsBlockStream) Stats() ckexec.QueryStats {
	return s.tracker.snapshot()
}

func (s *rowsBlockStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.rows != nil {
			closeErr = s.rows.Close()
		}
		term := s.termErr
		if term == nil && closeErr != nil {
			term = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, closeErr)
			closeErr = term
		}
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.snapshot(), term)
		if s.cancel != nil {
			s.cancel()
		}
	})
	return closeErr
}

func allocScanDests(colTypes []driver.ColumnType, n int) []any {
	dests := make([]any, n)
	for i := range n {
		if i < len(colTypes) && colTypes[i] != nil {
			if st := colTypes[i].ScanType(); st != nil {
				dests[i] = reflect.New(st).Interface()
				continue
			}
		}
		var v any
		dests[i] = &v
	}
	return dests
}

func derefScanDest(dest any) any {
	if dest == nil {
		return nil
	}
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return dest
	}
	return rv.Elem().Interface()
}

func buildMemBlock(
	colNames []string,
	colTypes []driver.ColumnType,
	projections []query.ProjectionMeta,
	colBuffers [][]any,
	rowCount int,
) (*ckexec.MemBlock, error) {
	cols := make([]*ckexec.MemColumn, len(colNames))
	for i, name := range colNames {
		var dbType string
		if i < len(colTypes) && colTypes[i] != nil {
			dbType = colTypes[i].DatabaseTypeName()
		} else if i < len(projections) {
			dbType = projections[i].TypeSQL
		}
		mc, err := buildMemColumn(name, dbType, colBuffers[i])
		if err != nil {
			return nil, err
		}
		cols[i] = mc
	}
	return &ckexec.MemBlock{RowCount: rowCount, Cols: cols}, nil
}

func buildMemColumn(name, dbType string, raw []any) (*ckexec.MemColumn, error) {
	norm := make([]any, len(raw))
	for i, v := range raw {
		nv, err := normalizeScannedCell(v, dbType)
		if err != nil {
			return nil, ckexec.NewDecodeError("", name, dbType, i, v, err)
		}
		norm[i] = nv
	}
	mc := &ckexec.MemColumn{
		ColInfo: ckexec.ColumnInfo{Name: name, Type: dbType},
		Slice:   norm,
	}
	if typed, bytes, offs, ok := packTypedSlice(norm); ok {
		mc.Slice = typed
		mc.Bytes = bytes
		mc.Offsets = offs
	}
	return mc, nil
}

func normalizeScannedCell(v any, dbType string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case decimal.Decimal:
		return cktype.ParseDecimal(x.String())
	case *decimal.Decimal:
		if x == nil {
			return nil, nil
		}
		return cktype.ParseDecimal(x.String())
	case uuid.UUID:
		return cktype.UUID(x), nil
	case *uuid.UUID:
		if x == nil {
			return nil, nil
		}
		return cktype.UUID(*x), nil
	case *big.Int:
		if x == nil {
			return nil, nil
		}
		return bigIntToCKType(x, dbType)
	case big.Int:
		return bigIntToCKType(&x, dbType)
	default:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return nil, nil
			}
			return normalizeScannedCell(rv.Elem().Interface(), dbType)
		}
		return v, nil
	}
}

func bigIntToCKType(bi *big.Int, dbType string) (any, error) {
	base := unwrapNullable(dbType)
	switch {
	case strings.HasPrefix(base, "Int128"):
		return cktype.Int128FromBigInt(bi)
	case strings.HasPrefix(base, "UInt128"):
		return cktype.UInt128FromBigInt(bi)
	case strings.HasPrefix(base, "Int256"):
		return cktype.Int256FromBigInt(bi)
	case strings.HasPrefix(base, "UInt256"):
		return cktype.UInt256FromBigInt(bi)
	default:
		return new(big.Int).Set(bi), nil
	}
}

func unwrapNullable(dbType string) string {
	for {
		switch {
		case strings.HasPrefix(dbType, "Nullable(") && strings.HasSuffix(dbType, ")"):
			dbType = dbType[len("Nullable(") : len(dbType)-1]
		case strings.HasPrefix(dbType, "LowCardinality(") && strings.HasSuffix(dbType, ")"):
			dbType = dbType[len("LowCardinality(") : len(dbType)-1]
		default:
			return dbType
		}
	}
}

// packTypedSlice converts a homogeneous non-nil []any slice into a typed []T slice
// (plus packed Bytes/Offsets when T is string) so ckexec.ColSlice[T] and ColBytes work.
func packTypedSlice(vals []any) (any, []byte, []uint32, bool) {
	if len(vals) == 0 || vals[0] == nil {
		return nil, nil, nil, false
	}
	firstType := reflect.TypeOf(vals[0])
	if ss, ok := tryTypedStrings(vals); ok {
		data, offs := ckexec.PackStrings(ss)
		return ss, data, offs, true
	}
	for i := 1; i < len(vals); i++ {
		if vals[i] == nil || reflect.TypeOf(vals[i]) != firstType {
			return nil, nil, nil, false
		}
	}
	sliceVal := reflect.MakeSlice(reflect.SliceOf(firstType), len(vals), len(vals))
	for i, v := range vals {
		sliceVal.Index(i).Set(reflect.ValueOf(v))
	}
	return sliceVal.Interface(), nil, nil, true
}

func tryTypedStrings(vals []any) ([]string, bool) {
	if _, ok := vals[0].(string); !ok {
		return nil, false
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

type stagedCol struct {
	slice   any
	ticks   []int64
	bytes   []byte
	offsets []uint32
}

type batchSink struct {
	batch       driver.Batch
	cols        []query.InsertColSpec
	tickParsers []tickParser
	queryID     string
	obs         *ckexec.Observation
	tracker     *statsTracker
	cancel      context.CancelFunc

	staged    []stagedCol
	sentRows  uint64
	sentBytes uint64
	committed bool
	aborted   bool
	closed    bool
	finishOnce sync.Once
}

func (s *batchSink) AppendColumnSlice(colIdx int, slice any) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("clickhousev2: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	if slice == nil {
		return validationErr("insert", "clickhousev2: nil column slice", nil)
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice {
		return validationErr("insert", fmt.Sprintf("clickhousev2: expected slice, got %T", slice), nil)
	}
	cloned := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	reflect.Copy(cloned, rv)
	s.staged[colIdx] = stagedCol{slice: cloned.Interface()}
	return nil
}

func (s *batchSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("clickhousev2: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = stagedCol{ticks: slices.Clone(ticks)}
	return nil
}

func (s *batchSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("clickhousev2: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = stagedCol{bytes: slices.Clone(data), offsets: slices.Clone(offsets)}
	return nil
}

func (s *batchSink) Reset() {
	clear(s.staged)
}

func (s *batchSink) Flush(ctx context.Context) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if ctx != nil && ctx.Err() != nil {
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}
	hasData, rows, bytesEstimate, err := s.pushStaged()
	if err != nil {
		return err
	}
	if !hasData {
		return nil
	}
	if err := s.batch.Flush(); err != nil {
		mapped := mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, err)
		s.finishObs(mapped)
		return mapped
	}
	s.sentRows += rows
	s.sentBytes += bytesEstimate
	clear(s.staged)
	return nil
}

func (s *batchSink) Commit(ctx context.Context) error {
	if s.closed || s.aborted {
		return validationErr("insert", "clickhousev2: sink already closed or aborted", nil)
	}
	if s.committed {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}
	_, rows, bytesEstimate, err := s.pushStaged()
	if err != nil {
		s.finishObs(err)
		return err
	}
	clear(s.staged)
	if err := s.batch.Send(); err != nil {
		mapped := mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, err)
		s.finishObs(mapped)
		return mapped
	}
	s.sentRows += rows
	s.sentBytes += bytesEstimate
	s.committed = true
	s.finishObs(nil)
	return nil
}

func (s *batchSink) Abort(_ context.Context) error {
	if s.aborted || s.committed {
		return nil
	}
	s.aborted = true
	clear(s.staged)
	var err error
	if s.batch != nil && !s.batch.IsSent() {
		if aerr := s.batch.Abort(); aerr != nil {
			err = mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, aerr)
		}
	}
	s.finishObs(err)
	return err
}

func (s *batchSink) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	if !s.committed && !s.aborted {
		err = s.Abort(context.Background())
	} else if s.batch != nil && !s.batch.IsSent() {
		_ = s.batch.Close()
	}
	s.finishObs(nil)
	if s.cancel != nil {
		s.cancel()
	}
	return err
}

func (s *batchSink) finishObs(err error) {
	s.finishOnce.Do(func() {
		s.obs.Finish(s.sentRows, s.sentBytes, false, s.tracker.snapshot(), err)
	})
}

func (s *batchSink) pushStaged() (bool, uint64, uint64, error) {
	rowCount := -1
	var bytesEstimate uint64
	for i, st := range s.staged {
		n := stagedRowCount(st)
		if n == 0 {
			continue
		}
		if rowCount < 0 {
			rowCount = n
		} else if n != rowCount {
			return false, 0, 0, validationErr("insert", fmt.Sprintf("clickhousev2: column %q row count %d != %d", s.cols[i].Name, n, rowCount), nil)
		}
	}
	if rowCount <= 0 {
		return false, 0, 0, nil
	}
	for i, st := range s.staged {
		col := s.batch.Column(i)
		if col == nil {
			return false, 0, 0, validationErr("insert", fmt.Sprintf("clickhousev2: batch missing column %d (%q)", i, s.cols[i].Name), nil)
		}
		b, err := appendStagedColumn(col, s.tickParsers[i], st)
		if err != nil {
			return false, 0, 0, mapDriverError("insert", s.queryID, ckexec.ExecutionStateNotSent, fmt.Errorf("column %q: %w", s.cols[i].Name, err))
		}
		bytesEstimate += b
	}
	return true, uint64(rowCount), bytesEstimate, nil
}

func stagedRowCount(st stagedCol) int {
	if st.ticks != nil {
		return len(st.ticks)
	}
	if st.offsets != nil {
		return len(st.offsets)
	}
	if st.slice != nil {
		return reflect.ValueOf(st.slice).Len()
	}
	return 0
}

func appendStagedColumn(col driver.BatchColumn, tp tickParser, st stagedCol) (uint64, error) {
	if st.ticks != nil {
		times := make([]time.Time, len(st.ticks))
		for i, tk := range st.ticks {
			t, err := cktype.Ticks64{Ticks: tk, Precision: tp.precision, TZ: tp.tz}.Time()
			if err != nil {
				return 0, err
			}
			times[i] = t
		}
		return uint64(len(times) * 8), col.Append(times)
	}
	if st.offsets != nil {
		strs := make([]string, len(st.offsets))
		var prev uint32
		for i, off := range st.offsets {
			if off < prev || int(off) > len(st.bytes) {
				return 0, fmt.Errorf("invalid packed string offset %d (prev=%d, len=%d)", off, prev, len(st.bytes))
			}
			strs[i] = string(st.bytes[prev:off])
			prev = off
		}
		return uint64(len(st.bytes)), col.Append(strs)
	}

	converted, estBytes, rowByRow, err := convertColumnSliceForAppend(st.slice)
	if err != nil {
		return 0, err
	}
	if rowByRow {
		rv := reflect.ValueOf(converted)
		for i := range rv.Len() {
			if err := col.AppendRow(rv.Index(i).Interface()); err != nil {
				return 0, err
			}
		}
		return estBytes, nil
	}
	return estBytes, col.Append(converted)
}

func convertColumnSliceForAppend(slice any) (converted any, estBytes uint64, rowByRow bool, err error) {
	switch s := slice.(type) {
	case []cktype.Decimal:
		out := make([]string, len(s))
		var b uint64
		for i, d := range s {
			str := d.String()
			out[i] = str
			b += uint64(len(str))
		}
		return out, b, false, nil
	case []cktype.UUID:
		out := make([]uuid.UUID, len(s))
		for i, u := range s {
			out[i] = uuid.UUID(u)
		}
		return out, uint64(len(s) * 16), false, nil
	case []cktype.Date:
		out := make([]time.Time, len(s))
		for i, d := range s {
			out[i] = d.Time()
		}
		return out, uint64(len(s) * 2), false, nil
	case []cktype.Date32:
		out := make([]time.Time, len(s))
		for i, d := range s {
			out[i] = d.Time()
		}
		return out, uint64(len(s) * 4), false, nil
	case []cktype.DateTime64:
		out := make([]time.Time, len(s))
		for i, d := range s {
			out[i] = d.Time()
		}
		return out, uint64(len(s) * 8), false, nil
	case []cktype.Ticks64:
		out := make([]time.Time, len(s))
		for i, tk := range s {
			t, terr := tk.Time()
			if terr != nil {
				return nil, 0, false, terr
			}
			out[i] = t
		}
		return out, uint64(len(s) * 8), false, nil
	case []cktype.Int128:
		return bigIntsFrom(len(s), func(i int) *big.Int { return s[i].BigInt() }, 16)
	case []cktype.UInt128:
		return bigIntsFrom(len(s), func(i int) *big.Int { return s[i].BigInt() }, 16)
	case []cktype.Int256:
		return bigIntsFrom(len(s), func(i int) *big.Int { return s[i].BigInt() }, 32)
	case []cktype.UInt256:
		return bigIntsFrom(len(s), func(i int) *big.Int { return s[i].BigInt() }, 32)
	case []cktype.BFloat16:
		out := make([]float32, len(s))
		for i, f := range s {
			out[i] = f.Float32()
		}
		return out, uint64(len(s) * 2), false, nil
	case []netip.Addr:
		out := make([]string, len(s))
		var b uint64
		for i, a := range s {
			str := a.String()
			out[i] = str
			b += uint64(len(str))
		}
		return out, b, false, nil
	}

	rv := reflect.ValueOf(slice)
	if isNullableOrOptionalElem(rv.Type().Elem()) {
		out := make([]any, rv.Len())
		for i := range rv.Len() {
			out[i] = unwrapBatchCell(rv.Index(i).Interface())
		}
		return out, uint64(rv.Len() * 8), true, nil
	}
	return slice, estimateSliceBytes(rv), false, nil
}

func bigIntsFrom(n int, at func(int) *big.Int, width uint64) ([]*big.Int, uint64, bool, error) {
	out := make([]*big.Int, n)
	for i := range n {
		out[i] = at(i)
	}
	return out, uint64(n) * width, false, nil
}

func isNullableOrOptionalElem(t reflect.Type) bool {
	if t.PkgPath() != reflect.TypeFor[cktype.Decimal]().PkgPath() {
		return false
	}
	nm := t.Name()
	return strings.HasPrefix(nm, "Nullable[") || strings.HasPrefix(nm, "Option[")
}

func unwrapBatchCell(v any) any {
	switch x := v.(type) {
	case interface {
		IsPresent() bool
		IsNull() bool
		AnyValue() (any, bool)
	}:
		if !x.IsPresent() || x.IsNull() {
			return nil
		}
		inner, _ := x.AnyValue()
		return normalizeBatchScalar(inner)
	case interface {
		AnyValue() (any, bool)
	}:
		inner, ok := x.AnyValue()
		if !ok {
			return nil
		}
		return normalizeBatchScalar(inner)
	default:
		return normalizeBatchScalar(v)
	}
}

func normalizeBatchScalar(v any) any {
	switch x := v.(type) {
	case cktype.Decimal:
		return x.String()
	case cktype.UUID:
		return uuid.UUID(x)
	case cktype.Date:
		return x.Time()
	case cktype.Date32:
		return x.Time()
	case cktype.DateTime64:
		return x.Time()
	case cktype.Ticks64:
		if t, err := x.Time(); err == nil {
			return t
		}
		return nil
	case cktype.Int128:
		return x.BigInt()
	case cktype.UInt128:
		return x.BigInt()
	case cktype.Int256:
		return x.BigInt()
	case cktype.UInt256:
		return x.BigInt()
	case cktype.BFloat16:
		return x.Float32()
	case netip.Addr:
		return x.String()
	default:
		return v
	}
}

type tickParser struct {
	precision uint8
	tz        string
}

func parseTickMeta(typeSQL string) tickParser {
	base := unwrapNullable(typeSQL)
	if !strings.HasPrefix(base, "DateTime64(") || !strings.HasSuffix(base, ")") {
		return tickParser{precision: 3}
	}
	inner := base[len("DateTime64(") : len(base)-1]
	pPart, tzPart, hasTZ := strings.Cut(inner, ",")
	p, err := strconv.ParseUint(strings.TrimSpace(pPart), 10, 8)
	if err != nil {
		return tickParser{precision: 3}
	}
	var tz string
	if hasTZ {
		tz = strings.Trim(strings.TrimSpace(tzPart), "'")
	}
	return tickParser{precision: uint8(p), tz: tz}
}

func estimateSliceBytes(rv reflect.Value) uint64 {
	n := rv.Len()
	if n == 0 {
		return 0
	}
	elem := rv.Type().Elem()
	if elem.Kind() == reflect.String {
		var b uint64
		for i := range n {
			b += uint64(rv.Index(i).Len())
		}
		return b
	}
	return uint64(n) * uint64(max(elem.Size(), 1))
}

func estimateValueBytes(v any) uint64 {
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case string:
		return uint64(len(x))
	case []byte:
		return uint64(len(x))
	default:
		return uint64(max(reflect.TypeOf(v).Size(), 1))
	}
}

func statementOp(sqlText, fallback string) string {
	op, _, _ := strings.Cut(strings.TrimSpace(sqlText), " ")
	if op == "" {
		return fallback
	}
	return strings.ToUpper(op)
}

func validationErr(op, msg string, cause error) *ckexec.Error {
	e := ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, msg, cause)
	e.Operation = op
	return e
}

func mapDriverError(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if err == nil {
		return nil
	}
	if ckexec.IsClickHouseError(err) || ckexec.IsDecodeError(err) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		e := ckexec.NewError(ckexec.ErrorKindTimeout, defaultState, err.Error(), err)
		e.Operation, e.QueryID = op, queryID
		return e
	}
	if errors.Is(err, context.Canceled) {
		e := ckexec.NewError(ckexec.ErrorKindAborted, defaultState, err.Error(), err)
		e.Operation, e.QueryID = op, queryID
		return e
	}
	if ex, ok := errors.AsType[*clickhouse.Exception](err); ok && ex != nil {
		e := &ckexec.Error{
			Kind:           ckexec.ErrorKindRequestFailed,
			ExecutionState: ckexec.ExecutionStateRejected,
			Operation:      op,
			QueryID:        queryID,
			ClickHouseCode: int(ex.Code),
			ClickHouseName: cmp.Or(ex.CodeName, ex.Name),
			Message:        ex.Message,
			Exception: &ckexec.ServerException{
				Code:    int(ex.Code),
				Name:    cmp.Or(ex.CodeName, ex.Name),
				Message: ex.Message,
				Stack:   ex.StackTrace,
			},
			Cause: err,
		}
		return e
	}
	e := ckexec.NewError(ckexec.ErrorKindRequestFailed, defaultState, err.Error(), err)
	e.Operation, e.QueryID = op, queryID
	return e
}
