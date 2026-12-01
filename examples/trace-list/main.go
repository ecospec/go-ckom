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
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

const (
	exampleName  = "trace-list"
	exampleTitle = "Trace list with filters and a total"
)

var (
	traceSchema = ckom.NewTableBuilder("traces", ckom.NewMemory())
	projectID   = ckom.AddColumn(traceSchema, ckom.Column("project_id", ckom.String()))
	traceID     = ckom.AddColumn(traceSchema, ckom.Column("trace_id", ckom.String()))
	traceName   = ckom.AddColumn(traceSchema, ckom.Column("name", ckom.String()))
	traceUser   = ckom.AddColumn(traceSchema, ckom.Column("user_id", ckom.String()))
	traceTags   = ckom.AddColumn(traceSchema, ckom.Column("tags", ckom.Array(ckom.String())))
	latencyMS   = ckom.AddColumn(traceSchema, ckom.Column("latency_ms", ckom.Float64()))
	totalCost   = ckom.AddColumn(traceSchema, ckom.Column("total_cost", ckom.Decimal(18, 6)))
	timestamp   = ckom.AddColumn(traceSchema, ckom.Column("timestamp", ckom.DateTime64(3, "UTC")))
	traces      = traceSchema.Build()
)

type traceFilters struct {
	Name, UserID, Tag *string
	MinLatencyMS      *float64
	From, To          *cktype.DateTime64
	Page, PageSize    uint64
}

type traceRow struct {
	TraceID   string            `db:"trace_id" json:"trace_id"`
	Name      string            `db:"name" json:"name"`
	UserID    string            `db:"user_id" json:"user_id"`
	LatencyMS float64           `db:"latency_ms" json:"latency_ms"`
	TotalCost cktype.Decimal    `db:"total_cost" json:"total_cost"`
	Timestamp cktype.DateTime64 `db:"timestamp" json:"timestamp"`
}

type tracePage struct {
	Total uint64     `json:"total"`
	Rows  []traceRow `json:"rows"`
}

func traceTime(minute int) (cktype.DateTime64, error) {
	return cktype.NewDateTime64(time.Date(2026, time.March, 1, 10, minute, 0, 0, time.UTC), 3)
}

func seedTraces(ctx context.Context, runner ckom.Runner) error {
	insert := ckom.Insert(traces)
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
		at, err := traceTime(row.minute)
		if err != nil {
			return err
		}
		cost, err := cktype.ParseDecimal(row.cost)
		if err != nil {
			return err
		}
		insert = insert.Values(
			ckom.Value(projectID, row.project), ckom.Value(traceID, row.id),
			ckom.Value(traceName, row.name), ckom.Value(traceUser, row.user),
			ckom.Value(traceTags, row.tags), ckom.Value(latencyMS, row.latency),
			ckom.Value(totalCost, cost), ckom.Value(timestamp, at),
		)
	}
	return insert.Exec(ctx, runner)
}

func listTraces(ctx context.Context, runner ckom.Runner, filters traceFilters) (tracePage, error) {
	page, size := cmp.Or(filters.Page, 1), cmp.Or(filters.PageSize, 2)
	if page-1 > math.MaxUint64/size {
		return tracePage{}, errors.New("trace page offset exceeds UInt64")
	}
	predicates := []ckom.BoolExpr{
		ckom.Eq(projectID, "acme"), ckom.EqOpt(traceName, filters.Name), ckom.EqOpt(traceUser, filters.UserID),
	}
	if filters.Tag != nil {
		predicates = append(predicates, ckom.Has(traceTags, *filters.Tag))
	}
	predicates = append(predicates, ckom.GteOpt(latencyMS, filters.MinLatencyMS),
		ckom.GteOpt(timestamp, filters.From), ckom.LtOpt(timestamp, filters.To))

	query := ckom.From(traces).Where(predicates...).
		OrderBy(ckom.Desc(timestamp), ckom.Asc(traceID)).Limit(size).Offset((page - 1) * size)
	rows, err := query.ScanStructs[traceRow](traceID, traceName, traceUser, latencyMS, totalCost, timestamp).All(ctx, runner)
	if err != nil {
		return tracePage{}, err
	}
	total, err := query.CountRows().One(ctx, runner)
	if err != nil {
		return tracePage{}, err
	}
	if rows == nil {
		rows = []traceRow{}
	}
	return tracePage{Total: total, Rows: rows}, nil
}

func withTraces(ctx context.Context, client *ckom.Client, use func(context.Context, *ckom.Session) error) error {
	var cleanupErr error
	_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, traces); err != nil {
			return struct{}{}, err
		}
		if err := seedTraces(ctx, session); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, use(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	var result tracePage
	err := withTraces(ctx, client, func(ctx context.Context, session *ckom.Session) (err error) {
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

func exampleSettings() ckom.Settings {
	return ckom.Settings{"async_insert": 0}
}

func statementLabel(req ckom.RecordedRequest) string {
	switch req.Operation {
	case "SELECT":
		if strings.HasPrefix(req.SQL, "SELECT count()") {
			return "count_traces"
		}
		return "list_traces"
	default:
		return strings.ToLower(req.Operation) + "_traces"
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

func captureWith(ctx context.Context, execute func(context.Context, *ckom.Client) error) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(captureResponse))
	defer server.Close()

	cfg := ckom.Config{Host: server.URL, DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: exampleSettings()}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return payload, err
	}
	recorder := ckom.NewRecordingTransport(transport)
	cfg.Transport = recorder
	client, err := ckom.Open(cfg)
	if err != nil {
		return payload, errors.Join(err, recorder.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := execute(ctx, client); err != nil {
		return payload, err
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for _, req := range recorder.Requests() {
		statement := captureStatement{
			Label: statementLabel(req), SQL: req.SQL, Format: req.Format,
			Params: map[string]string{}, Settings: map[string]string{},
		}
		maps.Copy(statement.Params, req.HTTPParams)
		for key, value := range req.Settings {
			statement.Settings[key] = fmt.Sprint(value)
		}
		if req.Body != "" {
			statement.SQL += "\n" + req.Body
		}
		payload.Statements = append(payload.Statements, statement)
	}
	return payload, nil
}

func captureResponse(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = r.PostForm.Get("query")
		} else {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
	}
	response := "Ok."
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "FORMAT JSON"):
		response = capturedRows(sql)
		w.Header().Set("Content-Type", "application/json")
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "), strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected ClickHouse statement", http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func connectAndRun(ctx context.Context) (err error) {
	client, err := ckom.Open(ckom.Config{
		Host: cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Auth: ckom.Auth{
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

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if *captureJSON {
		var payload capturePayload
		payload, err = capture(ctx)
		if err == nil {
			err = printJSON(os.Stdout, payload)
		}
	} else {
		err = connectAndRun(ctx)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
