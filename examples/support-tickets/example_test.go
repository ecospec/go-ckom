package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"os/exec"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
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

func TestTicketValidationBeforeSend(t *testing.T) {
	recorder := ckom.NewRecordingTransport(nil)
	client, err := ckom.Open(ckom.Config{Transport: recorder})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	valid := ticketInput{100, "open", "normal", " Ana@Example.com ", `{"plan":"team","seats":12}`}
	for _, tc := range []struct {
		name    string
		change  func(*ticketInput)
		message string
	}{
		{"email", func(row *ticketInput) { row.Email = "not-an-email" }, "expected an email address"},
		{"status", func(row *ticketInput) { row.Status = "unknown" }, "unknown Enum8"},
		{"priority", func(row *ticketInput) { row.Priority = "unknown" }, "unknown Enum8"},
		{"malformed JSON", func(row *ticketInput) { row.AccountJSON = `{"plan":}` }, "ticket 101 account"},
		{"non-object JSON", func(row *ticketInput) { row.AccountJSON = `[]` }, "JSONDoc requires an object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := valid
			invalid.ID = 101
			tc.change(&invalid)
			err := insertTickets(t.Context(), client, valid, invalid)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("insert error = %v, want %q", err, tc.message)
			}
			if requests := recorder.Requests(); len(requests) != 0 {
				t.Fatalf("invalid batch sent %d requests", len(requests))
			}
		})
	}
	if err := insertTickets(t.Context(), client, valid); err != nil {
		t.Fatal(err)
	}
	requests := recorder.Requests()
	if len(requests) != 1 || !strings.Contains(requests[0].Body, "'ana@example.com'") ||
		strings.Contains(requests[0].Body, "Ana@Example.com") {
		t.Fatalf("expected one normalized INSERT, got %+v", requests)
	}
}

func TestTicketQueueSQL(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Statements) != 4 {
		t.Fatalf("requests = %+v, want 4", payload.Statements)
	}
	create, insert, query := payload.Statements[0], payload.Statements[1], payload.Statements[2]
	const statusType = "Enum8('new' = 1, 'open' = 2, 'pending' = 3, 'hold' = 4, 'solved' = 5, 'closed' = 6)"
	requireClauses(t, create.SQL, "CREATE TEMPORARY TABLE `tickets`", "`ticket_id` UInt32", "`status` "+statusType,
		"`priority` Enum8('low' = 1, 'normal' = 2, 'high' = 3, 'urgent' = 4)", "`account` JSON(")
	requireClauses(t, insert.SQL, "FORMAT Values\n(", "'ana@example.com'")
	if strings.Contains(insert.SQL, "not-an-email") || strings.Contains(insert.SQL, "Ana@Example.com") {
		t.Errorf("INSERT includes an unvalidated value: %s", insert.SQL)
	}
	requireClauses(t, query.SQL, "`tickets`.`account`.plan AS `plan`",
		"WHERE (`tickets`.`status` IN {orm_param1:Array("+statusType+")})",
		"ORDER BY `tickets`.`priority` DESC, `tickets`.`ticket_id` ASC")
	if query.Format != "JSON" || !maps.Equal(query.Params, map[string]string{"orm_param1": "['new','open']"}) {
		t.Errorf("queue format = %q, parameters = %v", query.Format, query.Params)
	}
}
