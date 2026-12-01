package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func TestCapture(t *testing.T) {
	payload := captureExample(t)
	if payload.Name != exampleName || payload.Title != exampleTitle || payload.Transport != "http" ||
		len(payload.Statements) != 7 {
		t.Fatalf("unexpected capture payload: %+v", payload)
	}
	if got, want := captureBytes(t, captureExample(t)), captureBytes(t, payload); !bytes.Equal(got, want) {
		t.Fatalf("capture changed between runs\nfirst: %s\nsecond: %s", want, got)
	}
	for _, statement := range payload.Statements {
		if statement.Label == "" || statement.SQL == "" || statement.Params == nil || statement.Settings == nil {
			t.Fatalf("incomplete statement: %+v", statement)
		}
		for _, key := range []string{"query_id", "session_id"} {
			if _, ok := statement.Params[key]; ok {
				t.Errorf("%s leaked into %s parameters", key, statement.Label)
			}
			if _, ok := statement.Settings[key]; ok {
				t.Errorf("%s leaked into %s settings", key, statement.Label)
			}
		}
	}

	requireClauses(t, payload.Statements[0].SQL, "CREATE TEMPORARY TABLE `trades`",
		"`trade_id` UInt32", "`trade_time` DateTime64(3, 'UTC')", "ENGINE = Memory")
	requireClauses(t, payload.Statements[1].SQL, "CREATE TEMPORARY TABLE `quotes`",
		"`quote_time` DateTime64(3, 'UTC')", "`price` Decimal(20, 5)")
	requireClauses(t, payload.Statements[2].SQL, "INSERT INTO `trades`", "FORMAT Values\n", "'DOGEUSD'", "(6, 'BTCUSD', 1767261599000)")
	requireClauses(t, payload.Statements[3].SQL, "INSERT INTO `quotes`", "FORMAT Values\n", "65000.00001", "99999.99999")

	query := payload.Statements[4]
	requireClauses(t, query.SQL,
		"`quotes`.`price`", "(`quotes`.`quote_present` IS NOT NULL) AS `matched`",
		"LEFT ASOF JOIN (SELECT *, toUInt8(1) AS `quote_present` FROM `quotes`) AS `quotes`",
		"(`trades`.`symbol` = `quotes`.`symbol`)", "(`trades`.`trade_time` >= `quotes`.`quote_time`)",
		"ORDER BY `trades`.`trade_id` ASC")
	if query.Settings["join_use_nulls"] != "1" || query.Format != "JSON" || len(query.Params) != 0 {
		t.Fatalf("unexpected ASOF query metadata: %+v", query)
	}
	if strings.Contains(query.SQL, "BTCUSD") || strings.Contains(query.SQL, "DOGEUSD") {
		t.Fatalf("seed symbols leaked into join SQL: %s", query.SQL)
	}

	requireClauses(t, payload.Statements[5].SQL, "DROP TEMPORARY TABLE IF EXISTS `quotes`")
	requireClauses(t, payload.Statements[6].SQL, "DROP TEMPORARY TABLE IF EXISTS `trades`")
}

func TestCaptureJSONFlag(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "run", ".", "-capture-json").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			t.Fatalf("go run . -capture-json: %v\n%s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	want := append(captureBytes(t, captureExample(t)), '\n')
	if !json.Valid(output) || !bytes.Equal(output, want) {
		t.Fatalf("unexpected -capture-json output\ngot: %s\nwant: %s", output, want)
	}
}

func captureExample(t *testing.T) capturePayload {
	t.Helper()
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func captureBytes(t *testing.T, payload capturePayload) []byte {
	t.Helper()
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func requireClauses(t *testing.T, sql string, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(sql, clause) {
			t.Errorf("SQL missing %q in %s", clause, sql)
		}
	}
}

func Example() {
	payload, err := capture(context.Background())
	if err != nil {
		panic(err)
	}
	for _, statement := range payload.Statements {
		fmt.Println(statement.Label)
	}

	// Output:
	// create trades
	// create quotes
	// insert trades
	// insert quotes
	// match trade prices
	// drop quotes
	// drop trades
}
