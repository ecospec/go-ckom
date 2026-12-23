package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	name  = "query-plugins"
	title = "Log queries with slog, custom plugins, metrics, and HTTP headers"
)

const requestSource = "billing-worker"

type readingsTable struct {
	schema.Table[readingsTable, schema.CapPlain]
	ProbeID schema.Col[string]
	Signal  schema.Col[float64]
}

var readings = schema.DefineTemporary("readings", func(t *readingsTable, d *schema.Def[schema.CapPlain]) {
	d.Engine(schema.Memory())
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Signal = d.Col("signal", schema.Float64())
})

type requestLogPlugin struct {
	mu         sync.Mutex
	statements []string
}

func (p *requestLogPlugin) Start(_ context.Context, start ckexec.QueryStartEvent) ckexec.QueryScope {
	summary := start.Operation
	if start.Table != "" {
		summary += " " + start.Table
	}
	return ckexec.QueryScope{Finish: func(end ckexec.QueryFinishEvent) {
		if end.ErrorKind != "" {
			summary += " failed"
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.statements = append(p.statements, summary)
	}}
}

type metricsCollector struct {
	mu           sync.Mutex
	observations []ckotel.MetricObservation
}

func (m *metricsCollector) RecordQuery(_ context.Context, obs ckotel.MetricObservation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.observations = append(m.observations, obs)
}

type pluginBundle struct {
	lifecycle *requestLogPlugin
	metrics   *metricsCollector
	slogBuf   *bytes.Buffer
}

func configurePlugins(cfg *ckhttp.Config) *pluginBundle {
	bundle := &pluginBundle{
		lifecycle: &requestLogPlugin{},
		metrics:   &metricsCollector{},
		slogBuf:   &bytes.Buffer{},
	}
	logger := slog.New(slog.NewJSONHandler(bundle.slogBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg.Plugins = []ckexec.QueryPlugin{
		bundle.lifecycle,
		ckexec.NewSlogPlugin(logger),
		ckotel.NewMetricsPlugin(bundle.metrics),
	}
	cfg.Headers = http.Header{"X-Request-Source": {requestSource}}
	return bundle
}

type readingAverage struct {
	ProbeID string  `db:"probe_id" json:"probe_id"`
	Average float64 `db:"average" json:"average"`
}

func fetchRows(ctx context.Context, drv ckexec.Executor, opts ...ckexec.SessionOption) ([]readingAverage, error) {
	var cleanupErr error
	opts = append(opts, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]readingAverage, error) {
		if err := session.CreateTemporaryTable(ctx, readings); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(readings).
			Row(readings.ProbeID.Set("alpha"), readings.Signal.Set(1.5)).
			Row(readings.ProbeID.Set("alpha"), readings.Signal.Set(2.5)).
			Row(readings.ProbeID.Set("beta"), readings.Signal.Set(4)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, insPlan, ckexec.WithSettings(query.Setting("async_insert", 0))); err != nil {
			return nil, err
		}
		q := query.From(readings).
			Select(readings.ProbeID, expr.Avg(readings.Signal).As("average")).
			GroupBy(readings.ProbeID).
			OrderBy(readings.ProbeID.Asc())
		res, err := ckexec.ScanStructs[readingAverage](ctx, session, q)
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
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

func statementLabel(sql string) string {
	switch {
	case strings.HasPrefix(sql, "CREATE "):
		return "create readings"
	case strings.HasPrefix(sql, "INSERT "):
		return "insert readings"
	case strings.HasPrefix(sql, "SELECT "):
		return "select readings"
	case strings.HasPrefix(sql, "DROP "):
		return "drop readings"
	default:
		return "statement"
	}
}

func capture(ctx context.Context) (_ capturePayload, err error) {
	const rows = `{"meta":[{"name":"probe_id","type":"String"},{"name":"average","type":"Float64"}],"data":[{"probe_id":"alpha","average":2},{"probe_id":"beta","average":4}],"rows":2}`
	var (
		mu         sync.Mutex
		statements []capturedStatement
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()
		sql := queryParams.Get("query")
		if sql == "" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
		format := ""
		response := "Ok."
		if strings.HasPrefix(sql, "SELECT ") {
			format = cmp.Or(queryParams.Get("default_format"), "JSON")
			if trimmed, ok := strings.CutSuffix(sql, "\nFORMAT JSON"); ok {
				sql = trimmed
				format = "JSON"
			} else if trimmed, ok := strings.CutSuffix(sql, " FORMAT JSON"); ok {
				sql = trimmed
				format = "JSON"
			}
			response = rows
			w.Header().Set("Content-Type", "application/json")
		}
		settings := map[string]string{}
		for key, values := range queryParams {
			if len(values) == 0 {
				continue
			}
			switch key {
			case "query", "query_id", "session_id", "session_check", "session_timeout", "database", "default_format":
			default:
				settings[key] = values[0]
			}
		}
		mu.Lock()
		statements = append(statements, capturedStatement{
			Label:    statementLabel(sql),
			SQL:      sql,
			Params:   map[string]string{},
			Settings: settings,
			Format:   format,
		})
		mu.Unlock()
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()

	cfg := ckhttp.Config{
		Endpoints:     []string{server.URL},
		DisableProxy:  true,
		DefaultFormat: "JSON",
	}
	configurePlugins(&cfg)
	client, err := ckhttp.Open(cfg)
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if _, err := fetchRows(ctx, client, ckexec.WithSessionID("capture_query_plugins")); err != nil {
		return capturePayload{}, err
	}
	return capturePayload{
		Name:       name,
		Title:      title,
		Transport:  "http",
		Statements: statements,
	}, nil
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
	cfg := ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Database:  cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
	}
	bundle := configurePlugins(&cfg)
	client, err := ckhttp.Open(cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	runErr := run(ctx, client)
	return errors.Join(runErr, writeJSON(os.Stdout, map[string]any{
		"lifecycle":    bundle.lifecycle.statements,
		"metric_count": len(bundle.metrics.observations),
	}))
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded SQL and parameters without connecting to ClickHouse")
	flag.Parse()
	if err := execute(context.Background(), *captureJSON); err != nil {
		log.Fatal(err)
	}
}
