//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func openE2E(t *testing.T) *ckom.Client {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host := os.Getenv("CKOM_E2E_HTTP_URL")
	if host == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}
	cfg := ckom.Config{
		Host: host, Database: "default", DisableProxy: true, RequestTimeout: 30 * time.Second,
		Auth: ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	}
	admin, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Errorf("close admin client: %v", err)
		}
	})

	dbName := fmt.Sprintf("ckom_ex_trace_list_%d", time.Now().UnixNano())
	var client *ckom.Client
	if err := admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", cksql.Identifier(dbName))); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if client != nil {
			if err := client.Close(); err != nil {
				t.Errorf("close example client: %v", err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", cksql.Identifier(dbName), " SYNC")); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})

	cfg.Database, cfg.Settings = dbName, exampleSettings()
	client, err = ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestTraceListE2E(t *testing.T) {
	client := openE2E(t)
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	from, err := traceTime(5)
	if err != nil {
		t.Fatal(err)
	}
	to, err := traceTime(15)
	if err != nil {
		t.Fatal(err)
	}

	type expectedTrace struct {
		id, name, user, cost string
		latency              float64
		minute               int
	}
	t1 := expectedTrace{"t1", "chat", "alice", "0.001200", 820, 0}
	t2 := expectedTrace{"t2", "chat", "bob", "0.004500", 2400, 5}
	t3 := expectedTrace{"t3", "summarize", "alice", "0.002000", 1500, 10}
	t4 := expectedTrace{"t4", "chat", "alice", "0.006100", 3100, 15}
	t5 := expectedTrace{"t5", "chat", "carol", "0.000700", 450, 15}

	err = withTraces(t.Context(), client, func(_ context.Context, session *ckom.Session) error {
		for _, tc := range []struct {
			name    string
			filters traceFilters
			total   uint64
			rows    []expectedTrace
		}{
			{"page 1", traceFilters{Page: 1}, 5, []expectedTrace{t4, t5}},
			{"page 2", traceFilters{Page: 2}, 5, []expectedTrace{t3, t2}},
			{"page 3", traceFilters{Page: 3}, 5, []expectedTrace{t1}},
			{"empty page", traceFilters{Page: 4}, 5, nil},
			{"name and latency", traceFilters{Name: new("chat"), MinLatencyMS: new(800.0)}, 3, []expectedTrace{t4, t2}},
			{"tag and user", traceFilters{Tag: new("prod"), UserID: new("alice")}, 2, []expectedTrace{t3, t1}},
			{"missing name", traceFilters{Name: new("missing")}, 0, nil},
			{"half-open window", traceFilters{From: &from, To: &to}, 2, []expectedTrace{t3, t2}},
			{"explicit empty name", traceFilters{Name: new("")}, 0, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := listTraces(t.Context(), session, tc.filters)
				if err != nil {
					t.Fatal(err)
				}
				if got.Total != tc.total || len(got.Rows) != len(tc.rows) {
					t.Fatalf("result = %+v, want total %d and %d rows", got, tc.total, len(tc.rows))
				}
				for i, want := range tc.rows {
					row := got.Rows[i]
					at, err := traceTime(want.minute)
					if err != nil {
						t.Fatal(err)
					}
					cost, err := cktype.ParseDecimal(want.cost)
					if err != nil {
						t.Fatal(err)
					}
					if row.TraceID != want.id || row.Name != want.name || row.UserID != want.user ||
						row.LatencyMS != want.latency || !row.TotalCost.Equal(cost) || !row.Timestamp.Equal(at) {
						t.Errorf("row %d = %+v, want %+v", i, row, want)
					}
				}
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
