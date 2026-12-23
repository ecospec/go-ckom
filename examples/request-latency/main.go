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
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	name  = "request-latency"
	title = "Merge exact request latency percentiles"
)

const (
	requestsName = "ckom_example_latency_requests"
	minutesName  = "ckom_example_latency_minutes"
	viewName     = "ckom_example_latency_mv"
)

type requestsTable struct {
	schema.Table[requestsTable, schema.CapMergeTree]
	TenantID   schema.Col[string]
	Operation  schema.Col[string]
	OccurredAt schema.Col[time.Time]
	Status     schema.Col[uint16]
	LatencyMS  schema.Col[float64]
}

type minutesTable struct {
	schema.Table[minutesTable, schema.CapFinalizable]
	TenantID      schema.Col[string]
	Operation     schema.Col[string]
	Minute        schema.Col[time.Time]
	RequestsState schema.Col[cktype.AggState[uint64]]
	AverageState  schema.Col[cktype.AggState[float64]]
	LatencyState  schema.Col[cktype.AggState[[]float64]]
}

var (
	stamp       = schema.DateTime64(3, "UTC")
	latencyType = schema.AggregateFunction[[]float64]("quantilesExact", []any{0.95, 0.99}, schema.Float64())

	requests = schema.Define(requestsName, func(t *requestsTable, d *schema.Def[schema.CapMergeTree]) {
		d.Engine(schema.MergeTree())
		t.TenantID = d.Col("tenant_id", schema.String())
		t.Operation = d.Col("operation", schema.String())
		t.OccurredAt = d.Col("occurred_at", stamp)
		t.Status = d.Col("status", schema.UInt16())
		t.LatencyMS = d.Col("latency_ms", schema.Float64())
		d.OrderBy(t.TenantID, t.Operation, t.OccurredAt)
	})
	minutes = schema.Define(minutesName, func(t *minutesTable, d *schema.Def[schema.CapFinalizable]) {
		d.Engine(schema.AggregatingMergeTree())
		t.TenantID = d.Col("tenant_id", schema.String())
		t.Operation = d.Col("operation", schema.String())
		t.Minute = d.Col("minute", stamp)
		t.RequestsState = d.Col("requests_state", schema.AggregateFunction[uint64]("count", nil))
		t.AverageState = d.Col("average_state", schema.AggregateFunction[float64]("avg", nil, schema.Float64()))
		t.LatencyState = d.Col("latency_state", latencyType)
		d.OrderBy(t.TenantID, t.Operation, t.Minute)
	})
)

type latencyTotal struct {
	Tenant    string    `db:"tenant_id" json:"tenant_id"`
	Operation string    `db:"operation" json:"operation"`
	Minute    time.Time `db:"minute" json:"minute"`
	Requests  uint64    `db:"requests" json:"requests"`
	AverageMS float64   `db:"average_ms" json:"average_ms"`
	P95MS     float64   `db:"p95_ms" json:"p95_ms"`
	P99MS     float64   `db:"p99_ms" json:"p99_ms"`
}

func mustParseUTC(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func compileMaterializedView() (query.CompiledPlan, error) {
	bucket := expr.ToStartOfInterval(requests.OccurredAt, cktype.MustNewInterval(1, cktype.Minute), expr.IntervalTZ("UTC")).Cast(stamp)
	latencyStateExpr := cksql.Expr(cksql.SQL("quantilesExactState(0.95, 0.99)(?)", requests.LatencyMS), latencyType)
	mvSelect := query.From(requests).
		Where(
			requests.Status.GteExpr(expr.Lit(schema.UInt16(), uint16(200))),
			requests.Status.LtExpr(expr.Lit(schema.UInt16(), uint16(300))),
		).
		GroupBy(requests.TenantID, requests.Operation, bucket).
		Select(
			requests.TenantID,
			requests.Operation,
			bucket.As("minute"),
			expr.Count().State().As("requests_state"),
			expr.Avg(requests.LatencyMS).State().As("average_state"),
			latencyStateExpr.As("latency_state"),
		)
	hdr, err := cksql.SQL("CREATE MATERIALIZED VIEW ? TO ?", cksql.Ident(viewName), minutes).ToSQL()
	if err != nil {
		return query.CompiledPlan{}, err
	}
	sel, err := mvSelect.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return query.CompiledPlan{}, err
	}
	return query.CompiledPlan{Statement: hdr.Statement + " AS " + sel.Statement}, nil
}

func fetchRows(ctx context.Context, drv ckexec.Executor) (_ []latencyTotal, err error) {
	requestsDDL, err := requests.CreateDDL()
	if err != nil {
		return nil, err
	}
	minutesDDL, err := minutes.CreateDDL()
	if err != nil {
		return nil, err
	}
	viewPlan, err := compileMaterializedView()
	if err != nil {
		return nil, err
	}

	var created []string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, table := range slices.Backward(created) {
			dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", cksql.Ident(table)).ToSQL()
			if dropErr == nil {
				_, dropErr = ckexec.Run(cleanup, drv, dropPlan)
			}
			if dropErr != nil {
				err = errors.Join(err, fmt.Errorf("drop %s: %w", table, dropErr))
			}
		}
	}()

	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: requestsDDL}); err != nil {
		return nil, err
	}
	created = append(created, requestsName)
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: minutesDDL}); err != nil {
		return nil, err
	}
	created = append(created, minutesName)
	if _, err := ckexec.Run(ctx, drv, viewPlan); err != nil {
		return nil, err
	}
	created = append(created, viewName)

	requestRow := func(tenantID, op, at string, code uint16, ms float64) []schema.Assignment {
		return []schema.Assignment{
			requests.TenantID.Set(tenantID),
			requests.Operation.Set(op),
			requests.OccurredAt.Set(mustParseUTC(at)),
			requests.Status.Set(code),
			requests.LatencyMS.Set(ms),
		}
	}
	var samples [][]schema.Assignment
	for i := 1; i <= 20; i++ {
		samples = append(samples, requestRow("alpha", "Search", "2026-01-01T00:00:00Z", 200, float64(i)))
	}
	samples = append(samples, requestRow("alpha", "Search", "2026-01-01T00:00:59.999Z", 299, 21))

	first := query.InsertInto(requests)
	for _, row := range samples[:10] {
		first = first.Row(row...)
	}
	for _, row := range [][]schema.Assignment{
		requestRow("alpha", "GetUser", "2026-01-01T00:00:15Z", 200, 100),
		requestRow("beta", "Search", "2026-01-01T00:00:20Z", 200, 500),
		requestRow("alpha", "Search", "2026-01-01T00:01:00Z", 200, 5),
		requestRow("alpha", "Search", "2025-12-31T23:59:59.999Z", 200, 9999),
		requestRow("alpha", "Search", "2026-01-01T00:00:30Z", 199, 9999),
	} {
		first = first.Row(row...)
	}

	second := query.InsertInto(requests)
	for _, row := range samples[10:] {
		second = second.Row(row...)
	}
	for _, row := range [][]schema.Assignment{
		requestRow("alpha", "GetUser", "2026-01-01T00:00:45Z", 200, 200),
		requestRow("beta", "Search", "2026-01-01T00:00:50Z", 200, 700),
		requestRow("alpha", "Search", "2026-01-01T00:01:59.999Z", 200, 15),
		requestRow("beta", "Search", "2026-01-01T00:01:00Z", 200, 40),
		requestRow("alpha", "Search", "2026-01-01T00:02:00Z", 200, 9999),
		requestRow("alpha", "Search", "2026-01-01T00:00:30Z", 300, 9999),
		requestRow("alpha", "Search", "2026-01-01T00:00:30Z", 500, 9999),
	} {
		second = second.Row(row...)
	}

	syncInsert := ckexec.WithSettings(query.Setting("async_insert", 0))
	for _, batch := range []query.InsertBuilder[schema.CapMergeTree]{first, second} {
		plan, err := batch.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, drv, plan, syncInsert); err != nil {
			return nil, err
		}
	}

	from := mustParseUTC("2026-01-01T00:00:00Z")
	to := mustParseUTC("2026-01-01T00:02:00Z")
	quantiles := expr.Merge(minutes.LatencyState)
	q := query.From(minutes).
		Where(minutes.Minute.Gte(from), minutes.Minute.Lt(to)).
		GroupBy(minutes.TenantID, minutes.Operation, minutes.Minute).
		OrderBy(minutes.TenantID.Asc(), minutes.Operation.Asc(), minutes.Minute.Asc()).
		Select(
			minutes.TenantID,
			minutes.Operation,
			minutes.Minute,
			expr.Merge(minutes.RequestsState).As("requests"),
			expr.Merge(minutes.AverageState).As("average_ms"),
			expr.Call("arrayElement", schema.Float64(), quantiles, expr.Lit(schema.UInt8(), uint8(1))).As("p95_ms"),
			expr.Call("arrayElement", schema.Float64(), quantiles, expr.Lit(schema.UInt8(), uint8(2))).As("p99_ms"),
		)
	res, err := ckexec.ScanStructs[latencyTotal](ctx, drv, q)
	return res.Rows, err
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
	case strings.HasPrefix(sql, "CREATE TABLE `"+requestsName+"`"):
		return "create " + requestsName
	case strings.HasPrefix(sql, "CREATE TABLE `"+minutesName+"`"):
		return "create " + minutesName
	case strings.HasPrefix(sql, "CREATE MATERIALIZED VIEW `"+viewName+"`"):
		return "create " + viewName
	case strings.HasPrefix(sql, "INSERT INTO `"+requestsName+"`"):
		return "insert " + requestsName
	case strings.HasPrefix(sql, "SELECT "):
		return "select " + minutesName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+viewName+"`"):
		return "drop " + viewName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+minutesName+"`"):
		return "drop " + minutesName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+requestsName+"`"):
		return "drop " + requestsName
	default:
		return "statement"
	}
}

func capture(ctx context.Context) (_ capturePayload, err error) {
	const emptyJSON = `{"meta":[{"name":"tenant_id","type":"String"},{"name":"operation","type":"String"},{"name":"minute","type":"DateTime64(3, 'UTC')"},{"name":"requests","type":"UInt64"},{"name":"average_ms","type":"Float64"},{"name":"p95_ms","type":"Float64"},{"name":"p99_ms","type":"Float64"}],"data":[],"rows":0}`
	var (
		mu         sync.Mutex
		statements []capturedStatement
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()
		sql := queryParams.Get("query")
		params := map[string]string{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if sql == "" {
				sql = r.PostForm.Get("query")
			}
			for key, values := range r.PostForm {
				if pName, ok := strings.CutPrefix(key, "param_"); ok && len(values) > 0 {
					params[pName] = values[0]
				}
			}
		} else if sql == "" {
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
			response = emptyJSON
			w.Header().Set("Content-Type", "application/json")
		}
		settings := map[string]string{}
		for key, values := range queryParams {
			if len(values) == 0 {
				continue
			}
			if pName, ok := strings.CutPrefix(key, "param_"); ok {
				params[pName] = values[0]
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
			Params:   params,
			Settings: settings,
			Format:   format,
		})
		mu.Unlock()
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:     []string{server.URL},
		DisableProxy:  true,
		DefaultFormat: "JSON",
	})
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if _, err := fetchRows(ctx, client); err != nil {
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
