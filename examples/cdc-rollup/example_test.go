package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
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
	for _, ins := range s[3:5] {
		requireSQL(t, ins.SQL, "INSERT INTO `orders_cdc`", "VALUES ")
		if ins.Settings["async_insert"] != "0" || len(ins.Params) != 0 {
			t.Errorf("seed insert = %+v", ins)
		}
	}
	requireSQL(t, s[5].SQL, "INSERT INTO `current_orders`", "toDate(`orders_cdc`.`created_at`, 'UTC')",
		"FROM `orders_cdc` FINAL WHERE", "`_peerdb_is_deleted` = {ckp_1:Int8}")
	if s[5].Params["ckp_1"] != "0" || s[5].Settings["optimize_move_to_prewhere_if_final"] != "0" {
		t.Errorf("CDC filter = %+v", s[5])
	}
	requireSQL(t, s[6].SQL, "INSERT INTO `daily_revenue`", "count()", "CAST(sum(`current_orders`.`amount`) AS Decimal(38, 2))",
		"`status` = {ckp_1:String}", "GROUP BY `current_orders`.`day`")
	if s[6].Params["ckp_1"] != "paid" {
		t.Errorf("status filter = %v", s[6].Params)
	}
	for _, rollup := range s[5:7] {
		if rollup.Format != "" || strings.Contains(rollup.SQL, "VALUES ") {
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

func TestRun(t *testing.T) {
	drv := &captureDriver{
		queryBlock: func(query.CompiledPlan) ckexec.ColumnBlock {
			return &ckexec.MemBlock{
				RowCount: 2,
				Cols: []*ckexec.MemColumn{
					{ColInfo: ckexec.ColumnInfo{Name: "day", Type: "Date"}, Slice: []cktype.Date{cktype.MustParseDate("2026-02-01"), cktype.MustParseDate("2026-02-02")}},
					{ColInfo: ckexec.ColumnInfo{Name: "orders", Type: "UInt64"}, Slice: []uint64{1, 1}},
					{ColInfo: ckexec.ColumnInfo{Name: "revenue", Type: "Decimal(38, 2)"}, Slice: []cktype.Decimal{cktype.MustParseDecimal("120.00"), cktype.MustParseDecimal("10.00")}},
				},
			}
		},
	}
	if err := run(t.Context(), drv); err != nil {
		t.Fatal(err)
	}
	if len(drv.requests) != 11 {
		t.Fatalf("requests = %d, want 11", len(drv.requests))
	}
	for _, req := range drv.requests {
		if req.sessionID == "" || req.sessionID != drv.requests[0].sessionID {
			t.Fatalf("request outside the session: %+v", req)
		}
	}
	requireSQL(t, drv.requests[3].plan.Statement, "'pending'", "120.00", "2026-02-02 23:59:59.999")
	requireSQL(t, drv.requests[4].plan.Statement, "'refunded'", "'paid'", "toDateTime64('2026-02-02 08:00:00.000', 3, 'UTC'), 1, 2)")
	if strings.Contains(drv.requests[5].plan.Statement, "VALUES ") || strings.Contains(drv.requests[6].plan.Statement, "VALUES ") {
		t.Fatal("INSERT SELECT unexpectedly contained VALUES")
	}
}
