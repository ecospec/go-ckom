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
)

func TestCaptureJSON(t *testing.T) {
	first, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.Name != exampleName || first.Title != exampleTitle || first.Transport != "http" || len(first.Statements) != 5 {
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

func TestTraceFilters(t *testing.T) {
	const tenant = "`traces`.`project_id` = {ckp_1:String}"
	const order = " ORDER BY `traces`.`timestamp` DESC, `traces`.`trace_id` ASC"
	const injected = "chat' OR 1=1 --"
	from := traceTime(5)
	to := traceTime(15)
	for _, tc := range []struct {
		name              string
		filters           traceFilters
		where, pagination string
		params            map[string]string
	}{
		{
			"nil filters", traceFilters{}, tenant, " LIMIT 2 OFFSET 0",
			map[string]string{"ckp_1": "acme"},
		},
		{
			"explicit empty and zero", traceFilters{
				Name: new(injected), UserID: new(""), Tag: new(""), MinLatencyMS: new(0.0), From: &from, To: &to, Page: 2,
			},
			"(" + tenant + ") AND (`traces`.`name` = {ckp_2:String}) AND (`traces`.`user_id` = {ckp_3:String}) AND " +
				"(has(`traces`.`tags`, {ckp_4:String})) AND (`traces`.`latency_ms` >= {ckp_5:Float64}) AND " +
				"(`traces`.`timestamp` >= {ckp_6:DateTime64(3, 'UTC')}) AND (`traces`.`timestamp` < {ckp_7:DateTime64(3, 'UTC')})",
			" LIMIT 2 OFFSET 2",
			map[string]string{
				"ckp_1": "acme", "ckp_2": injected, "ckp_3": "", "ckp_4": "",
				"ckp_5": "0", "ckp_6": "2026-03-01 10:05:00.000", "ckp_7": "2026-03-01 10:15:00.000",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := captureWith(t.Context(), func(ctx context.Context, drv ckexec.Executor) error {
				return withTraces(ctx, drv, func(ctx context.Context, session *ckexec.Session) error {
					_, err := listTraces(ctx, session, tc.filters)
					return err
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(payload.Statements) != 5 {
				t.Fatalf("requests = %+v, want 5", payload.Statements)
			}
			create, insert := payload.Statements[0], payload.Statements[1]
			requireClauses(t, create.SQL, "CREATE TEMPORARY TABLE `traces`", "`total_cost` Decimal(18, 6)", "`timestamp` DateTime64(3, 'UTC')", "ENGINE = Memory")
			requireClauses(t, insert.SQL, "INSERT INTO `traces`", "VALUES (", "0.006100", "2026-03-01 10:15:00.000")
			page, count := payload.Statements[2], payload.Statements[3]
			wantPage := " FROM `traces` WHERE " + tc.where + order + tc.pagination
			if !strings.HasSuffix(page.SQL, wantPage) || strings.Contains(page.SQL, injected) {
				t.Errorf("page SQL = %s, want suffix %s", page.SQL, wantPage)
			}
			wantCount := "SELECT count() AS `count` FROM `traces` WHERE " + tc.where
			if count.SQL != wantCount {
				t.Errorf("count SQL = %s, want %s", count.SQL, wantCount)
			}
			for _, stmt := range []captureStatement{page, count} {
				if stmt.Format != "JSON" || !maps.Equal(stmt.Params, tc.params) {
					t.Errorf("%s format = %q, parameters = %v, want JSON and %v", stmt.Label, stmt.Format, stmt.Params, tc.params)
				}
			}
		})
	}
}
