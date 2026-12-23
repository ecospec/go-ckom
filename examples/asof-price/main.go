package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	exampleName  = "asof-price"
	exampleTitle = "Latest quote with ASOF JOIN"
)

type tradesTable struct {
	schema.Table[tradesTable, schema.CapPlain]
	TradeID   schema.Col[uint32]
	Symbol    schema.Col[string]
	TradeTime schema.Col[time.Time]
}

type quotesTable struct {
	schema.Table[quotesTable, schema.CapPlain]
	Symbol    schema.Col[string]
	QuoteTime schema.Col[time.Time]
	Price     schema.Col[cktype.Decimal]
}

var (
	trades = schema.DefineTemporary("trades", func(t *tradesTable, d *schema.Def[schema.CapPlain]) {
		t.TradeID = d.Col("trade_id", schema.UInt32())
		t.Symbol = d.Col("symbol", schema.String())
		t.TradeTime = d.Col("trade_time", schema.DateTime64(3, "UTC"))
		d.Engine(schema.Memory())
	})
	quotes = schema.DefineTemporary("quotes", func(t *quotesTable, d *schema.Def[schema.CapPlain]) {
		t.Symbol = d.Col("symbol", schema.String())
		t.QuoteTime = d.Col("quote_time", schema.DateTime64(3, "UTC"))
		t.Price = d.Col("price", schema.Decimal(20, 5))
		d.Engine(schema.Memory())
	})
)

type tradePrice struct {
	TradeID uint32                          `ch:"trade_id" json:"tradeId"`
	Symbol  string                          `ch:"symbol" json:"symbol"`
	Price   cktype.Nullable[cktype.Decimal] `ch:"price" json:"price"`
	Matched bool                            `ch:"matched" json:"matched"`
}

func tradePrices(ctx context.Context, drv ckexec.Executor) ([]tradePrice, error) {
	atSecond := func(second int) time.Time {
		return time.Date(2026, time.January, 1, 10, 0, second, 0, time.UTC)
	}
	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]tradePrice, error) {
		if err := session.CreateTemporaryTable(ctx, trades); err != nil {
			return nil, err
		}
		if err := session.CreateTemporaryTable(ctx, quotes); err != nil {
			return nil, err
		}

		tradeInsert := query.InsertInto(trades)
		for _, row := range []struct {
			id     uint32
			symbol string
			second int
		}{
			{6, "BTCUSD", -1}, {4, "ETHUSD", 5}, {2, "BTCUSD", 5}, {8, "ETHUSD", 10},
			{5, "DOGEUSD", 20}, {1, "BTCUSD", 0}, {7, "BTCUSD", 30}, {3, "BTCUSD", 10},
		} {
			tradeInsert = tradeInsert.Row(
				trades.TradeID.Set(row.id),
				trades.Symbol.Set(row.symbol),
				trades.TradeTime.Set(atSecond(row.second)),
			)
		}
		tradePlan, err := tradeInsert.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, fmt.Errorf("compile seed trades: %w", err)
		}
		if _, err := ckexec.Run(ctx, session, tradePlan); err != nil {
			return nil, fmt.Errorf("seed trades: %w", err)
		}

		quoteInsert := query.InsertInto(quotes)
		for _, row := range []struct {
			symbol string
			second int
			price  string
		}{
			{"BTCUSD", 60, "99999.99999"}, {"ETHUSD", 10, "3510.54321"},
			{"BTCUSD", 0, "65000.00001"}, {"ETHUSD", 3, "3500.12345"}, {"BTCUSD", 10, "65010.00002"},
		} {
			decimal, err := cktype.ParseDecimal(row.price)
			if err != nil {
				return nil, err
			}
			quoteInsert = quoteInsert.Row(
				quotes.Symbol.Set(row.symbol),
				quotes.QuoteTime.Set(atSecond(row.second)),
				quotes.Price.Set(decimal),
			)
		}
		quotePlan, err := quoteInsert.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, fmt.Errorf("compile seed quotes: %w", err)
		}
		if _, err := ckexec.Run(ctx, session, quotePlan); err != nil {
			return nil, fmt.Errorf("seed quotes: %w", err)
		}

		q := query.From(trades).
			AsofLeftJoin(quotes, trades.Symbol.EqExpr(quotes.Symbol).And(trades.TradeTime.GteExpr(quotes.QuoteTime))).
			Select(
				trades.TradeID,
				trades.Symbol.As("symbol"),
				expr.Nullable(quotes.Price).As("price"),
				quotes.Symbol.IsNotNull().As("matched"),
			).
			OrderBy(trades.TradeID.Asc())
		res, err := ckexec.ScanStructs[tradePrice](ctx, session, q)
		return res.Rows, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	rows, err := tradePrices(ctx, drv)
	if err != nil || len(rows) == 0 {
		return err
	}
	return printJSON(rows)
}

type capturePayload struct {
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Transport  string              `json:"transport"`
	Statements []capturedStatement `json:"statements"`
}

type capturedStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

type recordedOp struct {
	plan     query.CompiledPlan
	settings map[string]string
	format   string
}

type recordingDriver struct {
	client   *ckhttp.Client
	base     map[string]string
	mu       sync.Mutex
	recorded []recordedOp
}

func (r *recordingDriver) Capabilities() ckexec.DriverCap   { return r.client.Capabilities() }
func (r *recordingDriver) CompileTarget() query.CompileTarget { return r.client.CompileTarget() }

func (r *recordingDriver) record(plan query.CompiledPlan, sessionSettings []query.SettingKV, format string, opts []ckexec.ExecOption) {
	cfg := ckexec.ResolveExecOptions(opts...)
	settings := make(map[string]string, len(r.base)+len(sessionSettings)+len(plan.ForcedSettings)+len(plan.UserSettings)+len(cfg.Settings))
	maps.Copy(settings, r.base)
	for _, kv := range sessionSettings {
		settings[kv.Key] = fmt.Sprint(kv.Value)
	}
	for k, v := range plan.EffectiveSettings() {
		settings[k] = fmt.Sprint(v)
	}
	for k, v := range cfg.Settings {
		settings[k] = fmt.Sprint(v)
	}
	r.mu.Lock()
	r.recorded = append(r.recorded, recordedOp{plan: plan, settings: settings, format: format})
	r.mu.Unlock()
}

func (r *recordingDriver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	r.record(plan, nil, "JSON", opts)
	return r.client.QueryBlocks(ctx, plan, opts...)
}

func (r *recordingDriver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	r.record(plan, nil, "", opts)
	return r.client.ExecPlan(ctx, plan, opts...)
}

func (r *recordingDriver) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	h, err := r.client.OpenSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &recordingSession{parent: r, handle: h, settings: cfg.Settings}, nil
}

type recordingSession struct {
	parent   *recordingDriver
	handle   ckexec.SessionHandle
	settings []query.SettingKV
}

func (s *recordingSession) SessionID() string                  { return s.handle.SessionID() }
func (s *recordingSession) Capabilities() ckexec.DriverCap     { return s.handle.Capabilities() }
func (s *recordingSession) CompileTarget() query.CompileTarget { return s.handle.CompileTarget() }
func (s *recordingSession) Retire() error                      { return s.handle.Retire() }
func (s *recordingSession) Close() error                       { return s.handle.Close() }

func (s *recordingSession) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	s.parent.record(plan, s.settings, "JSON", opts)
	return s.handle.QueryBlocks(ctx, plan, opts...)
}

func (s *recordingSession) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	s.parent.record(plan, s.settings, "", opts)
	return s.handle.ExecPlan(ctx, plan, opts...)
}

func capture(ctx context.Context) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:      []string{server.URL},
		DisableProxy:   true,
		DefaultFormat:  "JSON",
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return payload, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	baseSettings := make(map[string]string, len(exampleSettings()))
	for _, kv := range exampleSettings() {
		baseSettings[kv.Key] = fmt.Sprint(kv.Value)
	}
	recorder := &recordingDriver{client: client, base: baseSettings}
	if err := run(ctx, recorder); err != nil {
		return payload, err
	}

	labels := []string{"create trades", "create quotes", "insert trades", "insert quotes", "match trade prices", "drop quotes", "drop trades"}
	if len(recorder.recorded) != len(labels) {
		return payload, fmt.Errorf("captured %d statements, want %d", len(recorder.recorded), len(labels))
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for i, op := range recorder.recorded {
		params := make(map[string]string, len(op.plan.OrderedParams))
		for _, p := range op.plan.OrderedParams {
			params[p.Name] = p.HTTPText
		}
		payload.Statements = append(payload.Statements, capturedStatement{
			Label:    labels[i],
			SQL:      op.plan.Statement,
			Params:   params,
			Settings: op.settings,
			Format:   op.format,
		})
	}
	return payload, nil
}

func serveCapture(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sql = string(body)
	}

	var reply string
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "\nFORMAT JSON"):
		w.Header().Set("Content-Type", "application/json")
		reply = `{"meta":[{"name":"trade_id","type":"UInt32"},{"name":"symbol","type":"String"},{"name":"price","type":"Nullable(Decimal(20, 5))"},{"name":"matched","type":"UInt8"}],"data":[],"rows":0}`
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
		strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
		reply = "Ok.\n"
	default:
		http.Error(w, fmt.Sprintf("unexpected ClickHouse statement: %q", sql), http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, reply); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func exampleSettings() []query.SettingKV {
	return []query.SettingKV{query.Setting("async_insert", 0)}
}

func printJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Println(string(data))
	return err
}

func runLive(ctx context.Context) (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Database:  cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(ctx, client)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print the example's recorded SQL and parameters without ClickHouse")
	flag.Parse()
	ctx := context.Background()

	if *captureJSON {
		payload, err := capture(ctx)
		if err == nil {
			err = printJSON(payload)
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := runLive(ctx); err != nil {
		log.Fatal(err)
	}
}
