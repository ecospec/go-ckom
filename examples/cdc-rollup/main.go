package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	name  = "cdc-rollup"
	title = "Roll up change data capture"
)

type ordersCDCTable struct {
	schema.Table[ordersCDCTable, schema.CapFinalizable]
	OrderID    schema.Col[uint32]
	CustomerID schema.Col[string]
	Status     schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	CreatedAt  schema.Col[time.Time]
	IsDeleted  schema.Col[int8]
	Version    schema.Col[uint64]
}

type currentOrdersTable struct {
	schema.Table[currentOrdersTable, schema.CapPlain]
	OrderID    schema.Col[uint32]
	CustomerID schema.Col[string]
	Status     schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	Day        schema.Col[cktype.Date]
}

type dailyRevenueTable struct {
	schema.Table[dailyRevenueTable, schema.CapPlain]
	Day     schema.Col[cktype.Date]
	Orders  schema.Col[uint64]
	Revenue schema.Col[cktype.Decimal]
}

var (
	ordersCDC = schema.DefineTemporary("orders_cdc", func(t *ordersCDCTable, d *schema.Def[schema.CapFinalizable]) {
		t.OrderID = d.Col("order_id", schema.UInt32())
		t.CustomerID = d.Col("customer_id", schema.String())
		t.Status = d.Col("status", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 2))
		t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
		t.IsDeleted = d.Col("_peerdb_is_deleted", schema.Int8())
		t.Version = d.Col("_peerdb_version", schema.UInt64())
		d.Engine(schema.ReplacingMergeTree(t.Version))
		d.OrderBy(t.OrderID)
	})
	currentOrders = schema.DefineTemporary("current_orders", func(t *currentOrdersTable, d *schema.Def[schema.CapPlain]) {
		t.OrderID = d.Col("order_id", schema.UInt32())
		t.CustomerID = d.Col("customer_id", schema.String())
		t.Status = d.Col("status", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 2))
		t.Day = d.Col("day", schema.Date())
		d.Engine(schema.Memory())
	})
	dailyRevenue = schema.DefineTemporary("daily_revenue", func(t *dailyRevenueTable, d *schema.Def[schema.CapPlain]) {
		t.Day = d.Col("day", schema.Date())
		t.Orders = d.Col("orders", schema.UInt64())
		t.Revenue = d.Col("revenue", schema.Decimal(38, 2))
		d.Engine(schema.Memory())
	})
)

type dailyTotal struct {
	Day     cktype.Date    `ch:"day" json:"day"`
	Orders  uint64         `ch:"orders" json:"orders"`
	Revenue cktype.Decimal `ch:"revenue" json:"revenue"`
}

func mustTimeUTC(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func fetchRows(ctx context.Context, drv ckexec.Executor, opts ...ckexec.SessionOption) ([]dailyTotal, error) {
	change := func(id uint32, customer, state, total, at string, deleted int8, ver uint64) []schema.Assignment {
		return []schema.Assignment{
			ordersCDC.OrderID.Set(id),
			ordersCDC.CustomerID.Set(customer),
			ordersCDC.Status.Set(state),
			ordersCDC.Amount.Set(cktype.MustParseDecimal(total)),
			ordersCDC.CreatedAt.Set(mustTimeUTC(at)),
			ordersCDC.IsDeleted.Set(deleted),
			ordersCDC.Version.Set(ver),
		}
	}

	var cleanupErr error
	opts = append(opts, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]dailyTotal, error) {
		for _, table := range []ckexec.TempTableDDLSource{ordersCDC, currentOrders, dailyRevenue} {
			if err := session.CreateTemporaryTable(ctx, table); err != nil {
				return nil, err
			}
		}

		syncInsert := ckexec.WithSettings(query.Setting("async_insert", 0))
		batch1, err := query.InsertInto(ordersCDC).
			Row(change(1, "c1", "paid", "120.00", "2026-02-01T09:00:00Z", 0, 1)...).
			Row(change(2, "c2", "paid", "80.50", "2026-02-01T15:30:00Z", 0, 1)...).
			Row(change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 0, 1)...).
			Row(change(4, "c3", "pending", "10.00", "2026-02-02T23:59:59.999Z", 0, 1)...).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, batch1, syncInsert); err != nil {
			return nil, err
		}

		batch2, err := query.InsertInto(ordersCDC).
			Row(change(2, "c2", "refunded", "80.50", "2026-02-01T15:30:00Z", 0, 2)...).
			Row(change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 1, 2)...).
			Row(change(4, "c3", "paid", "10.00", "2026-02-02T23:59:59.999Z", 0, 2)...).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, batch2, syncInsert); err != nil {
			return nil, err
		}

		utcDay := expr.Call("toDate", schema.Date(), ordersCDC.CreatedAt, expr.Lit(schema.String(), "UTC"))
		latest := query.From(ordersCDC).
			Pipe(query.Final).
			Where(ordersCDC.IsDeleted.Eq(0)).
			Select(ordersCDC.OrderID, ordersCDC.CustomerID, ordersCDC.Status, ordersCDC.Amount, utcDay.As("day"))
		// A tombstone must participate in FINAL before the deletion filter runs.
		rollupCurrent, err := query.InsertInto(currentOrders).FromSelect(latest).ToSQL(query.WithTarget(session.CompileTarget()))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, rollupCurrent, ckexec.WithSettings(
			query.Setting("async_insert", 0),
			query.Setting("optimize_move_to_prewhere_if_final", 0),
		)); err != nil {
			return nil, err
		}

		paid := query.From(currentOrders).
			Where(currentOrders.Status.Eq("paid")).
			GroupBy(currentOrders.Day).
			Select(
				currentOrders.Day,
				expr.Count().As("orders"),
				expr.Sum(currentOrders.Amount).Cast(schema.Decimal(38, 2)).As("revenue"),
			)
		rollupDaily, err := query.InsertInto(dailyRevenue).FromSelect(paid).ToSQL(query.WithTarget(session.CompileTarget()))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, rollupDaily, syncInsert); err != nil {
			return nil, err
		}

		readQuery := query.From(dailyRevenue).
			Select(dailyRevenue.Day, dailyRevenue.Orders, dailyRevenue.Revenue).
			OrderBy(dailyRevenue.Day.Asc())
		res, err := ckexec.ScanStructs[dailyTotal](ctx, session, readQuery)
		return res.Rows, err
	}, opts...)
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	rows, err := fetchRows(ctx, drv)
	if err != nil {
		return err
	}
	return writeJSON(os.Stdout, rows)
}

type capturePayload struct {
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Transport  string              `json:"transport"`
	Statements []capturedStatement `json:"statements"`
}

type capturedStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings map[string]any `json:"settings"`
	Format   string         `json:"format"`
}

type recordedRequest struct {
	sessionID string
	plan      query.CompiledPlan
	settings  map[string]any
	format    string
	isQuery   bool
}

type captureDriver struct {
	queryBlock func(query.CompiledPlan) ckexec.ColumnBlock
	mu         sync.Mutex
	requests   []recordedRequest
}

func (d *captureDriver) Capabilities() ckexec.DriverCap {
	return ckexec.CapHTTPParams | ckexec.CapSessions
}

func (d *captureDriver) CompileTarget() query.CompileTarget { return query.HTTPTarget() }

func (d *captureDriver) record(sessionID string, sessionSettings []query.SettingKV, plan query.CompiledPlan, format string, isQuery bool, opts []ckexec.ExecOption) {
	cfg := ckexec.ResolveExecOptions(opts...)
	settings := make(map[string]any, len(sessionSettings)+len(plan.ForcedSettings)+len(plan.UserSettings)+len(cfg.Settings))
	for _, kv := range sessionSettings {
		settings[kv.Key] = fmt.Sprint(kv.Value)
	}
	for k, v := range plan.EffectiveSettings() {
		settings[k] = fmt.Sprint(v)
	}
	for k, v := range cfg.Settings {
		settings[k] = fmt.Sprint(v)
	}
	d.mu.Lock()
	d.requests = append(d.requests, recordedRequest{
		sessionID: sessionID,
		plan:      plan,
		settings:  settings,
		format:    format,
		isQuery:   isQuery,
	})
	d.mu.Unlock()
}

func (d *captureDriver) QueryBlocks(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.record("", nil, plan, "JSON", true, opts)
	return &sliceBlockStream{blk: d.makeBlock(plan)}, nil
}

func (d *captureDriver) ExecPlan(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	d.record("", nil, plan, "", false, opts)
	return ckexec.ExecSummary{}, nil
}

func (d *captureDriver) OpenSession(_ context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return &captureSession{drv: d, id: cfg.ID, settings: cfg.Settings}, nil
}

func (d *captureDriver) makeBlock(plan query.CompiledPlan) ckexec.ColumnBlock {
	if d.queryBlock != nil {
		return d.queryBlock(plan)
	}
	return &ckexec.MemBlock{}
}

type captureSession struct {
	drv      *captureDriver
	id       string
	settings []query.SettingKV
}

func (s *captureSession) SessionID() string                  { return s.id }
func (s *captureSession) Capabilities() ckexec.DriverCap     { return s.drv.Capabilities() }
func (s *captureSession) CompileTarget() query.CompileTarget { return s.drv.CompileTarget() }
func (s *captureSession) Retire() error                      { return nil }
func (s *captureSession) Close() error                       { return nil }

func (s *captureSession) QueryBlocks(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	s.drv.record(s.id, s.settings, plan, "JSON", true, opts)
	return &sliceBlockStream{blk: s.drv.makeBlock(plan)}, nil
}

func (s *captureSession) ExecPlan(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	s.drv.record(s.id, s.settings, plan, "", false, opts)
	return ckexec.ExecSummary{}, nil
}

type sliceBlockStream struct {
	blk  ckexec.ColumnBlock
	sent bool
}

func (s *sliceBlockStream) NextBlock(_ context.Context) (ckexec.ColumnBlock, error) {
	if s.sent || s.blk == nil || s.blk.Rows() == 0 {
		return nil, io.EOF
	}
	s.sent = true
	return s.blk, nil
}
func (s *sliceBlockStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *sliceBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *sliceBlockStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{} }
func (s *sliceBlockStream) Close() error                         { return nil }

func capture(ctx context.Context) (capturePayload, error) {
	drv := &captureDriver{}
	if _, err := fetchRows(ctx, drv, ckexec.WithSessionID("capture_cdc_rollup")); err != nil {
		return capturePayload{}, err
	}

	labels := []string{
		"create orders_cdc",
		"create current_orders",
		"create daily_revenue",
		"insert orders_cdc",
		"insert orders_cdc",
		"insert current_orders",
		"insert daily_revenue",
		"select daily_revenue",
		"drop daily_revenue",
		"drop current_orders",
		"drop orders_cdc",
	}
	if len(drv.requests) != len(labels) {
		return capturePayload{}, fmt.Errorf("captured %d statements, want %d", len(drv.requests), len(labels))
	}
	payload := capturePayload{
		Name:       name,
		Title:      title,
		Transport:  "http",
		Statements: make([]capturedStatement, 0, len(drv.requests)),
	}
	for i, req := range drv.requests {
		params := make(map[string]any, len(req.plan.OrderedParams))
		for _, p := range req.plan.OrderedParams {
			params[p.Name] = p.HTTPText
		}
		settings := make(map[string]any, len(req.settings))
		maps.Copy(settings, req.settings)
		payload.Statements = append(payload.Statements, capturedStatement{
			Label:    labels[i],
			SQL:      req.plan.Statement,
			Params:   params,
			Settings: settings,
			Format:   req.format,
		})
	}
	return payload, nil
}

func writeJSON(out io.Writer, value any) error {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

func execute(ctx context.Context, captureJSON bool) (err error) {
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return writeJSON(os.Stdout, payload)
	}
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Database:  cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(ctx, client)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded SQL and parameters without connecting to ClickHouse")
	flag.Parse()
	if err := execute(context.Background(), *captureJSON); err != nil {
		log.Fatal(err)
	}
}
