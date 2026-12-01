package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"strings"
	"testing"
)

func TestCapture(t *testing.T) {
	payload := captureExample(t)
	if payload.Name != exampleName || payload.Title != exampleTitle || payload.Transport != "http" ||
		len(payload.Statements) != 4 {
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

	requireClauses(t, payload.Statements[0].SQL, "CREATE TEMPORARY TABLE `interactions`",
		"`interaction_id` String", "`signals` Map(String, Float64)", "ENGINE = Memory")
	requireClauses(t, payload.Statements[1].SQL, "INSERT INTO `interactions`", "FORMAT Values\n",
		"('zero', {'new_model':0.0})", "('empty', {})")

	query := payload.Statements[2]
	requireClauses(t, query.SQL,
		"arrayElement(`interactions`.`signals`, {orm_param1:String}) AS `score`",
		"mapContains(`interactions`.`signals`, {orm_param2:String})",
		"(arrayElement(`interactions`.`signals`, {orm_param3:String}) >= {orm_param4:Float64})",
		"ORDER BY `interactions`.`interaction_id` ASC")
	want := map[string]string{"orm_param1": "new_model", "orm_param2": "new_model", "orm_param3": "new_model", "orm_param4": "0.8"}
	if query.Format != "JSON" || !maps.Equal(query.Params, want) {
		t.Fatalf("unexpected signal query metadata: %+v, want params %v", query, want)
	}
	if strings.Contains(query.SQL, "new_model") || strings.Contains(query.SQL, "0.8") {
		t.Fatalf("signal filter values leaked into SQL: %s", query.SQL)
	}
	requireClauses(t, payload.Statements[3].SQL, "DROP TEMPORARY TABLE IF EXISTS `interactions`")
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
	// create interactions
	// insert interactions
	// filter model signals
	// drop interactions
}
