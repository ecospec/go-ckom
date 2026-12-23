package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"math"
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
	exampleName  = "trace-list"
	exampleTitle = "Trace list with filters and a total"
)

type tracesTable struct {
	schema.Table[tracesTable, schema.CapPlain]
	ProjectID schema.Col[string]
	TraceID   schema.Col[string]
	Name      schema.Col[string]
	UserID    schema.Col[string]
	Tags      schema.Col[[]string]
	LatencyMS schema.Col[float64]
	TotalCost schema.Col[cktype.Decimal]
	Timestamp schema.Col[time.Time]
}

var traces = schema.DefineTemporary("traces", func(t *tracesTable, d *schema.Def[schema.CapPlain]) {
	d.Engine(schema.Memory())
	t.ProjectID = d.Col("project_id", schema.String())
	t.TraceID = d.Col("trace_id", schema.String())
	t.Name = d.Col("name", schema.String())
	t.UserID = d.Col("user_id", schema.String())
	t.Tags = d.Col("tags", schema.Array(schema.String()))
	t.LatencyMS = d.Col("latency_ms", schema.Float64())
	t.TotalCost = d.Col("total_cost", schema.Decimal(18, 6))
	t.Timestamp = d.Col("timestamp", schema.DateTime64(3, "UTC"))
})

type traceFilters struct {
	Name, UserID, Tag *string
	MinLatencyMS      *float64
	From, To          *time.Time
	Page, PageSize    uint64
}

type traceRow struct {
	TraceID   string         `db:"trace_id" json:"trace_id"`
	Name      string         `db:"name" json:"name"`
	UserID    string         `db:"user_id" json:"user_id"`
	LatencyMS float64        `db:"latency_ms" json:"latency_ms"`
	TotalCost cktype.Decimal `db:"total_cost" json:"total_cost"`
	Timestamp time.Time      `db:"timestamp" json:"timestamp"`
}

type tracePage struct {
	Total uint64     `json:"total"`
	Rows  []traceRow `json:"rows"`
}

func traceTime(minute int) time.Time {
	return time.Date(2026, time.March, 1, 10, minute, 0, 0, time.UTC)
}

func seedTraces(ctx context.Context, exec ckexec.Executor) error {
	ins := query.InsertInto(traces)
	for _, row := range []struct {
		project, id, name, user, cost string
		tags                          []string
		latency                       float64
		minute                        int
	}{
		{"acme", "t1", "chat", "alice", "0.001200", []string{"prod"}, 820, 0},
		{"acme", "t2", "chat", "bob", "0.004500", []string{"prod", "beta"}, 2400, 5},
		{"acme", "t3", "summarize", "alice", "0.002000", []string{"prod"}, 1500, 10},
		{"acme", "t4", "chat", "alice", "0.006100", []string{"staging"}, 3100, 15},
		{"acme", "t5", "chat", "carol", "0.000700", []string{}, 450, 15},
		{"other", "x1", "chat", "alice", "0.100000", []string{"prod"}, 9000, 20},
	} {
		cost, err := cktype.ParseDecimal(row.cost)
		if err != nil {
			return err
		}
		ins = ins.Row(
			traces.ProjectID.Set(row.project),
			traces.TraceID.Set(row.id),
			traces.Name.Set(row.name),
			traces.UserID.Set(row.user),
			traces.Tags.Set(row.tags),
			traces.LatencyMS.Set(row.latency),
			traces.TotalCost.Set(cost),
			traces.Timestamp.Set(traceTime(row.minute)),
		)
	}
	plan, err := ins.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, exec, plan)
	return err
}

func listTraces(ctx context.Context, exec ckexec.Executor, filters traceFilters) (tracePage, error) {
	page, size := cmp.Or(filters.Page, 1), cmp.Or(filters.PageSize, 2)
	if page-1 > math.MaxUint64/size {
		return tracePage{}, errors.New("trace page offset exceeds UInt64")
	}
	base := query.From(traces).Where(
		traces.ProjectID.Eq("acme"),
		expr.Opt(filters.Name, traces.Name.Eq),
		expr.Opt(filters.UserID, traces.UserID.Eq),
		expr.Opt(filters.Tag, func(tag string) expr.Bool { return expr.Has(traces.Tags, tag) }),
		expr.Opt(filters.MinLatencyMS, traces.LatencyMS.Gte),
		expr.Opt(filters.From, traces.Timestamp.Gte),
		expr.Opt(filters.To, traces.Timestamp.Lt),
	)
	pageQuery := base.
		Select(traces.TraceID, traces.Name, traces.UserID, traces.LatencyMS, traces.TotalCost, traces.Timestamp).
		OrderBy(traces.Timestamp.Desc(), traces.TraceID.Asc()).
		Limit(size).Offset((page - 1) * size)
	res, err := ckexec.ScanStructs[traceRow](ctx, exec, pageQuery)
	if err != nil {
		return tracePage{}, err
	}
	total, err := ckexec.Scalar[uint64](ctx, exec, base.Select(expr.Count().As("count")))
	if err != nil {
		return tracePage{}, err
	}
	rows := res.Rows
	if rows == nil {
		rows = []traceRow{}
	}
	return tracePage{Total: total, Rows: rows}, nil
}

func withTraces(ctx context.Context, drv ckexec.Executor, use func(context.Context, *ckexec.Session) error) error {
	var cleanupErr error
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, traces); err != nil {
			return struct{}{}, err
		}
		if err := seedTraces(ctx, session); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, use(ctx, session)
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	var result tracePage
	err := withTraces(ctx, drv, func(ctx context.Context, session *ckexec.Session) (err error) {
		result, err = listTraces(ctx, session, traceFilters{})
		return err
	})
	if err != nil {
		return err
	}
	if out, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return printJSON(out, result)
	}
	return nil
}

func exampleSettings() []query.SettingKV {
	return []query.SettingKV{query.Setting("async_insert", 0)}
}

func statementLabel(sql string) string {
	switch {
	case strings.HasPrefix(sql, "SELECT count()"):
		return "count_traces"
	case strings.HasPrefix(sql, "SELECT "):
		return "list_traces"
	case strings.HasPrefix(sql, "CREATE "):
		return "create_traces"
	case strings.HasPrefix(sql, "INSERT "):
		return "insert_traces"
	case strings.HasPrefix(sql, "DROP "):
		return "drop_traces"
	default:
		return "statement"
	}
}

func capturedRows(sql string) string {
	if strings.HasPrefix(sql, "SELECT count()") {
		return `{"meta":[{"name":"count","type":"UInt64"}],"data":[{"count":"5"}],"rows":1}`
	}
	return `{"meta":[{"name":"trace_id","type":"String"},{"name":"name","type":"String"},{"name":"user_id","type":"String"},{"name":"latency_ms","type":"Float64"},{"name":"total_cost","type":"Decimal(18, 6)"},{"name":"timestamp","type":"DateTime64(3, 'UTC')"}],"data":[{"trace_id":"t4","name":"chat","user_id":"alice","latency_ms":3100,"total_cost":"0.006100","timestamp":"2026-03-01T10:15:00.000Z"},{"trace_id":"t5","name":"chat","user_id":"carol","latency_ms":450,"total_cost":"0.000700","timestamp":"2026-03-01T10:15:00.000Z"}],"rows":2}`
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

type outputKey struct{}

func printJSON(w io.Writer, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(body, '\n'))
	return err
}

func capture(ctx context.Context) (capturePayload, error) {
	return captureWith(ctx, run)
}

func captureWith(ctx context.Context, execute func(context.Context, ckexec.Executor) error) (payload capturePayload, err error) {
	var (
		mu         sync.Mutex
		statements []captureStatement
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stmt, ok := serveCapture(w, r)
		if !ok {
			return
		}
		mu.Lock()
		statements = append(statements, stmt)
		mu.Unlock()
	}))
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

	if err := execute(ctx, client); err != nil {
		return payload, err
	}
	return capturePayload{
		Name:       exampleName,
		Title:      exampleTitle,
		Transport:  "http",
		Statements: statements,
	}, nil
}

func serveCapture(w http.ResponseWriter, r *http.Request) (captureStatement, bool) {
	queryParams := r.URL.Query()
	sql := queryParams.Get("query")
	params := map[string]string{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return captureStatement{}, false
		}
		if sql == "" {
			sql = r.PostForm.Get("query")
		}
		for key, values := range r.PostForm {
			if name, ok := strings.CutPrefix(key, "param_"); ok && len(values) > 0 {
				params[name] = values[0]
			}
		}
	} else if sql == "" {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return captureStatement{}, false
		}
		sql = string(body)
	}

	settings := map[string]string{}
	for key, values := range queryParams {
		if len(values) == 0 {
			continue
		}
		if name, ok := strings.CutPrefix(key, "param_"); ok {
			params[name] = values[0]
			continue
		}
		switch key {
		case "query", "query_id", "session_id", "session_check", "session_timeout", "database", "default_format":
		default:
			settings[key] = values[0]
		}
	}

	format := ""
	response := "Ok."
	switch {
	case strings.HasPrefix(sql, "SELECT "):
		format = cmp.Or(queryParams.Get("default_format"), "JSON")
		if trimmed, ok := strings.CutSuffix(sql, "\nFORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		} else if trimmed, ok := strings.CutSuffix(sql, " FORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		}
		response = capturedRows(sql)
		w.Header().Set("Content-Type", "application/json")
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "), strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected ClickHouse statement", http.StatusBadRequest)
		return captureStatement{}, false
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
	return captureStatement{
		Label:    statementLabel(sql),
		SQL:      sql,
		Params:   params,
		Settings: settings,
		Format:   format,
	}, true
}

func connectAndRun(ctx context.Context) (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		Database:       cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(context.WithValue(ctx, outputKey{}, os.Stdout), client)
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(os.Stdout, payload)
	}
	return connectAndRun(ctx)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
