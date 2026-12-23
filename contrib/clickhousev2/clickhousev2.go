// Package clickhousev2 adapts github.com/ClickHouse/clickhouse-go/v2 (driver.Conn)
// to go-ckom's Layer 4 ckexec.Executor and ckexec.BatchExecutor contracts.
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
	driverCapabilities = ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapStreaming |
		ckexec.CapColumnarBatch | ckexec.CapJSON | ckexec.CapVariant | ckexec.CapDynamic | ckexec.CapQBit
	defaultBlockSize = 1024
)

var (
	fieldDumpEscapes = map[byte]byte{'\\': '\\', '\'': '\'', 'n': '\n', 'r': '\r', 't': '\t', '0': 0}
	cktypePkgPath    = reflect.TypeFor[cktype.Decimal]().PkgPath()
	netipAddrType    = reflect.TypeFor[netip.Addr]()
	anyValuerType    = reflect.TypeFor[interface{ AnyValue() (any, bool) }]()
)

// WireCall holds a SQL statement paired with validated clickhouse-go/v2 parameters and settings.
type WireCall struct {
	Statement string
	Params    clickhouse.Parameters
	Settings  clickhouse.Settings
}

// Context applies WireCall's cloned parameters and settings onto ctx via clickhouse.Context.
func (w WireCall) Context(ctx context.Context) context.Context {
	ctx = cmp.Or(ctx, context.Background())
	if len(w.Params) == 0 && len(w.Settings) == 0 {
		return ctx
	}
	var opts []clickhouse.QueryOption
	if len(w.Params) > 0 {
		opts = append(opts, clickhouse.WithParameters(maps.Clone(w.Params)))
	}
	if len(w.Settings) > 0 {
		opts = append(opts, clickhouse.WithSettings(maps.Clone(w.Settings)))
	}
	return clickhouse.Context(ctx, opts...)
}

// BuildWireCall converts plan into validated clickhouse.Parameters and clickhouse.Settings.
func BuildWireCall(plan query.CompiledPlan) (WireCall, error) {
	if strings.TrimSpace(plan.Statement) == "" {
		return WireCall{}, validationErr("build_wire_call", "clickhousev2.BuildWireCall: empty statement", nil)
	}
	var params clickhouse.Parameters
	for _, p := range plan.OrderedParams {
		if !validKeyName(p.Name) {
			return WireCall{}, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: invalid parameter name %q", p.Name), nil)
		}
		val, err := decodeParamValue(p)
		if err != nil {
			return WireCall{}, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: parameter %q: %v", p.Name, err), err)
		}
		if params == nil {
			params = make(clickhouse.Parameters, len(plan.OrderedParams))
		} else if prev, dup := params[p.Name]; dup && prev != val {
			return WireCall{}, validationErr("build_wire_call", fmt.Sprintf("clickhousev2: conflicting duplicate parameter %q", p.Name), nil)
		}
		params[p.Name] = val
	}
	settings, err := mergeSettings("build_wire_call", nil, nil, plan.EffectiveSettings())
	if err != nil {
		return WireCall{}, err
	}
	return WireCall{Statement: plan.Statement, Params: params, Settings: settings}, nil
}

func decodeParamValue(p query.BoundParam) (string, error) {
	switch {
	case strings.EqualFold(p.TypeSQL, "Identifier"):
		ident := cmp.Or(p.NativeText, p.HTTPText)
		if ident == "" || strings.ContainsAny(ident, "\x00\n\r\t'`\";\\") {
			return "", fmt.Errorf("invalid Identifier %q", ident)
		}
		return ident, nil
	case p.NativeText != "":
		s := p.NativeText
		if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
			return "", fmt.Errorf("malformed native parameter framing %q", s)
		}
		var b strings.Builder
		b.Grow(len(s) - 2)
		for i := 1; i < len(s)-1; i++ {
			switch c := s[i]; c {
			case '\'':
				return "", errors.New("unescaped single quote inside native parameter")
			case '\\':
				if i++; i >= len(s)-1 || (fieldDumpEscapes[s[i]] == 0 && s[i] != '0') {
					return "", errors.New("invalid escape sequence in native parameter")
				}
				b.WriteByte(fieldDumpEscapes[s[i]])
			case 0, '\n', '\r', '\t':
				return "", fmt.Errorf("unescaped control byte 0x%02x in native parameter", c)
			default:
				b.WriteByte(c)
			}
		}
		return b.String(), nil
	case p.HTTPText != "":
		if strings.ContainsAny(p.HTTPText, "\x00\n\r\t") {
			return "", errors.New("raw control characters in HTTPText")
		}
		return p.HTTPText, nil
	case p.Value == "":
		return "", nil
	default:
		return "", errors.New("missing encoded NativeText/HTTPText")
	}
}

func mergeSettings(op string, base, spec []query.SettingKV, mapsIn ...map[string]any) (clickhouse.Settings, error) {
	merged := map[string]any{}
	for _, kvs := range [2][]query.SettingKV{base, spec} {
		for _, kv := range kvs {
			merged[kv.Key] = kv.Value
		}
	}
	for _, m := range mapsIn {
		maps.Copy(merged, m)
	}
	if len(merged) == 0 {
		return nil, nil
	}
	for k := range merged {
		if !validKeyName(k) {
			return nil, validationErr(op, fmt.Sprintf("clickhousev2: invalid setting key %q", k), nil)
		}
	}
	return clickhouse.Settings(merged), nil
}

func validKeyName(k string) bool {
	return k != "" && !strings.ContainsFunc(k, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '.'
	})
}

// Option configures a wrapped clickhousev2.Driver.
type Option func(*config)

type config struct {
	database, serverAddr  string
	serverPort, blockSize int
	settings              []query.SettingKV
	timeout               time.Duration
	plugins               []ckexec.QueryPlugin
	prepareBatchOpts      []driver.PrepareBatchOption
}

// WithDatabase sets the default database reported in QueryPlugin telemetry.
func WithDatabase(db string) Option { return func(c *config) { c.database = db } }

// WithServerAddress sets the peer address and port reported in QueryPlugin telemetry.
func WithServerAddress(host string, port int) Option {
	return func(c *config) { c.serverAddr, c.serverPort = host, port }
}

// WithSettings attaches default ClickHouse settings merged onto every operation.
func WithSettings(kvs ...query.SettingKV) Option {
	return func(c *config) { c.settings = append(c.settings, kvs...) }
}

// WithBlockSize configures the maximum number of rows per MemBlock emitted by QueryBlocks.
func WithBlockSize(rows int) Option {
	if rows <= 0 {
		return nil
	}
	return func(c *config) { c.blockSize = rows }
}

// WithTimeout sets the default per-operation timeout unless overridden by ckexec.WithTimeout.
func WithTimeout(d time.Duration) Option {
	if d <= 0 {
		return nil
	}
	return func(c *config) { c.timeout = d }
}

// WithPlugins registers Layer 4 QueryPlugins.
func WithPlugins(plugins ...ckexec.QueryPlugin) Option {
	filtered := slices.DeleteFunc(slices.Clone(plugins), func(p ckexec.QueryPlugin) bool { return p == nil })
	return func(c *config) { c.plugins = append(c.plugins, filtered...) }
}

// WithLogger enables structured slog telemetry.
func WithLogger(logger *slog.Logger) Option {
	if logger == nil {
		return nil
	}
	return WithPlugins(ckexec.NewSlogPlugin(logger))
}

// WithPrepareBatchOptions configures driver.PrepareBatchOption flags passed to conn.PrepareBatch.
func WithPrepareBatchOptions(opts ...driver.PrepareBatchOption) Option {
	return func(c *config) { c.prepareBatchOpts = append(c.prepareBatchOpts, opts...) }
}

// Driver wraps a clickhouse-go/v2 driver.Conn and implements ckexec.Executor and ckexec.BatchExecutor.
type Driver struct {
	conn driver.Conn
	cfg  config
}

var _ ckexec.Executor = (*Driver)(nil)
var _ ckexec.BatchExecutor = (*Driver)(nil)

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

type opState struct {
	wireCtx context.Context
	execCfg ckexec.ExecConfig
	obs     *ckexec.Observation
	tracker *statsTracker
	cancel  context.CancelFunc
}

func (st *opState) fail(mode string, err error) error {
	mapped := mapDriverError(mode, st.execCfg.QueryID, ckexec.ExecutionStateUnknown, err)
	st.obs.Finish(0, 0, false, st.tracker.snapshot(), mapped)
	st.cancel()
	return mapped
}

func (d *Driver) startOp(ctx context.Context, mode, db, table, format, stmt string, reqCaps query.DriverCapabilities, plan *query.CompiledPlan, specSettings []query.SettingKV, opts []ckexec.ExecOption) (*opState, error) {
	if ctx == nil || d == nil || d.conn == nil {
		return nil, validationErr(mode, "clickhousev2: nil context or wrapped driver.Conn", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, mapDriverError(mode, "", ckexec.ExecutionStateNotSent, err)
	}
	if err := ckexec.CheckCapabilities(reqCaps, d.Capabilities()); err != nil {
		return nil, err
	}
	op := "INSERT"
	var params clickhouse.Parameters
	var planSettings map[string]any
	if plan != nil {
		wc, err := BuildWireCall(*plan)
		if err != nil {
			return nil, err
		}
		stmt, params, planSettings = wc.Statement, wc.Params, wc.Settings
		verb, _, _ := strings.Cut(strings.TrimSpace(stmt), " ")
		op = strings.ToUpper(cmp.Or(verb, mode))
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	merged, err := mergeSettings("settings", d.cfg.settings, specSettings, planSettings, execCfg.Settings)
	if err != nil {
		return nil, err
	}
	timeout := cmp.Or(execCfg.Timeout, d.cfg.timeout)
	var opCtx context.Context
	var cancel context.CancelFunc
	if timeout > 0 {
		opCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		opCtx, cancel = context.WithCancel(ctx)
	}
	tracker := &statsTracker{userProgress: execCfg.OnProgress, userProfile: execCfg.OnProfileInfo}
	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, stmt, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: op, Transport: "clickhousev2", Mode: mode, QueryID: execCfg.QueryID, Database: db, Table: table, ServerAddress: d.cfg.serverAddr, ServerPort: d.cfg.serverPort, Format: format, RequestTimeout: timeout}
	})
	qOpts := []clickhouse.QueryOption{clickhouse.WithProgress(tracker.onProgress), clickhouse.WithProfileInfo(tracker.onProfileInfo)}
	if len(params) > 0 {
		qOpts = append(qOpts, clickhouse.WithParameters(maps.Clone(params)))
	}
	if len(merged) > 0 {
		qOpts = append(qOpts, clickhouse.WithSettings(merged))
	}
	if execCfg.QueryID != "" {
		qOpts = append(qOpts, clickhouse.WithQueryID(execCfg.QueryID))
	}
	if execCfg.QuotaKey != "" {
		qOpts = append(qOpts, clickhouse.WithQuotaKey(execCfg.QuotaKey))
	}
	if tc, ok := ckexec.TraceFromContext(obsCtx); ok {
		ts, _ := trace.ParseTraceState(tc.TraceState)
		if sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID(tc.TraceID), SpanID: trace.SpanID(tc.SpanID), TraceFlags: trace.TraceFlags(tc.TraceFlags), TraceState: ts}); sc.IsValid() {
			qOpts = append(qOpts, clickhouse.WithSpan(sc))
		}
	}
	return &opState{wireCtx: clickhouse.Context(obsCtx, qOpts...), execCfg: execCfg, obs: obs, tracker: tracker, cancel: cancel}, nil
}

// QueryBlocks executes plan via conn.Query and streams columnar MemBlocks.
func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	st, err := d.startOp(ctx, "query", d.cfg.database, "", "Native", "", plan.RequiredCaps, &plan, nil, opts)
	if err != nil {
		return nil, err
	}
	rows, err := d.conn.Query(st.wireCtx, plan.Statement)
	if err != nil {
		return nil, st.fail("query", err)
	}
	return &rowsBlockStream{rows: rows, projections: plan.Projections, withTotals: plan.WithTotals, blockSize: d.cfg.blockSize, queryID: st.execCfg.QueryID, obs: st.obs, tracker: st.tracker, cancel: st.cancel}, nil
}

// ExecPlan executes a non-row-returning plan via conn.Exec.
func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	st, err := d.startOp(ctx, "exec", d.cfg.database, "", "", "", plan.RequiredCaps, &plan, nil, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer st.cancel()
	err = mapDriverError("exec", st.execCfg.QueryID, ckexec.ExecutionStateUnknown, d.conn.Exec(st.wireCtx, plan.Statement))
	stats := st.tracker.snapshot()
	st.obs.Finish(0, 0, false, stats, err)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	return ckexec.ExecSummary{QueryID: st.execCfg.QueryID, Stats: stats}, nil
}

// OpenInsert prepares a streaming columnar batch insert via conn.PrepareBatch.
func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, validationErr("insert", "clickhousev2.OpenInsert: empty InsertSpec statement", nil)
	}
	st, err := d.startOp(ctx, "insert", cmp.Or(spec.Database, d.cfg.database), spec.Table, "Native", spec.Statement, spec.RequiredCaps, nil, spec.Settings, opts)
	if err != nil {
		return nil, err
	}
	batch, err := d.conn.PrepareBatch(st.wireCtx, spec.Statement, d.cfg.prepareBatchOpts...)
	if err != nil {
		return nil, st.fail("insert", err)
	}
	return &batchSink{batch: batch, cols: slices.Clone(spec.Columns), queryID: st.execCfg.QueryID, obs: st.obs, tracker: st.tracker, cancel: st.cancel, staged: make([]any, len(spec.Columns))}, nil
}

type statsTracker struct {
	mu           sync.Mutex
	stats        ckexec.QueryStats
	userProgress func(ckexec.Progress)
	userProfile  func(ckexec.ProfileInfo)
}

func (s *statsTracker) onProgress(p *clickhouse.Progress) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.stats.ReadRows, s.stats.ReadBytes, s.stats.Elapsed = s.stats.ReadRows+p.Rows, s.stats.ReadBytes+p.Bytes, max(s.stats.Elapsed, p.Elapsed)
	s.mu.Unlock()
	if s.userProgress != nil {
		s.userProgress(ckexec.Progress{Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows, WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: p.Elapsed})
	}
}
func (s *statsTracker) onProfileInfo(p *clickhouse.ProfileInfo) {
	if p == nil {
		return
	}
	s.mu.Lock()
	s.stats.BlocksRead, s.stats.Rows = s.stats.BlocksRead+p.Blocks, max(s.stats.Rows, p.Rows)
	if p.CalculatedRowsBeforeLimit {
		s.stats.HasRowsBeforeLimit, s.stats.RowsBeforeLimitAtLeast = true, p.RowsBeforeLimit
	}
	s.mu.Unlock()
	if s.userProfile != nil {
		s.userProfile(ckexec.ProfileInfo{Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes, AppliedLimit: p.AppliedLimit, RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit})
	}
}
func (s *statsTracker) snapshot() ckexec.QueryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

type rowsBlockStream struct {
	rows                  driver.Rows
	projections           []query.ProjectionMeta
	withTotals, eof       bool
	blockSize             int
	queryID               string
	obs                   *ckexec.Observation
	tracker               *statsTracker
	cancel                context.CancelFunc
	colInfo               []ckexec.ColumnInfo
	scanTypes             []reflect.Type
	totals                ckexec.ColumnBlock
	totalRows, totalBytes uint64
	termErr               error
	closeOnce             sync.Once
}

func (s *rowsBlockStream) fail(op string, state ckexec.ExecutionState, err error) error {
	s.termErr = mapDriverError(op, s.queryID, state, err)
	return s.termErr
}
func (s *rowsBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}
func (*rowsBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *rowsBlockStream) Stats() ckexec.QueryStats           { return s.tracker.snapshot() }
func (s *rowsBlockStream) initSchema() {
	if len(s.colInfo) > 0 {
		return
	}
	colTypes, colNames := s.rows.ColumnTypes(), s.rows.Columns()
	n := max(len(colNames), len(colTypes))
	s.colInfo, s.scanTypes = make([]ckexec.ColumnInfo, n), make([]reflect.Type, n)
	for i := range n {
		var name, dbType string
		if i < len(colNames) {
			name = colNames[i]
		}
		if i < len(colTypes) && colTypes[i] != nil {
			name, dbType, s.scanTypes[i] = cmp.Or(name, colTypes[i].Name()), colTypes[i].DatabaseTypeName(), colTypes[i].ScanType()
		} else if i < len(s.projections) {
			dbType = s.projections[i].TypeSQL
		}
		s.colInfo[i] = ckexec.ColumnInfo{Name: name, Type: dbType}
	}
}

func (s *rowsBlockStream) scanInto(scan func(...any) error, cols [][]any) (uint64, error) {
	dests := make([]any, len(cols))
	for i := range dests {
		if s.scanTypes[i] != nil {
			dests[i] = reflect.New(s.scanTypes[i]).Interface()
		} else {
			dests[i] = new(any)
		}
	}
	if err := scan(dests...); err != nil {
		return 0, err
	}
	var bytes uint64
	for i, d := range dests {
		raw := reflect.ValueOf(d).Elem().Interface()
		nv, err := normalizeScannedCell(raw, s.colInfo[i].Type)
		if err != nil {
			return 0, ckexec.NewDecodeError("", s.colInfo[i].Name, s.colInfo[i].Type, len(cols[i]), raw, err)
		}
		cols[i] = append(cols[i], nv)
		bytes += estimateBytes(nv)
	}
	return bytes, nil
}

func (s *rowsBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	ctx = cmp.Or(ctx, context.Background())
	var colBuffers [][]any
	rowCount, bytesAccum := 0, uint64(0)
	for rowCount < s.blockSize {
		if err := ctx.Err(); err != nil {
			return nil, s.fail("query", ckexec.ExecutionStateUnknown, err)
		}
		if !s.rows.Next() {
			s.eof = true
			if err := s.rows.Err(); err != nil {
				return nil, s.fail("query", ckexec.ExecutionStateUnknown, err)
			}
			if err := s.captureTotals(); err != nil {
				return nil, err
			}
			break
		}
		s.initSchema()
		if colBuffers == nil {
			colBuffers = make([][]any, len(s.colInfo))
		}
		b, err := s.scanInto(s.rows.Scan, colBuffers)
		if err != nil {
			return nil, s.fail("decode", ckexec.ExecutionStateRejected, err)
		}
		bytesAccum, rowCount = bytesAccum+b, rowCount+1
	}
	if rowCount == 0 {
		return nil, io.EOF
	}
	s.totalRows, s.totalBytes = s.totalRows+uint64(rowCount), s.totalBytes+bytesAccum
	s.tracker.mu.Lock()
	s.tracker.stats.Rows += uint64(rowCount)
	s.tracker.mu.Unlock()
	return s.buildBlock(colBuffers, rowCount), nil
}
func (s *rowsBlockStream) captureTotals() error {
	s.initSchema()
	if s.totals != nil || len(s.colInfo) == 0 {
		return nil
	}
	cols := make([][]any, len(s.colInfo))
	if _, err := s.scanInto(s.rows.Totals, cols); err != nil {
		if !errors.Is(err, sql.ErrNoRows) && s.withTotals {
			return s.fail("totals", ckexec.ExecutionStateUnknown, err)
		}
		return nil
	}
	s.totals = s.buildBlock(cols, 1)
	return nil
}
func (s *rowsBlockStream) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		if s.rows != nil {
			closeErr = s.rows.Close()
		}
		if s.termErr == nil && closeErr != nil {
			closeErr = s.fail("query", ckexec.ExecutionStateUnknown, closeErr)
		}
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.snapshot(), s.termErr)
		s.cancel()
	})
	return closeErr
}
func (s *rowsBlockStream) buildBlock(colBuffers [][]any, rowCount int) *ckexec.MemBlock {
	cols := make([]*ckexec.MemColumn, len(s.colInfo))
	for i, info := range s.colInfo {
		sl, rawBytes, offs := packTypedSlice(colBuffers[i])
		cols[i] = &ckexec.MemColumn{ColInfo: info, Slice: sl, Bytes: rawBytes, Offsets: offs}
	}
	return &ckexec.MemBlock{RowCount: rowCount, Cols: cols}
}
func packTypedSlice(vals []any) (any, []byte, []uint32) {
	if len(vals) == 0 || vals[0] == nil {
		return vals, nil, nil
	}
	t := reflect.TypeOf(vals[0])
	sv := reflect.MakeSlice(reflect.SliceOf(t), len(vals), len(vals))
	for i, v := range vals {
		if v == nil || reflect.TypeOf(v) != t {
			return vals, nil, nil
		}
		sv.Index(i).Set(reflect.ValueOf(v))
	}
	if ss, ok := sv.Interface().([]string); ok {
		data, offs := ckexec.PackStrings(ss)
		return ss, data, offs
	}
	return sv.Interface(), nil, nil
}
func normalizeScannedCell(v any, dbType string) (any, error) {
	for rv := reflect.ValueOf(v); v != nil && rv.Kind() == reflect.Pointer; rv = reflect.ValueOf(v) {
		if rv.IsNil() {
			return nil, nil
		}
		v = rv.Elem().Interface()
	}
	switch x := v.(type) {
	case decimal.Decimal:
		return cktype.ParseDecimal(x.String())
	case uuid.UUID:
		return cktype.UUID(x), nil
	case big.Int:
		switch unwrapNullable(dbType) {
		case "Int128":
			return cktype.Int128FromBigInt(&x)
		case "UInt128":
			return cktype.UInt128FromBigInt(&x)
		case "Int256":
			return cktype.Int256FromBigInt(&x)
		case "UInt256":
			return cktype.UInt256FromBigInt(&x)
		}
		return new(big.Int).Set(&x), nil
	}
	return v, nil
}
func unwrapNullable(s string) string {
	for _, p := range [...]string{"LowCardinality(", "Nullable("} {
		if inner, ok := strings.CutPrefix(s, p); ok && strings.HasSuffix(inner, ")") {
			return unwrapNullable(inner[:len(inner)-1])
		}
	}
	return s
}

const (
	sinkOpen uint8 = iota
	sinkCommitted
	sinkAborted
	sinkClosed
)

type batchSink struct {
	batch               driver.Batch
	cols                []query.InsertColSpec
	queryID             string
	obs                 *ckexec.Observation
	tracker             *statsTracker
	cancel              context.CancelFunc
	staged              []any
	sentRows, sentBytes uint64
	state               uint8
}

func (s *batchSink) stage(colIdx int, val any) error {
	if s.state != sinkOpen {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("clickhousev2: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = val
	return nil
}
func (s *batchSink) AppendColumnSlice(colIdx int, slice any) error {
	if slice == nil {
		return validationErr("insert", "clickhousev2: nil column slice", nil)
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice {
		return validationErr("insert", fmt.Sprintf("clickhousev2: expected slice, got %T", slice), nil)
	}
	cloned := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	reflect.Copy(cloned, rv)
	return s.stage(colIdx, cloned.Interface())
}
func (s *batchSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	if s.state != sinkOpen || colIdx < 0 || colIdx >= len(s.cols) {
		return s.stage(colIdx, nil)
	}
	prec, tz := uint8(3), ""
	if inner, ok := strings.CutPrefix(unwrapNullable(s.cols[colIdx].TypeSQL), "DateTime64("); ok && strings.HasSuffix(inner, ")") {
		pPart, tzPart, _ := strings.Cut(inner[:len(inner)-1], ",")
		if p, err := strconv.ParseUint(strings.TrimSpace(pPart), 10, 8); err == nil {
			prec, tz = uint8(p), strings.Trim(strings.TrimSpace(tzPart), "'")
		}
	}
	times := make([]time.Time, len(ticks))
	for i, tk := range ticks {
		t, err := cktype.Ticks64{Ticks: tk, Precision: prec, TZ: tz}.Time()
		if err != nil {
			return mapDriverError("insert", s.queryID, ckexec.ExecutionStateNotSent, fmt.Errorf("column %q: %w", s.cols[colIdx].Name, err))
		}
		times[i] = t
	}
	return s.stage(colIdx, times)
}
func (s *batchSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	strs := make([]string, len(offsets))
	var prev uint32
	for i, off := range offsets {
		if off < prev || int(off) > len(data) {
			return validationErr("insert", fmt.Sprintf("clickhousev2: invalid packed string offset %d", off), nil)
		}
		strs[i], prev = string(data[prev:off]), off
	}
	return s.stage(colIdx, strs)
}
func (s *batchSink) Reset()                           { clear(s.staged) }
func (s *batchSink) Flush(ctx context.Context) error  { return s.flushOrCommit(ctx, false) }
func (s *batchSink) Commit(ctx context.Context) error { return s.flushOrCommit(ctx, true) }
func (s *batchSink) finishObs(err error) {
	s.obs.Finish(s.sentRows, s.sentBytes, false, s.tracker.snapshot(), err)
}
func (s *batchSink) flushOrCommit(ctx context.Context, commit bool) error {
	if commit && s.state == sinkCommitted {
		return nil
	}
	if s.state != sinkOpen {
		return validationErr("insert", "clickhousev2: sink already closed or finalized", nil)
	}
	if err := cmp.Or(ctx, context.Background()).Err(); err != nil {
		return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, err)
	}
	rows, bytesEst, err := s.pushStaged()
	if err != nil {
		if commit {
			s.finishObs(err)
		}
		return err
	}
	if !commit && rows == 0 {
		return nil
	}
	clear(s.staged)
	op := s.batch.Flush
	if commit {
		op = s.batch.Send
	}
	if err := op(); err != nil {
		mapped := mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, err)
		s.finishObs(mapped)
		return mapped
	}
	s.sentRows, s.sentBytes = s.sentRows+rows, s.sentBytes+bytesEst
	if commit {
		s.state = sinkCommitted
		s.finishObs(nil)
	}
	return nil
}
func (s *batchSink) Abort(_ context.Context) error {
	if s.state != sinkOpen {
		return nil
	}
	s.state = sinkAborted
	clear(s.staged)
	var err error
	if s.batch != nil && !s.batch.IsSent() {
		err = mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, s.batch.Abort())
	}
	s.finishObs(err)
	return err
}
func (s *batchSink) Close() error {
	if s.state == sinkClosed {
		return nil
	}
	defer s.cancel()
	if s.state == sinkOpen {
		err := s.Abort(context.Background())
		s.state = sinkClosed
		return err
	}
	s.state = sinkClosed
	if s.batch != nil && !s.batch.IsSent() {
		_ = s.batch.Close()
	}
	s.finishObs(nil)
	return nil
}
func (s *batchSink) pushStaged() (uint64, uint64, error) {
	rowCount := -1
	for i, st := range s.staged {
		if st == nil {
			continue
		}
		if n := reflect.ValueOf(st).Len(); n > 0 {
			if rowCount >= 0 && n != rowCount {
				return 0, 0, validationErr("insert", fmt.Sprintf("clickhousev2: column %q row count %d != %d", s.cols[i].Name, n, rowCount), nil)
			}
			rowCount = n
		}
	}
	if rowCount <= 0 {
		return 0, 0, nil
	}
	var bytesEst uint64
	for i, st := range s.staged {
		col := s.batch.Column(i)
		if col == nil {
			return 0, 0, validationErr("insert", fmt.Sprintf("clickhousev2: batch missing column %d (%q)", i, s.cols[i].Name), nil)
		}
		b, err := appendStagedColumn(col, st)
		if err != nil {
			return 0, 0, mapDriverError("insert", s.queryID, ckexec.ExecutionStateNotSent, fmt.Errorf("column %q: %w", s.cols[i].Name, err))
		}
		bytesEst += b
	}
	return uint64(rowCount), bytesEst, nil
}

func appendStagedColumn(col driver.BatchColumn, slice any) (uint64, error) {
	if slice == nil {
		return 0, nil
	}
	rv := reflect.ValueOf(slice)
	n, elem := rv.Len(), rv.Type().Elem()
	rowByRow := elem.Implements(anyValuerType)
	if !rowByRow && (n == 0 || (elem.PkgPath() != cktypePkgPath && elem != netipAddrType)) {
		return estimateBytes(slice), col.Append(slice)
	}
	var out reflect.Value
	var est uint64
	for i := range n {
		v := rv.Index(i).Interface()
		if a, ok := v.(interface{ AnyValue() (any, bool) }); ok {
			v, _ = a.AnyValue()
		}
		var err error
		switch x := v.(type) {
		case cktype.Decimal, netip.Addr:
			v = x.(fmt.Stringer).String()
		case cktype.UUID:
			v = uuid.UUID(x)
		case cktype.BFloat16:
			v = x.Float32()
		case cktype.Ticks64:
			v, err = x.Time()
		case interface{ Time() time.Time }:
			v = x.Time()
		case interface{ BigInt() *big.Int }:
			v = x.BigInt()
		}
		if err != nil {
			return 0, err
		}
		if rowByRow {
			if err := col.AppendRow(v); err != nil {
				return 0, err
			}
			est += 8
			continue
		}
		if !out.IsValid() {
			out = reflect.MakeSlice(reflect.SliceOf(reflect.TypeOf(v)), n, n)
		}
		out.Index(i).Set(reflect.ValueOf(v))
		est += estimateBytes(v)
	}
	if rowByRow {
		return est, nil
	}
	return est, col.Append(out.Interface())
}
func estimateBytes(v any) uint64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return uint64(len(x))
	case []string:
		var b uint64
		for _, s := range x {
			b += uint64(len(s))
		}
		return b
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice {
		return uint64(rv.Len()) * uint64(max(rv.Type().Elem().Size(), 1))
	}
	return uint64(max(reflect.TypeOf(v).Size(), 1))
}
func validationErr(op, msg string, cause error) *ckexec.Error {
	return &ckexec.Error{Kind: ckexec.ErrorKindClientValidation, ExecutionState: ckexec.ExecutionStateNotSent, Operation: op, Message: msg, Cause: cause}
}

func mapDriverError(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if err == nil || ckexec.IsClickHouseError(err) || ckexec.IsDecodeError(err) {
		return err
	}
	if ex, ok := errors.AsType[*clickhouse.Exception](err); ok && ex != nil {
		name := cmp.Or(ex.CodeName, ex.Name)
		return &ckexec.Error{Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, Operation: op, QueryID: queryID, ClickHouseCode: int(ex.Code), ClickHouseName: name, Message: ex.Message, Exception: &ckexec.ServerException{Code: int(ex.Code), Name: name, Message: ex.Message, Stack: ex.StackTrace}, Cause: err}
	}
	kind := ckexec.ErrorKindRequestFailed
	if errors.Is(err, context.DeadlineExceeded) {
		kind = ckexec.ErrorKindTimeout
	} else if errors.Is(err, context.Canceled) {
		kind = ckexec.ErrorKindAborted
	}
	return &ckexec.Error{Kind: kind, ExecutionState: defaultState, Operation: op, QueryID: queryID, Message: err.Error(), Cause: err}
}
