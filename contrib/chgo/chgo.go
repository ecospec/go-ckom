// Package chgo adapts github.com/ClickHouse/ch-go (*ch.Client, *chpool.Pool, or
// any Doer) to go-ckom's Layer 4 ckexec.Executor and ckexec.BatchExecutor
// contracts while emitting pre-formatted FieldDump proto.Parameters to prevent
// unescaped parameter injection (ch-go#1198).
package chgo

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

const driverCapabilities = ckexec.CapNativeParams |
	ckexec.CapStreaming |
	ckexec.CapColumnarBatch |
	ckexec.CapJSON |
	ckexec.CapVariant |
	ckexec.CapDynamic |
	ckexec.CapQBit

var fieldDumpEscaper = strings.NewReplacer(
	`\`, `\\`,
	`'`, `\'`,
	"\n", `\n`,
	"\r", `\r`,
	"\t", `\t`,
	"\x00", `\0`,
)

// Doer is the minimal ch-go execution contract satisfied directly by *ch.Client
// and *chpool.Pool.
type Doer interface {
	Do(ctx context.Context, q ch.Query) error
}

// ProtoQuery holds a validated SQL body paired with FieldDump-safe []proto.Parameter
// and []ch.Setting values ready for ch-go Query execution.
type ProtoQuery struct {
	Body       string
	Parameters []proto.Parameter
	Settings   []ch.Setting
}

// Query materializes a ch.Query initialized with Body, cloned Parameters, and cloned Settings.
func (pq ProtoQuery) Query() ch.Query {
	return ch.Query{
		Body:       pq.Body,
		Parameters: slices.Clone(pq.Parameters),
		Settings:   slices.Clone(pq.Settings),
	}
}

// BuildProtoQuery converts plan into a ProtoQuery whose []proto.Parameter values use
// pre-formatted FieldDump NativeText directly, preventing ch-go#1198 unescaped
// parameter injection and validating parameter framing strictly.
func BuildProtoQuery(plan query.CompiledPlan) (ProtoQuery, error) {
	if strings.TrimSpace(plan.Statement) == "" {
		return ProtoQuery{}, validationErr("build_proto_query", "chgo.BuildProtoQuery: empty statement", nil)
	}
	params, err := buildProtoParameters(plan.OrderedParams)
	if err != nil {
		return ProtoQuery{}, err
	}
	settings, err := buildProtoSettings(plan.EffectiveSettings())
	if err != nil {
		return ProtoQuery{}, err
	}
	return ProtoQuery{
		Body:       plan.Statement,
		Parameters: params,
		Settings:   settings,
	}, nil
}

func buildProtoParameters(ordered []query.BoundParam) ([]proto.Parameter, error) {
	if len(ordered) == 0 {
		return nil, nil
	}
	params := make([]proto.Parameter, 0, len(ordered))
	seen := make(map[string]string, len(ordered))
	for _, p := range ordered {
		if !validKeyName(p.Name) {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid parameter name %q", p.Name), nil)
		}
		val, err := encodeProtoParam(p)
		if err != nil {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: parameter %q: %v", p.Name, err), err)
		}
		if prev, dup := seen[p.Name]; dup {
			if prev != val {
				return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: conflicting duplicate parameter %q", p.Name), nil)
			}
			continue
		}
		seen[p.Name] = val
		params = append(params, proto.Parameter{Key: p.Name, Value: val})
	}
	return params, nil
}

func encodeProtoParam(p query.BoundParam) (string, error) {
	if strings.EqualFold(p.TypeSQL, "Identifier") {
		ident := cmp.Or(p.NativeText, p.HTTPText)
		if !validIdentifierParam(ident) {
			return "", fmt.Errorf("invalid Identifier parameter %q", ident)
		}
		return ident, nil
	}
	if p.NativeText != "" {
		if err := validateFieldDumpLiteral(p.NativeText); err != nil {
			return "", err
		}
		return p.NativeText, nil
	}
	if p.HTTPText != "" {
		if hasControlBytes(p.HTTPText) {
			return "", errors.New("raw control characters in HTTPText parameter")
		}
		return "'" + fieldDumpEscaper.Replace(p.HTTPText) + "'", nil
	}
	if s, ok := p.Value.(string); ok && s == "" {
		return "''", nil
	}
	return "", errors.New("missing encoded NativeText/HTTPText parameter text")
}

func validateFieldDumpLiteral(s string) error {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return fmt.Errorf("malformed native parameter framing %q", s)
	}
	inner := s[1 : len(s)-1]
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c == '\'' {
			return errors.New("unescaped single quote inside native parameter")
		}
		if c == '\\' {
			if i+1 >= len(inner) {
				return errors.New("trailing backslash inside native parameter")
			}
			i++
			switch inner[i] {
			case '\\', '\'', 'n', 'r', 't', '0':
			default:
				return fmt.Errorf("unsupported escape sequence \\%c in native parameter", inner[i])
			}
			continue
		}
		if hasControlByte(c) {
			return fmt.Errorf("unescaped control byte 0x%02x in native parameter", c)
		}
	}
	return nil
}

func buildProtoSettings(raw map[string]any) ([]ch.Setting, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	keys := slices.Sorted(maps.Keys(raw))
	out := make([]ch.Setting, 0, len(keys))
	for _, k := range keys {
		if !validKeyName(k) {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid setting key %q", k), nil)
		}
		txt, ok := formatSettingText(raw[k])
		if !ok || hasControlBytes(txt) {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid setting value for %q", k), nil)
		}
		out = append(out, ch.Setting{Key: k, Value: txt})
	}
	return out, nil
}

func formatSettingText(val any) (string, bool) {
	if val == nil {
		return "", false
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.String:
		return rv.String(), true
	case reflect.Bool:
		if rv.Bool() {
			return "1", true
		}
		return "0", true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(rv.Uint(), 10), true
	case reflect.Float32, reflect.Float64:
		f := rv.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		return strconv.FormatFloat(f, 'g', -1, rv.Type().Bits()), true
	default:
		return "", false
	}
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

// Option configures a wrapped chgo.Driver.
type Option func(*config)

type config struct {
	database   string
	serverAddr string
	serverPort int
	settings   map[string]any
	timeout    time.Duration
	plugins    []ckexec.QueryPlugin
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

// WithLogger enables safe structured slog telemetry.
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) {
		if logger != nil {
			c.plugins = append(c.plugins, ckexec.NewSlogPlugin(logger))
		}
	}
}

// Driver wraps a ch-go Doer (*ch.Client or *chpool.Pool) and implements
// ckexec.Executor and ckexec.BatchExecutor.
type Driver struct {
	runner Doer
	cfg    config
}

var (
	_ ckexec.Executor      = (*Driver)(nil)
	_ ckexec.BatchExecutor = (*Driver)(nil)
)

// Wrap adapts runner into a Layer 4 ckexec.Executor and ckexec.BatchExecutor.
func Wrap(runner Doer, opts ...Option) *Driver {
	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Driver{runner: runner, cfg: cfg}
}

// Doer returns the underlying ch-go runner.
func (d *Driver) Doer() Doer {
	if d == nil {
		return nil
	}
	return d.runner
}

// Capabilities reports the ClickHouse capabilities supported via ch-go.
func (*Driver) Capabilities() ckexec.DriverCap { return driverCapabilities }

// CompileTarget returns the ClickHouse Native TCP compile target with out-of-band settings.
func (*Driver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

// QueryBlocks executes plan via ch-go Do() and streams snapshotted columnar MemBlocks.
func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if err := d.ready(ctx, "query"); err != nil {
		return nil, err
	}
	if err := ckexec.CheckCapabilities(plan.RequiredCaps, d.Capabilities()); err != nil {
		return nil, err
	}
	pq, err := BuildProtoQuery(plan)
	if err != nil {
		return nil, err
	}

	execCfg := ckexec.ResolveExecOptions(opts...)
	settings, err := d.mergeSettings(plan.EffectiveSettings(), execCfg.Settings)
	if err != nil {
		return nil, err
	}

	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, pq.Body, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      statementOp(pq.Body, "SELECT"),
			Transport:      "chgo",
			Mode:           "query",
			QueryID:        execCfg.QueryID,
			Database:       d.cfg.database,
			ServerAddress:  d.cfg.serverAddr,
			ServerPort:     d.cfg.serverPort,
			Format:         "Native",
			RequestTimeout: cmp.Or(execCfg.Timeout, d.cfg.timeout),
		}
	})
	streamCtx, streamCancel := context.WithCancel(attachOTelSpan(obsCtx))

	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)
	capRes := &capturingResult{projections: plan.Projections}
	blocksCh := make(chan ckexec.ColumnBlock, 1)
	closedCh := make(chan struct{})
	doneCh := make(chan error, 1)

	q := pq.Query()
	q.Settings = settings
	q.QueryID = execCfg.QueryID
	q.QuotaKey = execCfg.QuotaKey
	q.Result = capRes
	q.OnProgress = tracker.onProgress
	q.OnProfile = tracker.onProfile
	q.OnResult = func(rCtx context.Context, block proto.Block) error {
		if block.Rows == 0 || len(capRes.cols) == 0 {
			return nil
		}
		mb, snapErr := capRes.snapshotBlock(block.Rows)
		if snapErr != nil {
			return snapErr
		}
		select {
		case blocksCh <- mb:
			return nil
		case <-rCtx.Done():
			return rCtx.Err()
		case <-closedCh:
			return context.Canceled
		}
	}

	go func() {
		defer close(blocksCh)
		doneCh <- d.runner.Do(streamCtx, q)
		close(doneCh)
	}()

	return &protoBlockStream{
		queryID:      execCfg.QueryID,
		obs:          obs,
		tracker:      tracker,
		blocksCh:     blocksCh,
		doneCh:       doneCh,
		closedCh:     closedCh,
		streamCancel: streamCancel,
		opCancel:     cancel,
	}, nil
}

// ExecPlan executes a non-row-returning plan via ch-go Do().
func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	if err := d.ready(ctx, "exec"); err != nil {
		return ckexec.ExecSummary{}, err
	}
	if err := ckexec.CheckCapabilities(plan.RequiredCaps, d.Capabilities()); err != nil {
		return ckexec.ExecSummary{}, err
	}
	pq, err := BuildProtoQuery(plan)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}

	execCfg := ckexec.ResolveExecOptions(opts...)
	settings, err := d.mergeSettings(plan.EffectiveSettings(), execCfg.Settings)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}

	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	defer cancel()

	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, pq.Body, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      statementOp(pq.Body, "EXEC"),
			Transport:      "chgo",
			Mode:           "exec",
			QueryID:        execCfg.QueryID,
			Database:       d.cfg.database,
			ServerAddress:  d.cfg.serverAddr,
			ServerPort:     d.cfg.serverPort,
			RequestTimeout: cmp.Or(execCfg.Timeout, d.cfg.timeout),
		}
	})

	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)
	q := pq.Query()
	q.Settings = settings
	q.QueryID = execCfg.QueryID
	q.QuotaKey = execCfg.QuotaKey
	q.OnProgress = tracker.onProgress
	q.OnProfile = tracker.onProfile

	err = d.runner.Do(attachOTelSpan(obsCtx), q)
	if err != nil {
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

// OpenInsert opens a streaming columnar batch insert backed by proto.Input and ch.Query.OnInput.
func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if err := d.ready(ctx, "insert"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, validationErr("insert", "chgo.OpenInsert: empty InsertSpec statement", nil)
	}
	if err := ckexec.CheckCapabilities(spec.RequiredCaps, d.Capabilities()); err != nil {
		return nil, err
	}

	specSettings := make(map[string]any, len(spec.Settings))
	for _, kv := range spec.Settings {
		specSettings[kv.Key] = kv.Value
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	settings, err := d.mergeSettings(specSettings, execCfg.Settings)
	if err != nil {
		return nil, err
	}

	cols, input, err := buildProtoInput(spec.Columns)
	if err != nil {
		return nil, validationErr("insert", err.Error(), err)
	}

	opCtx, cancel := d.withTimeout(ctx, execCfg.Timeout)
	db := cmp.Or(spec.Database, d.cfg.database)
	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, spec.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      "INSERT",
			Transport:      "chgo",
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
	streamCtx, streamCancel := context.WithCancel(attachOTelSpan(obsCtx))
	tracker := newStatsTracker(execCfg.OnProgress, execCfg.OnProfileInfo)

	sink := &protoInsertSink{
		specs:        slices.Clone(spec.Columns),
		cols:         cols,
		input:        input,
		staged:       make([]stagedCol, len(spec.Columns)),
		queryID:      execCfg.QueryID,
		obs:          obs,
		tracker:      tracker,
		streamCancel: streamCancel,
		opCancel:     cancel,
		reqCh:        make(chan insertCmd),
		doDone:       make(chan struct{}),
	}

	q := ch.Query{
		Body:       spec.Statement,
		QueryID:    execCfg.QueryID,
		QuotaKey:   execCfg.QuotaKey,
		Settings:   settings,
		Input:      input,
		OnInput:    sink.onInput,
		OnProgress: tracker.onProgress,
		OnProfile:  tracker.onProfile,
	}

	go func() {
		defer close(sink.doDone)
		sink.doErr = d.runner.Do(streamCtx, q)
	}()

	return sink, nil
}

func (d *Driver) ready(ctx context.Context, op string) error {
	if ctx == nil {
		return validationErr(op, "chgo: nil context", nil)
	}
	if d == nil || d.runner == nil {
		return validationErr(op, "chgo: nil wrapped Doer", nil)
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

func (d *Driver) mergeSettings(planSettings, execSettings map[string]any) ([]ch.Setting, error) {
	if len(d.cfg.settings) == 0 && len(planSettings) == 0 && len(execSettings) == 0 {
		return nil, nil
	}
	merged := make(map[string]any, len(d.cfg.settings)+len(planSettings)+len(execSettings))
	maps.Copy(merged, d.cfg.settings)
	maps.Copy(merged, planSettings)
	maps.Copy(merged, execSettings)
	return buildProtoSettings(merged)
}

func attachOTelSpan(ctx context.Context) context.Context {
	tc, ok := ckexec.TraceFromContext(ctx)
	if !ok {
		return ctx
	}
	cfg := trace.SpanContextConfig{
		TraceID:    trace.TraceID(tc.TraceID),
		SpanID:     trace.SpanID(tc.SpanID),
		TraceFlags: trace.TraceFlags(tc.TraceFlags),
	}
	if tc.TraceState != "" {
		if ts, err := trace.ParseTraceState(tc.TraceState); err == nil {
			cfg.TraceState = ts
		}
	}
	sc := trace.NewSpanContext(cfg)
	if !sc.IsValid() {
		return ctx
	}
	return trace.ContextWithSpanContext(ctx, sc)
}

type statsTracker struct {
	mu           sync.Mutex
	stats        ckexec.QueryStats
	userProgress func(ckexec.Progress)
	userProfile  func(ckexec.ProfileInfo)
}

func newStatsTracker(onProg func(ckexec.Progress), onProf func(ckexec.ProfileInfo)) *statsTracker {
	return &statsTracker{userProgress: onProg, userProfile: onProf}
}

func (s *statsTracker) onProgress(_ context.Context, p proto.Progress) error {
	s.mu.Lock()
	s.stats.ReadRows += p.Rows
	s.stats.ReadBytes += p.Bytes
	s.stats.Elapsed += time.Duration(p.ElapsedNs)
	s.mu.Unlock()
	if s.userProgress != nil {
		s.userProgress(ckexec.Progress{
			Rows:       p.Rows,
			Bytes:      p.Bytes,
			TotalRows:  p.TotalRows,
			WroteRows:  p.WroteRows,
			WroteBytes: p.WroteBytes,
			Elapsed:    time.Duration(p.ElapsedNs),
		})
	}
	return nil
}

func (s *statsTracker) onProfile(_ context.Context, p proto.Profile) error {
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
	return nil
}

func (s *statsTracker) addDelivered(rows uint64) {
	s.mu.Lock()
	s.stats.BlocksRead++
	s.stats.Rows += rows
	s.mu.Unlock()
}

func (s *statsTracker) snapshot() ckexec.QueryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

type protoBlockStream struct {
	queryID      string
	obs          *ckexec.Observation
	tracker      *statsTracker
	blocksCh     chan ckexec.ColumnBlock
	doneCh       chan error
	closedCh     chan struct{}
	streamCancel context.CancelFunc
	opCancel     context.CancelFunc

	totalRows  uint64
	totalBytes uint64
	termErr    error
	eof        bool
	closeOnce  sync.Once
}

func (s *protoBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
		return nil, s.termErr
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case <-ctxDone:
		s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
		return nil, s.termErr
	case blk, ok := <-s.blocksCh:
		if ok {
			rows := uint64(blk.Rows())
			s.totalRows += rows
			s.totalBytes += estimateBlockBytes(blk)
			s.tracker.addDelivered(rows)
			return blk, nil
		}
		s.eof = true
		if err, hasErr := <-s.doneCh; hasErr && err != nil {
			s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, err)
			return nil, s.termErr
		}
		return nil, io.EOF
	}
}

func (*protoBlockStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (*protoBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *protoBlockStream) Stats() ckexec.QueryStats             { return s.tracker.snapshot() }

func (s *protoBlockStream) Close() error {
	s.closeOnce.Do(func() {
		close(s.closedCh)
		s.streamCancel()
		for range s.blocksCh {
		}
		if err, hasErr := <-s.doneCh; hasErr && err != nil && s.termErr == nil && !s.eof {
			if !errors.Is(err, context.Canceled) {
				s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, err)
			}
		}
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.snapshot(), s.termErr)
		s.opCancel()
	})
	return nil
}

type capturedCol struct {
	name    string
	rawType string
	data    proto.Column
}

type capturingResult struct {
	projections []query.ProjectionMeta
	cols        []capturedCol
}

func (r *capturingResult) DecodeResult(reader *proto.Reader, version int, b proto.Block) error {
	if len(r.cols) == 0 {
		if b.Columns == 0 {
			return nil
		}
		cols := make([]capturedCol, b.Columns)
		for i := range b.Columns {
			colName, err := reader.Str()
			if err != nil {
				return fmt.Errorf("chgo: column [%d] name: %w", i, err)
			}
			colTypeRaw, err := reader.Str()
			if err != nil {
				return fmt.Errorf("chgo: column [%d] type: %w", i, err)
			}
			if proto.FeatureCustomSerialization.In(version) {
				custom, err := reader.Bool()
				if err != nil {
					return fmt.Errorf("chgo: column [%d] custom serialization: %w", i, err)
				}
				if custom {
					return fmt.Errorf("chgo: column [%d] custom serialization unsupported", i)
				}
			}
			col, err := inferProtoColumn(proto.ColumnType(colTypeRaw))
			if err != nil {
				return err
			}
			col.Reset()
			if b.Rows > 0 {
				if sd, ok := col.(proto.StateDecoder); ok {
					if err := sd.DecodeState(reader); err != nil {
						return fmt.Errorf("chgo: %s state: %w", colName, err)
					}
				}
				if err := col.DecodeColumn(reader, b.Rows); err != nil {
					return fmt.Errorf("chgo: %s: %w", colName, err)
				}
			}
			cols[i] = capturedCol{name: colName, rawType: colTypeRaw, data: col}
		}
		r.cols = cols
		return nil
	}

	if b.Columns != len(r.cols) {
		return fmt.Errorf("chgo: %d result columns != expected %d", b.Columns, len(r.cols))
	}
	for i := range b.Columns {
		colName, err := reader.Str()
		if err != nil {
			return fmt.Errorf("chgo: column [%d] name: %w", i, err)
		}
		colTypeRaw, err := reader.Str()
		if err != nil {
			return fmt.Errorf("chgo: column [%d] type: %w", i, err)
		}
		if proto.FeatureCustomSerialization.In(version) {
			custom, err := reader.Bool()
			if err != nil {
				return fmt.Errorf("chgo: column [%d] custom serialization: %w", i, err)
			}
			if custom {
				return fmt.Errorf("chgo: column [%d] custom serialization unsupported", i)
			}
		}
		c := &r.cols[i]
		if c.name == "" {
			c.name = colName
		}
		if c.name != colName {
			return fmt.Errorf("chgo: unexpected column %q (expected %q)", colName, c.name)
		}
		if colTypeRaw != "" {
			c.rawType = colTypeRaw
		}
		if c.data == nil || c.data.Type().Conflicts(proto.ColumnType(colTypeRaw)) {
			col, err := inferProtoColumn(proto.ColumnType(colTypeRaw))
			if err != nil {
				return err
			}
			c.data = col
		} else if inf, ok := c.data.(proto.Inferable); ok {
			if err := inf.Infer(proto.ColumnType(colTypeRaw)); err != nil {
				return err
			}
		}
		c.data.Reset()
		if b.Rows == 0 {
			continue
		}
		if sd, ok := c.data.(proto.StateDecoder); ok {
			if err := sd.DecodeState(reader); err != nil {
				return fmt.Errorf("chgo: %s state: %w", colName, err)
			}
		}
		if err := c.data.DecodeColumn(reader, b.Rows); err != nil {
			return fmt.Errorf("chgo: %s: %w", colName, err)
		}
	}
	return nil
}

func (r *capturingResult) snapshotBlock(rows int) (*ckexec.MemBlock, error) {
	cols := make([]*ckexec.MemColumn, len(r.cols))
	for i, c := range r.cols {
		typeSQL := c.rawType
		if typeSQL == "" && i < len(r.projections) {
			typeSQL = r.projections[i].TypeSQL
		}
		if typeSQL == "" {
			typeSQL = string(c.data.Type())
		}
		mc, err := extractProtoColumn(c.name, typeSQL, c.data, rows)
		if err != nil {
			return nil, err
		}
		cols[i] = mc
	}
	return &ckexec.MemBlock{RowCount: rows, Cols: cols}, nil
}

func extractProtoColumn(name, typeSQL string, col proto.Column, rows int) (*ckexec.MemColumn, error) {
	info := ckexec.ColumnInfo{Name: name, Type: typeSQL}
	switch c := col.(type) {
	case *proto.ColInt8:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColInt16:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColInt32:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColInt64:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColUInt8:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColUInt16:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColUInt32:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColUInt64:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColFloat32:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColFloat64:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(*c)}, nil
	case *proto.ColBool:
		out := make([]bool, rows)
		for i := range rows {
			out[i] = c.Row(i)
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColStr:
		vals := make([]string, rows)
		for i := range rows {
			vals[i] = c.Row(i)
		}
		data, offs := ckexec.PackStrings(vals)
		return &ckexec.MemColumn{ColInfo: info, Slice: vals, Bytes: data, Offsets: offs}, nil
	case *proto.ColBytes:
		vals := make([][]byte, rows)
		for i := range rows {
			vals[i] = slices.Clone(c.Row(i))
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
	case *proto.ColFixedStr:
		vals := make([]string, rows)
		for i := range rows {
			vals[i] = string(c.Row(i))
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
	case *proto.ColBFloat16:
		out := make([]cktype.BFloat16, rows)
		for i := range rows {
			out[i] = cktype.BFloat16FromBits((*c)[i])
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColUUID:
		out := make([]cktype.UUID, rows)
		for i := range rows {
			out[i] = cktype.UUID(c.Row(i))
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDate:
		out := make([]cktype.Date, rows)
		for i := range rows {
			out[i] = cktype.Date((*c)[i])
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDate32:
		out := make([]cktype.Date32, rows)
		for i := range rows {
			out[i] = cktype.Date32((*c)[i])
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDateTime:
		out := make([]time.Time, rows)
		for i := range rows {
			out[i] = c.Row(i)
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDateTime64:
		out := make([]time.Time, rows)
		ticks := make([]int64, rows)
		for i := range rows {
			out[i] = c.Row(i)
			ticks[i] = int64(c.Data[i])
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out, Ticks: ticks}, nil
	case *proto.ColInt128:
		out := make([]cktype.Int128, rows)
		for i := range rows {
			v := c.Row(i)
			out[i] = cktype.Int128{v.Low, v.High}
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColUInt128:
		out := make([]cktype.UInt128, rows)
		for i := range rows {
			v := c.Row(i)
			out[i] = cktype.UInt128{v.Low, v.High}
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColInt256:
		out := make([]cktype.Int256, rows)
		for i := range rows {
			v := c.Row(i)
			out[i] = cktype.Int256{v.Low.Low, v.Low.High, v.High.Low, v.High.High}
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColUInt256:
		out := make([]cktype.UInt256, rows)
		for i := range rows {
			v := c.Row(i)
			out[i] = cktype.UInt256{v.Low.Low, v.Low.High, v.High.Low, v.High.High}
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDecimal32:
		prec, scale := parseDecimalMeta(typeSQL, 9, 0)
		out := make([]cktype.Decimal, rows)
		for i := range rows {
			d, err := cktype.DecimalFromUnscaledInt64(int64(c.Row(i)), prec, scale)
			if err != nil {
				return nil, ckexec.NewDecodeError("", name, typeSQL, i, c.Row(i), err)
			}
			out[i] = d
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDecimal64:
		prec, scale := parseDecimalMeta(typeSQL, 18, 0)
		out := make([]cktype.Decimal, rows)
		for i := range rows {
			d, err := cktype.DecimalFromUnscaledInt64(int64(c.Row(i)), prec, scale)
			if err != nil {
				return nil, ckexec.NewDecodeError("", name, typeSQL, i, c.Row(i), err)
			}
			out[i] = d
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDecimal128:
		prec, scale := parseDecimalMeta(typeSQL, 38, 0)
		out := make([]cktype.Decimal, rows)
		for i := range rows {
			v := c.Row(i)
			d, err := cktype.DecimalFromUnscaledInt128(cktype.Int128{v.Low, v.High}, prec, scale)
			if err != nil {
				return nil, ckexec.NewDecodeError("", name, typeSQL, i, v, err)
			}
			out[i] = d
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColDecimal256:
		prec, scale := parseDecimalMeta(typeSQL, 76, 0)
		out := make([]cktype.Decimal, rows)
		for i := range rows {
			v := c.Row(i)
			d, err := cktype.DecimalFromUnscaledBigInt(int256ToSignedBigInt(proto.Int256(v)), prec, scale)
			if err != nil {
				return nil, ckexec.NewDecodeError("", name, typeSQL, i, v, err)
			}
			out[i] = d
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColIPv4:
		out := make([]netip.Addr, rows)
		for i := range rows {
			out[i] = c.Row(i).ToIP()
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColIPv6:
		out := make([]netip.Addr, rows)
		for i := range rows {
			out[i] = c.Row(i).ToIP()
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case *proto.ColEnum:
		return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(c.Values)}, nil
	case *proto.ColNothing:
		return &ckexec.MemColumn{ColInfo: info, Slice: make([]any, rows)}, nil
	default:
		return extractReflectColumn(name, typeSQL, col, rows)
	}
}

func extractReflectColumn(name, typeSQL string, col proto.Column, rows int) (*ckexec.MemColumn, error) {
	info := ckexec.ColumnInfo{Name: name, Type: typeSQL}
	rv := reflect.ValueOf(col)
	rowFn := rv.MethodByName("Row")
	if !rowFn.IsValid() || rowFn.Type().NumIn() != 1 || rowFn.Type().NumOut() != 1 {
		return nil, ckexec.NewDecodeError("", name, typeSQL, 0, nil, fmt.Errorf("chgo: unsupported proto column %T", col))
	}
	vals := make([]any, rows)
	innerType := unwrapTypeSQL(typeSQL)
	for i := range rows {
		cell := rowFn.Call([]reflect.Value{reflect.ValueOf(i)})[0].Interface()
		nv, err := normalizeProtoCell(cell, innerType)
		if err != nil {
			return nil, ckexec.NewDecodeError("", name, typeSQL, i, cell, err)
		}
		vals[i] = nv
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
}

func normalizeProtoCell(cell any, baseTypeSQL string) (any, error) {
	if cell == nil {
		return nil, nil
	}
	rv := reflect.ValueOf(cell)
	if rv.Kind() == reflect.Struct && rv.NumField() == 2 {
		fSet := rv.FieldByName("Set")
		fVal := rv.FieldByName("Value")
		if fSet.IsValid() && fSet.Kind() == reflect.Bool && fVal.IsValid() {
			if !fSet.Bool() {
				return nil, nil
			}
			return normalizeProtoCell(fVal.Interface(), baseTypeSQL)
		}
	}
	switch x := cell.(type) {
	case uuid.UUID:
		return cktype.UUID(x), nil
	case proto.Date:
		return cktype.Date(x), nil
	case proto.Date32:
		return cktype.Date32(x), nil
	case proto.Int128:
		return cktype.Int128{x.Low, x.High}, nil
	case proto.UInt128:
		return cktype.UInt128{x.Low, x.High}, nil
	case proto.Int256:
		return cktype.Int256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}, nil
	case proto.UInt256:
		return cktype.UInt256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}, nil
	case proto.Decimal32:
		prec, scale := parseDecimalMeta(baseTypeSQL, 9, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), prec, scale)
	case proto.Decimal64:
		prec, scale := parseDecimalMeta(baseTypeSQL, 18, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), prec, scale)
	case proto.Decimal128:
		prec, scale := parseDecimalMeta(baseTypeSQL, 38, 0)
		return cktype.DecimalFromUnscaledInt128(cktype.Int128{x.Low, x.High}, prec, scale)
	case proto.Decimal256:
		prec, scale := parseDecimalMeta(baseTypeSQL, 76, 0)
		return cktype.DecimalFromUnscaledBigInt(int256ToSignedBigInt(proto.Int256(x)), prec, scale)
	case proto.IPv4:
		return x.ToIP(), nil
	case proto.IPv6:
		return x.ToIP(), nil
	default:
		return cell, nil
	}
}

type stagedCol struct {
	slice   any
	ticks   []int64
	bytes   []byte
	offsets []uint32
}

type cmdKind uint8

const (
	cmdFlush cmdKind = iota + 1
	cmdCommit
	cmdAbort
)

type insertCmd struct {
	kind   cmdKind
	staged []stagedCol
	reply  chan error
}

type protoInsertSink struct {
	specs        []query.InsertColSpec
	cols         []proto.ColInput
	input        proto.Input
	staged       []stagedCol
	queryID      string
	obs          *ckexec.Observation
	tracker      *statsTracker
	streamCancel context.CancelFunc
	opCancel     context.CancelFunc

	reqCh      chan insertCmd
	doDone     chan struct{}
	doErr      error
	prevReply  chan error
	sentBlocks uint64
	sentRows   uint64
	sentBytes  uint64

	committed  bool
	aborted    bool
	closed     bool
	finishOnce sync.Once
}

func (s *protoInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("chgo: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	if slice == nil {
		return validationErr("insert", "chgo: nil column slice", nil)
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice {
		return validationErr("insert", fmt.Sprintf("chgo: expected slice, got %T", slice), nil)
	}
	cloned := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	reflect.Copy(cloned, rv)
	s.staged[colIdx] = stagedCol{slice: cloned.Interface()}
	return nil
}

func (s *protoInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("chgo: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = stagedCol{ticks: slices.Clone(ticks)}
	return nil
}

func (s *protoInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("chgo: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = stagedCol{bytes: slices.Clone(data), offsets: slices.Clone(offsets)}
	return nil
}

func (s *protoInsertSink) Reset() {
	clear(s.staged)
}

func (s *protoInsertSink) Flush(ctx context.Context) error {
	if s.closed || s.committed || s.aborted {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	if ctx != nil && ctx.Err() != nil {
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}
	rows, bytesEst, err := validateStaged(s.specs, s.staged)
	if err != nil {
		return err
	}
	if rows == 0 {
		return nil
	}
	snapshot := slices.Clone(s.staged)
	reply := make(chan error, 1)
	if err := s.sendCmd(ctx, insertCmd{kind: cmdFlush, staged: snapshot, reply: reply}); err != nil {
		s.finishObs(err)
		return err
	}
	s.sentRows += rows
	s.sentBytes += bytesEst
	clear(s.staged)
	return nil
}

func (s *protoInsertSink) Commit(ctx context.Context) error {
	if s.closed || s.aborted {
		return validationErr("insert", "chgo: sink already closed or aborted", nil)
	}
	if s.committed {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}
	rows, bytesEst, err := validateStaged(s.specs, s.staged)
	if err != nil {
		s.finishObs(err)
		return err
	}
	snapshot := slices.Clone(s.staged)
	reply := make(chan error, 1)
	if err := s.sendCmd(ctx, insertCmd{kind: cmdCommit, staged: snapshot, reply: reply}); err != nil {
		s.finishObs(err)
		return err
	}
	select {
	case <-s.doDone:
	case <-ctxDone(ctx):
		s.streamCancel()
		<-s.doDone
		mapped := mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
		s.finishObs(mapped)
		return mapped
	}
	if s.doErr != nil {
		mapped := mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, s.doErr)
		s.finishObs(mapped)
		return mapped
	}
	s.sentRows += rows
	s.sentBytes += bytesEst
	clear(s.staged)
	s.committed = true
	s.finishObs(nil)
	return nil
}

func (s *protoInsertSink) Abort(ctx context.Context) error {
	if s.aborted || s.committed {
		return nil
	}
	s.aborted = true
	clear(s.staged)

	reply := make(chan error, 1)
	var err error
	select {
	case s.reqCh <- insertCmd{kind: cmdAbort, reply: reply}:
		select {
		case err = <-reply:
		case <-s.doDone:
		}
	case <-s.doDone:
	default:
		s.streamCancel()
	}
	s.streamCancel()
	<-s.doDone

	if err == nil && s.doErr != nil && !errors.Is(s.doErr, context.Canceled) {
		err = mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, s.doErr)
	}
	s.finishObs(err)
	return err
}

func (s *protoInsertSink) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	if !s.committed && !s.aborted {
		err = s.Abort(context.Background())
	} else {
		s.streamCancel()
		<-s.doDone
	}
	s.finishObs(nil)
	s.opCancel()
	return err
}

func (s *protoInsertSink) sendCmd(ctx context.Context, cmd insertCmd) error {
	select {
	case s.reqCh <- cmd:
	case <-s.doDone:
		if s.doErr != nil {
			return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, s.doErr)
		}
		return validationErr("insert", "chgo: insert stream closed unexpectedly", nil)
	case <-ctxDone(ctx):
		s.streamCancel()
		<-s.doDone
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}

	select {
	case err := <-cmd.reply:
		return err
	case <-s.doDone:
		if s.doErr != nil {
			return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, s.doErr)
		}
		return nil
	case <-ctxDone(ctx):
		s.streamCancel()
		<-s.doDone
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, ctx.Err())
	}
}

func (s *protoInsertSink) onInput(ctx context.Context) error {
	if s.prevReply != nil {
		s.prevReply <- nil
		s.prevReply = nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case cmd := <-s.reqCh:
		switch cmd.kind {
		case cmdAbort:
			s.input.Reset()
			cmd.reply <- nil
			if s.sentBlocks == 0 {
				return io.EOF
			}
			return context.Canceled
		case cmdFlush:
			s.input.Reset()
			if err := s.encodeStaged(cmd.staged); err != nil {
				cmd.reply <- err
				return err
			}
			s.sentBlocks++
			s.prevReply = cmd.reply
			return nil
		case cmdCommit:
			s.input.Reset()
			if rows, _, _ := validateStaged(s.specs, cmd.staged); rows > 0 {
				if err := s.encodeStaged(cmd.staged); err != nil {
					cmd.reply <- err
					return err
				}
				s.sentBlocks++
			}
			cmd.reply <- nil
			return io.EOF
		default:
			err := validationErr("insert", "chgo: unknown insert command", nil)
			cmd.reply <- err
			return err
		}
	}
}

func (s *protoInsertSink) encodeStaged(staged []stagedCol) error {
	for i, st := range staged {
		if err := appendProtoInputCol(s.cols[i], s.specs[i].TypeSQL, st); err != nil {
			return mapDriverError("insert", s.queryID, ckexec.ExecutionStateNotSent, fmt.Errorf("column %q: %w", s.specs[i].Name, err))
		}
	}
	return nil
}

func (s *protoInsertSink) finishObs(err error) {
	s.finishOnce.Do(func() {
		s.obs.Finish(s.sentRows, s.sentBytes, false, s.tracker.snapshot(), err)
	})
}

func validateStaged(specs []query.InsertColSpec, staged []stagedCol) (uint64, uint64, error) {
	rowCount := -1
	var bytesEst uint64
	for i, st := range staged {
		n, b := stagedStats(st)
		bytesEst += b
		if n == 0 {
			continue
		}
		if rowCount < 0 {
			rowCount = n
		} else if n != rowCount {
			return 0, 0, validationErr("insert", fmt.Sprintf("chgo: column %q row count %d != %d", specs[i].Name, n, rowCount), nil)
		}
	}
	if rowCount <= 0 {
		return 0, 0, nil
	}
	return uint64(rowCount), bytesEst, nil
}

func stagedStats(st stagedCol) (int, uint64) {
	if st.ticks != nil {
		return len(st.ticks), uint64(len(st.ticks) * 8)
	}
	if st.offsets != nil {
		return len(st.offsets), uint64(len(st.bytes))
	}
	if st.slice != nil {
		rv := reflect.ValueOf(st.slice)
		return rv.Len(), estimateSliceBytes(rv)
	}
	return 0, 0
}

func buildProtoInput(specs []query.InsertColSpec) ([]proto.ColInput, proto.Input, error) {
	cols := make([]proto.ColInput, len(specs))
	input := make(proto.Input, len(specs))
	for i, spec := range specs {
		col, err := inferProtoColumn(proto.ColumnType(spec.TypeSQL))
		if err != nil {
			return nil, nil, fmt.Errorf("chgo: column %q (%s): %w", spec.Name, spec.TypeSQL, err)
		}
		cols[i] = col
		input[i] = proto.InputColumn{Name: spec.Name, Data: col}
	}
	return cols, input, nil
}

func inferProtoColumn(t proto.ColumnType) (proto.Column, error) {
	switch t {
	case proto.ColumnTypeBFloat16:
		return new(proto.ColBFloat16), nil
	case proto.ColumnTypeNullable.Sub(proto.ColumnTypeBFloat16):
		return new(proto.ColBFloat16).Nullable(), nil
	case proto.ColumnTypeArray.Sub(proto.ColumnTypeBFloat16):
		return new(proto.ColBFloat16).Array(), nil
	case proto.ColumnTypeLowCardinality.Sub(proto.ColumnTypeBFloat16):
		return new(proto.ColBFloat16).LowCardinality(), nil
	}
	auto := &proto.ColAuto{}
	if err := auto.Infer(t); err != nil {
		return nil, err
	}
	return auto.Data, nil
}

func appendProtoInputCol(col proto.ColInput, typeSQL string, st stagedCol) error {
	if st.ticks != nil {
		dt64, ok := col.(*proto.ColDateTime64)
		if !ok {
			return fmt.Errorf("AppendColumnTicks requires DateTime64 column, got %T", col)
		}
		for _, tk := range st.ticks {
			dt64.AppendRaw(proto.DateTime64(tk))
		}
		return nil
	}
	if st.offsets != nil {
		sc, ok := col.(*proto.ColStr)
		if !ok {
			return fmt.Errorf("AppendColumnBytes requires String column, got %T", col)
		}
		var prev uint32
		for _, off := range st.offsets {
			if off < prev || int(off) > len(st.bytes) {
				return fmt.Errorf("invalid packed string offset %d (prev=%d, len=%d)", off, prev, len(st.bytes))
			}
			sc.AppendBytes(st.bytes[prev:off])
			prev = off
		}
		return nil
	}
	if st.slice == nil {
		return nil
	}

	switch s := st.slice.(type) {
	case []int8:
		c, ok := col.(*proto.ColInt8)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []int16:
		c, ok := col.(*proto.ColInt16)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []int32:
		c, ok := col.(*proto.ColInt32)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []int64:
		c, ok := col.(*proto.ColInt64)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []uint8:
		c, ok := col.(*proto.ColUInt8)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []uint16:
		c, ok := col.(*proto.ColUInt16)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []uint32:
		c, ok := col.(*proto.ColUInt32)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []uint64:
		c, ok := col.(*proto.ColUInt64)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []float32:
		c, ok := col.(*proto.ColFloat32)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []float64:
		c, ok := col.(*proto.ColFloat64)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []bool:
		c, ok := col.(*proto.ColBool)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []string:
		return appendStringSlice(col, s)
	case [][]byte:
		c, ok := col.(*proto.ColBytes)
		if !ok {
			return typeMismatchErr(col, s)
		}
		c.AppendArr(s)
	case []cktype.BFloat16:
		c, ok := col.(*proto.ColBFloat16)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, v := range s {
			*c = append(*c, v.Bits())
		}
	case []cktype.UUID:
		c, ok := col.(*proto.ColUUID)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, u := range s {
			c.Append(uuid.UUID(u))
		}
	case []cktype.Date:
		c, ok := col.(*proto.ColDate)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, d := range s {
			*c = append(*c, proto.Date(d))
		}
	case []cktype.Date32:
		c, ok := col.(*proto.ColDate32)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, d := range s {
			*c = append(*c, proto.Date32(d))
		}
	case []time.Time:
		return appendTimeSlice(col, s)
	case []cktype.DateTime64:
		c, ok := col.(*proto.ColDateTime64)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, dt := range s {
			c.AppendRaw(proto.DateTime64(dt.Ticks()))
		}
	case []cktype.Ticks64:
		c, ok := col.(*proto.ColDateTime64)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, tk := range s {
			c.AppendRaw(proto.DateTime64(tk.Ticks))
		}
	case []cktype.Int128:
		c, ok := col.(*proto.ColInt128)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, v := range s {
			c.Append(proto.Int128{Low: v[0], High: v[1]})
		}
	case []cktype.UInt128:
		c, ok := col.(*proto.ColUInt128)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, v := range s {
			c.Append(proto.UInt128{Low: v[0], High: v[1]})
		}
	case []cktype.Int256:
		c, ok := col.(*proto.ColInt256)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, v := range s {
			c.Append(proto.Int256{Low: proto.UInt128{Low: v[0], High: v[1]}, High: proto.UInt128{Low: v[2], High: v[3]}})
		}
	case []cktype.UInt256:
		c, ok := col.(*proto.ColUInt256)
		if !ok {
			return typeMismatchErr(col, s)
		}
		for _, v := range s {
			c.Append(proto.UInt256{Low: proto.UInt128{Low: v[0], High: v[1]}, High: proto.UInt128{Low: v[2], High: v[3]}})
		}
	case []cktype.Decimal:
		return appendDecimalSlice(col, typeSQL, s)
	case []netip.Addr:
		return appendIPSlice(col, s)
	default:
		return appendReflectSlice(col, typeSQL, st.slice)
	}
	return nil
}

func appendStringSlice(col proto.ColInput, s []string) error {
	switch c := col.(type) {
	case *proto.ColStr:
		c.AppendArr(s)
		return nil
	case *proto.ColFixedStr:
		for _, v := range s {
			c.Append([]byte(v))
		}
		return nil
	case *proto.ColEnum:
		c.AppendArr(s)
		return nil
	case *proto.ColLowCardinality[string]:
		c.AppendArr(s)
		return nil
	default:
		return typeMismatchErr(col, s)
	}
}

func appendTimeSlice(col proto.ColInput, s []time.Time) error {
	switch c := col.(type) {
	case *proto.ColDateTime:
		c.AppendArr(s)
		return nil
	case *proto.ColDateTime64:
		c.AppendArr(s)
		return nil
	default:
		return typeMismatchErr(col, s)
	}
}

func appendIPSlice(col proto.ColInput, s []netip.Addr) error {
	switch c := col.(type) {
	case *proto.ColIPv4:
		for _, a := range s {
			if !a.Is4() {
				return fmt.Errorf("expected IPv4 address, got %v", a)
			}
			c.Append(proto.ToIPv4(a))
		}
		return nil
	case *proto.ColIPv6:
		for _, a := range s {
			c.Append(proto.ToIPv6(a))
		}
		return nil
	default:
		return typeMismatchErr(col, s)
	}
}

func appendDecimalSlice(col proto.ColInput, typeSQL string, s []cktype.Decimal) error {
	prec, scale := parseDecimalMeta(typeSQL, 38, 0)
	spec, err := cktype.NewDecimalSpec(prec, scale)
	if err != nil {
		return err
	}
	var buf [32]byte
	for i, d := range s {
		raw, err := spec.AppendBinary(buf[:0], d)
		if err != nil {
			return fmt.Errorf("row %d: %w", i, err)
		}
		if err := appendDecimalBinary(col, raw); err != nil {
			return fmt.Errorf("row %d: %w", i, err)
		}
	}
	return nil
}

func appendDecimalBinary(col proto.ColInput, raw []byte) error {
	switch c := col.(type) {
	case *proto.ColDecimal32:
		if len(raw) != 4 {
			return fmt.Errorf("expected 4-byte Decimal32, got %d", len(raw))
		}
		c.Append(proto.Decimal32(int32(binary.LittleEndian.Uint32(raw))))
	case *proto.ColDecimal64:
		if len(raw) != 8 {
			return fmt.Errorf("expected 8-byte Decimal64, got %d", len(raw))
		}
		c.Append(proto.Decimal64(int64(binary.LittleEndian.Uint64(raw))))
	case *proto.ColDecimal128:
		if len(raw) != 16 {
			return fmt.Errorf("expected 16-byte Decimal128, got %d", len(raw))
		}
		c.Append(proto.Decimal128{
			Low:  binary.LittleEndian.Uint64(raw[0:8]),
			High: binary.LittleEndian.Uint64(raw[8:16]),
		})
	case *proto.ColDecimal256:
		if len(raw) != 32 {
			return fmt.Errorf("expected 32-byte Decimal256, got %d", len(raw))
		}
		c.Append(proto.Decimal256{
			Low:  proto.UInt128{Low: binary.LittleEndian.Uint64(raw[0:8]), High: binary.LittleEndian.Uint64(raw[8:16])},
			High: proto.UInt128{Low: binary.LittleEndian.Uint64(raw[16:24]), High: binary.LittleEndian.Uint64(raw[24:32])},
		})
	default:
		return fmt.Errorf("expected Decimal proto column, got %T", col)
	}
	return nil
}

func appendReflectSlice(col proto.ColInput, typeSQL string, slice any) error {
	rv := reflect.ValueOf(slice)
	if !strings.HasPrefix(typeSQL, "Nullable(") {
		return typeMismatchErr(col, slice)
	}
	colVal := reflect.ValueOf(col)
	if colVal.Kind() != reflect.Pointer {
		return typeMismatchErr(col, slice)
	}
	elem := colVal.Elem()
	nullsField := elem.FieldByName("Nulls")
	valuesField := elem.FieldByName("Values")
	if !nullsField.IsValid() || !valuesField.IsValid() {
		return typeMismatchErr(col, slice)
	}
	nulls, ok := nullsField.Addr().Interface().(*proto.ColUInt8)
	if !ok {
		return typeMismatchErr(col, slice)
	}
	innerCol, ok := valuesField.Interface().(proto.ColInput)
	if !ok {
		return typeMismatchErr(col, slice)
	}
	innerSQL := unwrapTypeSQL(typeSQL)
	n := rv.Len()
	for i := range n {
		val, isNull := unwrapNullableOrOption(rv.Index(i).Interface())
		if isNull {
			nulls.Append(1)
			if err := appendZeroRow(innerCol); err != nil {
				return err
			}
			continue
		}
		nulls.Append(0)
		oneSlice := reflect.MakeSlice(reflect.SliceOf(reflect.TypeOf(val)), 1, 1)
		oneSlice.Index(0).Set(reflect.ValueOf(val))
		if err := appendProtoInputCol(innerCol, innerSQL, stagedCol{slice: oneSlice.Interface()}); err != nil {
			return err
		}
	}
	return nil
}

func appendZeroRow(col proto.ColInput) error {
	switch c := col.(type) {
	case *proto.ColInt8:
		c.Append(0)
	case *proto.ColInt16:
		c.Append(0)
	case *proto.ColInt32:
		c.Append(0)
	case *proto.ColInt64:
		c.Append(0)
	case *proto.ColUInt8:
		c.Append(0)
	case *proto.ColUInt16:
		c.Append(0)
	case *proto.ColUInt32:
		c.Append(0)
	case *proto.ColUInt64:
		c.Append(0)
	case *proto.ColFloat32:
		c.Append(0)
	case *proto.ColFloat64:
		c.Append(0)
	case *proto.ColBool:
		c.Append(false)
	case *proto.ColStr:
		c.Append("")
	case *proto.ColUUID:
		c.Append(uuid.UUID{})
	case *proto.ColDate:
		*c = append(*c, 0)
	case *proto.ColDate32:
		*c = append(*c, 0)
	case *proto.ColDateTime:
		c.Append(time.Unix(0, 0).UTC())
	case *proto.ColDateTime64:
		c.AppendRaw(0)
	case *proto.ColDecimal32:
		c.Append(0)
	case *proto.ColDecimal64:
		c.Append(0)
	case *proto.ColDecimal128:
		c.Append(proto.Decimal128{})
	case *proto.ColDecimal256:
		c.Append(proto.Decimal256{})
	default:
		return fmt.Errorf("chgo: unsupported nullable inner column %T", col)
	}
	return nil
}

func unwrapNullableOrOption(v any) (any, bool) {
	switch x := v.(type) {
	case interface {
		IsPresent() bool
		IsNull() bool
		AnyValue() (any, bool)
	}:
		if !x.IsPresent() || x.IsNull() {
			return nil, true
		}
		inner, _ := x.AnyValue()
		return inner, false
	case interface {
		AnyValue() (any, bool)
	}:
		inner, ok := x.AnyValue()
		return inner, !ok
	default:
		return v, v == nil
	}
}

func typeMismatchErr(col proto.ColInput, slice any) error {
	return fmt.Errorf("chgo: cannot append %T into proto column %T (%s)", slice, col, col.Type())
}

func unwrapTypeSQL(typeSQL string) string {
	for {
		switch {
		case strings.HasPrefix(typeSQL, "Nullable(") && strings.HasSuffix(typeSQL, ")"):
			typeSQL = typeSQL[len("Nullable(") : len(typeSQL)-1]
		case strings.HasPrefix(typeSQL, "LowCardinality(") && strings.HasSuffix(typeSQL, ")"):
			typeSQL = typeSQL[len("LowCardinality(") : len(typeSQL)-1]
		default:
			return typeSQL
		}
	}
}

func parseDecimalMeta(typeSQL string, defPrec, defScale uint8) (uint8, uint8) {
	base := unwrapTypeSQL(typeSQL)
	switch {
	case strings.HasPrefix(base, "Decimal32("):
		if s, ok := parseSingleUint8(base[len("Decimal32(") : len(base)-1]); ok {
			return 9, s
		}
	case strings.HasPrefix(base, "Decimal64("):
		if s, ok := parseSingleUint8(base[len("Decimal64(") : len(base)-1]); ok {
			return 18, s
		}
	case strings.HasPrefix(base, "Decimal128("):
		if s, ok := parseSingleUint8(base[len("Decimal128(") : len(base)-1]); ok {
			return 38, s
		}
	case strings.HasPrefix(base, "Decimal256("):
		if s, ok := parseSingleUint8(base[len("Decimal256(") : len(base)-1]); ok {
			return 76, s
		}
	case strings.HasPrefix(base, "Decimal(") && strings.HasSuffix(base, ")"):
		inner := base[len("Decimal(") : len(base)-1]
		pStr, sStr, ok := strings.Cut(inner, ",")
		if ok {
			p, okP := parseSingleUint8(pStr)
			sc, okS := parseSingleUint8(sStr)
			if okP && okS {
				return p, sc
			}
		}
	}
	return defPrec, defScale
}

func parseSingleUint8(s string) (uint8, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 8)
	return uint8(n), err == nil
}

func int256ToSignedBigInt(v proto.Int256) *big.Int {
	var raw [32]byte
	binary.BigEndian.PutUint64(raw[0:8], v.High.High)
	binary.BigEndian.PutUint64(raw[8:16], v.High.Low)
	binary.BigEndian.PutUint64(raw[16:24], v.Low.High)
	binary.BigEndian.PutUint64(raw[24:32], v.Low.Low)
	neg := raw[0]&0x80 != 0
	if !neg {
		return new(big.Int).SetBytes(raw[:])
	}
	var inv [32]byte
	for i := range raw {
		inv[i] = ^raw[i]
	}
	out := new(big.Int).SetBytes(inv[:])
	out.Add(out, big.NewInt(1))
	return out.Neg(out)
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

func estimateBlockBytes(blk ckexec.ColumnBlock) uint64 {
	cols := blk.Columns()
	var total uint64
	for i := range cols {
		cd, err := blk.Column(i)
		if err != nil {
			continue
		}
		if data, _, ok := cd.RawBytes(); ok {
			total += uint64(len(data))
			continue
		}
		if sl := cd.RawSlice(); sl != nil {
			total += estimateSliceBytes(reflect.ValueOf(sl))
		}
	}
	return total
}

func ctxDone(ctx context.Context) <-chan struct{} {
	if ctx == nil {
		return nil
	}
	return ctx.Done()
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
	if ex, ok := ch.AsException(err); ok && ex != nil {
		return &ckexec.Error{
			Kind:           ckexec.ErrorKindRequestFailed,
			ExecutionState: ckexec.ExecutionStateRejected,
			Operation:      op,
			QueryID:        queryID,
			ClickHouseCode: int(ex.Code),
			ClickHouseName: ex.Name,
			Message:        ex.Message,
			Exception: &ckexec.ServerException{
				Code:    int(ex.Code),
				Name:    ex.Name,
				Message: ex.Message,
				Stack:   ex.Stack,
			},
			Cause: err,
		}
	}
	e := ckexec.NewError(ckexec.ErrorKindRequestFailed, defaultState, err.Error(), err)
	e.Operation, e.QueryID = op, queryID
	return e
}
