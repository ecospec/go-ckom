package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestCapture(t *testing.T) {
	var output [2]bytes.Buffer
	var payload capturePayload
	for i := range output {
		var err error
		payload, err = capture(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(&output[i], payload); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(output[0].Bytes(), output[1].Bytes()) {
		t.Fatal("capture JSON changed between runs")
	}
	if payload.Name != name || payload.Title == "" || payload.Transport != "http" || len(payload.Statements) != 11 {
		t.Fatalf("capture metadata or statement count = %+v", payload)
	}
	for _, statement := range payload.Statements {
		if statement.Label == "" || statement.SQL == "" || statement.Params == nil || statement.Settings == nil {
			t.Fatalf("incomplete statement: %+v", statement)
		}
	}
	if !strings.Contains(output[0].String(), `"params": {}`) || strings.Contains(output[0].String(), `"settings": null`) {
		t.Fatalf("capture did not encode maps as objects: %s", &output[0])
	}
	s := payload.Statements
	requireSQL(t, s[0].SQL, "CREATE TEMPORARY TABLE `orders_cdc`", "ENGINE = ReplacingMergeTree(`_peerdb_version`)", "ORDER BY `order_id`")
	requireSQL(t, s[1].SQL, "CREATE TEMPORARY TABLE `current_orders`", "ENGINE = Memory")
	requireSQL(t, s[2].SQL, "CREATE TEMPORARY TABLE `daily_revenue`", "Decimal(38, 2)")
	for _, insert := range s[3:5] {
		requireSQL(t, insert.SQL, "INSERT INTO `orders_cdc`", "FORMAT Values")
		if insert.Format != "Values" || insert.Settings["async_insert"] != "0" || len(insert.Params) != 0 {
			t.Errorf("seed insert = %+v", insert)
		}
	}
	requireSQL(t, s[5].SQL, "INSERT INTO `current_orders`", "toDate(`orders_cdc`.`created_at`, 'UTC')",
		"FROM `orders_cdc` FINAL WHERE", "`_peerdb_is_deleted` = {orm_param1:Int8}")
	if s[5].Params["orm_param1"] != "0" || s[5].Settings["optimize_move_to_prewhere_if_final"] != "0" {
		t.Errorf("CDC filter = %+v", s[5])
	}
	requireSQL(t, s[6].SQL, "INSERT INTO `daily_revenue`", "count()", "sum(`current_orders`.`amount`)",
		"`status` = {orm_param1:String}", "GROUP BY `current_orders`.`day`")
	if s[6].Params["orm_param1"] != "paid" {
		t.Errorf("status filter = %v", s[6].Params)
	}
	for _, rollup := range s[5:7] {
		if rollup.Format != "" || strings.Contains(rollup.SQL, "FORMAT Values") {
			t.Errorf("INSERT SELECT must be SQL-only: %+v", rollup)
		}
	}
	requireSQL(t, s[7].SQL, "ORDER BY `daily_revenue`.`day` ASC")
	if s[7].Format != "JSON" {
		t.Errorf("read format = %q", s[7].Format)
	}
	for i, table := range []string{"daily_revenue", "current_orders", "orders_cdc"} {
		if s[8+i].SQL != "DROP TEMPORARY TABLE IF EXISTS `"+table+"`" {
			t.Errorf("drop %d = %s", i, s[8+i].SQL)
		}
	}
}

func requireSQL(t *testing.T, sql string, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(sql, clause) {
			t.Errorf("SQL missing %q:\n%s", clause, sql)
		}
	}
}

func Example() {
	payload, err := capture(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(payload.Statements[0].Label)
	// Output: create orders_cdc
}

type transportFunc func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error)

func (f transportFunc) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	return f(ctx, req)
}

func openClient(t *testing.T, cfg ckom.Config) *ckom.Client {
	t.Helper()
	client, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}

func TestRun(t *testing.T) {
	recorder := ckom.NewRecordingTransport(transportFunc(func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		if req.Operation == "SELECT" {
			return ckom.TransportResponse{Rows: [][]any{
				{cktype.MustParseDate("2026-02-01"), uint64(1), cktype.MustParseDecimal("120.00")},
				{cktype.MustParseDate("2026-02-02"), uint64(1), cktype.MustParseDecimal("10.00")},
			}}, nil
		}
		return ckom.TransportResponse{}, nil
	}))
	client := openClient(t, ckom.Config{Transport: recorder})
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	requests := recorder.Requests()
	if len(requests) != 11 {
		t.Fatalf("requests = %d, want 11", len(requests))
	}
	for _, req := range requests {
		if req.SessionID == "" || req.SessionID != requests[0].SessionID {
			t.Fatalf("request outside the session: %+v", req)
		}
	}
	requireSQL(t, requests[3].Body, "'pending'", "120.00", "1770076799999")
	requireSQL(t, requests[4].Body, "'refunded'", "'paid'", "1770019200000, 1, 2)")
	if requests[5].Body != "" || requests[6].Body != "" {
		t.Fatal("INSERT SELECT sent a row body")
	}
}
