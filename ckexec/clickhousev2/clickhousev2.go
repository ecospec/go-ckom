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
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/ext"
	"github.com/ClickHouse/clickhouse-go/v2/lib/column"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/drvutil"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"go.opentelemetry.io/otel/trace"
)

const (
	baseCapabilities = ckexec.CapNativeParams | ckexec.CapProgress | ckexec.CapStreaming |
		ckexec.CapColumnarBatch | ckexec.CapExternalTables | ckexec.CapJSON | ckexec.CapVariant | ckexec.CapDynamic | ckexec.CapQBit
	defaultBlockSize = 65536
)

var (
	cktypePkgPath = reflect.TypeFor[cktype.Decimal]().PkgPath()
	netipAddrType = reflect.TypeFor[netip.Addr]()
	bigTen        = big.NewInt(10)
)

type (
	WireCall struct {
		Statement string
		Params    clickhouse.Parameters
		Settings  clickhouse.Settings
	}
	Option func(*config)
	config struct {
		drvutil.CommonCfg
		blockSize        int
		protocol         clickhouse.Protocol
		sessionOpener    func(context.Context, ckexec.SessionConfig) (ckexec.SessionHandle, error)
		prepareBatchOpts []driver.PrepareBatchOption
	}
	Driver struct {
		conn      driver.Conn
		cfg       config
		closeOnce sync.Once
		closeErr  error
	}
	opState struct {
		*drvutil.OpBase
		settings clickhouse.Settings
		chCtx    context.Context
		stmt     string
	}
	colAccum interface {
		reset(int)
		scanDest() any
		push() error
		build(ckexec.ColumnInfo) *ckexec.MemColumn
	}
	rowResetter      interface{ resetRow() }
	primAccum[T any] struct {
		cur T
		buf []T
	}
	ptrAccum[T any] struct {
		cur *T
		buf []cktype.Nullable[T]
	}
	convAccum[R, O any] struct {
		cur  R
		buf  []O
		conv func(R) (O, error)
	}
	ptrConvAccum[R, O any] struct {
		cur  *R
		buf  []cktype.Nullable[O]
		conv func(R) (O, error)
	}
	anyAccum struct {
		dbType  string
		dest    any
		destVal reflect.Value
		buf     []any
	}
	rowsBlockStream struct {
		rows                  driver.Rows
		projections           []query.ProjectionMeta
		blockSize, prevRows   int
		withTotals            bool
		queryID               string
		obs                   *ckexec.Observation
		tracker               *drvutil.StatsTracker
		cancel                context.CancelFunc
		colInfo               []ckexec.ColumnInfo
		accums                []colAccum
		resetters             []rowResetter
		dests                 []any
		totals                *ckexec.MemBlock
		totalRows, totalBytes uint64
		termErr               error
		eof                   bool
		closeOnce             sync.Once
	}
	batchSink struct {
		drvutil.SinkCore
		batch driver.Batch
	}
)

var (
	_ ckexec.Executor        = (*Driver)(nil)
	_ ckexec.BatchExecutor   = (*Driver)(nil)
	_ ckexec.SessionExecutor = (*Driver)(nil)
)

func BuildWireCall(plan query.CompiledPlan) (WireCall, error) {
	stmt, keys, vals, err := drvutil.ExtractParams("clickhousev2", "build_wire_call", plan, true)
	if err != nil {
		return WireCall{}, err
	}
	var params clickhouse.Parameters
	if len(keys) > 0 {
		params = make(clickhouse.Parameters, len(keys))
		for i, k := range keys {
			params[k] = vals[i]
		}
	}
	settings, err := drvutil.MergeSettings("clickhousev2", "build_wire_call", nil, nil, plan.EffectiveSettings())
	return WireCall{stmt, params, clickhouse.Settings(settings)}, err
}

func WithDatabase(db string) Option { return func(c *config) { c.Database = db } }
func WithSettings(kvs ...query.SettingKV) Option {
	return func(c *config) { c.Settings = append(c.Settings, kvs...) }
}
func WithBlockSize(rows int) Option {
	return func(c *config) { c.blockSize = cmp.Or(max(rows, 0), defaultBlockSize) }
}
func WithCloseConn(closeConn bool) Option        { return func(c *config) { c.CloseUnderlying = closeConn } }
func WithPlugins(p ...ckexec.QueryPlugin) Option { return func(c *config) { c.AddPlugins(p) } }
func WithPrepareBatchOptions(o ...driver.PrepareBatchOption) Option {
	return func(c *config) { c.prepareBatchOpts = append(c.prepareBatchOpts, o...) }
}
func WithTimeout(d time.Duration) Option {
	return func(c *config) {
		if d > 0 {
			c.Timeout = d
		}
	}
}
func WithLogger(l *slog.Logger) Option {
	return func(c *config) {
		if l != nil {
			c.AddPlugins([]ckexec.QueryPlugin{ckexec.NewSlogPlugin(l)})
		}
	}
}

func Open(opt *clickhouse.Options, opts ...Option) (*Driver, error) {
	if opt == nil {
		return nil, drvutil.ValidationErr("open", "clickhousev2.Open: nil Options", nil)
	}
	for _, addr := range opt.Addr {
		if strings.Contains(addr, "://") {
			return nil, drvutil.ValidationErr("open", fmt.Sprintf("clickhousev2.Open: Options.Addr %q must be host:port without URL scheme; set Protocol: clickhouse.HTTP with host:port or use clickhousev2.OpenDSN(%q)", addr, addr), nil)
		}
	}
	base := cloneOptions(opt)
	conn, err := clickhouse.Open(cloneOptions(base))
	if err != nil {
		return nil, mapDriverError("open", "", ckexec.ExecutionStateNotSent, err)
	}
	defPort := 9000
	if base.Protocol == clickhouse.HTTP {
		defPort = 8123
	}
	cfg := config{CommonCfg: drvutil.CommonCfg{Database: base.Auth.Database, CloseUnderlying: true}, protocol: base.Protocol, blockSize: defaultBlockSize}
	if len(base.Addr) > 0 {
		cfg.InitAddr(base.Addr[0], defPort)
	}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	cfg.sessionOpener = optionsSessionOpener(base, cfg)
	return &Driver{conn: conn, cfg: cfg}, nil
}
func OpenDSN(dsn string, opts ...Option) (*Driver, error) {
	parsed, err := clickhouse.ParseDSN(dsn)
	if err != nil {
		return nil, drvutil.ValidationErr("open_dsn", fmt.Sprintf("clickhousev2.OpenDSN: %v", err), err)
	}
	return Open(parsed, opts...)
}
func Wrap(conn driver.Conn, opts ...Option) *Driver {
	cfg := config{blockSize: defaultBlockSize}
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return &Driver{conn: conn, cfg: cfg}
}
func (*Driver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *Driver) Capabilities() ckexec.DriverCap {
	caps := baseCapabilities
	if d != nil && d.cfg.protocol == clickhouse.HTTP {
		caps |= ckexec.CapHTTPParams
	} else {
		caps |= ckexec.CapTotals
	}
	if d != nil && d.cfg.sessionOpener != nil {
		caps |= ckexec.CapSessions | ckexec.CapTransactions
	}
	return caps
}
func (d *Driver) Ping(ctx context.Context) error {
	if ctx == nil || d == nil || d.conn == nil {
		return drvutil.ValidationErr("ping", "clickhousev2: nil context or driver", nil)
	}
	opCtx, cancel := drvutil.OpTimeoutCtx(ctx, d.cfg.Timeout)
	defer cancel()
	return mapDriverError("ping", "", ckexec.ExecutionStateUnknown, d.conn.Ping(opCtx))
}
func (d *Driver) Close() error {
	if d == nil || d.conn == nil || !d.cfg.CloseUnderlying {
		return nil
	}
	d.closeOnce.Do(func() { d.closeErr = d.conn.Close() })
	return d.closeErr
}
func (d *Driver) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	if ctx == nil || d == nil {
		return nil, drvutil.ValidationErr("open_session", "clickhousev2: nil context or driver", nil)
	}
	if d.cfg.sessionOpener == nil {
		return nil, fmt.Errorf("%w: clickhousev2 requires Open or OpenDSN for sessions", ckexec.ErrMissingCapability)
	}
	return d.cfg.sessionOpener(ctx, cfg)
}
func optionsSessionOpener(base *clickhouse.Options, baseCfg config) func(context.Context, ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return func(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
		if ctx == nil || ctx.Err() != nil {
			return nil, mapDriverError("open_session", "", ckexec.ExecutionStateNotSent, cmp.Or(ctx.Err(), errors.New("clickhousev2: nil context")))
		}
		so := cloneOptions(base)
		so.MaxOpenConns, so.MaxIdleConns, so.ConnMaxLifetime = 1, 1, 0
		extra, err := drvutil.MergeSettings("clickhousev2", "open_session", nil, cfg.Settings)
		if err != nil {
			return nil, err
		}
		if len(extra) > 0 || so.Protocol == clickhouse.HTTP {
			if so.Settings == nil {
				so.Settings = make(clickhouse.Settings, len(extra)+2)
			}
			maps.Copy(so.Settings, extra)
		}
		if so.Protocol == clickhouse.HTTP && cfg.ID != "" {
			so.Settings["session_id"] = cfg.ID
		}
		conn, err := clickhouse.Open(so)
		if err != nil {
			return nil, mapDriverError("open_session", "", ckexec.ExecutionStateNotSent, err)
		}
		if so.Protocol == clickhouse.Native {
			pCtx, cancel := drvutil.OpTimeoutCtx(ctx, baseCfg.Timeout)
			err = conn.Ping(pCtx)
			cancel()
			if err != nil {
				_ = conn.Close()
				return nil, mapDriverError("open_session", "", ckexec.ExecutionStateNotSent, err)
			}
		}
		sessCfg := baseCfg
		sessCfg.CloseUnderlying, sessCfg.sessionOpener = true, nil
		sessCfg.Settings, sessCfg.Plugins, sessCfg.prepareBatchOpts = slices.Clone(baseCfg.Settings), slices.Clone(baseCfg.Plugins), slices.Clone(baseCfg.prepareBatchOpts)
		drv := &Driver{conn: conn, cfg: sessCfg}
		return &drvutil.SessionHandle{Exec: drv, ID: cfg.ID, CloseFn: drv.Close, MapErr: func(op string, err error) error { return mapDriverError(op, "", ckexec.ExecutionStateNotSent, err) }}, nil
	}
}
func cloneOptions(opt *clickhouse.Options) *clickhouse.Options {
	cp := *opt
	cp.Addr, cp.Settings, cp.HttpHeaders = slices.Clone(opt.Addr), maps.Clone(opt.Settings), maps.Clone(opt.HttpHeaders)
	if opt.TLS != nil {
		cp.TLS = opt.TLS.Clone()
	}
	return &cp
}
func (st *opState) fail(mode string, err error) error {
	mapped := mapDriverError(mode, st.ExecCfg.QueryID, ckexec.ExecutionStateUnknown, err)
	st.Obs.Finish(0, 0, false, st.Tracker.Snapshot(), mapped)
	st.Cancel()
	return mapped
}
func (d *Driver) startOp(ctx context.Context, mode, db, table, format, stmt string, reqCaps query.DriverCapabilities, plan *query.CompiledPlan, specSettings []query.SettingKV, opts []ckexec.ExecOption) (*opState, error) {
	if ctx == nil || d == nil || d.conn == nil {
		return nil, drvutil.ValidationErr(mode, "clickhousev2: nil context or Conn", nil)
	}
	var call WireCall
	var extTables []*ext.Table
	op := "INSERT"
	if plan != nil {
		var err error
		if call, err = BuildWireCall(*plan); err != nil {
			return nil, err
		}
		if len(plan.ExternalTables) > 0 {
			if extTables, err = buildExternalTables(mode, plan.ExternalTables); err != nil {
				return nil, err
			}
		}
		stmt = call.Statement
		verb, _, _ := strings.Cut(strings.TrimSpace(stmt), " ")
		op = strings.ToUpper(cmp.Or(verb, mode))
	}
	base, err := drvutil.PrepareOp(ctx, d.cfg.CommonCfg, d.Capabilities(), "clickhousev2", mode, op, db, table, format, stmt, reqCaps, opts, mapDriverError)
	if err != nil {
		return nil, err
	}
	merged, err := drvutil.MergeSettings("clickhousev2", mode, d.cfg.Settings, specSettings, call.Settings, base.ExecCfg.Settings)
	if err != nil {
		base.Cancel()
		return nil, err
	}
	settings, qOpts := clickhouse.Settings(merged), make([]clickhouse.QueryOption, 0, 8)
	if len(call.Params) > 0 {
		qOpts = append(qOpts, clickhouse.WithParameters(call.Params))
	}
	if len(settings) > 0 {
		qOpts = append(qOpts, clickhouse.WithSettings(settings))
	}
	if base.ExecCfg.QueryID != "" {
		qOpts = append(qOpts, clickhouse.WithQueryID(base.ExecCfg.QueryID))
	}
	if len(extTables) > 0 {
		qOpts = append(qOpts, clickhouse.WithExternalTable(extTables...))
	}
	qOpts = append(qOpts,
		clickhouse.WithProgress(func(p *clickhouse.Progress) {
			if p != nil {
				base.Tracker.RecordProgress(ckexec.Progress{Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows, WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: p.Elapsed})
			}
		}),
		clickhouse.WithProfileInfo(func(p *clickhouse.ProfileInfo) {
			if p != nil {
				base.Tracker.RecordProfile(ckexec.ProfileInfo{Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes, AppliedLimit: p.AppliedLimit, RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit})
			}
		}),
	)
	if tc, ok := ckexec.TraceFromContext(base.ObsCtx); ok {
		ts, _ := trace.ParseTraceState(tc.TraceState)
		if sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID(tc.TraceID), SpanID: trace.SpanID(tc.SpanID), TraceFlags: trace.TraceFlags(tc.TraceFlags), TraceState: ts}); sc.IsValid() {
			qOpts = append(qOpts, clickhouse.WithSpan(sc))
		}
	}
	return &opState{base, settings, clickhouse.Context(base.ObsCtx, qOpts...), stmt}, nil
}

func (d *Driver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	st, err := d.startOp(ctx, "query", d.cfg.Database, "", "Native", "", plan.RequiredCaps, &plan, nil, opts)
	if err != nil {
		return nil, err
	}
	rows, err := d.conn.Query(st.chCtx, st.stmt)
	if err != nil {
		return nil, st.fail("query", err)
	}
	blkSize := max(d.cfg.blockSize, 1)
	if v, ok := st.settings["max_block_size"].(int); ok && v > 0 && v < blkSize {
		blkSize = v
	}
	return &rowsBlockStream{rows: rows, projections: plan.Projections, blockSize: blkSize, withTotals: plan.WithTotals, queryID: st.ExecCfg.QueryID, obs: st.Obs, tracker: st.Tracker, cancel: st.Cancel}, nil
}
func (d *Driver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	st, err := d.startOp(ctx, "exec", d.cfg.Database, "", "", "", plan.RequiredCaps, &plan, nil, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer st.Cancel()
	err = mapDriverError("exec", st.ExecCfg.QueryID, ckexec.ExecutionStateUnknown, d.conn.Exec(st.chCtx, st.stmt))
	stats := st.Tracker.Snapshot()
	st.Obs.Finish(0, 0, false, stats, err)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	return ckexec.ExecSummary{QueryID: st.ExecCfg.QueryID, Stats: stats}, nil
}
func (d *Driver) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if strings.TrimSpace(spec.Statement) == "" {
		return nil, drvutil.ValidationErr("insert", "clickhousev2.OpenInsert: empty statement", nil)
	}
	for _, c := range spec.Columns {
		if drvutil.HasQBitFloat64(c.TypeSQL) {
			return nil, drvutil.ValidationErr("insert", fmt.Sprintf("%s: clickhousev2 cannot write %s without float32 truncation (upstream ch-go#1313); use ckexec/chgo for lossless QBit(Float64, N)", ckexec.ErrMissingCapability, c.TypeSQL), ckexec.ErrMissingCapability)
		}
	}
	st, err := d.startOp(ctx, "insert", cmp.Or(spec.Database, d.cfg.Database), spec.Table, "Native", spec.Statement, spec.RequiredCaps, nil, spec.Settings, opts)
	if err != nil {
		return nil, err
	}
	batch, err := d.conn.PrepareBatch(st.chCtx, spec.Statement, d.cfg.prepareBatchOpts...)
	if err != nil {
		return nil, st.fail("insert", err)
	}
	return &batchSink{
		SinkCore: drvutil.SinkCore{Drv: "clickhousev2", QueryID: st.ExecCfg.QueryID, Cols: slices.Clone(spec.Columns), Staged: make([]any, len(spec.Columns)), Obs: st.Obs, Tracker: st.Tracker, Cancel: st.Cancel},
		batch:    batch,
	}, nil
}

func (a *primAccum[T]) reset(n int)   { a.buf = make([]T, 0, n) }
func (a *primAccum[T]) scanDest() any { return &a.cur }
func (a *primAccum[T]) push() error   { a.buf = append(a.buf, a.cur); return nil }
func (a *primAccum[T]) build(i ckexec.ColumnInfo) *ckexec.MemColumn {
	out := a.buf
	a.buf = nil
	return &ckexec.MemColumn{ColInfo: i, Slice: out}
}
func (a *ptrAccum[T]) reset(n int)   { a.buf = make([]cktype.Nullable[T], 0, n) }
func (a *ptrAccum[T]) scanDest() any { return &a.cur }
func (a *ptrAccum[T]) resetRow()     { a.cur = nil }
func (a *ptrAccum[T]) build(i ckexec.ColumnInfo) *ckexec.MemColumn {
	out := a.buf
	a.buf = nil
	return &ckexec.MemColumn{ColInfo: i, Slice: out}
}
func (a *ptrAccum[T]) push() error {
	var nv cktype.Nullable[T]
	if a.cur != nil {
		nv = cktype.Nullable[T]{Val: *a.cur, Valid: true}
	}
	a.buf = append(a.buf, nv)
	return nil
}
func (a *convAccum[R, O]) reset(n int)   { a.buf = make([]O, 0, n) }
func (a *convAccum[R, O]) scanDest() any { return &a.cur }
func (a *convAccum[R, O]) build(i ckexec.ColumnInfo) *ckexec.MemColumn {
	out := a.buf
	a.buf = nil
	return &ckexec.MemColumn{ColInfo: i, Slice: out}
}
func (a *convAccum[R, O]) push() error {
	v, err := a.conv(a.cur)
	if err == nil {
		a.buf = append(a.buf, v)
	}
	return err
}
func (a *ptrConvAccum[R, O]) reset(n int)   { a.buf = make([]cktype.Nullable[O], 0, n) }
func (a *ptrConvAccum[R, O]) scanDest() any { return &a.cur }
func (a *ptrConvAccum[R, O]) resetRow()     { a.cur = nil }
func (a *ptrConvAccum[R, O]) build(i ckexec.ColumnInfo) *ckexec.MemColumn {
	out := a.buf
	a.buf = nil
	return &ckexec.MemColumn{ColInfo: i, Slice: out}
}
func (a *ptrConvAccum[R, O]) push() error {
	var nv cktype.Nullable[O]
	if a.cur != nil {
		v, err := a.conv(*a.cur)
		if err != nil {
			return err
		}
		nv = cktype.Nullable[O]{Val: v, Valid: true}
	}
	a.buf = append(a.buf, nv)
	return nil
}
func (a *anyAccum) reset(n int)   { a.buf = make([]any, 0, n) }
func (a *anyAccum) scanDest() any { return a.dest }
func (a *anyAccum) resetRow()     { a.destVal.SetZero() }
func (a *anyAccum) build(i ckexec.ColumnInfo) *ckexec.MemColumn {
	vals := a.buf
	a.buf = nil
	return drvutil.ToTypedColumn(i, vals)
}
func (a *anyAccum) push() error {
	nv, err := normalizeScannedCell(a.destVal.Interface(), a.dbType)
	if err == nil {
		a.buf = append(a.buf, nv)
	}
	return err
}
func primF[T any]() func() colAccum { return func() colAccum { return &primAccum[T]{} } }
func ptrF[T any]() func() colAccum  { return func() colAccum { return &ptrAccum[T]{} } }
func uuidToCK(u uuid.UUID) (cktype.UUID, error) {
	return cktype.UUID(u), nil
}

var accumFactories = map[reflect.Type]func() colAccum{
	reflect.TypeFor[string]():           primF[string](),
	reflect.TypeFor[time.Time]():        primF[time.Time](),
	reflect.TypeFor[decimal.Decimal]():  func() colAccum { return &convAccum[decimal.Decimal, cktype.Decimal]{conv: decimalFromShopspring} },
	reflect.TypeFor[*decimal.Decimal](): func() colAccum { return &ptrConvAccum[decimal.Decimal, cktype.Decimal]{conv: decimalFromShopspring} },
	reflect.TypeFor[uuid.UUID]():        func() colAccum { return &convAccum[uuid.UUID, cktype.UUID]{conv: uuidToCK} },
	reflect.TypeFor[*uuid.UUID]():       func() colAccum { return &ptrConvAccum[uuid.UUID, cktype.UUID]{conv: uuidToCK} },
	reflect.TypeFor[net.IP]():           func() colAccum { return &convAccum[net.IP, netip.Addr]{conv: netIPToAddr} },
	reflect.TypeFor[*net.IP]():          func() colAccum { return &ptrConvAccum[net.IP, netip.Addr]{conv: netIPToAddr} },
	reflect.TypeFor[bool]():             primF[bool](),
	reflect.TypeFor[int8]():             primF[int8](),
	reflect.TypeFor[int16]():            primF[int16](),
	reflect.TypeFor[int32]():            primF[int32](),
	reflect.TypeFor[int64]():            primF[int64](),
	reflect.TypeFor[uint8]():            primF[uint8](),
	reflect.TypeFor[uint16]():           primF[uint16](),
	reflect.TypeFor[uint32]():           primF[uint32](),
	reflect.TypeFor[uint64]():           primF[uint64](),
	reflect.TypeFor[float32]():          primF[float32](),
	reflect.TypeFor[float64]():          primF[float64](),
	reflect.TypeFor[*string]():          ptrF[string](),
	reflect.TypeFor[*int32]():           ptrF[int32](),
	reflect.TypeFor[*int64]():           ptrF[int64](),
	reflect.TypeFor[*uint64]():          ptrF[uint64](),
	reflect.TypeFor[*float64]():         ptrF[float64](),
	reflect.TypeFor[*time.Time]():       ptrF[time.Time](),
	reflect.TypeFor[[]uint8]():          primF[[]uint8](),
	reflect.TypeFor[[]string]():         primF[[]string](),
	reflect.TypeFor[[]uuid.UUID]():      func() colAccum { return &convAccum[[]uuid.UUID, []cktype.UUID]{conv: uuidsToCK} },
	reflect.TypeFor[clickhouse.JSON]():  func() colAccum { return &convAccum[clickhouse.JSON, cktype.JSONDoc]{conv: jsonDocFromCH} },
	reflect.TypeFor[*clickhouse.JSON](): func() colAccum { return &convAccum[*clickhouse.JSON, cktype.JSONDoc]{conv: jsonDocFromCHPtr} },
}

func jsonDocFromCH(j clickhouse.JSON) (cktype.JSONDoc, error) {
	raw, err := j.MarshalJSON()
	if err != nil {
		return cktype.JSONDoc{}, err
	}
	return cktype.ParseJSONDoc(raw)
}
func jsonDocFromCHPtr(j *clickhouse.JSON) (cktype.JSONDoc, error) {
	if j == nil {
		return cktype.JSONDoc{}, nil
	}
	return jsonDocFromCH(*j)
}

func uuidsToCK(src []uuid.UUID) ([]cktype.UUID, error) {
	out := make([]cktype.UUID, len(src))
	for i, u := range src {
		out[i] = cktype.UUID(u)
	}
	return out, nil
}

func makeColAccum(scanType reflect.Type, dbType string) colAccum {
	if fn := accumFactories[scanType]; fn != nil {
		return fn()
	}
	ptr := reflect.ValueOf(new(any))
	if scanType != nil {
		ptr = reflect.New(scanType)
	}
	return &anyAccum{dbType, ptr.Interface(), ptr.Elem(), nil}
}

func (s *rowsBlockStream) fail(op string, state ckexec.ExecutionState, err error) error {
	s.termErr = mapDriverError(op, s.queryID, state, err)
	return s.termErr
}
func (s *rowsBlockStream) Totals() (ckexec.ColumnBlock, bool) { return s.totals, s.totals != nil }
func (s *rowsBlockStream) Stats() ckexec.QueryStats           { return s.tracker.Snapshot() }
func (s *rowsBlockStream) initSchema() error {
	if len(s.colInfo) > 0 {
		return nil
	}
	colTypes, colNames := s.rows.ColumnTypes(), s.rows.Columns()
	n := max(len(colNames), len(colTypes))
	s.colInfo, s.accums, s.dests = make([]ckexec.ColumnInfo, n), make([]colAccum, n), make([]any, n)
	for i := range n {
		var name, dbType string
		var scanType reflect.Type
		if i < len(colNames) {
			name = colNames[i]
		}
		if i < len(colTypes) && colTypes[i] != nil {
			name, dbType, scanType = cmp.Or(name, colTypes[i].Name()), colTypes[i].DatabaseTypeName(), colTypes[i].ScanType()
		} else if i < len(s.projections) {
			dbType = s.projections[i].TypeSQL
		}
		if drvutil.HasQBitFloat64(dbType) {
			return s.fail("query", ckexec.ExecutionStateRejected, fmt.Errorf("%w: clickhousev2 cannot read %s without float32 truncation (upstream ch-go#1313); use ckexec/chgo for lossless QBit(Float64, N)", ckexec.ErrMissingCapability, dbType))
		}
		s.colInfo[i] = ckexec.ColumnInfo{Name: name, Type: dbType}
		acc := makeColAccum(scanType, dbType)
		s.accums[i], s.dests[i] = acc, acc.scanDest()
		if rr, ok := acc.(rowResetter); ok {
			s.resetters = append(s.resetters, rr)
		}
	}
	return nil
}
func (s *rowsBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	ctx, rowCount := cmp.Or(ctx, context.Background()), 0
	for rowCount < s.blockSize {
		if rowCount&255 == 0 && ctx.Err() != nil {
			return nil, s.fail("query", ckexec.ExecutionStateUnknown, ctx.Err())
		}
		if !s.rows.Next() {
			s.eof = true
			if err := s.rows.Err(); err != nil {
				return nil, s.fail("query", ckexec.ExecutionStateUnknown, err)
			}
			break
		}
		if rowCount == 0 {
			if err := s.initSchema(); err != nil {
				return nil, err
			}
			capHint := min(max(s.prevRows, min(s.blockSize, 1024)), s.blockSize)
			for _, acc := range s.accums {
				acc.reset(capHint)
			}
		}
		for _, r := range s.resetters {
			r.resetRow()
		}
		if err := s.rows.Scan(s.dests...); err != nil {
			return nil, s.fail("decode", ckexec.ExecutionStateRejected, err)
		}
		for i, acc := range s.accums {
			if err := acc.push(); err != nil {
				return nil, s.fail("decode", ckexec.ExecutionStateRejected, ckexec.NewDecodeError("", s.colInfo[i].Name, s.colInfo[i].Type, rowCount, nil, err))
			}
		}
		rowCount++
	}
	var blk *ckexec.MemBlock
	if rowCount > 0 {
		s.prevRows = rowCount
		cols := make([]*ckexec.MemColumn, len(s.colInfo))
		for i, info := range s.colInfo {
			cols[i] = s.accums[i].build(info)
			if s.obs != nil {
				s.totalBytes += drvutil.EstimateBytes(cols[i].Slice)
			}
		}
		s.totalRows += uint64(rowCount)
		s.tracker.AddRows(0, uint64(rowCount))
		blk = &ckexec.MemBlock{RowCount: rowCount, Cols: cols}
	}
	if s.eof {
		if err := s.captureTotals(); err != nil {
			return nil, err
		}
	}
	if blk == nil {
		return nil, io.EOF
	}
	return blk, nil
}
func (s *rowsBlockStream) captureTotals() error {
	if err := s.initSchema(); err != nil {
		return err
	}
	if s.totals != nil || len(s.colInfo) == 0 {
		return nil
	}
	for _, r := range s.resetters {
		r.resetRow()
	}
	if err := s.rows.Totals(s.dests...); err != nil {
		if !errors.Is(err, sql.ErrNoRows) && s.withTotals {
			return s.fail("totals", ckexec.ExecutionStateUnknown, err)
		}
		return nil
	}
	cols := make([]*ckexec.MemColumn, len(s.colInfo))
	for i, info := range s.colInfo {
		s.accums[i].reset(1)
		if err := s.accums[i].push(); err != nil {
			return s.fail("totals", ckexec.ExecutionStateUnknown, err)
		}
		cols[i] = s.accums[i].build(info)
	}
	s.totals = &ckexec.MemBlock{RowCount: 1, Cols: cols}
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
		s.obs.Finish(s.totalRows, s.totalBytes, true, s.tracker.Snapshot(), s.termErr)
		s.cancel()
	})
	return closeErr
}

func normalizeScannedCell(v any, dbType string) (any, error) {
	for v != nil {
		rv := reflect.ValueOf(v)
		if rv.Kind() != reflect.Pointer {
			break
		}
		if rv.IsNil() {
			return nil, nil
		}
		v = rv.Elem().Interface()
	}
	switch x := v.(type) {
	case clickhouse.JSON:
		return jsonDocFromCH(x)
	case clickhouse.Variant:
		base := drvutil.UnwrapTypeSQL(dbType)
		isDyn := strings.HasPrefix(base, "Dynamic")
		if x.Nil() || !x.HasType() {
			if isDyn {
				return cktype.Dynamic{}, nil
			}
			return cktype.Variant{}, nil
		}
		inner, err := normalizeScannedCell(x.Any(), x.Type())
		if err != nil {
			return nil, err
		}
		if isDyn {
			return cktype.NewDynamic(x.Type(), inner)
		}
		return cktype.NewVariant(x.Type(), inner)
	case decimal.Decimal:
		return decimalFromShopspring(x)
	case uuid.UUID:
		return cktype.UUID(x), nil
	case net.IP:
		return netIPToAddr(x)
	case big.Int:
		switch drvutil.UnwrapTypeSQL(dbType) {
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
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			nv, err := normalizeScannedCell(elem, "")
			if err != nil {
				return nil, err
			}
			out[i] = nv
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, elem := range x {
			nv, err := normalizeScannedCell(elem, "")
			if err != nil {
				return nil, err
			}
			out[k] = nv
		}
		return out, nil
	}
	return v, nil
}
func netIPToAddr(ip net.IP) (netip.Addr, error) {
	if addr, ok := netip.AddrFromSlice(ip); ok {
		return addr.Unmap(), nil
	}
	return netip.Addr{}, nil
}
func decimalFromShopspring(x decimal.Decimal) (cktype.Decimal, error) {
	if x.IsZero() {
		return cktype.Decimal{}, nil
	}
	exp := x.Exponent()
	if exp > cktype.MaxDecimalDigits || exp < -cktype.MaxDecimalScale {
		return cktype.Decimal{}, cktype.ErrDecimalBudget
	}
	if exp <= 0 && x.NumDigits() <= 18 {
		return cktype.NewDecimal(x.CoefficientInt64(), -exp)
	}
	coef := x.Coefficient()
	if exp > 0 {
		return cktype.DecimalFromBigInt(new(big.Int).Mul(coef, new(big.Int).Exp(bigTen, big.NewInt(int64(exp)), nil)), 0)
	}
	return cktype.DecimalFromBigInt(coef, -exp)
}

func (s *batchSink) Flush(ctx context.Context) error  { return s.flushOrCommit(ctx, false) }
func (s *batchSink) Commit(ctx context.Context) error { return s.flushOrCommit(ctx, true) }
func (s *batchSink) flushOrCommit(ctx context.Context, commit bool) error {
	if commit && s.State == drvutil.SinkCommitted {
		return nil
	}
	if s.State != drvutil.SinkOpen {
		return drvutil.ValidationErr("insert", "clickhousev2: sink closed", nil)
	}
	if err := cmp.Or(ctx, context.Background()).Err(); err != nil {
		return mapDriverError("insert", s.QueryID, ckexec.ExecutionStateUnknown, err)
	}
	rowCount, _, err := s.ValidateRows(false)
	if err != nil || (!commit && rowCount == 0) {
		if err != nil && commit {
			s.FinishObs(err)
		}
		return err
	}
	var bytesEst uint64
	if rowCount > 0 {
		for i, st := range s.Staged {
			col := s.batch.Column(i)
			if col == nil {
				err = drvutil.ValidationErr("insert", fmt.Sprintf("clickhousev2: missing col %d", i), nil)
			} else if b, aErr := appendStagedColumn(col, st, s.Obs != nil); aErr != nil {
				err = mapDriverError("insert", s.QueryID, ckexec.ExecutionStateNotSent, fmt.Errorf("col %q: %w", s.Cols[i].Name, aErr))
			} else {
				bytesEst += b
			}
			if err != nil {
				if commit {
					s.FinishObs(err)
				}
				return err
			}
		}
	}
	clear(s.Staged)
	op := s.batch.Flush
	if commit {
		op = s.batch.Send
	}
	if err := mapDriverError("insert", s.QueryID, ckexec.ExecutionStateUnknown, op()); err != nil {
		s.FinishObs(err)
		return err
	}
	s.SentRows, s.SentBytes = s.SentRows+uint64(rowCount), s.SentBytes+bytesEst
	if commit {
		s.State = drvutil.SinkCommitted
		s.FinishObs(nil)
	}
	return nil
}
func (s *batchSink) Abort(_ context.Context) error {
	if s.State != drvutil.SinkOpen {
		return nil
	}
	s.State = drvutil.SinkAborted
	clear(s.Staged)
	var err error
	if s.batch != nil && !s.batch.IsSent() {
		err = mapDriverError("insert", s.QueryID, ckexec.ExecutionStateUnknown, s.batch.Abort())
	}
	s.FinishObs(err)
	return err
}
func (s *batchSink) Close() error {
	if s.State == drvutil.SinkClosed {
		return nil
	}
	defer s.Cancel()
	var err error
	if s.State == drvutil.SinkOpen {
		err = s.Abort(context.Background())
	} else {
		if s.batch != nil && !s.batch.IsSent() {
			_ = s.batch.Close()
		}
		s.FinishObs(nil)
	}
	s.State = drvutil.SinkClosed
	return err
}

func mapSlice[In, Out any](in []In, fn func(In) Out) []Out {
	out := make([]Out, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}
func canonicalTaggedType(typeName string) (string, error) {
	s := canonicalExtType(typeName)
	if s == "" {
		return "", errors.New("clickhousev2: empty tagged type name")
	}
	return s, nil
}
func toCHDriverScalar(v any) (any, error) {
	if a, ok := v.(interface{ AnyValue() (any, bool) }); ok {
		var valid bool
		v, valid = a.AnyValue()
		if !valid {
			return nil, nil
		}
	}
	switch x := v.(type) {
	case nil:
		return nil, nil
	case cktype.Decimal:
		return decimal.NewFromString(x.String())
	case cktype.JSONDoc, netip.Addr:
		return x.(fmt.Stringer).String(), nil
	case cktype.UUID:
		return uuid.UUID(x), nil
	case cktype.BFloat16:
		return x.Float32(), nil
	case cktype.QBit[cktype.BFloat16]:
		return mapSlice(x.Values(), cktype.BFloat16.Float32), nil
	case cktype.QBit[float32]:
		return x.Values(), nil
	case cktype.QBit[float64]:
		return nil, fmt.Errorf("%w: clickhousev2 cannot write QBit(Float64, N) without float32 truncation (upstream ch-go#1313); use ckexec/chgo", ckexec.ErrMissingCapability)
	case cktype.Ticks64:
		return x.Time()
	case interface{ Time() time.Time }:
		return x.Time(), nil
	case interface{ BigInt() *big.Int }:
		return x.BigInt(), nil
	}
	return v, nil
}
func toCHVariant(typeName string, val any, isNull bool) (clickhouse.Variant, error) {
	if isNull {
		return clickhouse.NewVariant(nil), nil
	}
	canon, err := canonicalTaggedType(typeName)
	if err != nil {
		return clickhouse.Variant{}, err
	}
	dv, err := toCHDriverScalar(val)
	if err != nil {
		return clickhouse.Variant{}, err
	}
	if dv == nil {
		return clickhouse.NewVariant(nil), nil
	}
	return clickhouse.NewVariantWithType(dv, canon), nil
}

func appendStagedColumn(col driver.BatchColumn, slice any, wantBytes bool) (uint64, error) {
	switch s := slice.(type) {
	case nil:
		return 0, nil
	case []cktype.Decimal:
		return uint64(len(s)) * 16, col.Append(mapSlice(s, cktype.Decimal.String))
	case []cktype.UUID:
		return uint64(len(s)) * 16, col.Append(mapSlice(s, func(u cktype.UUID) uuid.UUID { return uuid.UUID(u) }))
	case [][]cktype.UUID:
		out := make([][]uuid.UUID, len(s))
		var est uint64
		for i, row := range s {
			out[i] = mapSlice(row, func(u cktype.UUID) uuid.UUID { return uuid.UUID(u) })
			est += uint64(len(row)) * 16
		}
		return est, col.Append(out)
	case []cktype.Variant:
		out := make([]clickhouse.Variant, len(s))
		for i, item := range s {
			vt, err := toCHVariant(item.Type(), item.Value(), item.IsNull())
			if err != nil {
				return 0, err
			}
			out[i] = vt
		}
		return uint64(len(s)) * 16, col.Append(out)
	case []cktype.Dynamic:
		out := make([]clickhouse.Dynamic, len(s))
		for i, item := range s {
			vt, err := toCHVariant(item.Type(), item.Value(), item.IsNull())
			if err != nil {
				return 0, err
			}
			out[i] = vt
		}
		return uint64(len(s)) * 16, col.Append(out)
	}
	rv := reflect.ValueOf(slice)
	n, elem := rv.Len(), rv.Type().Elem()
	if elem.Kind() == reflect.Interface {
		var est uint64
		for i := range n {
			v, err := convertRowScalar(rv.Index(i).Interface())
			if err != nil {
				return 0, err
			}
			if err := col.AppendRow(v); err != nil {
				return 0, err
			}
			est += 8
		}
		return est, nil
	}
	dstElem, changed := driverGoType(elem)
	if !changed {
		var est uint64
		if wantBytes {
			est = drvutil.EstimateBytes(slice)
		}
		return est, col.Append(slice)
	}
	out := reflect.MakeSlice(reflect.SliceOf(dstElem), n, n)
	for i := range n {
		cv, err := convertToDriverValue(rv.Index(i), dstElem)
		if err != nil {
			return 0, err
		}
		out.Index(i).Set(cv)
	}
	var est uint64
	if wantBytes {
		est = drvutil.EstimateBytes(out.Interface())
	}
	return est, col.Append(out.Interface())
}

var (
	shopDecimalType  = reflect.TypeFor[decimal.Decimal]()
	googleUUIDType   = reflect.TypeFor[uuid.UUID]()
	netIPType        = reflect.TypeFor[net.IP]()
	stringType       = reflect.TypeFor[string]()
	float32Type      = reflect.TypeFor[float32]()
	float32SlType    = reflect.TypeFor[[]float32]()
	float64SlType    = reflect.TypeFor[[]float64]()
	timeType         = reflect.TypeFor[time.Time]()
	bigIntPtrType    = reflect.TypeFor[*big.Int]()
	chVariantType    = reflect.TypeFor[clickhouse.Variant]()
	chDynamicType    = reflect.TypeFor[clickhouse.Dynamic]()
	anyType          = reflect.TypeFor[any]()
	anySliceType     = reflect.TypeFor[[]any]()
	mapStringAnyType = reflect.TypeFor[map[string]any]()
)

func isCKNullableType(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && t.PkgPath() == cktypePkgPath && t.NumField() == 2 && strings.HasPrefix(t.Name(), "Nullable[")
}

func driverGoType(t reflect.Type) (reflect.Type, bool) {
	if isCKNullableType(t) {
		inner, _ := driverGoType(t.Field(0).Type)
		if inner.Kind() == reflect.Pointer {
			return inner, true
		}
		return reflect.PointerTo(inner), true
	}
	switch t {
	case reflect.TypeFor[cktype.Decimal]():
		return shopDecimalType, true
	case reflect.TypeFor[cktype.UUID]():
		return googleUUIDType, true
	case reflect.TypeFor[cktype.JSONDoc]():
		return stringType, true
	case netipAddrType:
		return netIPType, true
	case reflect.TypeFor[cktype.BFloat16]():
		return float32Type, true
	case reflect.TypeFor[cktype.QBit[cktype.BFloat16]](), reflect.TypeFor[cktype.QBit[float32]]():
		return float32SlType, true
	case reflect.TypeFor[cktype.QBit[float64]]():
		return float64SlType, true
	case reflect.TypeFor[cktype.Date](), reflect.TypeFor[cktype.Date32](), reflect.TypeFor[cktype.DateTime64](), reflect.TypeFor[cktype.Ticks64]():
		return timeType, true
	case reflect.TypeFor[cktype.Int128](), reflect.TypeFor[cktype.UInt128](), reflect.TypeFor[cktype.Int256](), reflect.TypeFor[cktype.UInt256]():
		return bigIntPtrType, true
	case reflect.TypeFor[cktype.Variant]():
		return chVariantType, true
	case reflect.TypeFor[cktype.Dynamic]():
		return chDynamicType, true
	case anySliceType, mapStringAnyType:
		return t, true
	}
	switch t.Kind() {
	case reflect.Slice:
		if et, ok := driverGoType(t.Elem()); ok {
			return reflect.SliceOf(et), true
		}
	case reflect.Map:
		kt, kOk := driverGoType(t.Key())
		vt, vOk := driverGoType(t.Elem())
		if kOk || vOk {
			return reflect.MapOf(kt, vt), true
		}
	case reflect.Pointer:
		if et, ok := driverGoType(t.Elem()); ok {
			if et.Kind() == reflect.Pointer {
				return et, true
			}
			return reflect.PointerTo(et), true
		}
	}
	return t, false
}

func convertRowScalar(v any) (any, error) {
	if a, ok := v.(interface{ AnyValue() (any, bool) }); ok {
		var valid bool
		v, valid = a.AnyValue()
		if !valid {
			return nil, nil
		}
	}
	switch x := v.(type) {
	case nil:
		return nil, nil
	case cktype.Decimal:
		return decimal.NewFromString(x.String())
	case cktype.JSONDoc:
		return x.String(), nil
	case netip.Addr:
		return net.IP(x.AsSlice()), nil
	case cktype.Variant:
		return toCHVariant(x.Type(), x.Value(), x.IsNull())
	case cktype.Dynamic:
		return toCHVariant(x.Type(), x.Value(), x.IsNull())
	case cktype.UUID:
		return uuid.UUID(x), nil
	case cktype.BFloat16:
		return x.Float32(), nil
	case cktype.QBit[cktype.BFloat16]:
		return mapSlice(x.Values(), cktype.BFloat16.Float32), nil
	case cktype.QBit[float32]:
		return x.Values(), nil
	case cktype.QBit[float64]:
		return nil, fmt.Errorf("%w: clickhousev2 cannot write QBit(Float64, N) without float32 truncation (upstream ch-go#1313); use ckexec/chgo", ckexec.ErrMissingCapability)
	case cktype.Ticks64:
		return x.Time()
	case interface{ Time() time.Time }:
		return x.Time(), nil
	case interface{ BigInt() *big.Int }:
		return x.BigInt(), nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			cv, err := convertRowScalar(item)
			if err != nil {
				return nil, err
			}
			out[i] = cv
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			cv, err := convertRowScalar(item)
			if err != nil {
				return nil, err
			}
			out[k] = cv
		}
		return out, nil
	}
	return v, nil
}

func convertToDriverValue(src reflect.Value, dstType reflect.Type) (reflect.Value, error) {
	srcType := src.Type()
	if srcType == dstType && dstType != anySliceType && dstType != mapStringAnyType && dstType != anyType {
		return src, nil
	}
	if isCKNullableType(srcType) {
		if !src.Field(1).Bool() {
			return reflect.Zero(dstType), nil
		}
		innerSrc := src.Field(0)
		if dstType.Kind() == reflect.Pointer && dstType != bigIntPtrType {
			elem, err := convertToDriverValue(innerSrc, dstType.Elem())
			if err != nil {
				return reflect.Value{}, err
			}
			ptr := reflect.New(dstType.Elem())
			ptr.Elem().Set(elem)
			return ptr, nil
		}
		return convertToDriverValue(innerSrc, dstType)
	}
	switch srcType.Kind() {
	case reflect.Slice:
		if src.IsNil() {
			return reflect.Zero(dstType), nil
		}
		n := src.Len()
		out := reflect.MakeSlice(dstType, n, n)
		et := dstType.Elem()
		for i := range n {
			cv, err := convertToDriverValue(src.Index(i), et)
			if err != nil {
				return reflect.Value{}, err
			}
			out.Index(i).Set(cv)
		}
		return out, nil
	case reflect.Map:
		if src.IsNil() {
			return reflect.Zero(dstType), nil
		}
		out := reflect.MakeMapWithSize(dstType, src.Len())
		kt, vt := dstType.Key(), dstType.Elem()
		for it := src.MapRange(); it.Next(); {
			ck, err := convertToDriverValue(it.Key(), kt)
			if err != nil {
				return reflect.Value{}, err
			}
			cv, err := convertToDriverValue(it.Value(), vt)
			if err != nil {
				return reflect.Value{}, err
			}
			out.SetMapIndex(ck, cv)
		}
		return out, nil
	case reflect.Pointer:
		if src.IsNil() {
			return reflect.Zero(dstType), nil
		}
		if dstType == bigIntPtrType {
			return convertToDriverValue(src.Elem(), dstType)
		}
		elem, err := convertToDriverValue(src.Elem(), dstType.Elem())
		if err != nil {
			return reflect.Value{}, err
		}
		ptr := reflect.New(dstType.Elem())
		ptr.Elem().Set(elem)
		return ptr, nil
	}
	v, err := convertRowScalar(src.Interface())
	if err != nil {
		return reflect.Value{}, err
	}
	if v == nil {
		return reflect.Zero(dstType), nil
	}
	rv := reflect.ValueOf(v)
	if rv.Type().AssignableTo(dstType) {
		return rv, nil
	}
	return reflect.Value{}, fmt.Errorf("clickhousev2: cannot convert %T to %v", v, dstType)
}
func mapDriverError(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if ex, ok := errors.AsType[*clickhouse.Exception](err); ok && ex != nil {
		return drvutil.SanitizeException(op, queryID, int(ex.Code), cmp.Or(ex.CodeName, ex.Name), ex.Message, ex.StackTrace, err)
	}
	return drvutil.MapCommonErr(op, queryID, defaultState, err)
}
func canonicalExtType(s string) string {
	s = strings.TrimSpace(s)
	for _, a := range [...]struct {
		pre string
		p   int
	}{{"Decimal32(", 9}, {"Decimal64(", 18}, {"Decimal128(", 38}, {"Decimal256(", 76}} {
		if inner, ok := strings.CutPrefix(s, a.pre); ok && strings.HasSuffix(inner, ")") {
			return fmt.Sprintf("Decimal(%d, %s)", a.p, strings.TrimSpace(inner[:len(inner)-1]))
		}
	}
	for _, w := range [...]string{"Nullable(", "LowCardinality(", "Array("} {
		if inner, ok := strings.CutPrefix(s, w); ok && strings.HasSuffix(inner, ")") {
			return w + canonicalExtType(inner[:len(inner)-1]) + ")"
		}
	}
	return s
}
func buildExternalTables(op string, specs []query.ExternalTableSpec) ([]*ext.Table, error) {
	tables := make([]*ext.Table, 0, len(specs))
	for _, spec := range specs {
		var tbl *ext.Table
		var extCols []drvutil.ExtCol
		err := drvutil.ParseExternalTable(spec, func(cols []drvutil.ExtCol) error {
			extCols = cols
			opts := make([]func(*ext.Table) error, len(cols))
			for i, c := range cols {
				opts[i] = ext.Column(c.Name, column.Type(canonicalExtType(c.TypeSQL)))
			}
			var e error
			tbl, e = ext.NewTable(spec.Name, opts...)
			return e
		}, func(vals []any) error {
			for i, v := range vals {
				switch x := v.(type) {
				case cktype.Decimal:
					vals[i], _ = decimal.NewFromString(x.String())
				case cktype.UUID:
					vals[i] = uuid.UUID(x)
				case interface{ Time() time.Time }:
					vals[i] = x.Time()
				case netip.Addr:
					vals[i] = net.IP(x.AsSlice())
				case []byte:
					if extCols[i].BaseKind == "FixedString" {
						vals[i] = string(x)
					}
				}
			}
			return tbl.Append(vals...)
		})
		if err != nil {
			return nil, drvutil.ValidationErr(op, "clickhousev2: "+err.Error(), err)
		}
		tables = append(tables, tbl)
	}
	return tables, nil
}
