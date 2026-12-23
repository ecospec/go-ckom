package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os/exec"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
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

type recordingExec struct {
	plans []query.CompiledPlan
}

func (r *recordingExec) Capabilities() ckexec.DriverCap       { return 0 }
func (r *recordingExec) CompileTarget() query.CompileTarget   { return query.DefaultTarget() }
func (r *recordingExec) QueryBlocks(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return nil, nil
}
func (r *recordingExec) ExecPlan(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	r.plans = append(r.plans, plan)
	return ckexec.ExecSummary{}, nil
}

func TestTicketValidationBeforeSend(t *testing.T) {
	recorder := &recordingExec{}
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
			err := insertTickets(t.Context(), recorder, valid, invalid)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("insert error = %v, want %q", err, tc.message)
			}
			if len(recorder.plans) != 0 {
				t.Fatalf("invalid batch sent %d requests", len(recorder.plans))
			}
		})
	}
	if err := insertTickets(t.Context(), recorder, valid); err != nil {
		t.Fatal(err)
	}
	if len(recorder.plans) != 1 || !strings.Contains(recorder.plans[0].Statement, "'ana@example.com'") ||
		strings.Contains(recorder.plans[0].Statement, "Ana@Example.com") {
		t.Fatalf("expected one normalized INSERT, got %+v", recorder.plans)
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
	create, insert, sel := payload.Statements[0], payload.Statements[1], payload.Statements[2]
	const statusType = "Enum8('new' = 1, 'open' = 2, 'pending' = 3, 'hold' = 4, 'solved' = 5, 'closed' = 6)"
	requireClauses(t, create.SQL, "CREATE TEMPORARY TABLE `tickets`", "`ticket_id` UInt32", "`status` "+statusType,
		"`priority` Enum8('low' = 1, 'normal' = 2, 'high' = 3, 'urgent' = 4)", "`account` JSON(")
	requireClauses(t, insert.SQL, "INSERT INTO `tickets`", "VALUES (", "'ana@example.com'")
	if strings.Contains(insert.SQL, "not-an-email") || strings.Contains(insert.SQL, "Ana@Example.com") {
		t.Errorf("INSERT includes an unvalidated value: %s", insert.SQL)
	}
	requireClauses(t, sel.SQL, "`tickets`.`account`.plan AS `plan`",
		"`tickets`.`status` IN {ckp_1:Array("+statusType+")}",
		"ORDER BY `tickets`.`priority` DESC, `tickets`.`ticket_id` ASC")
	if sel.Format != "JSON" || !maps.Equal(sel.Params, map[string]string{"ckp_1": "['new','open']"}) {
		t.Errorf("queue format = %q, parameters = %v", sel.Format, sel.Params)
	}
}
