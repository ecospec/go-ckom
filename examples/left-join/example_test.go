package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func checkCapture(t *testing.T, wantStatements int) capturePayload {
	t.Helper()
	ctx := t.Context()
	payload, err := capture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Name != name || payload.Title != title || payload.Transport != "http" {
		t.Fatalf("capture metadata = (%q, %q, %q)", payload.Name, payload.Title, payload.Transport)
	}
	if len(payload.Statements) != wantStatements {
		t.Fatalf("captured %d statements, want %d", len(payload.Statements), wantStatements)
	}
	for _, stmt := range payload.Statements {
		if stmt.Label == "" || stmt.SQL == "" || stmt.Params == nil || stmt.Settings == nil {
			t.Fatalf("incomplete captured statement: %+v", stmt)
		}
		for _, field := range []string{"query_id", "session_id"} {
			if _, ok := stmt.Params[field]; ok {
				t.Errorf("%s contains ephemeral param %q", stmt.Label, field)
			}
			if _, ok := stmt.Settings[field]; ok {
				t.Errorf("%s contains ephemeral setting %q", stmt.Label, field)
			}
		}
	}

	var first, fromFlag bytes.Buffer
	if err := writeJSON(&first, payload); err != nil {
		t.Fatal(err)
	}
	if err := execute(ctx, true, &fromFlag); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(fromFlag.Bytes()) || !bytes.Equal(first.Bytes(), fromFlag.Bytes()) {
		t.Fatalf("non-deterministic capture\nfirst:\n%s\nsecond:\n%s", &first, &fromFlag)
	}
	return payload
}

func requireSQL(t *testing.T, stmt capturedStatement, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(stmt.SQL, clause) {
			t.Errorf("%s SQL missing %q: %s", stmt.Label, clause, stmt.SQL)
		}
	}
}

func checkRunOutput(t *testing.T, want string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()
	t.Setenv("CKOM_URL", server.URL)
	t.Setenv("CKOM_USER", "default")
	t.Setenv("CKOM_PASSWORD", "")
	t.Setenv("CKOM_DATABASE", "default")

	var output, compact bytes.Buffer
	if err := execute(t.Context(), false, &output); err != nil {
		t.Fatal(err)
	}
	if err := json.Compact(&compact, output.Bytes()); err != nil {
		t.Fatal(err)
	}
	if got := compact.String(); got != want {
		t.Fatalf("run output = %s, want %s", got, want)
	}
}

func TestCapture(t *testing.T) {
	statements := checkCapture(t, 7).Statements
	requireSQL(t, statements[0], "CREATE TEMPORARY TABLE `probes`", "`probe_id` String", "ENGINE = Memory")
	requireSQL(t, statements[1], "CREATE TEMPORARY TABLE `missions`", "`name` String", "ENGINE = Memory")
	requireSQL(t, statements[2], "INSERT INTO `probes`", "VALUES ", "'alpha'", "'beta'", "'gamma'")
	requireSQL(t, statements[3], "INSERT INTO `missions`", "VALUES ", "'Voyager'", "'gamma'")
	q := statements[4]
	requireSQL(t, q,
		"`missions`.`name` AS `mission`",
		"`missions`.`probe_id` IS NOT NULL AS `matched`",
		"LEFT JOIN `missions` ON `probes`.`probe_id` = `missions`.`probe_id`",
		"ORDER BY `probes`.`probe_id` ASC",
		"LIMIT 10")
	if q.Format != "JSON" || len(q.Params) != 0 || q.Settings["join_use_nulls"] != "1" {
		t.Errorf("SELECT format = %q, params = %v, settings = %v", q.Format, q.Params, q.Settings)
	}
	requireSQL(t, statements[5], "DROP TEMPORARY TABLE IF EXISTS `missions`")
	requireSQL(t, statements[6], "DROP TEMPORARY TABLE IF EXISTS `probes`")
}

func TestRunOutput(t *testing.T) {
	checkRunOutput(t, `[{"probe_id":"alpha","mission":"Voyager","matched":true},{"probe_id":"beta","mission":null,"matched":false},{"probe_id":"gamma","mission":"","matched":true}]`)
}
