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
	name  = "usage-metering"
	title = "Merge minute usage totals"
)

const (
	eventsName  = "ckom_example_usage_events"
	minutesName = "ckom_example_usage_minutes"
	viewName    = "ckom_example_usage_mv"
)

type eventsTable struct {
	schema.Table[eventsTable, schema.CapMergeTree]
	TenantID   schema.Col[string]
	UserID     schema.Col[string]
	Meter      schema.Col[string]
	OccurredAt schema.Col[time.Time]
	Units      schema.Col[uint64]
}

type minutesTable struct {
	schema.Table[minutesTable, schema.CapFinalizable]
	TenantID    schema.Col[string]
	UserID      schema.Col[string]
	Meter       schema.Col[string]
	Minute      schema.Col[time.Time]
	UsageState  schema.Col[cktype.AggState[uint64]]
	EventsState schema.Col[cktype.AggState[uint64]]
}

var (
	stamp = schema.DateTime64(3, "UTC")

	events = schema.Define(eventsName, func(t *eventsTable, d *schema.Def[schema.CapMergeTree]) {
		d.Engine(schema.MergeTree())
		t.TenantID = d.Col("tenant_id", schema.String())
		t.UserID = d.Col("user_id", schema.String())
		t.Meter = d.Col("meter", schema.String())
		t.OccurredAt = d.Col("occurred_at", stamp)
		t.Units = d.Col("units", schema.UInt64())
		d.OrderBy(t.TenantID, t.UserID, t.Meter, t.OccurredAt)
	})
	minutes = schema.Define(minutesName, func(t *minutesTable, d *schema.Def[schema.CapFinalizable]) {
		d.Engine(schema.AggregatingMergeTree())
		t.TenantID = d.Col("tenant_id", schema.String())
		t.UserID = d.Col("user_id", schema.String())
		t.Meter = d.Col("meter", schema.String())
		t.Minute = d.Col("minute", stamp)
		t.UsageState = d.Col("usage_state", schema.AggregateFunction[uint64]("sum", nil, schema.UInt64()))
		t.EventsState = d.Col("events_state", schema.AggregateFunction[uint64]("count", nil))
		d.OrderBy(t.TenantID, t.UserID, t.Meter, t.Minute)
	})
)

type usageTotal struct {
	Tenant string    `db:"tenant_id" json:"tenant_id"`
	User   string    `db:"user_id" json:"user_id"`
	Minute time.Time `db:"minute" json:"minute"`
	Usage  uint64    `db:"usage" json:"usage"`
	Events uint64    `db:"events" json:"events"`
}

func mustParseUTC(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func compileMaterializedView() (query.CompiledPlan, error) {
	bucket := expr.ToStartOfInterval(events.OccurredAt, cktype.MustNewInterval(1, cktype.Minute), expr.IntervalTZ("UTC")).Cast(stamp)
	mvSelect := query.From(events).
		GroupBy(events.TenantID, events.UserID, events.Meter, bucket).
		Select(
			events.TenantID,
			events.UserID,
			events.Meter,
			bucket.As("minute"),
			expr.Sum(events.Units).State().As("usage_state"),
			expr.Count().State().As("events_state"),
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

func fetchRows(ctx context.Context, drv ckexec.Executor) (_ []usageTotal, err error) {
	eventsDDL, err := events.CreateDDL()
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

	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: eventsDDL}); err != nil {
		return nil, err
	}
	created = append(created, eventsName)
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: minutesDDL}); err != nil {
		return nil, err
	}
	created = append(created, minutesName)
	if _, err := ckexec.Run(ctx, drv, viewPlan); err != nil {
		return nil, err
	}
	created = append(created, viewName)

	eventRow := func(tenantID, userID, meterName, at string, n uint64) []schema.Assignment {
		return []schema.Assignment{
			events.TenantID.Set(tenantID),
			events.UserID.Set(userID),
			events.Meter.Set(meterName),
			events.OccurredAt.Set(mustParseUTC(at)),
			events.Units.Set(n),
		}
	}

	first := query.InsertInto(events).
		Row(eventRow("alpha", "alex", "api_tokens", "2026-01-01T00:00:00Z", 2)...).
		Row(eventRow("alpha", "alex", "api_tokens", "2026-01-01T00:00:59.999Z", 3)...).
		Row(eventRow("alpha", "blair", "api_tokens", "2026-01-01T00:00:15Z", 7)...).
		Row(eventRow("beta", "alex", "api_tokens", "2026-01-01T00:00:20Z", 11)...).
		Row(eventRow("alpha", "alex", "storage_bytes", "2026-01-01T00:00:30Z", 13)...).
		Row(eventRow("alpha", "alex", "api_tokens", "2025-12-31T23:59:59.999Z", 1000)...)

	second := query.InsertInto(events).
		Row(eventRow("alpha", "alex", "api_tokens", "2026-01-01T00:00:30Z", 5)...).
		Row(eventRow("alpha", "blair", "api_tokens", "2026-01-01T00:01:00Z", 17)...).
		Row(eventRow("beta", "alex", "api_tokens", "2026-01-01T00:01:59.999Z", 19)...).
		Row(eventRow("alpha", "alex", "api_tokens", "2026-01-01T00:01:00Z", 23)...).
		Row(eventRow("alpha", "alex", "api_tokens", "2026-01-01T00:02:00Z", 2000)...)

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
	q := query.From(minutes).
		Where(minutes.Meter.Eq("api_tokens"), minutes.Minute.Gte(from), minutes.Minute.Lt(to)).
		GroupBy(minutes.TenantID, minutes.UserID, minutes.Minute).
		OrderBy(minutes.TenantID.Asc(), minutes.UserID.Asc(), minutes.Minute.Asc()).
		Select(
			minutes.TenantID,
			minutes.UserID,
			minutes.Minute,
			expr.SumMerge(minutes.UsageState).As("usage"),
			expr.Merge(minutes.EventsState).As("events"),
		)
	res, err := ckexec.ScanStructs[usageTotal](ctx, drv, q)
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
	case strings.HasPrefix(sql, "CREATE TABLE `"+eventsName+"`"):
		return "create " + eventsName
	case strings.HasPrefix(sql, "CREATE TABLE `"+minutesName+"`"):
		return "create " + minutesName
	case strings.HasPrefix(sql, "CREATE MATERIALIZED VIEW `"+viewName+"`"):
		return "create " + viewName
	case strings.HasPrefix(sql, "INSERT INTO `"+eventsName+"`"):
		return "insert " + eventsName
	case strings.HasPrefix(sql, "SELECT "):
		return "select " + minutesName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+viewName+"`"):
		return "drop " + viewName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+minutesName+"`"):
		return "drop " + minutesName
	case strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+eventsName+"`"):
		return "drop " + eventsName
	default:
		return "statement"
	}
}

func capture(ctx context.Context) (_ capturePayload, err error) {
	const emptyJSON = `{"meta":[{"name":"tenant_id","type":"String"},{"name":"user_id","type":"String"},{"name":"minute","type":"DateTime64(3, 'UTC')"},{"name":"usage","type":"UInt64"},{"name":"events","type":"UInt64"}],"data":[],"rows":0}`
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
