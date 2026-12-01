package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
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
		"INTERVAL 1 MINUTE, 'UTC'", "countState()", "GROUP BY", "avgState(", "quantilesExactState(0.95, 0.99)(", "`status` >= 200", "`status` < 300")
	if len(s[2].Params) != 0 {
		t.Errorf("persisted view parameters = %v", s[2].Params)
	}
	for _, insert := range s[3:5] {
		requireSQL(t, insert.SQL, "INSERT INTO `"+requestsName+"`", "FORMAT Values")
		if insert.Format != "Values" || insert.Settings["async_insert"] != "0" || len(insert.Params) != 0 {
			t.Errorf("seed insert = %+v", insert)
		}
	}
	read := s[5]
	requireSQL(t, read.SQL, "countMerge(", "GROUP BY", "ORDER BY", "avgMerge(", "arrayElement(quantilesExactMerge(0.95, 0.99)(", "), 1) AS `p95_ms`", "), 2) AS `p99_ms`", "`minute` >= {orm_param1:DateTime64(3, 'UTC')}", "`minute` < {orm_param2:DateTime64(3, 'UTC')}")
	if read.Format != "JSON" || !reflect.DeepEqual(read.Params, map[string]any{"orm_param1": "2026-01-01 00:00:00.000", "orm_param2": "2026-01-01 00:02:00.000"}) {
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

type transportFunc func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error)

func (f transportFunc) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	return f(ctx, req)
}

func openClient(t *testing.T, cfg ckom.Config) *ckom.Client {
	t.Helper()
	client, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}

func TestRunFailureAndCleanup(t *testing.T) {
	dropFailure := errors.New("view drop failed")
	var drops []string
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recorder := ckom.NewRecordingTransport(transportFunc(func(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		switch req.Operation {
		case "SELECT":
			cancel()
			return ckom.TransportResponse{}, ctx.Err()
		case "DROP":
			drops = append(drops, req.Table)
			if ctx.Err() != nil {
				t.Errorf("drop %s used canceled context", req.Table)
			}
			if req.Table == viewName {
				return ckom.TransportResponse{}, dropFailure
			}
		}
		return ckom.TransportResponse{}, nil
	}))
	client := openClient(t, ckom.Config{Transport: recorder})
	if err := run(ctx, client); !errors.Is(err, context.Canceled) || !errors.Is(err, dropFailure) {
		t.Fatalf("expected both SELECT and DROP errors, got %v", err)
	}
	if want := []string{viewName, minutesName, requestsName}; !slices.Equal(drops, want) {
		t.Errorf("drops = %v, want %v", drops, want)
	}
	seeds := recorder.Requests()[3:5]
	for i, seed := range seeds {
		if seed.Body == "" {
			t.Fatalf("missing seed %d body", i)
		}
	}
	requireSQL(t, seeds[0].Body, "1767225599999", ", 199, 9999.0)")
	requireSQL(t, seeds[1].Body, "1767225659999, 299, 21.0)", ", 300, 9999.0)", ", 500, 9999.0)")
}

func TestRunPreservesCollisions(t *testing.T) {
	tables := []string{requestsName, minutesName, viewName}
	for i, table := range tables {
		t.Run(table, func(t *testing.T) {
			collision := errors.New("already exists")
			var drops []string
			client := openClient(t, ckom.Config{Transport: transportFunc(func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				switch req.Operation {
				case "CREATE":
					if req.Table == table {
						return ckom.TransportResponse{}, collision
					}
				case "DROP":
					drops = append(drops, req.Table)
				default:
					t.Errorf("request after CREATE collision: %s", req.SQL)
				}
				return ckom.TransportResponse{}, nil
			})})
			if err := run(t.Context(), client); !errors.Is(err, collision) {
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
