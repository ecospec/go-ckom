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
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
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

type latencyTotal struct {
	Tenant    string            `db:"tenant_id" json:"tenant_id"`
	Operation string            `db:"operation" json:"operation"`
	Minute    cktype.DateTime64 `db:"minute" json:"minute"`
	Requests  uint64            `db:"requests" json:"requests"`
	AverageMS float64           `db:"average_ms" json:"average_ms"`
	P95MS     float64           `db:"p95_ms" json:"p95_ms"`
	P99MS     float64           `db:"p99_ms" json:"p99_ms"`
}

func fetchRows(ctx context.Context, client *ckom.Client) (_ []latencyTotal, err error) {
	stamp := ckom.DateTime64(3, "UTC")
	source := ckom.NewTableBuilder(requestsName, ckom.NewMergeTree())
	tenant := ckom.AddColumn(source, ckom.Column("tenant_id", ckom.String()))
	operation := ckom.AddColumn(source, ckom.Column("operation", ckom.String()))
	occurredAt := ckom.AddColumn(source, ckom.Column("occurred_at", stamp))
	status := ckom.AddColumn(source, ckom.Column("status", ckom.UInt16()))
	latency := ckom.AddColumn(source, ckom.Column("latency_ms", ckom.Float64()))
	requests := source.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenant, operation, occurredAt}})

	target := ckom.NewTableBuilder(minutesName, ckom.NewAggregatingMergeTree())
	minuteTenant := ckom.AddColumn(target, ckom.Column("tenant_id", ckom.String()))
	minuteOperation := ckom.AddColumn(target, ckom.Column("operation", ckom.String()))
	minute := ckom.AddColumn(target, ckom.Column("minute", stamp))
	requestsState := ckom.AddColumn(target, ckom.Column("requests_state", ckom.AggregateFunction[uint64]("count")))
	averageState := ckom.AddColumn(target, ckom.Column("average_state", ckom.AggregateFunction[float64]("avg", ckom.Float64())))
	latencyType := ckom.AggregateFunction[[]float64]("quantilesExact(0.95, 0.99)", ckom.Float64())
	latencyState := ckom.AddColumn(target, ckom.Column("latency_state", latencyType))
	minutes := target.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{minuteTenant, minuteOperation, minute}})

	levels := []ckom.AnyExpr{ckom.Literal(ckom.Float64(), 0.95), ckom.Literal(ckom.Float64(), 0.99)}
	bucket := ckom.Cast(fn.ToStartOfInterval(occurredAt, fn.NewInterval(1, fn.UnitMinute), "UTC"), stamp)
	view := ckom.NewMaterializedView(viewName, ckom.MaterializedViewOptions{
		To: minutes,
		Select: ckom.From(requests).Where(ckom.GteExpr(status, ckom.Literal(ckom.UInt16(), 200)), ckom.LtExpr(status, ckom.Literal(ckom.UInt16(), 300))).
			GroupBy(tenant, operation, bucket).
			Select(tenant, operation, ckom.As(bucket, "minute"), ckom.As(fn.CountState(), "requests_state"),
				ckom.As(fn.AvgState(latency), "average_state"),
				ckom.As(ckom.ParametricFuncExpr[cktype.AggState[[]float64]]("quantilesExactState", levels, latency), "latency_state")),
	})

	var created []ckom.TableRef
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, table := range slices.Backward(created) {
			if dropErr := client.DropTableRef(cleanup, table, ckom.DropOptions{IfExists: true, Sync: true}); dropErr != nil {
				err = errors.Join(err, fmt.Errorf("drop %s: %w", table.Name, dropErr))
			}
		}
	}()
	if err := client.CreateTable(ctx, requests); err != nil {
		return nil, err
	}
	created = append(created, requests.Ref())
	if err := client.CreateTable(ctx, minutes); err != nil {
		return nil, err
	}
	created = append(created, minutes.Ref())
	if err := client.CreateMaterializedView(ctx, view); err != nil {
		return nil, err
	}
	created = append(created, view.Ref())

	request := func(tenantID, op, at string, code uint16, ms float64) []ckom.Assignment {
		return []ckom.Assignment{
			ckom.Value(tenant, tenantID), ckom.Value(operation, op),
			ckom.Value(occurredAt, cktype.MustParseDateTime64(at, 3)), ckom.Value(status, code), ckom.Value(latency, ms),
		}
	}
	var samples [][]ckom.Assignment
	for i := 1; i <= 20; i++ {
		samples = append(samples, request("alpha", "Search", "2026-01-01T00:00:00Z", 200, float64(i)))
	}
	samples = append(samples, request("alpha", "Search", "2026-01-01T00:00:59.999Z", 299, 21))

	first := ckom.Insert(requests).ValuesRows(samples[:10]...).ValuesRows(
		request("alpha", "GetUser", "2026-01-01T00:00:15Z", 200, 100),
		request("beta", "Search", "2026-01-01T00:00:20Z", 200, 500),
		request("alpha", "Search", "2026-01-01T00:01:00Z", 200, 5),
		request("alpha", "Search", "2025-12-31T23:59:59.999Z", 200, 9999),
		request("alpha", "Search", "2026-01-01T00:00:30Z", 199, 9999),
	)
	second := ckom.Insert(requests).ValuesRows(samples[10:]...).ValuesRows(
		request("alpha", "GetUser", "2026-01-01T00:00:45Z", 200, 200),
		request("beta", "Search", "2026-01-01T00:00:50Z", 200, 700),
		request("alpha", "Search", "2026-01-01T00:01:59.999Z", 200, 15),
		request("beta", "Search", "2026-01-01T00:01:00Z", 200, 40),
		request("alpha", "Search", "2026-01-01T00:02:00Z", 200, 9999),
		request("alpha", "Search", "2026-01-01T00:00:30Z", 300, 9999),
		request("alpha", "Search", "2026-01-01T00:00:30Z", 500, 9999),
	)
	syncInsert := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
	if err := first.Exec(ctx, client, syncInsert); err != nil {
		return nil, err
	}
	if err := second.Exec(ctx, client, syncInsert); err != nil {
		return nil, err
	}

	from := cktype.MustParseDateTime64("2026-01-01T00:00:00Z", 3)
	to := cktype.MustParseDateTime64("2026-01-01T00:02:00Z", 3)
	quantiles := ckom.ParametricWindowExpr[[]float64]("quantilesExactMerge", levels, latencyState)
	return ckom.From(minutes).Where(ckom.Gte(minute, from), ckom.Lt(minute, to)).
		GroupBy(minuteTenant, minuteOperation, minute).
		OrderBy(ckom.Asc(minuteTenant), ckom.Asc(minuteOperation), ckom.Asc(minute)).
		ScanStructs[latencyTotal](minuteTenant, minuteOperation, minute,
		ckom.As(fn.CountMerge(requestsState), "requests"), ckom.As(fn.AvgMerge(averageState), "average_ms"),
		ckom.As(fn.ArrayElement(quantiles, ckom.LiteralAny(1)), "p95_ms"),
		ckom.As(fn.ArrayElement(quantiles, ckom.LiteralAny(2)), "p99_ms")).All(ctx, client)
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

	client, err := ckom.Open(cfg)
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if _, err := fetchRows(ctx, client); err != nil {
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

	client, err := ckom.Open(cfg)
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
