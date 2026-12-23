package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/query"
)

func TestCapture(t *testing.T) {
	var output [2]bytes.Buffer
	var payload capturePayload
	for i := range output {
		var err error
		payload, err = capture(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(&output[i], payload); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(output[0].Bytes(), output[1].Bytes()) {
		t.Fatal("capture JSON changed between runs")
	}
	if payload.Name != name || payload.Title == "" || payload.Transport != "http" || len(payload.Statements) != 9 {
		t.Fatalf("capture metadata or statement count = %+v", payload)
	}
	for _, statement := range payload.Statements {
		if statement.Label == "" || statement.SQL == "" || statement.Params == nil || statement.Settings == nil {
			t.Fatalf("incomplete statement: %+v", statement)
		}
	}
	if !strings.Contains(output[0].String(), `"params": {}`) || strings.Contains(output[0].String(), `"settings": null`) {
		t.Fatalf("capture did not encode maps as objects: %s", &output[0])
	}
	s := payload.Statements
	requireSQL(t, s[0].SQL, "CREATE TABLE `"+requestsName+"`", "ENGINE = MergeTree", "DateTime64(3, 'UTC')")
	requireSQL(t, s[1].SQL, "CREATE TABLE `"+minutesName+"`", "ENGINE = AggregatingMergeTree", "AggregateFunction(count)", "AggregateFunction(avg, Float64)", "AggregateFunction(quantilesExact(0.95, 0.99), Float64)")
	requireSQL(t, s[2].SQL, "CREATE MATERIALIZED VIEW `"+viewName+"` TO `"+minutesName+"`",
		"INTERVAL 1 Minute, 'UTC'", "countState()", "GROUP BY", "avgState(", "quantilesExactState(0.95, 0.99)(", "`status` >= 200", "`status` < 300")
	if len(s[2].Params) != 0 {
		t.Errorf("persisted view parameters = %v", s[2].Params)
	}
	for _, insert := range s[3:5] {
		requireSQL(t, insert.SQL, "INSERT INTO `"+requestsName+"`", "VALUES (")
		if insert.Settings["async_insert"] != "0" || len(insert.Params) != 0 {
			t.Errorf("seed insert = %+v", insert)
		}
	}
	read := s[5]
	requireSQL(t, read.SQL, "countMerge(", "GROUP BY", "ORDER BY", "avgMerge(", "arrayElement(quantilesExactMerge(0.95, 0.99)(", "), 1) AS `p95_ms`", "), 2) AS `p99_ms`", "`minute` >= {ckp_1:DateTime64(3, 'UTC')}", "`minute` < {ckp_2:DateTime64(3, 'UTC')}")
	if read.Format != "JSON" || !maps.Equal(read.Params, map[string]string{"ckp_1": "2026-01-01 00:00:00.000", "ckp_2": "2026-01-01 00:02:00.000"}) {
		t.Errorf("read = %+v", read)
	}
	for i, table := range []string{viewName, minutesName, requestsName} {
		if s[i+6].SQL != "DROP TABLE IF EXISTS `"+table+"` SYNC" {
			t.Errorf("drop %d = %s", i, s[i+6].SQL)
		}
	}
}

func requireSQL(t *testing.T, sql string, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(sql, clause) {
			t.Errorf("SQL missing %q:\n%s", clause, sql)
		}
	}
}

func Example() {
	payload, err := capture(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(payload.Statements[0].Label)
	// Output: create ckom_example_latency_requests
}

type stubExecutor struct {
	exec  func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) error
	query func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error)
}

func (s *stubExecutor) Capabilities() ckexec.DriverCap     { return ckexec.CapHTTPParams }
func (s *stubExecutor) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (s *stubExecutor) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	if s.exec != nil {
		return ckexec.ExecSummary{}, s.exec(ctx, plan, opts...)
	}
	return ckexec.ExecSummary{}, nil
}
func (s *stubExecutor) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if s.query != nil {
		return s.query(ctx, plan, opts...)
	}
	return nil, nil
}

func extractTargetTable(sql string) string {
	for _, table := range []string{viewName, minutesName, requestsName} {
		if strings.HasPrefix(sql, "CREATE TABLE `"+table+"`") ||
			strings.HasPrefix(sql, "CREATE MATERIALIZED VIEW `"+table+"`") ||
			strings.HasPrefix(sql, "DROP TABLE IF EXISTS `"+table+"`") {
			return table
		}
	}
	return ""
}

func TestRunFailureAndCleanup(t *testing.T) {
	dropFailure := errors.New("view drop failed")
	var drops []string
	var inserts []string
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	drv := &stubExecutor{
		exec: func(ctx context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) error {
			switch {
			case strings.HasPrefix(plan.Statement, "INSERT "):
				inserts = append(inserts, plan.Statement)
			case strings.HasPrefix(plan.Statement, "DROP "):
				table := extractTargetTable(plan.Statement)
				drops = append(drops, table)
				if ctx.Err() != nil {
					t.Errorf("drop %s used canceled context", table)
				}
				if table == viewName {
					return dropFailure
				}
			}
			return nil
		},
		query: func(ctx context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			cancel()
			return nil, ctx.Err()
		},
	}
	if err := run(ctx, drv); !errors.Is(err, context.Canceled) || !errors.Is(err, dropFailure) {
		t.Fatalf("expected both SELECT and DROP errors, got %v", err)
	}
	if want := []string{viewName, minutesName, requestsName}; !slices.Equal(drops, want) {
		t.Errorf("drops = %v, want %v", drops, want)
	}
	if len(inserts) != 2 {
		t.Fatalf("inserts = %d, want 2", len(inserts))
	}
	requireSQL(t, inserts[0], "toDateTime64('2025-12-31 23:59:59.999', 3, 'UTC')", ", 199, 9999.0)")
	requireSQL(t, inserts[1], "toDateTime64('2026-01-01 00:00:59.999', 3, 'UTC'), 299, 21.0)", ", 300, 9999.0)", ", 500, 9999.0)")
}

func TestRunPreservesCollisions(t *testing.T) {
	tables := []string{requestsName, minutesName, viewName}
	for i, table := range tables {
		t.Run(table, func(t *testing.T) {
			collision := errors.New("already exists")
			var drops []string
			drv := &stubExecutor{
				exec: func(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) error {
					switch {
					case strings.HasPrefix(plan.Statement, "CREATE "):
						if extractTargetTable(plan.Statement) == table {
							return collision
						}
					case strings.HasPrefix(plan.Statement, "DROP "):
						drops = append(drops, extractTargetTable(plan.Statement))
					default:
						t.Errorf("request after CREATE collision: %s", plan.Statement)
					}
					return nil
				},
				query: func(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
					t.Errorf("query after CREATE collision: %s", plan.Statement)
					return nil, nil
				},
			}
			if err := run(t.Context(), drv); !errors.Is(err, collision) {
				t.Fatalf("CREATE error = %v", err)
			}
			want := slices.Clone(tables[:i])
			slices.Reverse(want)
			if !slices.Equal(drops, want) {
				t.Errorf("drops = %v, want %v", drops, want)
			}
		})
	}
}
