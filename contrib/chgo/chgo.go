// Package chgo adapts github.com/ClickHouse/ch-go (*ch.Client, *chpool.Pool, or
// any Doer) to go-ckom's Layer 4 ckexec.Executor and ckexec.BatchExecutor
// contracts while emitting pre-formatted FieldDump proto.Parameters (ch-go#1198).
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

const driverCapabilities = ckexec.CapNativeParams | ckexec.CapStreaming | ckexec.CapColumnarBatch |
	ckexec.CapJSON | ckexec.CapVariant | ckexec.CapDynamic | ckexec.CapQBit

var (
	fieldDumpEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\0`)
	decimalPrecs     = map[string]uint8{"Decimal32": 9, "Decimal64": 18, "Decimal128": 38, "Decimal256": 76}
)

// Doer is the minimal ch-go execution contract satisfied by *ch.Client and *chpool.Pool.
type Doer interface {
	Do(ctx context.Context, q ch.Query) error
}

// ProtoQuery holds a validated SQL body paired with FieldDump-safe parameters and settings.
type ProtoQuery struct {
	Body       string
	Parameters []proto.Parameter
	Settings   []ch.Setting
}

// Query materializes a ch.Query with cloned Parameters and Settings.
func (pq ProtoQuery) Query() ch.Query {
	return ch.Query{Body: pq.Body, Parameters: slices.Clone(pq.Parameters), Settings: slices.Clone(pq.Settings)}
}

// BuildProtoQuery converts plan into a ProtoQuery using pre-formatted FieldDump NativeText
// directly, preventing ch-go#1198 unescaped parameter injection.
func BuildProtoQuery(plan query.CompiledPlan) (ProtoQuery, error) {
	if strings.TrimSpace(plan.Statement) == "" {
		return ProtoQuery{}, validationErr("build_proto_query", "chgo.BuildProtoQuery: empty statement", nil)
	}
	var params []proto.Parameter
	if len(plan.OrderedParams) > 0 {
		seen := make(map[string]string, len(plan.OrderedParams))
		params = make([]proto.Parameter, 0, len(plan.OrderedParams))
		for _, p := range plan.OrderedParams {
			if !validKeyName(p.Name) {
				return ProtoQuery{}, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid parameter name %q", p.Name), nil)
			}
			val, err := encodeProtoParam(p)
			if err != nil {
				return ProtoQuery{}, validationErr("build_proto_query", fmt.Sprintf("chgo: parameter %q: %v", p.Name, err), err)
			}
			if prev, dup := seen[p.Name]; dup {
				if prev != val {
					return ProtoQuery{}, validationErr("build_proto_query", fmt.Sprintf("chgo: conflicting duplicate parameter %q", p.Name), nil)
				}
				continue
			}
			seen[p.Name] = val
			params = append(params, proto.Parameter{Key: p.Name, Value: val})
		}
	}
	settings, err := buildProtoSettings(nil, plan.EffectiveSettings(), nil, nil)
	if err != nil {
		return ProtoQuery{}, err
	}
	return ProtoQuery{Body: plan.Statement, Parameters: params, Settings: settings}, nil
}

func encodeProtoParam(p query.BoundParam) (string, error) {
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
		for i := 1; i < len(s)-1; i++ {
			switch c := s[i]; c {
			case '\'':
				return "", errors.New("unescaped single quote inside native parameter")
			case '\\':
				if i++; i >= len(s)-1 || !strings.ContainsRune(`\'nrt0`, rune(s[i])) {
					return "", errors.New("invalid escape sequence in native parameter")
				}
			case 0, '\n', '\r', '\t':
				return "", fmt.Errorf("unescaped control byte 0x%02x in native parameter", c)
			}
		}
		return s, nil
	case p.HTTPText != "":
		if strings.ContainsAny(p.HTTPText, "\x00\n\r\t") {
			return "", errors.New("raw control characters in HTTPText")
		}
		return "'" + fieldDumpEscaper.Replace(p.HTTPText) + "'", nil
	case p.Value == "":
		return "''", nil
	default:
		return "", errors.New("missing encoded NativeText/HTTPText")
	}
}

func buildProtoSettings(base []query.SettingKV, plan map[string]any, spec []query.SettingKV, exec map[string]any) ([]ch.Setting, error) {
	merged := map[string]any{}
	for _, kvs := range [2][]query.SettingKV{base, spec} {
		for _, kv := range kvs {
			merged[kv.Key] = kv.Value
		}
	}
	maps.Copy(merged, plan)
	maps.Copy(merged, exec)
	if len(merged) == 0 {
		return nil, nil
	}
	out := make([]ch.Setting, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		if !validKeyName(k) {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid setting key %q", k), nil)
		}
		txt, ok := "", false
		if v := merged[k]; v != nil {
			switch rv := reflect.ValueOf(v); {
			case rv.Kind() == reflect.String:
				txt, ok = rv.String(), true
			case rv.Kind() == reflect.Bool:
				txt, ok = "0", true
				if rv.Bool() {
					txt = "1"
				}
			case rv.CanInt():
				txt, ok = strconv.FormatInt(rv.Int(), 10), true
			case rv.CanUint():
				txt, ok = strconv.FormatUint(rv.Uint(), 10), true
			case rv.CanFloat():
				if f := rv.Float(); !math.IsNaN(f) && !math.IsInf(f, 0) {
					txt, ok = strconv.FormatFloat(f, 'g', -1, rv.Type().Bits()), true
				}
			}
		}
		if !ok || strings.ContainsAny(txt, "\x00\n\r\t") {
			return nil, validationErr("build_proto_query", fmt.Sprintf("chgo: invalid setting value for %q", k), nil)
		}
		out = append(out, ch.Setting{Key: k, Value: txt})
	}
	return out, nil
}

func validKeyName(k string) bool {
	return k != "" && !strings.ContainsFunc(k, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '.'
	})
}

// Option configures a wrapped chgo.Driver.
type Option func(*config)

type config struct {
	database, serverAddr string
	serverPort           int
	settings             []query.SettingKV
	timeout              time.Duration
	plugins              []ckexec.QueryPlugin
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

// Driver wraps a ch-go Doer and implements ckexec.Executor and ckexec.BatchExecutor.
type Driver struct {
	runner Doer
	cfg    config
}

var _ ckexec.Executor = (*Driver)(nil)
var _ ckexec.BatchExecutor = (*Driver)(nil)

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

type opSetup struct {
	execCfg ckexec.ExecConfig
	cancel  context.CancelFunc
	obsCtx  context.Context
	obs     *ckexec.Observation
	tracker *statsTracker
	query   ch.Query
}

func (d *Driver) startOp(ctx context.Context, mode, db, table, format string, reqCaps query.DriverCapabilities, plan *query.CompiledPlan, q ch.Query, specSettings []query.SettingKV, opts []ckexec.ExecOption) (*opSetup, error) {
	if ctx == nil || d == nil || d.runner == nil {
		return nil, validationErr(mode, "chgo: nil context or wrapped Doer", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, mapDriverError(mode, "", ckexec.ExecutionStateNotSent, err)
	}
	if err := ckexec.CheckCapabilities(reqCaps, d.Capabilities()); err != nil {
		return nil, err
	}
	op := "INSERT"
	var planSettings map[string]any
	if plan != nil {
		pq, err := BuildProtoQuery(*plan)
		if err != nil {
			return nil, err
		}
		q, planSettings = pq.Query(), plan.EffectiveSettings()
		verb, _, _ := strings.Cut(strings.TrimSpace(pq.Body), " ")
		op = strings.ToUpper(cmp.Or(verb, mode))
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	settings, err := buildProtoSettings(d.cfg.settings, planSettings, specSettings, execCfg.Settings)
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
	obsCtx, obs := ckexec.Observe(opCtx, d.cfg.plugins, q.Body, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: op, Transport: "chgo", Mode: mode, QueryID: execCfg.QueryID, Database: db, Table: table, ServerAddress: d.cfg.serverAddr, ServerPort: d.cfg.serverPort, Format: format, RequestTimeout: timeout}
	})
	if tc, ok := ckexec.TraceFromContext(obsCtx); ok {
		ts, _ := trace.ParseTraceState(tc.TraceState)
		if sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID(tc.TraceID), SpanID: trace.SpanID(tc.SpanID), TraceFlags: trace.TraceFlags(tc.TraceFlags), TraceState: ts}); sc.IsValid() {
			obsCtx = trace.ContextWithSpanContext(obsCtx, sc)
		}
	}
	tracker := &statsTracker{userProgress: execCfg.OnProgress, userProfile: execCfg.OnProfileInfo}
	q.Settings, q.QueryID, q.QuotaKey, q.OnProgress, q.OnProfile = settings, execCfg.QueryID, execCfg.QuotaKey, tracker.onProgress, tracker.onProfile
	return &opSetup{execCfg: execCfg, cancel: cancel, obsCtx: obsCtx, obs: obs, tracker: tracker, query: q}, nil
}

// QueryBlocks executes plan via ch-go Do() and streams snapshotted columnar MemBlocks.
func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	st, err := d.startOp(ctx, "query", d.cfg.database, "", "Native", plan.RequiredCaps, &plan, ch.Query{}, nil, opts)
	if err != nil {
		return nil, err
	}
	stream := &protoBlockStream{queryID: st.execCfg.QueryID, obs: st.obs, tracker: st.tracker, blocksCh: make(chan *ckexec.MemBlock, 1), doneCh: make(chan error, 1), cancel: st.cancel}
	capRes := &capturingResult{}
	st.query.Result = capRes
	st.query.OnResult = func(rCtx context.Context, block proto.Block) error {
		if block.Rows == 0 || len(capRes.cols) == 0 {
			return nil
		}
		cols := make([]*ckexec.MemColumn, len(capRes.cols))
		for i, c := range capRes.cols {
			typ := c.rawType
			if typ == "" && i < len(plan.Projections) {
				typ = plan.Projections[i].TypeSQL
			}
			if cols[i], err = extractProtoColumn(ckexec.ColumnInfo{Name: c.name, Type: cmp.Or(typ, string(c.data.Type()))}, c.data, block.Rows); err != nil {
				return err
			}
		}
		select {
		case stream.blocksCh <- &ckexec.MemBlock{RowCount: block.Rows, Cols: cols}:
			return nil
		case <-rCtx.Done():
			return rCtx.Err()
		case <-st.obsCtx.Done():
			return st.obsCtx.Err()
		}
	}
	go func() {
		defer close(stream.blocksCh)
		stream.doneCh <- d.runner.Do(st.obsCtx, st.query)
		close(stream.doneCh)
	}()
	return stream, nil
}

// ExecPlan executes a non-row-returning plan via ch-go Do().
func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	st, err := d.startOp(ctx, "exec", d.cfg.database, "", "", plan.RequiredCaps, &plan, ch.Query{}, nil, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer st.cancel()
	err = mapDriverError("exec", st.execCfg.QueryID, ckexec.ExecutionStateUnknown, d.runner.Do(st.obsCtx, st.query))
	stats := st.tracker.snapshot()
	st.obs.Finish(0, 0, false, stats, err)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	return ckexec.ExecSummary{QueryID: st.execCfg.QueryID, Stats: stats}, nil
}

// OpenInsert opens a streaming columnar batch insert backed by proto.Input and ch.Query.OnInput.
func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, validationErr("insert", "chgo.OpenInsert: empty InsertSpec statement", nil)
	}
	input := make(proto.Input, len(spec.Columns))
	for i, c := range spec.Columns {
		col, err := inferProtoColumn(proto.ColumnType(c.TypeSQL))
		if err != nil {
			return nil, validationErr("insert", fmt.Sprintf("chgo: column %q (%s): %v", c.Name, c.TypeSQL, err), err)
		}
		input[i] = proto.InputColumn{Name: c.Name, Data: col}
	}
	st, err := d.startOp(ctx, "insert", cmp.Or(spec.Database, d.cfg.database), spec.Table, "Native", spec.RequiredCaps, nil, ch.Query{Body: spec.Statement, Input: input}, spec.Settings, opts)
	if err != nil {
		return nil, err
	}
	sink := &protoInsertSink{specs: slices.Clone(spec.Columns), input: input, staged: make([]any, len(spec.Columns)), queryID: st.execCfg.QueryID, obs: st.obs, tracker: st.tracker, cancel: st.cancel, reqCh: make(chan insertCmd), doDone: make(chan struct{})}
	st.query.OnInput = sink.onInput
	go func() {
		defer close(sink.doDone)
		sink.doErr = d.runner.Do(st.obsCtx, st.query)
	}()
	return sink, nil
}

type statsTracker struct {
	mu           sync.Mutex
	stats        ckexec.QueryStats
	userProgress func(ckexec.Progress)
	userProfile  func(ckexec.ProfileInfo)
}

func (s *statsTracker) onProgress(_ context.Context, p proto.Progress) error {
	s.mu.Lock()
	s.stats.ReadRows, s.stats.ReadBytes, s.stats.Elapsed = s.stats.ReadRows+p.Rows, s.stats.ReadBytes+p.Bytes, s.stats.Elapsed+time.Duration(p.ElapsedNs)
	s.mu.Unlock()
	if s.userProgress != nil {
		s.userProgress(ckexec.Progress{Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows, WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: time.Duration(p.ElapsedNs)})
	}
	return nil
}
func (s *statsTracker) onProfile(_ context.Context, p proto.Profile) error {
	s.mu.Lock()
	s.stats.BlocksRead, s.stats.Rows = s.stats.BlocksRead+p.Blocks, max(s.stats.Rows, p.Rows)
	if p.CalculatedRowsBeforeLimit {
		s.stats.HasRowsBeforeLimit, s.stats.RowsBeforeLimitAtLeast = true, p.RowsBeforeLimit
	}
	s.mu.Unlock()
	if s.userProfile != nil {
		s.userProfile(ckexec.ProfileInfo{Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes, AppliedLimit: p.AppliedLimit, RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit})
	}
	return nil
}
func (s *statsTracker) snapshot() ckexec.QueryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

type protoBlockStream struct {
	queryID               string
	obs                   *ckexec.Observation
	tracker               *statsTracker
	blocksCh              chan *ckexec.MemBlock
	doneCh                chan error
	cancel                context.CancelFunc
	totalRows, totalBytes uint64
	termErr               error
	eof                   bool
	closeOnce             sync.Once
}

func (s *protoBlockStream) fail(err error) error {
	s.termErr = mapDriverError("query", s.queryID, ckexec.ExecutionStateUnknown, err)
	return s.termErr
}
func (*protoBlockStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (*protoBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *protoBlockStream) Stats() ckexec.QueryStats           { return s.tracker.snapshot() }

func (s *protoBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	ctx = cmp.Or(ctx, context.Background())
	if err := ctx.Err(); err != nil {
		return nil, s.fail(err)
	}
	select {
	case <-ctx.Done():
		return nil, s.fail(ctx.Err())
	case blk, ok := <-s.blocksCh:
		if !ok {
			s.eof = true
			if err := <-s.doneCh; err != nil {
				return nil, s.fail(err)
			}
			return nil, io.EOF
		}
		rows := uint64(blk.RowCount)
		s.totalRows += rows
		for _, c := range blk.Cols {
			s.totalBytes += estimateSliceBytes(c.Slice)
		}
		s.tracker.mu.Lock()
		s.tracker.stats.BlocksRead, s.tracker.stats.Rows = s.tracker.stats.BlocksRead+1, s.tracker.stats.Rows+rows
		s.tracker.mu.Unlock()
		return blk, nil
	}
}
func (s *protoBlockStream) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		for range s.blocksCh {
		}
		if err := <-s.doneCh; err != nil && s.termErr == nil && !s.eof && !errors.Is(err, context.Canceled) {
			_ = s.fail(err)
		}
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.snapshot(), s.termErr)
	})
	return nil
}

type capturedCol struct {
	name, rawType string
	data          proto.Column
}
type capturingResult struct{ cols []capturedCol }

func (r *capturingResult) DecodeResult(reader *proto.Reader, version int, b proto.Block) error {
	if len(r.cols) == 0 {
		if b.Columns == 0 {
			return nil
		}
		r.cols = make([]capturedCol, b.Columns)
	} else if b.Columns != len(r.cols) {
		return fmt.Errorf("chgo: %d result columns != expected %d", b.Columns, len(r.cols))
	}
	for i := range b.Columns {
		colName, err := reader.Str()
		colTypeRaw := ""
		if err == nil {
			colTypeRaw, err = reader.Str()
		}
		if err != nil {
			return fmt.Errorf("chgo: column [%d] header: %w", i, err)
		}
		if proto.FeatureCustomSerialization.In(version) {
			if custom, err := reader.Bool(); err != nil || custom {
				return fmt.Errorf("chgo: column [%d] custom serialization: %w", i, cmp.Or(err, errors.New("unsupported")))
			}
		}
		c, ct := &r.cols[i], proto.ColumnType(colTypeRaw)
		if c.name != "" && c.name != colName {
			return fmt.Errorf("chgo: unexpected column %q (expected %q)", colName, c.name)
		}
		c.name, c.rawType = cmp.Or(c.name, colName), cmp.Or(colTypeRaw, c.rawType)
		if c.data == nil || c.data.Type().Conflicts(ct) {
			c.data, err = inferProtoColumn(ct)
		} else if inf, ok := c.data.(proto.Inferable); ok {
			err = inf.Infer(ct)
		}
		if err != nil {
			return err
		}
		c.data.Reset()
		if b.Rows == 0 {
			continue
		}
		if sd, ok := c.data.(proto.StateDecoder); ok {
			err = sd.DecodeState(reader)
		}
		if err == nil {
			err = c.data.DecodeColumn(reader, b.Rows)
		}
		if err != nil {
			return fmt.Errorf("chgo: %s: %w", colName, err)
		}
	}
	return nil
}

func mapRows[T any](n int, at func(int) T) []T {
	out := make([]T, n)
	for i := range n {
		out[i] = at(i)
	}
	return out
}
func extractProtoColumn(info ckexec.ColumnInfo, col proto.Column, rows int) (*ckexec.MemColumn, error) {
	var sl any
	switch c := col.(type) {
	case *proto.ColInt8, *proto.ColInt16, *proto.ColInt32, *proto.ColInt64, *proto.ColUInt8, *proto.ColUInt16, *proto.ColUInt32, *proto.ColUInt64, *proto.ColFloat32, *proto.ColFloat64:
		src := reflect.ValueOf(col).Elem()
		dst := reflect.MakeSlice(reflect.SliceOf(src.Type().Elem()), rows, rows)
		reflect.Copy(dst, src)
		sl = dst.Interface()
	case *proto.ColStr:
		vals := mapRows(rows, c.Row)
		data, offs := ckexec.PackStrings(vals)
		return &ckexec.MemColumn{ColInfo: info, Slice: vals, Bytes: data, Offsets: offs}, nil
	case *proto.ColFixedStr:
		sl = mapRows(rows, func(i int) string { return string(c.Row(i)) })
	case *proto.ColBFloat16:
		sl = mapRows(rows, func(i int) cktype.BFloat16 { return cktype.BFloat16FromBits((*c)[i]) })
	case *proto.ColDate:
		sl = mapRows(rows, func(i int) cktype.Date { return cktype.Date((*c)[i]) })
	case *proto.ColDate32:
		sl = mapRows(rows, func(i int) cktype.Date32 { return cktype.Date32((*c)[i]) })
	case *proto.ColDateTime64:
		return &ckexec.MemColumn{ColInfo: info, Slice: mapRows(rows, c.Row), Ticks: mapRows(rows, func(i int) int64 { return int64(c.Data[i]) })}, nil
	case *proto.ColNothing:
		sl = make([]any, rows)
	default:
		return extractByRow(info, col, rows)
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: sl}, nil
}
func extractByRow(info ckexec.ColumnInfo, col proto.Column, rows int) (*ckexec.MemColumn, error) {
	rowFn := reflect.ValueOf(col).MethodByName("Row")
	if !rowFn.IsValid() || rowFn.Type().NumIn() != 1 || rowFn.Type().NumOut() != 1 {
		return nil, ckexec.NewDecodeError("", info.Name, info.Type, 0, nil, fmt.Errorf("chgo: unsupported proto column %T", col))
	}
	vals, innerType := make([]any, rows), unwrapTypeSQL(info.Type)
	for i := range rows {
		cell := rowFn.Call([]reflect.Value{reflect.ValueOf(i)})[0].Interface()
		nv, err := normalizeProtoCell(cell, innerType)
		if err != nil {
			return nil, ckexec.NewDecodeError("", info.Name, info.Type, i, cell, err)
		}
		vals[i] = nv
	}
	if rows > 0 && vals[0] != nil {
		t := reflect.TypeOf(vals[0])
		sv := reflect.MakeSlice(reflect.SliceOf(t), rows, rows)
		for i, v := range vals {
			if v == nil || reflect.TypeOf(v) != t {
				return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
			}
			sv.Index(i).Set(reflect.ValueOf(v))
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: sv.Interface()}, nil
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
}
func normalizeProtoCell(cell any, baseTypeSQL string) (any, error) {
	if n, ok := cell.(interface{ IsSet() bool }); ok {
		if !n.IsSet() {
			return nil, nil
		}
		cell = reflect.ValueOf(cell).FieldByName("Value").Interface()
	}
	switch x := cell.(type) {
	case []byte:
		return slices.Clone(x), nil
	case uuid.UUID:
		return cktype.UUID(x), nil
	case proto.Int128:
		return cktype.Int128{x.Low, x.High}, nil
	case proto.UInt128:
		return cktype.UInt128{x.Low, x.High}, nil
	case proto.Int256:
		return cktype.Int256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}, nil
	case proto.UInt256:
		return cktype.UInt256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}, nil
	case proto.Decimal32:
		p, s := parseDecimalMeta(baseTypeSQL, 9, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), p, s)
	case proto.Decimal64:
		p, s := parseDecimalMeta(baseTypeSQL, 18, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), p, s)
	case proto.Decimal128:
		p, s := parseDecimalMeta(baseTypeSQL, 38, 0)
		return cktype.DecimalFromUnscaledInt128(cktype.Int128{x.Low, x.High}, p, s)
	case proto.Decimal256:
		p, s := parseDecimalMeta(baseTypeSQL, 76, 0)
		return cktype.DecimalFromUnscaledBigInt(cktype.Int256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}.BigInt(), p, s)
	case interface{ ToIP() netip.Addr }:
		return x.ToIP(), nil
	}
	return cell, nil
}

const (
	sinkOpen uint8 = iota
	sinkCommitted
	sinkAborted
	sinkClosed
)

type insertCmd struct {
	commit, abort bool
	staged        []any
	reply         chan struct{}
}

type protoInsertSink struct {
	specs                       []query.InsertColSpec
	input                       proto.Input
	staged                      []any
	queryID                     string
	obs                         *ckexec.Observation
	tracker                     *statsTracker
	cancel                      context.CancelFunc
	reqCh                       chan insertCmd
	doDone, prevReply           chan struct{}
	doErr                       error
	sentBlocks, sentRows, bytes uint64
	state                       uint8
}

func (s *protoInsertSink) wrapErr(err error) error {
	return mapDriverError("insert", s.queryID, ckexec.ExecutionStateUnknown, err)
}
func (s *protoInsertSink) finishObs(err error) {
	s.obs.Finish(s.sentRows, s.bytes, false, s.tracker.snapshot(), err)
}
func (s *protoInsertSink) Reset()                           { clear(s.staged) }
func (s *protoInsertSink) Flush(ctx context.Context) error  { return s.flushOrCommit(ctx, false) }
func (s *protoInsertSink) Commit(ctx context.Context) error { return s.flushOrCommit(ctx, true) }
func (s *protoInsertSink) stage(colIdx int, val any) error {
	if s.state != sinkOpen {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	if colIdx < 0 || colIdx >= len(s.staged) {
		return validationErr("insert", fmt.Sprintf("chgo: column index %d out of range [0,%d)", colIdx, len(s.staged)), nil)
	}
	s.staged[colIdx] = val
	return nil
}
func (s *protoInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	if slice == nil {
		return validationErr("insert", "chgo: nil column slice", nil)
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice {
		return validationErr("insert", fmt.Sprintf("chgo: expected slice, got %T", slice), nil)
	}
	cloned := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
	reflect.Copy(cloned, rv)
	return s.stage(colIdx, cloned.Interface())
}
func (s *protoInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	return s.stage(colIdx, mapRows(len(ticks), func(i int) proto.DateTime64 { return proto.DateTime64(ticks[i]) }))
}
func (s *protoInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	strs := make([]string, len(offsets))
	var prev uint32
	for i, off := range offsets {
		if off < prev || int(off) > len(data) {
			return validationErr("insert", fmt.Sprintf("chgo: invalid packed string offset %d", off), nil)
		}
		strs[i], prev = string(data[prev:off]), off
	}
	return s.stage(colIdx, strs)
}
func (s *protoInsertSink) flushOrCommit(ctx context.Context, commit bool) error {
	if commit && s.state == sinkCommitted {
		return nil
	}
	if s.state != sinkOpen {
		return validationErr("insert", "chgo: sink already closed or finalized", nil)
	}
	ctx = cmp.Or(ctx, context.Background())
	if err := ctx.Err(); err != nil {
		return s.wrapErr(err)
	}
	rowCount := -1
	var bytesEst uint64
	for i, st := range s.staged {
		if st == nil {
			continue
		}
		bytesEst += estimateSliceBytes(st)
		if n := reflect.ValueOf(st).Len(); n > 0 {
			if rowCount >= 0 && n != rowCount {
				err := validationErr("insert", fmt.Sprintf("chgo: column %q row count %d != %d", s.specs[i].Name, n, rowCount), nil)
				if commit {
					s.finishObs(err)
				}
				return err
			}
			rowCount = n
		}
	}
	rows := uint64(max(rowCount, 0))
	if !commit && rows == 0 {
		return nil
	}
	cmd := insertCmd{commit: commit}
	if !commit {
		cmd.reply = make(chan struct{})
	}
	if rows > 0 {
		cmd.staged = slices.Clone(s.staged)
	}
	var err error
	select {
	case s.reqCh <- cmd:
		select {
		case <-cmd.reply:
		case <-s.doDone:
			err = s.doErr
		case <-ctx.Done():
			err = ctx.Err()
		}
	case <-s.doDone:
		err = cmp.Or(s.doErr, error(validationErr("insert", "chgo: insert stream closed unexpectedly", nil)))
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		s.cancel()
		<-s.doDone
		err = s.wrapErr(err)
		s.finishObs(err)
		return err
	}
	s.sentRows, s.bytes = s.sentRows+rows, s.bytes+bytesEst
	clear(s.staged)
	if commit {
		s.state = sinkCommitted
		s.finishObs(nil)
	}
	return nil
}
func (s *protoInsertSink) Abort(_ context.Context) error {
	if s.state != sinkOpen {
		return nil
	}
	s.state = sinkAborted
	clear(s.staged)
	select {
	case s.reqCh <- insertCmd{abort: true}:
	case <-s.doDone:
	default:
		s.cancel()
	}
	<-s.doDone
	s.cancel()
	var err error
	if s.doErr != nil && !errors.Is(s.doErr, context.Canceled) {
		err = s.wrapErr(s.doErr)
	}
	s.finishObs(err)
	return err
}
func (s *protoInsertSink) Close() error {
	if s.state == sinkClosed {
		return nil
	}
	if s.state == sinkOpen {
		err := s.Abort(context.Background())
		s.state = sinkClosed
		return err
	}
	s.state = sinkClosed
	s.cancel()
	<-s.doDone
	s.finishObs(nil)
	return nil
}
func (s *protoInsertSink) onInput(ctx context.Context) error {
	if s.prevReply != nil {
		close(s.prevReply)
		s.prevReply = nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case cmd := <-s.reqCh:
		s.input.Reset()
		if cmd.abort {
			if s.sentBlocks == 0 {
				return io.EOF
			}
			return context.Canceled
		}
		for i, st := range cmd.staged {
			if err := appendProtoInputCol(s.input[i].Data, s.specs[i].TypeSQL, st); err != nil {
				return mapDriverError("insert", s.queryID, ckexec.ExecutionStateNotSent, fmt.Errorf("column %q: %w", s.specs[i].Name, err))
			}
		}
		if len(cmd.staged) > 0 {
			s.sentBlocks++
		}
		if cmd.commit {
			return io.EOF
		}
		s.prevReply = cmd.reply
		return nil
	}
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
	var auto proto.ColAuto
	if err := auto.Infer(t); err != nil {
		return nil, err
	}
	return auto.Data, nil
}
func u128(lo, hi uint64) proto.UInt128 { return proto.UInt128{Low: lo, High: hi} }
func appendProtoInputCol(col proto.ColInput, typeSQL string, slice any) error {
	if slice == nil {
		return nil
	}
	rv := reflect.ValueOf(slice)
	if m := reflect.ValueOf(col).MethodByName("AppendArr"); m.IsValid() && m.Type().NumIn() == 1 && m.Type().NumOut() == 0 && m.Type().In(0) == rv.Type() {
		m.Call([]reflect.Value{rv})
		return nil
	}
	var nulls *proto.ColUInt8
	inner, innerSQL := col, typeSQL
	if cv := reflect.ValueOf(col); strings.HasPrefix(typeSQL, "Nullable(") && cv.Kind() == reflect.Pointer {
		if nf, vf := cv.Elem().FieldByName("Nulls"), cv.Elem().FieldByName("Values"); nf.IsValid() && vf.IsValid() {
			nCol, okN := nf.Addr().Interface().(*proto.ColUInt8)
			vCol, okV := vf.Interface().(proto.ColInput)
			if okN && okV {
				nulls, inner, innerSQL = nCol, vCol, unwrapTypeSQL(typeSQL)
			}
		}
	}
	for i := range rv.Len() {
		val := rv.Index(i).Interface()
		if nulls != nil {
			if a, ok := val.(interface{ AnyValue() (any, bool) }); ok {
				val, _ = a.AnyValue()
			}
			var isNull uint8
			if val == nil {
				isNull = 1
			}
			nulls.Append(isNull)
		}
		if err := appendProtoRow(inner, innerSQL, val); err != nil {
			return err
		}
	}
	return nil
}
func appendProtoRow(col proto.ColInput, typeSQL string, v any) error {
	switch x := v.(type) {
	case nil:
		switch c := col.(type) {
		case *proto.ColDateTime:
			v = time.Unix(0, 0).UTC()
		case *proto.ColDateTime64:
			v = proto.DateTime64(0)
		case *proto.ColFixedStr:
			v = make([]byte, c.Size)
		}
	case string:
		if _, ok := col.(*proto.ColFixedStr); ok {
			v = []byte(x)
		}
	case cktype.BFloat16:
		if _, ok := col.(*proto.ColBFloat16); ok {
			v = x.Bits()
		}
	case cktype.UUID:
		v = uuid.UUID(x)
	case cktype.Date:
		v = proto.Date(x)
	case cktype.Date32:
		v = proto.Date32(x)
	case cktype.DateTime64:
		v = proto.DateTime64(x.Ticks())
	case cktype.Ticks64:
		v = proto.DateTime64(x.Ticks)
	case cktype.Int128:
		v = proto.Int128{Low: x[0], High: x[1]}
	case cktype.UInt128:
		v = u128(x[0], x[1])
	case cktype.Int256:
		v = proto.Int256{Low: u128(x[0], x[1]), High: u128(x[2], x[3])}
	case cktype.UInt256:
		v = proto.UInt256{Low: u128(x[0], x[1]), High: u128(x[2], x[3])}
	case netip.Addr:
		if _, ok := col.(*proto.ColIPv6); ok {
			v = proto.ToIPv6(x)
		} else if !x.Is4() {
			return fmt.Errorf("expected IPv4 address, got %v", x)
		} else {
			v = proto.ToIPv4(x)
		}
	case cktype.Decimal:
		spec, err := cktype.NewDecimalSpec(parseDecimalMeta(typeSQL, 38, 0))
		if err != nil {
			return err
		}
		var buf [32]byte
		raw, err := spec.AppendBinary(buf[:0], x)
		if err != nil {
			return err
		}
		u64 := binary.LittleEndian.Uint64
		switch len(raw) {
		case 4:
			v = proto.Decimal32(int32(binary.LittleEndian.Uint32(raw)))
		case 8:
			v = proto.Decimal64(int64(u64(raw)))
		case 16:
			v = proto.Decimal128{Low: u64(raw[0:]), High: u64(raw[8:])}
		case 32:
			v = proto.Decimal256{Low: u128(u64(raw[0:]), u64(raw[8:])), High: u128(u64(raw[16:]), u64(raw[24:]))}
		}
	}
	if dt, ok := col.(*proto.ColDateTime64); ok {
		if raw, ok := v.(proto.DateTime64); ok {
			dt.AppendRaw(raw)
			return nil
		}
	}
	valFor := func(t reflect.Type) (reflect.Value, bool) {
		if v == nil {
			return reflect.Zero(t), true
		}
		vv := reflect.ValueOf(v)
		return vv, vv.Type() == t
	}
	cv := reflect.ValueOf(col)
	if cv.Kind() == reflect.Pointer && cv.Elem().Kind() == reflect.Slice {
		if vv, ok := valFor(cv.Elem().Type().Elem()); ok {
			cv.Elem().Set(reflect.Append(cv.Elem(), vv))
			return nil
		}
	}
	if m := cv.MethodByName("Append"); m.IsValid() && m.Type().NumIn() == 1 && m.Type().NumOut() == 0 {
		if vv, ok := valFor(m.Type().In(0)); ok {
			m.Call([]reflect.Value{vv})
			return nil
		}
	}
	return fmt.Errorf("chgo: cannot append %T into proto column %T (%s)", v, col, col.Type())
}

func unwrapTypeSQL(s string) string {
	for _, p := range [...]string{"LowCardinality(", "Nullable("} {
		if inner, ok := strings.CutPrefix(s, p); ok && strings.HasSuffix(inner, ")") {
			return unwrapTypeSQL(inner[:len(inner)-1])
		}
	}
	return s
}
func parseDecimalMeta(typeSQL string, defPrec, defScale uint8) (uint8, uint8) {
	inner, ok := strings.CutSuffix(unwrapTypeSQL(typeSQL), ")")
	prefix, args, hasParen := strings.Cut(inner, "(")
	if !ok || !hasParen {
		return defPrec, defScale
	}
	if p, ok := decimalPrecs[prefix]; ok {
		if s, err := strconv.ParseUint(strings.TrimSpace(args), 10, 8); err == nil {
			return p, uint8(s)
		}
	} else if pStr, sStr, ok := strings.Cut(args, ","); prefix == "Decimal" && ok {
		p, errP := strconv.ParseUint(strings.TrimSpace(pStr), 10, 8)
		sc, errS := strconv.ParseUint(strings.TrimSpace(sStr), 10, 8)
		if errP == nil && errS == nil {
			return uint8(p), uint8(sc)
		}
	}
	return defPrec, defScale
}
func estimateSliceBytes(v any) uint64 {
	if v == nil {
		return 0
	}
	if ss, ok := v.([]string); ok {
		var b uint64
		for _, s := range ss {
			b += uint64(len(s))
		}
		return b
	}
	rv := reflect.ValueOf(v)
	return uint64(rv.Len()) * uint64(max(rv.Type().Elem().Size(), 1))
}
func validationErr(op, msg string, cause error) *ckexec.Error {
	return &ckexec.Error{Kind: ckexec.ErrorKindClientValidation, ExecutionState: ckexec.ExecutionStateNotSent, Operation: op, Message: msg, Cause: cause}
}

func mapDriverError(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if err == nil || ckexec.IsClickHouseError(err) || ckexec.IsDecodeError(err) {
		return err
	}
	if ex, ok := ch.AsException(err); ok && ex != nil {
		return &ckexec.Error{Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, Operation: op, QueryID: queryID, ClickHouseCode: int(ex.Code), ClickHouseName: ex.Name, Message: ex.Message, Exception: &ckexec.ServerException{Code: int(ex.Code), Name: ex.Name, Message: ex.Message, Stack: ex.Stack}, Cause: err}
	}
	kind := ckexec.ErrorKindRequestFailed
	if errors.Is(err, context.DeadlineExceeded) {
		kind = ckexec.ErrorKindTimeout
	} else if errors.Is(err, context.Canceled) {
		kind = ckexec.ErrorKindAborted
	}
	return &ckexec.Error{Kind: kind, ExecutionState: defaultState, Operation: op, QueryID: queryID, Message: err.Error(), Cause: err}
}
