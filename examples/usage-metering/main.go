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
	name  = "usage-metering"
	title = "Merge minute usage totals"
)

const (
	eventsName  = "ckom_example_usage_events"
	minutesName = "ckom_example_usage_minutes"
	viewName    = "ckom_example_usage_mv"
)

type usageTotal struct {
	Tenant string            `db:"tenant_id" json:"tenant_id"`
	User   string            `db:"user_id" json:"user_id"`
	Minute cktype.DateTime64 `db:"minute" json:"minute"`
	Usage  uint64            `db:"usage" json:"usage"`
	Events uint64            `db:"events" json:"events"`
}

func fetchRows(ctx context.Context, client *ckom.Client) (_ []usageTotal, err error) {
	stamp := ckom.DateTime64(3, "UTC")
	source := ckom.NewTableBuilder(eventsName, ckom.NewMergeTree())
	tenant := ckom.AddColumn(source, ckom.Column("tenant_id", ckom.String()))
	user := ckom.AddColumn(source, ckom.Column("user_id", ckom.String()))
	meter := ckom.AddColumn(source, ckom.Column("meter", ckom.String()))
	occurredAt := ckom.AddColumn(source, ckom.Column("occurred_at", stamp))
	units := ckom.AddColumn(source, ckom.Column("units", ckom.UInt64()))
	events := source.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenant, user, meter, occurredAt}})

	target := ckom.NewTableBuilder(minutesName, ckom.NewAggregatingMergeTree())
	minuteTenant := ckom.AddColumn(target, ckom.Column("tenant_id", ckom.String()))
	minuteUser := ckom.AddColumn(target, ckom.Column("user_id", ckom.String()))
	minuteMeter := ckom.AddColumn(target, ckom.Column("meter", ckom.String()))
	minute := ckom.AddColumn(target, ckom.Column("minute", stamp))
	usageState := ckom.AddColumn(target, ckom.Column("usage_state", ckom.AggregateFunction[uint64]("sum", ckom.UInt64())))
	eventsState := ckom.AddColumn(target, ckom.Column("events_state", ckom.AggregateFunction[uint64]("count")))
	minutes := target.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{minuteTenant, minuteUser, minuteMeter, minute}})

	bucket := ckom.Cast(fn.ToStartOfInterval(occurredAt, fn.NewInterval(1, fn.UnitMinute), "UTC"), stamp)
	view := ckom.NewMaterializedView(viewName, ckom.MaterializedViewOptions{
		To: minutes,
		Select: ckom.From(events).GroupBy(tenant, user, meter, bucket).
			Select(tenant, user, meter, ckom.As(bucket, "minute"),
				ckom.As(fn.SumState[uint64](units), "usage_state"), ckom.As(fn.CountState(), "events_state")),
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
	if err := client.CreateTable(ctx, events); err != nil {
		return nil, err
	}
	created = append(created, events.Ref())
	if err := client.CreateTable(ctx, minutes); err != nil {
		return nil, err
	}
	created = append(created, minutes.Ref())
	if err := client.CreateMaterializedView(ctx, view); err != nil {
		return nil, err
	}
	created = append(created, view.Ref())

	event := func(tenantID, userID, meterName, at string, n uint64) []ckom.Assignment {
		return []ckom.Assignment{
			ckom.Value(tenant, tenantID), ckom.Value(user, userID), ckom.Value(meter, meterName),
			ckom.Value(occurredAt, cktype.MustParseDateTime64(at, 3)), ckom.Value(units, n),
		}
	}
	syncInsert := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
	if err := ckom.Insert(events).ValuesRows(
		event("alpha", "alex", "api_tokens", "2026-01-01T00:00:00Z", 2),
		event("alpha", "alex", "api_tokens", "2026-01-01T00:00:59.999Z", 3),
		event("alpha", "blair", "api_tokens", "2026-01-01T00:00:15Z", 7),
		event("beta", "alex", "api_tokens", "2026-01-01T00:00:20Z", 11),
		event("alpha", "alex", "storage_bytes", "2026-01-01T00:00:30Z", 13),
		event("alpha", "alex", "api_tokens", "2025-12-31T23:59:59.999Z", 1000),
	).Exec(ctx, client, syncInsert); err != nil {
		return nil, err
	}
	if err := ckom.Insert(events).ValuesRows(
		event("alpha", "alex", "api_tokens", "2026-01-01T00:00:30Z", 5),
		event("alpha", "blair", "api_tokens", "2026-01-01T00:01:00Z", 17),
		event("beta", "alex", "api_tokens", "2026-01-01T00:01:59.999Z", 19),
		event("alpha", "alex", "api_tokens", "2026-01-01T00:01:00Z", 23),
		event("alpha", "alex", "api_tokens", "2026-01-01T00:02:00Z", 2000),
	).Exec(ctx, client, syncInsert); err != nil {
		return nil, err
	}

	from := cktype.MustParseDateTime64("2026-01-01T00:00:00Z", 3)
	to := cktype.MustParseDateTime64("2026-01-01T00:02:00Z", 3)
	return ckom.From(minutes).Where(ckom.Eq(minuteMeter, "api_tokens"), ckom.Gte(minute, from), ckom.Lt(minute, to)).
		GroupBy(minuteTenant, minuteUser, minute).
		OrderBy(ckom.Asc(minuteTenant), ckom.Asc(minuteUser), ckom.Asc(minute)).
		ScanStructs[usageTotal](minuteTenant, minuteUser, minute,
		ckom.As(fn.SumMerge(usageState), "usage"), ckom.As(fn.CountMerge(eventsState), "events")).All(ctx, client)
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
