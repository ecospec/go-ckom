package main

import (
	"bytes"
	"encoding/json"
	"maps"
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
	statements := checkCapture(t, 4).Statements
	requireSQL(t, statements[0], "CREATE TEMPORARY TABLE `probes`", "`seen_at` DateTime64(3, 'UTC')", "ENGINE = Memory")
	requireSQL(t, statements[1], "INSERT INTO `probes`", "VALUES ",
		`('Needle%_\\tail', toDateTime64('2026-01-01 00:00:00.000', 3, 'UTC'))`, `('old-Needle%_\\tail', toDateTime64('2025-12-31 23:59:59.999', 3, 'UTC'))`)
	q := statements[2]
	requireSQL(t, q,
		"position(`probes`.`probe_id`, {ckp_1:String}) > 0",
		"`probes`.`seen_at` >= {ckp_2:DateTime64(3, 'UTC')}",
		"ORDER BY `probes`.`probe_id` ASC",
		"LIMIT 5")
	if strings.Contains(q.SQL, "Needle") || strings.Contains(q.SQL, "2026-01-01") {
		t.Errorf("search text or cutoff interpolated into SQL: %s", q.SQL)
	}
	wantParams := map[string]string{
		"ckp_1": `Needle%_\\tail`,
		"ckp_2": "2026-01-01 00:00:00.000",
	}
	if q.Format != "JSON" || !maps.Equal(q.Params, wantParams) {
		t.Errorf("SELECT format = %q, params = %q, want %q", q.Format, q.Params, wantParams)
	}
	requireSQL(t, statements[3], "DROP TEMPORARY TABLE IF EXISTS `probes`")
}

func TestRunOutput(t *testing.T) {
	checkRunOutput(t, `["Needle%_\\tail"]`)
}
