package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os/exec"
	"strings"
	"testing"
)

func TestCaptureJSON(t *testing.T) {
	first, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.Name != exampleName || first.Title != exampleTitle || first.Transport != "http" || len(first.Statements) != 4 {
		t.Fatalf("unexpected capture: %+v", first)
	}
	for _, statement := range first.Statements {
		if statement.Label == "" || statement.SQL == "" || statement.Params == nil || statement.Settings == nil {
			t.Fatalf("incomplete statement: %+v", statement)
		}
		for _, key := range []string{"query_id", "session_id"} {
			if _, ok := statement.Params[key]; ok {
				t.Errorf("unexpected parameter %q", key)
			}
			if _, ok := statement.Settings[key]; ok {
				t.Errorf("unexpected setting %q", key)
			}
		}
	}
	want, err := json.MarshalIndent(first, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	second, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	again, err := json.MarshalIndent(second, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, again) {
		t.Fatalf("capture changed between invocations:\n%s\n%s", want, again)
	}
	cmd := exec.CommandContext(t.Context(), "go", "run", ".", "-capture-json")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, append(want, '\n')) {
		t.Fatalf("unexpected -capture-json output:\n%s\nwant:\n%s", out, want)
	}
}

func requireClauses(t *testing.T, sql string, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(sql, clause) {
			t.Errorf("SQL lacks %q:\n%s", clause, sql)
		}
	}
}

func TestWebsiteAnalyticsSQL(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Statements) != 4 {
		t.Fatalf("requests = %+v, want 4", payload.Statements)
	}
	create, insert, query := payload.Statements[0], payload.Statements[1], payload.Statements[2]
	requireClauses(t, create.SQL, "CREATE TEMPORARY TABLE `website_events`", "`timestamp` DateTime64(3, 'UTC')")
	requireClauses(t, insert.SQL, "FORMAT Values\n(", "'at-end', 'pageview', '/', 1767312000000",
		"'before', 'pageview', '/', 1767225599999", "'other.example'", "'signup'", "'bob', 'pageview', '/', 1767311999999")
	const want = "SELECT `website_events`.`pathname`, count() AS `pageviews`, uniqExact(`website_events`.`user_id`) AS `visitors` " +
		"FROM `website_events` WHERE ((`website_events`.`site_id` = {orm_param1:String}) AND (`website_events`.`name` = {orm_param2:String}) AND " +
		"(`website_events`.`timestamp` >= {orm_param3:DateTime64(3, 'UTC')}) AND (`website_events`.`timestamp` < {orm_param4:DateTime64(3, 'UTC')})) " +
		"GROUP BY `website_events`.`pathname` ORDER BY `website_events`.`pathname` ASC"
	if query.SQL != want {
		t.Errorf("analytics SQL = %s\nwant %s", query.SQL, want)
	}
	params := map[string]string{
		"orm_param1": "example.com", "orm_param2": "pageview",
		"orm_param3": "2026-01-01 00:00:00.000", "orm_param4": "2026-01-02 00:00:00.000",
	}
	if query.Format != "JSON" || !maps.Equal(query.Params, params) {
		t.Errorf("analytics format = %q, parameters = %v, want JSON and %v", query.Format, query.Params, params)
	}
}
