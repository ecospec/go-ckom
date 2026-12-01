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
		len(payload.Statements) != 5 {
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

	requireClauses(t, payload.Statements[0].SQL, "CREATE TEMPORARY TABLE `bluesky`",
		"`data` JSON(commit.collection LowCardinality(String), commit.operation LowCardinality(String), did String, kind LowCardinality(String), time_us UInt64)")
	requireClauses(t, payload.Statements[1].SQL, "INSERT INTO `bluesky`", "FORMAT Values\n", "rev-1732206349000167", "bonjour")

	counts, posts := payload.Statements[2], payload.Statements[3]
	requireClauses(t, counts.SQL, "`bluesky`.`data`.commit.collection AS `collection`",
		"count() AS `events`", "uniqExact(`bluesky`.`data`.did) AS `users`",
		"GROUP BY `bluesky`.`data`.commit.collection", "ORDER BY count() DESC, `bluesky`.`data`.commit.collection ASC")
	requireClauses(t, posts.SQL, "`bluesky`.`data`.time_us AS `time_us`",
		"`bluesky`.`data`.commit.record.text.:String AS `text`", "`bluesky`.`data`.^commit AS `commit`",
		"(`bluesky`.`data`.commit.collection = {orm_param3:String})", "ORDER BY `bluesky`.`data`.time_us ASC")
	for _, query := range []capturedStatement{counts, posts} {
		requireClauses(t, query.SQL, "(`bluesky`.`data`.kind = {orm_param1:String})",
			"(`bluesky`.`data`.commit.operation = {orm_param2:String})")
		want := map[string]string{"orm_param1": "commit", "orm_param2": "create"}
		if query.Label == posts.Label {
			want["orm_param3"] = "app.bsky.feed.post"
		}
		if query.Format != "JSON" || !maps.Equal(query.Params, want) {
			t.Fatalf("unexpected JSON query metadata: %+v, want params %v", query, want)
		}
		for _, literal := range []string{"'commit'", "'create'", "app.bsky.feed.post"} {
			if strings.Contains(query.SQL, literal) {
				t.Errorf("filter value %q leaked into SQL: %s", literal, query.SQL)
			}
		}
	}
	requireClauses(t, payload.Statements[4].SQL, "DROP TEMPORARY TABLE IF EXISTS `bluesky`")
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
	// create bluesky
	// insert events
	// count created events by collection
	// read posts
	// drop bluesky
}
