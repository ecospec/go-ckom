package main

import (
	"bytes"
	"context"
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
	const tenant = "(`traces`.`project_id` = {orm_param1:String})"
	const order = " ORDER BY `traces`.`timestamp` DESC, `traces`.`trace_id` ASC"
	const injected = "chat' OR 1=1 --"
	from, err := traceTime(5)
	if err != nil {
		t.Fatal(err)
	}
	to, err := traceTime(15)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		filters           traceFilters
		where, pagination string
		params            map[string]string
	}{
		{
			"nil filters", traceFilters{}, tenant, " LIMIT 2 OFFSET 0",
			map[string]string{"orm_param1": "acme"},
		},
		{
			"explicit empty and zero", traceFilters{
				Name: new(injected), UserID: new(""), Tag: new(""), MinLatencyMS: new(0.0), From: &from, To: &to, Page: 2,
			},
			"(" + tenant + " AND (`traces`.`name` = {orm_param2:String}) AND (`traces`.`user_id` = {orm_param3:String}) AND " +
				"has(`traces`.`tags`, {orm_param4:String}) AND (`traces`.`latency_ms` >= {orm_param5:Float64}) AND " +
				"(`traces`.`timestamp` >= {orm_param6:DateTime64(3, 'UTC')}) AND (`traces`.`timestamp` < {orm_param7:DateTime64(3, 'UTC')}))",
			" LIMIT 2 OFFSET 2",
			map[string]string{"orm_param1": "acme", "orm_param2": injected, "orm_param3": "", "orm_param4": "",
				"orm_param5": "0", "orm_param6": "2026-03-01 10:05:00.000", "orm_param7": "2026-03-01 10:15:00.000"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := captureWith(t.Context(), func(ctx context.Context, client *ckom.Client) error {
				return withTraces(ctx, client, func(ctx context.Context, session *ckom.Session) error {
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
			requireClauses(t, insert.SQL, "FORMAT Values\n(", "0.006100, 1772360100000")
			page, count := payload.Statements[2], payload.Statements[3]
			wantPage := " FROM `traces` WHERE " + tc.where + order + tc.pagination
			if !strings.HasSuffix(page.SQL, wantPage) || strings.Contains(page.SQL, injected) {
				t.Errorf("page SQL = %s, want suffix %s", page.SQL, wantPage)
			}
			wantCount := "SELECT count() AS `count` FROM `traces` WHERE " + tc.where
			if count.SQL != wantCount {
				t.Errorf("count SQL = %s, want %s", count.SQL, wantCount)
			}
			for _, query := range []captureStatement{page, count} {
				if query.Format != "JSON" || !maps.Equal(query.Params, tc.params) {
					t.Errorf("%s format = %q, parameters = %v, want JSON and %v", query.Label, query.Format, query.Params, tc.params)
				}
			}
		})
	}
}
