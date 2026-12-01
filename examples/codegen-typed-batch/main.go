//go:build !ckgen

// Generate typed batch and result bindings from a MergeTree schema.
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func expectedOrders() []OrdersSelectRow {
	return []OrdersSelectRow{
		{ID: 1, Quantity: 2, Amount: cktype.MustParseDecimal("12.30"),
			CreatedAt: cktype.MustParseDateTime64("2026-01-02T03:04:05.123Z", 3), Channel: "web", ChannelUpper: "WEB"},
		{ID: 2, Quantity: 4, Amount: cktype.MustParseDecimal("0.05"),
			CreatedAt: cktype.MustParseDateTime64("2026-01-02T03:04:05.456Z", 3), Channel: "store", ChannelUpper: "STORE"},
	}
}

func insertOrder(ctx context.Context, client *ckom.Client, row OrdersInsertRow, columns ...ckom.WriteColumn) (err error) {
	batch, err := NewOrdersBatchInserter(ctx, client, orders, columns...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, batch.Abort(ctx)) }()
	if err := batch.Append(row); err != nil {
		return err
	}
	return batch.Send(ctx)
}

func run(ctx context.Context, client *ckom.Client) (err error) {
	if err := client.CreateTable(ctx, orders); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = errors.Join(err, client.DropTable(cleanup, orders, ckom.DropOptions{Sync: true}))
	}()
	if err := checkSchema(ctx, client); err != nil {
		return err
	}

	want := expectedOrders()
	// The INSERT header omits quantity for the entire first batch, so ClickHouse applies DEFAULT.
	if err := insertOrder(ctx, client, OrdersInsertRow{ID: 1, Amount: want[0].Amount, CreatedAt: want[0].CreatedAt, Channel: "web"},
		orderID, amount, createdAt, channel); err != nil {
		return err
	}
	if err := insertOrder(ctx, client, OrdersInsertRow{ID: 2, Quantity: cktype.Some(uint32(4)), Amount: want[1].Amount,
		CreatedAt: want[1].CreatedAt, Channel: "store"}); err != nil {
		return err
	}

	query := ckom.From(orders).OrderBy(ckom.Asc(orderID))
	bound, err := query.SelectRow(func(b *ckom.RowBinder, r *OrdersSelectRow) {
		b.Bind(orderID, &r.ID)
		b.Bind(quantity, &r.Quantity)
		b.Bind(amount, &r.Amount)
		b.Bind(createdAt, &r.CreatedAt)
		b.Bind(channel, &r.Channel)
		b.Bind(channelUpper, &r.ChannelUpper)
	}).All(ctx, client)
	if err != nil {
		return fmt.Errorf("row binder: %w", err)
	}
	scanned, err := query.ScanStructs[OrdersSelectRow](orderID, quantity, amount, createdAt, channel, channelUpper).All(ctx, client)
	if err != nil {
		return fmt.Errorf("struct scan: %w", err)
	}
	for _, rows := range [][]OrdersSelectRow{bound, scanned} {
		if len(rows) != len(want) {
			return fmt.Errorf("got %d orders, want %d", len(rows), len(want))
		}
		for i, got := range rows {
			w := want[i]
			if got.ID != w.ID || got.Quantity != w.Quantity || got.Amount.String() != w.Amount.String() ||
				got.Amount.Scale() != 2 || got.CreatedAt.Ticks() != w.CreatedAt.Ticks() || got.CreatedAt.Precision() != 3 ||
				got.Channel != w.Channel || got.ChannelUpper != w.ChannelUpper {
				return fmt.Errorf("order %d = %+v, want %+v", i, got, w)
			}
		}
	}
	return nil
}

func expectedColumns() [][3]string {
	return [][3]string{
		{"id", "UInt64", ""}, {"quantity", "UInt32", "DEFAULT"}, {"amount", "Decimal(18,2)", ""},
		{"created_at", "DateTime64(3,'UTC')", ""}, {"channel", "LowCardinality(String)", ""},
		{"channel_upper", "String", "MATERIALIZED"},
	}
}

func checkSchema(ctx context.Context, client *ckom.Client) (err error) {
	rows, err := client.RawQueryFragment(ctx, cksql.Build(
		"SELECT name, type, default_kind FROM system.columns WHERE database = currentDatabase() AND table = ",
		cksql.Param(ckom.String(), orders.Name()), " ORDER BY position"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	want := expectedColumns()
	i := 0
	for rows.Next() {
		var got [3]string
		if err := rows.ScanRow(&got[0], &got[1], &got[2]); err != nil {
			return err
		}
		got[1] = strings.ReplaceAll(got[1], " ", "")
		if i == len(want) || got != want[i] {
			return fmt.Errorf("unexpected schema column %d: %v", i, got)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if i != len(want) {
		return fmt.Errorf("schema has %d columns, want %d", i, len(want))
	}
	return nil
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print deterministic SQL capture without a server")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if *captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if err := printJSON(payload); err != nil {
			log.Fatal(err)
		}
		return
	}
	client, err := ckom.Open(ckom.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckom.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		log.Fatal(err)
	}
	if err := printJSON(map[string]any{"orders": expectedOrders()}); err != nil {
		log.Fatal(err)
	}
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings ckom.Settings  `json:"settings"`
	Format   string         `json:"format"`
}

func printJSON(value any) error {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

func capture(ctx context.Context) (capturePayload, error) {
	payload := capturePayload{Name: "codegen-typed-batch", Title: "Generated batch inserts and typed reads", Transport: "http"}
	recording := ckom.NewRecordingTransport(orderFixture{})
	client, err := ckom.Open(ckom.Config{Transport: recording})
	if err != nil {
		return payload, err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return payload, err
	}
	labels := []string{"create orders", "inspect schema", "insert with server default", "insert with explicit quantity",
		"read with RowBinder", "scan generated struct", "drop orders"}
	requests := recording.Requests()
	if len(requests) != len(labels) {
		return payload, fmt.Errorf("captured %d requests, want %d", len(requests), len(labels))
	}
	for i, req := range requests {
		sql := req.SQL
		if req.Mode == "insert" {
			// The recorder sees the batch header before the HTTP upload adds its format clause.
			sql += " FORMAT " + req.Format
		}
		payload.Statements = append(payload.Statements, captureStatement{labels[i], sql, req.Params, req.Settings, req.Format})
	}
	return payload, nil
}

type orderFixture struct{}

func (orderFixture) Execute(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	var response ckom.TransportResponse
	if strings.Contains(req.SQL, "system.columns") {
		for _, col := range expectedColumns() {
			response.Rows = append(response.Rows, []any{col[0], col[1], col[2]})
		}
	} else if req.Mode == "query" {
		for _, row := range expectedOrders() {
			response.Rows = append(response.Rows, []any{row.ID, row.Quantity, row.Amount, row.CreatedAt, row.Channel, row.ChannelUpper})
		}
	}
	return response, nil
}
