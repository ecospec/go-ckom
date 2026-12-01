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
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

const (
	name  = "cdc-rollup"
	title = "Roll up change data capture"
)

type dailyTotal struct {
	Day     cktype.Date    `db:"day" json:"day"`
	Orders  uint64         `db:"orders" json:"orders"`
	Revenue cktype.Decimal `db:"revenue" json:"revenue"`
}

func fetchRows(ctx context.Context, client *ckom.Client, opts ...ckom.SessionOption) ([]dailyTotal, error) {
	source := ckom.NewTableBuilder("orders_cdc", ckom.NewReplacingMergeTree("_peerdb_version", ""))
	orderID := ckom.AddColumn(source, ckom.Column("order_id", ckom.UInt32()))
	customerID := ckom.AddColumn(source, ckom.Column("customer_id", ckom.String()))
	status := ckom.AddColumn(source, ckom.Column("status", ckom.String()))
	amount := ckom.AddColumn(source, ckom.Column("amount", ckom.Decimal(18, 2)))
	createdAt := ckom.AddColumn(source, ckom.Column("created_at", ckom.DateTime64(3, "UTC")))
	isDeleted := ckom.AddColumn(source, ckom.Column("_peerdb_is_deleted", ckom.Int8()))
	version := ckom.AddColumn(source, ckom.Column("_peerdb_version", ckom.UInt64()))
	ordersCDC := source.Build(ckom.TableOptions{Temporary: true, OrderBy: []ckom.AnyExpr{orderID}})

	current := ckom.NewTableBuilder("current_orders", ckom.NewMemory())
	currentID := ckom.AddColumn(current, ckom.Column("order_id", ckom.UInt32()))
	currentCustomer := ckom.AddColumn(current, ckom.Column("customer_id", ckom.String()))
	currentStatus := ckom.AddColumn(current, ckom.Column("status", ckom.String()))
	currentAmount := ckom.AddColumn(current, ckom.Column("amount", ckom.Decimal(18, 2)))
	currentDay := ckom.AddColumn(current, ckom.Column("day", ckom.Date()))
	currentOrders := current.Build(ckom.TableOptions{Temporary: true})

	daily := ckom.NewTableBuilder("daily_revenue", ckom.NewMemory())
	day := ckom.AddColumn(daily, ckom.Column("day", ckom.Date()))
	orders := ckom.AddColumn(daily, ckom.Column("orders", ckom.UInt64()))
	revenue := ckom.AddColumn(daily, ckom.Column("revenue", ckom.Decimal(38, 2)))
	dailyRevenue := daily.Build(ckom.TableOptions{Temporary: true})

	change := func(id uint32, customer, state, total, at string, deleted int8, ver uint64) []ckom.Assignment {
		return []ckom.Assignment{
			ckom.Value(orderID, id), ckom.Value(customerID, customer), ckom.Value(status, state),
			ckom.Value(amount, cktype.MustParseDecimal(total)), ckom.Value(createdAt, cktype.MustParseDateTime64(at, 3)),
			ckom.Value(isDeleted, deleted), ckom.Value(version, ver),
		}
	}
	var cleanupErr error
	opts = append(opts, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]dailyTotal, error) {
		for _, table := range []ckom.AnyTable{ordersCDC, currentOrders, dailyRevenue} {
			if err := session.CreateTemporaryTable(ctx, table); err != nil {
				return nil, err
			}
		}
		syncInsert := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
		if err := ckom.Insert(ordersCDC).ValuesRows(
			change(1, "c1", "paid", "120.00", "2026-02-01T09:00:00Z", 0, 1),
			change(2, "c2", "paid", "80.50", "2026-02-01T15:30:00Z", 0, 1),
			change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 0, 1),
			change(4, "c3", "pending", "10.00", "2026-02-02T23:59:59.999Z", 0, 1),
		).Exec(ctx, session, syncInsert); err != nil {
			return nil, err
		}
		if err := ckom.Insert(ordersCDC).ValuesRows(
			change(2, "c2", "refunded", "80.50", "2026-02-01T15:30:00Z", 0, 2),
			change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 1, 2),
			change(4, "c3", "paid", "10.00", "2026-02-02T23:59:59.999Z", 0, 2),
		).Exec(ctx, session, syncInsert); err != nil {
			return nil, err
		}
		latest := ckom.Final(ckom.From(ordersCDC)).Where(ckom.Eq(isDeleted, 0)).
			Select(orderID, customerID, status, amount, ckom.As(fn.ToDate(createdAt, "UTC"), "day"))
		// A tombstone must participate in FINAL before the deletion filter runs.
		if err := ckom.InsertFromSelect(currentOrders, latest, currentID, currentCustomer, currentStatus, currentAmount, currentDay).
			Exec(ctx, session, ckom.WithExecSettings(ckom.Settings{"async_insert": 0, "optimize_move_to_prewhere_if_final": 0})); err != nil {
			return nil, err
		}
		paid := ckom.From(currentOrders).Where(ckom.Eq(currentStatus, "paid")).GroupBy(currentDay).
			Select(currentDay, ckom.As(fn.Count(), "orders"), ckom.As(fn.SumDecimal(currentAmount), "revenue"))
		if err := ckom.InsertFromSelect(dailyRevenue, paid, day, orders, revenue).Exec(ctx, session, syncInsert); err != nil {
			return nil, err
		}
		return ckom.From(dailyRevenue).OrderBy(ckom.Asc(day)).ScanStructs[dailyTotal](day, orders, revenue).All(ctx, session)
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

	client, err := ckom.Open(cfg)
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if _, err := fetchRows(ctx, client, ckom.WithSessionName("capture_cdc_rollup")); err != nil {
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
