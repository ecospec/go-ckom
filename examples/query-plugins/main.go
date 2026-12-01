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
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

const (
	name  = "query-plugins"
	title = "Log queries and tag HTTP requests"
)

const requestSource = "billing-worker"

type requestLogPlugin struct {
	mu         sync.Mutex
	statements []string
}

func (p *requestLogPlugin) Start(_ context.Context, start ckom.QueryStart) ckom.QueryScope {
	summary := start.Operation
	if start.Operation == "INSERT" || start.Operation == "SELECT" {
		summary += " " + start.Table
	}
	return ckom.QueryScope{Finish: func(end ckom.QueryEnd) {
		if end.ErrorKind != "" {
			summary += " failed"
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.statements = append(p.statements, summary)
	}}
}

func (p *requestLogPlugin) configure(cfg *ckom.Config) {
	ckom.WithPlugins(p)(cfg)
	ckom.WithHeaders(http.Header{"X-Request-Source": {requestSource}})(cfg)
}

type readingAverage struct {
	ProbeID string  `db:"probe_id" json:"probe_id"`
	Average float64 `db:"average" json:"average"`
}

func fetchRows(ctx context.Context, client *ckom.Client, opts ...ckom.SessionOption) ([]readingAverage, error) {
	table := ckom.NewTableBuilder("readings", ckom.NewMemory())
	probe := ckom.AddColumn(table, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(table, ckom.Column("signal", ckom.Float64()))
	readings := table.Build(ckom.TableOptions{Temporary: true})

	var cleanupErr error
	opts = append(opts, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]readingAverage, error) {
		if err := session.CreateTemporaryTable(ctx, readings); err != nil {
			return nil, err
		}
		if err := ckom.Insert(readings).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, 1.5)).
			Values(ckom.Value(probe, "alpha"), ckom.Value(signal, 2.5)).
			Values(ckom.Value(probe, "beta"), ckom.Value(signal, 4)).
			Exec(ctx, session, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			return nil, err
		}
		return ckom.From(readings).GroupBy(probe).OrderBy(ckom.Asc(probe)).
			ScanStructs[readingAverage](probe, ckom.As(fn.Avg(signal), "average")).All(ctx, session)
	}, opts...)
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	rows, err := fetchRows(ctx, client)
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
	Settings ckom.Settings  `json:"settings"`
	Format   string         `json:"format"`
}

func capture(ctx context.Context) (_ capturePayload, err error) {
	recorder := ckom.NewRecordingTransport(nil)
	cfg := ckom.Config{Protocol: ckom.ProtocolHTTP, Transport: recorder}
	(&requestLogPlugin{}).configure(&cfg)
	client, err := ckom.Open(cfg)
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if _, err := fetchRows(ctx, client, ckom.WithSessionName("capture_query_plugins")); err != nil {
		return capturePayload{}, err
	}

	requests := recorder.Requests()
	payload := capturePayload{Name: name, Title: title, Transport: "http",
		Statements: make([]capturedStatement, 0, len(requests))}
	for _, req := range requests {
		label := strings.ToLower(req.Operation)
		if req.Table != "" {
			label += " " + req.Table
		}
		// The statement contains FORMAT Values for seed inserts. The row body is separate.
		params := make(map[string]any, len(req.HTTPParams))
		for key, value := range req.HTTPParams {
			params[key] = value
		}
		settings := req.Settings
		if settings == nil {
			settings = ckom.Settings{}
		}
		payload.Statements = append(payload.Statements, capturedStatement{
			Label: label, SQL: req.SQL, Params: params,
			Settings: settings, Format: req.Format,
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
	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP,
		Host:     cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Database: cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckom.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
	}
	plugin := &requestLogPlugin{}
	plugin.configure(&cfg)
	client, err := ckom.Open(cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	runErr := run(ctx, client)
	return errors.Join(runErr, writeJSON(os.Stdout, map[string][]string{"lifecycle": plugin.statements}))
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded SQL and parameters without connecting to ClickHouse")
	flag.Parse()
	if err := execute(context.Background(), *captureJSON); err != nil {
		log.Fatal(err)
	}
}
