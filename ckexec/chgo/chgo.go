// Package chgo adapts github.com/ClickHouse/ch-go (*ch.Client, *chpool.Pool, or
// any Doer) to go-ckom's Layer 4 ckexec.Executor, BatchExecutor, and SessionExecutor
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
	"unsafe"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/drvutil"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

const baseCapabilities = ckexec.CapNativeParams | ckexec.CapProgress | ckexec.CapStreaming | ckexec.CapColumnarBatch |
	ckexec.CapJSON | ckexec.CapQBit | ckexec.CapExternalTables

type (
	Doer interface {
		Do(ctx context.Context, q ch.Query) error
	}
	ProtoQuery struct {
		Body       string
		Parameters []proto.Parameter
		Settings   []ch.Setting
	}
	Option func(*config)
	config struct {
		drvutil.CommonCfg
		sessionOpener func(context.Context, ckexec.SessionConfig) (ckexec.SessionHandle, error)
	}
	Driver struct {
		runner    Doer
		cfg       config
		closeOnce sync.Once
		closeErr  error
	}
	poolAcquirer interface {
		Acquire(context.Context) (*chpool.Client, error)
	}
	opSetup struct {
		*drvutil.OpBase
		query ch.Query
	}
)

var (
	_ ckexec.Executor        = (*Driver)(nil)
	_ ckexec.BatchExecutor   = (*Driver)(nil)
	_ ckexec.SessionExecutor = (*Driver)(nil)
)

func BuildProtoQuery(plan query.CompiledPlan) (ProtoQuery, error) {
	stmt, keys, vals, err := drvutil.ExtractParams("chgo", "build_proto_query", plan, false)
	if err != nil {
		return ProtoQuery{}, err
	}
	params := make([]proto.Parameter, len(keys))
	for i, k := range keys {
		params[i] = proto.Parameter{Key: k, Value: vals[i]}
	}
	if len(params) == 0 {
		params = nil
	}
	settings, err := buildProtoSettings(nil, plan.EffectiveSettings(), nil, nil)
	return ProtoQuery{stmt, params, settings}, err
}

func buildProtoSettings(base []query.SettingKV, plan map[string]any, spec []query.SettingKV, exec map[string]any) ([]ch.Setting, error) {
	merged, err := drvutil.MergeSettings("chgo", "build_proto_query", base, spec, plan, exec)
	if err != nil || len(merged) == 0 {
		return nil, err
	}
	out := make([]ch.Setting, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		v, txt := merged[k], ""
		switch x := v.(type) {
		case nil:
			return nil, drvutil.ValidationErr("build_proto_query", fmt.Sprintf("chgo: nil setting %q", k), nil)
		case string:
			txt = x
		case bool:
			txt = "0"
			if x {
				txt = "1"
			}
		default:
			if f, ok := v.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
				return nil, drvutil.ValidationErr("build_proto_query", fmt.Sprintf("chgo: non-finite setting %q", k), nil)
			}
			txt = fmt.Sprint(v)
		}
		if strings.ContainsAny(txt, "\x00\n\r\t") {
			return nil, drvutil.ValidationErr("build_proto_query", fmt.Sprintf("chgo: invalid setting %q", k), nil)
		}
		out = append(out, ch.Setting{Key: k, Value: txt})
	}
	return out, nil
}

func WithDatabase(db string) Option { return func(c *config) { c.Database = db } }
func WithSettings(kvs ...query.SettingKV) Option {
	return func(c *config) { c.Settings = append(c.Settings, kvs...) }
}
func WithCloseDoer(closeDoer bool) Option { return func(c *config) { c.CloseUnderlying = closeDoer } }
func WithPlugins(plugins ...ckexec.QueryPlugin) Option {
	return func(c *config) { c.AddPlugins(plugins) }
}
func WithTimeout(d time.Duration) Option {
	return func(c *config) {
		if d > 0 {
			c.Timeout = d
		}
	}
}
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) {
		if logger != nil {
			c.AddPlugins([]ckexec.QueryPlugin{ckexec.NewSlogPlugin(logger)})
		}
	}
}

func initCfg(db, addr string, closeDoer bool, opts []Option) config {
	cfg := config{CommonCfg: drvutil.CommonCfg{Database: db, CloseUnderlying: closeDoer}}
	cfg.InitAddr(addr, 9000)
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}
func Open(ctx context.Context, opt chpool.Options, opts ...Option) (*Driver, error) {
	if ctx == nil {
		return nil, drvutil.ValidationErr("open", "chgo.Open: nil context", nil)
	}
	pool, err := chpool.Dial(ctx, opt)
	if err != nil {
		return nil, mapDriverError("open", "", ckexec.ExecutionStateNotSent, err)
	}
	cfg := initCfg(opt.ClientOptions.Database, opt.ClientOptions.Address, true, opts)
	cfg.sessionOpener = poolOpener(pool, cfg)
	return &Driver{runner: pool, cfg: cfg}, nil
}
func OpenClient(ctx context.Context, opt ch.Options, opts ...Option) (*Driver, error) {
	if ctx == nil {
		return nil, drvutil.ValidationErr("open_client", "chgo.OpenClient: nil context", nil)
	}
	base := opt
	base.Settings = slices.Clone(opt.Settings)
	client, err := ch.Dial(ctx, base)
	if err != nil {
		return nil, mapDriverError("open_client", "", ckexec.ExecutionStateNotSent, err)
	}
	cfg := initCfg(base.Database, base.Address, true, opts)
	cfg.sessionOpener = makeSessionOpener(cfg, func(c context.Context) (Doer, func() error, error) {
		cp := base
		if base.TLS != nil {
			cp.TLS = base.TLS.Clone()
		}
		cp.Settings = slices.Clone(base.Settings)
		cl, err := ch.Dial(c, cp)
		return cl, cl.Close, err
	})
	return &Driver{runner: client, cfg: cfg}, nil
}
func Wrap(runner Doer, opts ...Option) *Driver {
	cfg := initCfg("", "", false, opts)
	if acq, ok := runner.(poolAcquirer); ok {
		cfg.sessionOpener = poolOpener(acq, cfg)
	}
	return &Driver{runner: runner, cfg: cfg}
}
func poolOpener(acq poolAcquirer, cfg config) func(context.Context, ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return makeSessionOpener(cfg, func(c context.Context) (Doer, func() error, error) {
		p, err := acq.Acquire(c)
		if err != nil {
			return nil, nil, err
		}
		return p, p.Close, nil
	})
}
func makeSessionOpener(baseCfg config, dial func(context.Context) (Doer, func() error, error)) func(context.Context, ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return func(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
		if ctx == nil || ctx.Err() != nil {
			return nil, mapDriverError("open_session", "", ckexec.ExecutionStateNotSent, cmp.Or(ctx.Err(), errors.New("chgo: nil context")))
		}
		runner, closeFn, err := dial(ctx)
		if err != nil {
			return nil, mapDriverError("open_session", "", ckexec.ExecutionStateNotSent, err)
		}
		sessCfg := baseCfg
		sessCfg.CloseUnderlying, sessCfg.sessionOpener = false, nil
		sessCfg.Plugins, sessCfg.Settings = slices.Clone(baseCfg.Plugins), append(slices.Clone(baseCfg.Settings), cfg.Settings...)
		return &drvutil.SessionHandle{
			Exec: &Driver{runner: runner, cfg: sessCfg}, ID: cfg.ID, CloseFn: closeFn,
			MapErr: func(op string, err error) error { return mapDriverError(op, "", ckexec.ExecutionStateNotSent, err) },
		}, nil
	}
}

func (*Driver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *Driver) Capabilities() ckexec.DriverCap {
	caps := baseCapabilities
	if d != nil && d.cfg.sessionOpener != nil {
		caps |= ckexec.CapSessions | ckexec.CapTransactions
	}
	return caps
}
func (d *Driver) Ping(ctx context.Context) error {
	if ctx == nil || d == nil || d.runner == nil {
		return drvutil.ValidationErr("ping", "chgo: nil context or driver", nil)
	}
	if err := ctx.Err(); err != nil {
		return mapDriverError("ping", "", ckexec.ExecutionStateNotSent, err)
	}
	opCtx, cancel := drvutil.OpTimeoutCtx(ctx, d.cfg.Timeout)
	defer cancel()
	if pinger, ok := d.runner.(interface{ Ping(context.Context) error }); ok {
		return mapDriverError("ping", "", ckexec.ExecutionStateUnknown, pinger.Ping(opCtx))
	}
	_, err := d.ExecPlan(opCtx, query.CompiledPlan{Statement: "SELECT 1"})
	return err
}
func (d *Driver) Close() error {
	if d == nil || d.runner == nil || !d.cfg.CloseUnderlying {
		return nil
	}
	d.closeOnce.Do(func() {
		switch c := d.runner.(type) {
		case interface{ Close() error }:
			d.closeErr = c.Close()
		case interface{ Close() }:
			c.Close()
		}
	})
	return d.closeErr
}
func (d *Driver) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	if ctx == nil || d == nil {
		return nil, drvutil.ValidationErr("open_session", "chgo: nil context or driver", nil)
	}
	if d.cfg.sessionOpener == nil {
		return nil, fmt.Errorf("%w: chgo requires Open, OpenClient, or *chpool.Pool for sessions", ckexec.ErrMissingCapability)
	}
	return d.cfg.sessionOpener(ctx, cfg)
}

func (d *Driver) startOp(ctx context.Context, mode, db, table, format string, reqCaps query.DriverCapabilities, plan *query.CompiledPlan, q ch.Query, specSettings []query.SettingKV, opts []ckexec.ExecOption) (*opSetup, error) {
	if ctx == nil || d == nil || d.runner == nil {
		return nil, drvutil.ValidationErr(mode, "chgo: nil context or Doer", nil)
	}
	op := "INSERT"
	var planSettings map[string]any
	if plan != nil {
		pq, err := BuildProtoQuery(*plan)
		if err != nil {
			return nil, err
		}
		extTables, err := buildExternalTables(mode, plan.ExternalTables)
		if err != nil {
			return nil, err
		}
		q, planSettings = ch.Query{Body: pq.Body, Parameters: pq.Parameters, Settings: pq.Settings, ExternalTables: extTables}, plan.EffectiveSettings()
		verb, _, _ := strings.Cut(strings.TrimSpace(pq.Body), " ")
		op = strings.ToUpper(cmp.Or(verb, mode))
	}
	base, err := drvutil.PrepareOp(ctx, d.cfg.CommonCfg, d.Capabilities(), "chgo", mode, op, db, table, format, q.Body, reqCaps, opts, mapDriverError)
	if err != nil {
		return nil, err
	}
	baseSettings := d.cfg.Settings
	if reqCaps&query.CapJSON != 0 {
		baseSettings = slices.Clone(baseSettings)
		if mode == "query" {
			baseSettings = append([]query.SettingKV{{Key: "output_format_native_write_json_as_string", Value: 1}}, baseSettings...)
		}
		if mode == "insert" || (plan != nil && len(plan.ExternalTables) > 0) {
			baseSettings = append([]query.SettingKV{{Key: "input_format_binary_read_json_as_string", Value: 1}}, baseSettings...)
		}
	}
	if q.Settings, err = buildProtoSettings(baseSettings, planSettings, specSettings, base.ExecCfg.Settings); err != nil {
		base.Cancel()
		return nil, err
	}
	if tc, ok := ckexec.TraceFromContext(base.ObsCtx); ok {
		ts, _ := trace.ParseTraceState(tc.TraceState)
		if sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID(tc.TraceID), SpanID: trace.SpanID(tc.SpanID), TraceFlags: trace.TraceFlags(tc.TraceFlags), TraceState: ts}); sc.IsValid() {
			base.ObsCtx = trace.ContextWithSpanContext(base.ObsCtx, sc)
		}
	}
	q.QueryID = base.ExecCfg.QueryID
	q.OnProgress = func(_ context.Context, p proto.Progress) error {
		base.Tracker.RecordProgress(ckexec.Progress{Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows, WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: time.Duration(p.ElapsedNs)})
		return nil
	}
	q.OnProfile = func(_ context.Context, p proto.Profile) error {
		base.Tracker.RecordProfile(ckexec.ProfileInfo{Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes, AppliedLimit: p.AppliedLimit, RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit})
		return nil
	}
	return &opSetup{base, q}, nil
}

func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	st, err := d.startOp(ctx, "query", d.cfg.Database, "", "Native", plan.RequiredCaps, &plan, ch.Query{}, nil, opts)
	if err != nil {
		return nil, err
	}
	stream := &protoBlockStream{queryID: st.ExecCfg.QueryID, obs: st.Obs, tracker: st.Tracker, blocksCh: make(chan *ckexec.MemBlock, 4), doneCh: make(chan error, 1), cancel: st.Cancel}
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
		case <-st.ObsCtx.Done():
			return st.ObsCtx.Err()
		}
	}
	go func() {
		defer close(stream.blocksCh)
		stream.doneCh <- d.runner.Do(st.ObsCtx, st.query)
		close(stream.doneCh)
	}()
	return stream, nil
}

func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	st, err := d.startOp(ctx, "exec", d.cfg.Database, "", "", plan.RequiredCaps, &plan, ch.Query{}, nil, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer st.Cancel()
	// Drain any status/result blocks returned by admin statements (e.g. KILL QUERY SYNC, CHECK TABLE).
	var discard capturingResult
	st.query.Result = &discard
	st.query.OnResult = func(context.Context, proto.Block) error {
		for i := range discard.cols {
			if discard.cols[i].data != nil {
				discard.cols[i].data.Reset()
			}
		}
		return nil
	}
	err = mapDriverError("exec", st.ExecCfg.QueryID, ckexec.ExecutionStateUnknown, d.runner.Do(st.ObsCtx, st.query))
	stats := st.Tracker.Snapshot()
	st.Obs.Finish(0, 0, false, stats, err)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	return ckexec.ExecSummary{QueryID: st.ExecCfg.QueryID, Stats: stats}, nil
}

func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, drvutil.ValidationErr("insert", "chgo.OpenInsert: empty statement", nil)
	}
	input := make(proto.Input, len(spec.Columns))
	for i, c := range spec.Columns {
		col, err := inferProtoColumn(proto.ColumnType(c.TypeSQL))
		if err != nil {
			return nil, drvutil.ValidationErr("insert", fmt.Sprintf("chgo: col %q (%s): %v", c.Name, c.TypeSQL, err), err)
		}
		input[i] = proto.InputColumn{Name: c.Name, Data: wrapTypedInput(col, proto.ColumnType(c.TypeSQL))}
	}
	st, err := d.startOp(ctx, "insert", cmp.Or(spec.Database, d.cfg.Database), spec.Table, "Native", spec.RequiredCaps, nil, ch.Query{Body: spec.Statement, Input: input}, spec.Settings, opts)
	if err != nil {
		return nil, err
	}
	sink := &protoInsertSink{
		SinkCore: drvutil.SinkCore{Drv: "chgo", QueryID: st.ExecCfg.QueryID, Cols: slices.Clone(spec.Columns), Staged: make([]any, len(spec.Columns)), Obs: st.Obs, Tracker: st.Tracker, Cancel: st.Cancel},
		input:    input, reqCh: make(chan insertCmd), doDone: make(chan struct{}),
	}
	st.query.OnInput = sink.onInput
	go func() {
		defer close(sink.doDone)
		sink.doErr = d.runner.Do(st.ObsCtx, st.query)
	}()
	return sink, nil
}

type protoBlockStream struct {
	queryID               string
	obs                   *ckexec.Observation
	tracker               *drvutil.StatsTracker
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
func (*protoBlockStream) Totals() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *protoBlockStream) Stats() ckexec.QueryStats         { return s.tracker.Snapshot() }
func (s *protoBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	if ctx = cmp.Or(ctx, context.Background()); ctx.Err() != nil {
		return nil, s.fail(ctx.Err())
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
		if s.obs != nil {
			for _, c := range blk.Cols {
				s.totalBytes += drvutil.EstimateBytes(c.Slice)
			}
		}
		s.tracker.AddRows(1, rows)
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
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.Snapshot(), s.termErr)
	})
	return nil
}

type (
	capturedCol struct {
		name, rawType string
		data          proto.Column
	}
	capturingResult struct{ cols []capturedCol }
)

func (r *capturingResult) DecodeResult(reader *proto.Reader, version int, b proto.Block) error {
	if len(r.cols) == 0 {
		if b.Columns == 0 {
			return nil
		}
		r.cols = make([]capturedCol, b.Columns)
	} else if b.Columns != len(r.cols) {
		return fmt.Errorf("chgo: %d result columns != %d", b.Columns, len(r.cols))
	}
	for i := range b.Columns {
		colName, err := reader.Str()
		colTypeRaw := ""
		if err == nil {
			colTypeRaw, err = reader.Str()
		}
		if err != nil {
			return err
		}
		if proto.FeatureCustomSerialization.In(version) {
			if custom, err := reader.Bool(); err != nil || custom {
				return cmp.Or(err, errors.New("chgo: unsupported custom serialization"))
			}
		}
		c, ct := &r.cols[i], proto.ColumnType(colTypeRaw)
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
func takeProto[T any, S ~[]T](p *S, n int) []T {
	out := []T((*p)[:n:n])
	*p = nil
	return out
}
func extractProtoColumn(info ckexec.ColumnInfo, col proto.Column, rows int) (*ckexec.MemColumn, error) {
	if tc, ok := col.(*typedProtoCol); ok {
		col = tc.Column
	}
	var sl any
	switch c := col.(type) {
	case *proto.ColUInt64:
		sl = takeProto[uint64](c, rows)
	case *proto.ColInt64:
		sl = takeProto[int64](c, rows)
	case *proto.ColFloat64:
		sl = takeProto[float64](c, rows)
	case *proto.ColStr:
		var all string
		if len(c.Buf) > 0 {
			all = unsafe.String(&c.Buf[0], len(c.Buf))
			c.Buf = nil
		}
		vals := make([]string, rows)
		for i, p := range c.Pos[:rows] {
			vals[i] = all[p.Start:p.End]
		}
		sl = vals
	case *proto.ColJSONStr:
		vals := make([]cktype.JSONDoc, rows)
		for i := range rows {
			doc, err := cktype.ParseJSONDoc(c.RowBytes(i))
			if err != nil {
				return nil, ckexec.NewDecodeError("", info.Name, info.Type, i, c.Row(i), err)
			}
			vals[i] = doc
		}
		sl = vals
	case *proto.ColLowCardinality[string]:
		sl = mapRows(rows, c.Row)
	case *proto.ColBFloat16:
		sl = mapRows(rows, func(i int) cktype.BFloat16 { return cktype.BFloat16FromBits((*c)[i]) })
	case *proto.ColDate:
		sl = mapRows(rows, func(i int) cktype.Date { return cktype.Date((*c)[i]) })
	case *proto.ColDate32:
		sl = mapRows(rows, func(i int) cktype.Date32 { return cktype.Date32((*c)[i]) })
	case *proto.ColDateTime:
		if c.Location == nil || c.Location == time.UTC {
			out := make([]time.Time, rows)
			for i, sec := range c.Data[:rows] {
				out[i] = time.Unix(int64(sec), 0).UTC()
			}
			sl = out
		} else {
			sl = mapRows(rows, c.Row)
		}
	case *proto.ColDateTime64:
		sl = mapRows(rows, c.Row)
	case *proto.ColArr[uint8]:
		if raw, ok := any(c.Data).(*proto.ColUInt8); ok {
			flat, out, prev := takeProto[uint8](raw, len(*raw)), make([][]uint8, rows), uint64(0)
			for i, end := range c.Offsets[:rows] {
				out[i], prev = flat[prev:end:end], end
			}
			sl = out
		} else {
			sl = mapRows(rows, c.Row)
		}
	case *colLowCardinalityNullable:
		return c.extract(info, rows)
	case *colDynNull:
		return c.extract(info, rows)
	case *colDynArr:
		return c.extract(info, rows)
	case *colDynMap:
		return c.extract(info, rows)
	case *colDynTuple:
		return c.extract(info, rows)
	case *colQBit:
		return c.extract(info, rows)
	case *colDynEnum:
		return c.extract(info, rows)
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
		return nil, ckexec.NewDecodeError("", info.Name, info.Type, 0, nil, fmt.Errorf("chgo: unsupported column %T", col))
	}
	vals, innerType := make([]any, rows), drvutil.UnwrapTypeSQL(info.Type)
	for i := range rows {
		cell := rowFn.Call([]reflect.Value{reflect.ValueOf(i)})[0].Interface()
		nv, err := normalizeProtoCell(cell, innerType)
		if err != nil {
			return nil, ckexec.NewDecodeError("", info.Name, info.Type, i, cell, err)
		}
		vals[i] = nv
	}
	return drvutil.ToTypedColumn(info, vals), nil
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
		p, s := drvutil.ParseDecimalMeta(baseTypeSQL, 9, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), p, s)
	case proto.Decimal64:
		p, s := drvutil.ParseDecimalMeta(baseTypeSQL, 18, 0)
		return cktype.DecimalFromUnscaledInt64(int64(x), p, s)
	case proto.Decimal128:
		p, s := drvutil.ParseDecimalMeta(baseTypeSQL, 38, 0)
		return cktype.DecimalFromUnscaledInt128(cktype.Int128{x.Low, x.High}, p, s)
	case proto.Decimal256:
		p, s := drvutil.ParseDecimalMeta(baseTypeSQL, 76, 0)
		return cktype.DecimalFromUnscaledBigInt(cktype.Int256{x.Low.Low, x.Low.High, x.High.Low, x.High.High}.BigInt(), p, s)
	case interface{ ToIP() netip.Addr }:
		return x.ToIP(), nil
	}
	return cell, nil
}

type (
	insertCmd struct {
		commit, abort bool
		staged        []any
		reply         chan struct{}
	}
	protoInsertSink struct {
		drvutil.SinkCore
		input             proto.Input
		reqCh             chan insertCmd
		doDone, prevReply chan struct{}
		doErr             error
		sentBlocks        uint64
		commitAfterNext   bool
	}
)

func (s *protoInsertSink) wrapErr(err error) error {
	return mapDriverError("insert", s.QueryID, ckexec.ExecutionStateUnknown, err)
}
func (s *protoInsertSink) Flush(ctx context.Context) error  { return s.flushOrCommit(ctx, false) }
func (s *protoInsertSink) Commit(ctx context.Context) error { return s.flushOrCommit(ctx, true) }
func (s *protoInsertSink) flushOrCommit(ctx context.Context, commit bool) error {
	if commit && s.State == drvutil.SinkCommitted {
		return nil
	}
	if s.State != drvutil.SinkOpen {
		return drvutil.ValidationErr("insert", "chgo: sink closed", nil)
	}
	if ctx = cmp.Or(ctx, context.Background()); ctx.Err() != nil {
		return s.wrapErr(ctx.Err())
	}
	rowCount, bytesEst, err := s.ValidateRows(s.Obs != nil)
	if err != nil || (!commit && rowCount == 0) {
		if err != nil && commit {
			s.FinishObs(err)
		}
		return err
	}
	cmd := insertCmd{commit: commit}
	if !commit {
		cmd.reply = make(chan struct{})
	}
	if rowCount > 0 {
		cmd.staged = slices.Clone(s.Staged)
	}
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
		err = cmp.Or(s.doErr, error(drvutil.ValidationErr("insert", "chgo: insert stream closed", nil)))
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		s.Cancel()
		<-s.doDone
		err = s.wrapErr(err)
		s.FinishObs(err)
		return err
	}
	s.SentRows, s.SentBytes = s.SentRows+uint64(rowCount), s.SentBytes+bytesEst
	clear(s.Staged)
	if commit {
		s.State = drvutil.SinkCommitted
		s.FinishObs(nil)
	}
	return nil
}
func (s *protoInsertSink) Abort(_ context.Context) error {
	if s.State != drvutil.SinkOpen {
		return nil
	}
	s.State = drvutil.SinkAborted
	clear(s.Staged)
	select {
	case s.reqCh <- insertCmd{abort: true}:
	case <-s.doDone:
	default:
		s.Cancel()
	}
	<-s.doDone
	s.Cancel()
	var err error
	if s.doErr != nil && !errors.Is(s.doErr, context.Canceled) {
		err = s.wrapErr(s.doErr)
	}
	s.FinishObs(err)
	return err
}
func (s *protoInsertSink) Close() error {
	if s.State == drvutil.SinkClosed {
		return nil
	}
	var err error
	if s.State == drvutil.SinkOpen {
		err = s.Abort(context.Background())
	} else {
		s.Cancel()
		<-s.doDone
		s.FinishObs(nil)
	}
	s.State = drvutil.SinkClosed
	return err
}
func (s *protoInsertSink) onInput(ctx context.Context) error {
	if s.prevReply != nil {
		close(s.prevReply)
		s.prevReply = nil
	}
	if s.commitAfterNext {
		s.input.Reset()
		return io.EOF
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
			if err := appendProtoInputCol(s.input[i].Data, s.Cols[i].TypeSQL, st, cmd.commit); err != nil {
				return mapDriverError("insert", s.QueryID, ckexec.ExecutionStateNotSent, fmt.Errorf("col %q: %w", s.Cols[i].Name, err))
			}
		}
		if len(cmd.staged) > 0 {
			s.sentBlocks++
			if cmd.commit {
				s.commitAfterNext = true
				return nil
			}
		} else if cmd.commit {
			return io.EOF
		}
		s.prevReply = cmd.reply
		return nil
	}
}

type typedProtoCol struct {
	proto.Column
	typ proto.ColumnType
}

func wrapTypedInput(col proto.Column, t proto.ColumnType) proto.Column {
	if col == nil || t == "" || col.Type() == t {
		return col
	}
	return &typedProtoCol{col, t}
}
func (c *typedProtoCol) Type() proto.ColumnType { return c.typ }
func (c *typedProtoCol) DecodeState(r *proto.Reader) error {
	if sd, ok := c.Column.(proto.StateDecoder); ok {
		return sd.DecodeState(r)
	}
	return nil
}
func (c *typedProtoCol) EncodeState(b *proto.Buffer) {
	if se, ok := c.Column.(proto.StateEncoder); ok {
		se.EncodeState(b)
	}
}
func (c *typedProtoCol) Prepare() error {
	if p, ok := c.Column.(proto.Preparable); ok {
		return p.Prepare()
	}
	return nil
}

func isJSONProtoType(t proto.ColumnType) bool {
	return t == proto.ColumnTypeJSON || strings.HasPrefix(string(t), "JSON(")
}

func inferProtoColumn(t proto.ColumnType) (proto.Column, error) {
	t = proto.ColumnType(strings.TrimSpace(string(t)))
	if t.Base() == proto.ColumnTypeLowCardinality && t.Elem().Base() == proto.ColumnTypeNullable {
		inner := t.Elem().Elem()
		idxCol, e1 := inferProtoColumn(inner)
		stgCol, e2 := inferProtoColumn(inner)
		if err := cmp.Or(e1, e2); err != nil {
			return nil, err
		}
		return &colLowCardinalityNullable{ColLowCardinalityRaw: proto.ColLowCardinalityRaw{Index: idxCol}, staged: stgCol, innerSQL: string(inner)}, nil
	}
	if isJSONProtoType(t) {
		return new(proto.ColJSONStr), nil
	}
	switch t.Base() {
	case "SimpleAggregateFunction":
		parts := splitTopLevelTypeArgs(string(t.Elem()))
		if len(parts) != 2 {
			return nil, fmt.Errorf("chgo: invalid SimpleAggregateFunction type %q", t)
		}
		inner, err := inferProtoColumn(proto.ColumnType(parts[1]))
		if err != nil {
			return nil, err
		}
		return wrapTypedInput(inner, t), nil
	case proto.ColumnTypeQBit:
		return newColQBit(t)
	case proto.ColumnTypeEnum8, proto.ColumnTypeEnum16:
		return newColDynEnum(t)
	case proto.ColumnTypeFixedString:
		n, err := strconv.Atoi(strings.TrimSpace(string(t.Elem())))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("chgo: invalid FixedString size in %q", t)
		}
		return &proto.ColFixedStr{Size: n}, nil
	case proto.ColumnTypeNullable:
		innerSQL := strings.TrimSpace(string(t.Elem()))
		inner, err := inferProtoColumn(proto.ColumnType(innerSQL))
		if err != nil {
			return nil, err
		}
		return &colDynNull{values: inner, innerSQL: innerSQL, rawType: t}, nil
	case proto.ColumnTypeArray:
		if t == "Array(UInt8)" {
			var auto proto.ColAuto
			return auto.Data, auto.Infer(t)
		}
		elemSQL := strings.TrimSpace(string(t.Elem()))
		elem, err := inferProtoColumn(proto.ColumnType(elemSQL))
		if err != nil {
			return nil, err
		}
		return &colDynArr{data: elem, elemSQL: elemSQL, rawType: t}, nil
	case proto.ColumnTypeMap:
		parts := splitTopLevelTypeArgs(string(t.Elem()))
		if len(parts) != 2 {
			return nil, fmt.Errorf("chgo: invalid Map type %q", t)
		}
		kCol, err := inferProtoColumn(proto.ColumnType(parts[0]))
		if err != nil {
			return nil, err
		}
		vCol, err := inferProtoColumn(proto.ColumnType(parts[1]))
		if err != nil {
			return nil, err
		}
		return &colDynMap{keys: kCol, values: vCol, keySQL: parts[0], valSQL: parts[1], rawType: t}, nil
	case proto.ColumnTypeTuple:
		parts := splitTopLevelTypeArgs(string(t.Elem()))
		if len(parts) == 0 {
			return nil, fmt.Errorf("chgo: empty Tuple type %q", t)
		}
		cols := make([]proto.Column, len(parts))
		sqls := make([]string, len(parts))
		names := make([]string, len(parts))
		isNamed := true
		for i, p := range parts {
			names[i], sqls[i] = parseTupleField(p)
			if names[i] == "" {
				isNamed = false
			}
			col, err := inferProtoColumn(proto.ColumnType(sqls[i]))
			if err != nil {
				return nil, err
			}
			cols[i] = col
		}
		return &colDynTuple{cols: cols, colSQLs: sqls, fieldNames: names, isNamed: isNamed, rawType: t}, nil
	}
	switch t {
	case proto.ColumnTypeBFloat16:
		return new(proto.ColBFloat16), nil
	case proto.ColumnTypeLowCardinality.Sub(proto.ColumnTypeBFloat16):
		return new(proto.ColBFloat16).LowCardinality(), nil
	}
	var auto proto.ColAuto
	return auto.Data, auto.Infer(t)
}

func u128(lo, hi uint64) proto.UInt128 { return proto.UInt128{Low: lo, High: hi} }
func setOrAppend[T any, S ~[]T](dst *S, src []T, borrow bool) {
	if borrow && len(*dst) == 0 {
		*dst = S(src)
		return
	}
	*dst = append(*dst, src...)
}

func appendProtoInputCol(col proto.ColInput, typeSQL string, slice any, borrow bool) error {
	if slice == nil {
		return nil
	}
	if tc, ok := col.(*typedProtoCol); ok {
		col = tc.Column
	}
	switch c := col.(type) {
	case *proto.ColUInt64:
		if v, ok := slice.([]uint64); ok {
			setOrAppend(c, v, borrow)
			return nil
		}
	case *proto.ColInt64:
		if v, ok := slice.([]int64); ok {
			setOrAppend(c, v, borrow)
			return nil
		}
	case *proto.ColFloat64:
		if v, ok := slice.([]float64); ok {
			setOrAppend(c, v, borrow)
			return nil
		}
	case *proto.ColStr:
		if v, ok := slice.([]string); ok {
			total := 0
			for _, s := range v {
				total += len(s)
			}
			base := len(c.Pos)
			c.Buf, c.Pos = slices.Grow(c.Buf, total), slices.Grow(c.Pos, len(v))[:base+len(v)]
			for i, s := range v {
				start := len(c.Buf)
				c.Buf = append(c.Buf, s...)
				c.Pos[base+i] = proto.Position{Start: start, End: len(c.Buf)}
			}
			return nil
		}
	case *proto.ColJSONStr:
		switch v := slice.(type) {
		case []cktype.JSONDoc:
			for _, d := range v {
				c.Append(d.String())
			}
			return nil
		case []string:
			c.AppendArr(v)
			return nil
		}
	case *proto.ColDateTime:
		if v, ok := slice.([]time.Time); ok {
			base := len(c.Data)
			c.Data = slices.Grow(c.Data, len(v))[:base+len(v)]
			for i, tm := range v {
				c.Data[base+i] = proto.ToDateTime(tm)
			}
			return nil
		}
	case *proto.ColArr[uint8]:
		if v, ok := slice.([][]uint8); ok {
			if raw, ok := any(c.Data).(*proto.ColUInt8); ok {
				total := 0
				for _, row := range v {
					total += len(row)
				}
				base := len(c.Offsets)
				c.Offsets, *raw = slices.Grow(c.Offsets, len(v))[:base+len(v)], slices.Grow(*raw, total)
				cur := uint64(len(*raw))
				for i, row := range v {
					*raw, cur = append(*raw, row...), cur+uint64(len(row))
					c.Offsets[base+i] = cur
				}
				return nil
			}
			c.AppendArr(v)
			return nil
		}
	}
	rv := reflect.ValueOf(slice)
	if m := reflect.ValueOf(col).MethodByName("AppendArr"); m.IsValid() && m.Type().NumIn() == 1 && m.Type().NumOut() == 0 && m.Type().In(0) == rv.Type() {
		m.Call([]reflect.Value{rv})
		return nil
	}
	nulls, inner, innerSQL := unwrapNullableInput(col, typeSQL)
	for i := range rv.Len() {
		val := rv.Index(i).Interface()
		if nulls != nil {
			if a, ok := val.(interface{ AnyValue() (any, bool) }); ok {
				val, _ = a.AnyValue()
			}
			var flag uint8
			if val == nil {
				flag = 1
			}
			nulls.Append(flag)
		}
		if err := appendProtoRow(inner, innerSQL, val); err != nil {
			return err
		}
	}
	return nil
}

func unwrapNullableInput(col proto.ColInput, typeSQL string) (*proto.ColUInt8, proto.ColInput, string) {
	if tc, ok := col.(*typedProtoCol); ok {
		col = tc.Column
	}
	if cn, ok := col.(*colDynNull); ok {
		return &cn.nulls, cn.values, cn.innerSQL
	}
	if lc, ok := col.(*colLowCardinalityNullable); ok {
		return &lc.nulls, lc.staged, lc.innerSQL
	}
	if cv := reflect.ValueOf(col); strings.HasPrefix(strings.TrimSpace(typeSQL), "Nullable(") && cv.Kind() == reflect.Pointer {
		if nf, vf := cv.Elem().FieldByName("Nulls"), cv.Elem().FieldByName("Values"); nf.IsValid() && vf.IsValid() {
			if nCol, ok := nf.Addr().Interface().(*proto.ColUInt8); ok {
				if vCol, ok := vf.Interface().(proto.ColInput); ok {
					return nCol, vCol, drvutil.UnwrapTypeSQL(typeSQL)
				}
			}
		}
	}
	return nil, col, typeSQL
}

type colLowCardinalityNullable struct {
	proto.ColLowCardinalityRaw
	staged   proto.Column
	nulls    proto.ColUInt8
	innerSQL string
	decoded  bool
}

func (c *colLowCardinalityNullable) Type() proto.ColumnType {
	return proto.ColumnTypeLowCardinality.Sub(proto.ColumnTypeNullable.Sub(proto.ColumnType(c.innerSQL)))
}
func (c *colLowCardinalityNullable) Rows() int {
	if c.decoded {
		return c.ColLowCardinalityRaw.Rows()
	}
	return len(c.nulls)
}
func (c *colLowCardinalityNullable) Reset() {
	c.ColLowCardinalityRaw.Reset()
	c.staged.Reset()
	c.nulls.Reset()
	c.decoded = false
}
func (c *colLowCardinalityNullable) DecodeColumn(r *proto.Reader, rows int) error {
	c.decoded = true
	return c.ColLowCardinalityRaw.DecodeColumn(r, rows)
}
func (c *colLowCardinalityNullable) Prepare() error {
	c.ColLowCardinalityRaw.Reset()
	n := len(c.nulls)
	if n == 0 {
		return nil
	}
	if err := appendProtoRow(c.Index, c.innerSQL, nil); err != nil {
		return err
	}
	ext, err := extractProtoColumn(ckexec.ColumnInfo{Type: c.innerSQL}, c.staged, n)
	if err != nil {
		return err
	}
	rv, keys, dedup := reflect.ValueOf(ext.Slice), make([]int, n), make(map[any]int)
	for i := range n {
		if c.nulls[i] == 1 {
			continue
		}
		val := rv.Index(i).Interface()
		if existing, ok := dedup[val]; ok {
			keys[i] = existing
			continue
		}
		idx := c.Index.Rows()
		if err := appendProtoRow(c.Index, c.innerSQL, val); err != nil {
			return err
		}
		if t := reflect.TypeOf(val); t != nil && t.Comparable() {
			dedup[val] = idx
		}
		keys[i] = idx
	}
	c.Key = proto.KeyUInt8
	if dr := c.Index.Rows(); dr > math.MaxUint16+1 {
		c.Key = proto.KeyUInt32
	} else if dr > math.MaxUint8+1 {
		c.Key = proto.KeyUInt16
	}
	for _, k := range keys {
		c.AppendKey(k)
	}
	if p, ok := c.Index.(proto.Preparable); ok {
		return p.Prepare()
	}
	return nil
}
func (c *colLowCardinalityNullable) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	vals := make([]any, rows)
	if rows == 0 {
		return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
	}
	dictCol, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name, Type: c.innerSQL}, c.Index, c.Index.Rows())
	if err != nil {
		return nil, err
	}
	rv := reflect.ValueOf(dictCol.Slice)
	for i := range rows {
		var k int
		switch c.Key {
		case proto.KeyUInt8:
			k = int(c.Keys8[i])
		case proto.KeyUInt16:
			k = int(c.Keys16[i])
		case proto.KeyUInt32:
			k = int(c.Keys32[i])
		case proto.KeyUInt64:
			k = int(c.Keys64[i])
		}
		if k > 0 && k < rv.Len() {
			vals[i] = rv.Index(k).Interface()
		}
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
}

func appendProtoRow(col proto.ColInput, typeSQL string, v any) error {
	if tc, ok := col.(*typedProtoCol); ok {
		col = tc.Column
	}
	if handled, err := appendCompositeProtoRow(col, v); handled {
		return err
	}
	switch x := v.(type) {
	case nil:
		switch c := col.(type) {
		case *proto.ColJSONStr:
			v = "{}"
		case *proto.ColDateTime:
			v = time.Unix(0, 0).UTC()
		case *proto.ColDateTime64:
			v = proto.DateTime64(0)
		case *proto.ColFixedStr:
			v = make([]byte, c.Size)
		}
	case string:
		if fx, ok := col.(*proto.ColFixedStr); ok {
			b := make([]byte, fx.Size)
			copy(b, x)
			v = b
		}
	case cktype.JSONDoc:
		v = x.String()
	case cktype.BFloat16:
		v = x.Bits()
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
		} else {
			v = proto.ToIPv4(x)
		}
	case cktype.Decimal:
		spec, err := cktype.NewDecimalSpec(drvutil.ParseDecimalMeta(typeSQL, 38, 0))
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
	cv := reflect.ValueOf(col)
	if cv.Kind() == reflect.Pointer && cv.Elem().Kind() == reflect.Slice {
		et := cv.Elem().Type().Elem()
		vv := reflect.Zero(et)
		if v != nil {
			vv = reflect.ValueOf(v)
		}
		if vv.Type() == et {
			cv.Elem().Set(reflect.Append(cv.Elem(), vv))
			return nil
		}
	}
	if m := cv.MethodByName("Append"); m.IsValid() && m.Type().NumIn() == 1 && m.Type().NumOut() == 0 {
		et := m.Type().In(0)
		vv := reflect.Zero(et)
		if v != nil {
			vv = reflect.ValueOf(v)
		}
		if vv.Type() == et {
			m.Call([]reflect.Value{vv})
			return nil
		}
	}
	return fmt.Errorf("chgo: cannot append %T into %T (%s)", v, col, col.Type())
}

func buildExternalTables(op string, specs []query.ExternalTableSpec) ([]ch.ExternalTable, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]ch.ExternalTable, 0, len(specs))
	for _, spec := range specs {
		var input proto.Input
		type colTarget struct {
			nulls    *proto.ColUInt8
			inner    proto.ColInput
			innerSQL string
		}
		var targets []colTarget
		err := drvutil.ParseExternalTable(spec, func(cols []drvutil.ExtCol) error {
			input, targets = make(proto.Input, len(cols)), make([]colTarget, len(cols))
			for i, c := range cols {
				col, err := inferProtoColumn(proto.ColumnType(c.TypeSQL))
				if err != nil {
					return err
				}
				n, in, sql := unwrapNullableInput(col, c.TypeSQL)
				input[i] = proto.InputColumn{Name: c.Name, Data: wrapTypedInput(col, proto.ColumnType(c.TypeSQL))}
				targets[i] = colTarget{n, in, sql}
			}
			return nil
		}, func(vals []any) error {
			for i, t := range targets {
				if t.nulls != nil {
					var flag uint8
					if vals[i] == nil {
						flag = 1
					}
					t.nulls.Append(flag)
				}
				if err := appendProtoRow(t.inner, t.innerSQL, vals[i]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return nil, drvutil.ValidationErr(op, "chgo: "+err.Error(), err)
		}
		out = append(out, ch.ExternalTable{Name: spec.Name, Data: input})
	}
	return out, nil
}

func mapDriverError(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if ex, ok := ch.AsException(err); ok && ex != nil {
		return drvutil.SanitizeException(op, queryID, int(ex.Code), ex.Name, ex.Message, ex.Stack, err)
	}
	return drvutil.MapCommonErr(op, queryID, defaultState, err)
}
