//go:build e2e

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestLiveMinuteTotals(t *testing.T) {
	cfg := liveDatabase(t)
	cfg.Settings = ckom.Settings{"session_timezone": "America/Los_Angeles"}
	observer := openClient(t, cfg)
	var parts uint64
	paused := false
	client := liveWithHook(t, cfg, func(ctx context.Context, req ckom.TransportRequest) error {
		switch req.Operation {
		case "INSERT":
			if !paused {
				paused = true
				return observer.ExecFragment(ctx, cksql.Build("SYSTEM STOP MERGES ", cksql.Identifier(minutesName)))
			}
		case "SELECT":
			return scanOne(ctx, observer, cksql.Build("SELECT uniqExact(_part) FROM ", cksql.Identifier(minutesName),
				" WHERE ", "tenant_id = 'alpha' AND user_id = 'alex' AND meter = 'api_tokens'",
				" AND minute = toDateTime64('2026-01-01 00:00:00', 3, 'UTC')"), &parts)
		}
		return nil
	})
	got, err := fetchRows(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	if parts != 2 {
		t.Errorf("parts for the shared minute key = %d, want 2", parts)
	}
	first := cktype.MustParseDateTime64("2026-01-01T00:00:00Z", 3)
	second := cktype.MustParseDateTime64("2026-01-01T00:01:00Z", 3)
	want := []usageTotal{
		{"alpha", "alex", first, 10, 3},
		{"alpha", "alex", second, 23, 1},
		{"alpha", "blair", first, 7, 1},
		{"alpha", "blair", second, 17, 1},
		{"beta", "alex", first, 11, 1},
		{"beta", "alex", second, 19, 1},
	}
	if !slices.EqualFunc(got, want, func(a, b usageTotal) bool {
		if !a.Minute.Equal(b.Minute) || a.Minute.Time().Location().String() != "UTC" {
			return false
		}
		return a.Tenant == b.Tenant && a.User == b.User && a.Usage == b.Usage && a.Events == b.Events
	}) {
		t.Errorf("minute totals = %+v, want %+v", got, want)
	}
	assertObjects(t, observer)
}

func TestLiveCleanupAfterSelectFailure(t *testing.T) {
	cfg := liveDatabase(t)
	client := liveWithHook(t, cfg, func(_ context.Context, req ckom.TransportRequest) error {
		if req.Operation == "SELECT" {
			req.Settings["max_result_rows"] = 1
			req.Settings["result_overflow_mode"] = "throw"
		}
		return nil
	})
	_, err := fetchRows(t.Context(), client)
	if ch, ok := ckom.AsClickHouseError(err); !ok || ch.ClickHouseName != "TOO_MANY_ROWS_OR_BYTES" {
		t.Fatalf("SELECT error = %v, want TOO_MANY_ROWS_OR_BYTES", err)
	}
	assertObjects(t, openClient(t, cfg))
}

func liveWithHook(t *testing.T, cfg ckom.Config, before func(context.Context, ckom.TransportRequest) error) *ckom.Client {
	t.Helper()
	inner, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closer, ok := inner.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	cfg.Transport = transportFunc(func(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		if err := before(ctx, req); err != nil {
			return ckom.TransportResponse{}, err
		}
		return inner.Execute(ctx, req)
	})
	return openClient(t, cfg)
}

func scanOne(ctx context.Context, client *ckom.Client, query ckom.Fragment, dst any) (err error) {
	rows, err := client.RawQueryFragment(ctx, query)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if !rows.Next() {
		return cmp.Or(rows.Err(), ckom.ErrNoRows)
	}
	if err := rows.ScanRow(dst); err != nil {
		return err
	}
	if rows.Next() {
		return ckom.ErrMultipleRows
	}
	return rows.Err()
}

func assertObjects(t *testing.T, client *ckom.Client, want ...string) {
	t.Helper()
	var names []string
	err := scanOne(t.Context(), client, cksql.Raw("SELECT arraySort(groupArray(name)) FROM system.tables WHERE database = currentDatabase()"), &names)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, want) {
		t.Errorf("objects in example database = %v, want %v", names, want)
	}
}

func TestLivePreserveExistingTable(t *testing.T) {
	cfg := liveDatabase(t)
	client := openClient(t, cfg)
	// The events table is already owned by the example when this later CREATE collides.
	identifier := cksql.Identifier(minutesName)
	if err := client.ExecFragment(t.Context(), cksql.Build("CREATE TABLE ", identifier, " (marker String) ENGINE = Memory")); err != nil {
		t.Fatal(err)
	}
	if err := client.ExecFragment(t.Context(), cksql.Build("INSERT INTO ", identifier, " VALUES ('keep-me')")); err != nil {
		t.Fatal(err)
	}
	_, err := fetchRows(t.Context(), client)
	if ch, ok := ckom.AsClickHouseError(err); !ok || ch.ClickHouseName != "TABLE_ALREADY_EXISTS" {
		t.Fatalf("CREATE error = %v, want TABLE_ALREADY_EXISTS", err)
	}
	assertObjects(t, client, minutesName)
	var marker string
	if err := scanOne(t.Context(), client, cksql.Build("SELECT marker FROM ", identifier), &marker); err != nil {
		t.Fatal(err)
	}
	if marker != "keep-me" {
		t.Errorf("pre-existing row = %q, want keep-me", marker)
	}
}

func liveDatabase(t *testing.T) ckom.Config {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host, user := os.Getenv("CKOM_E2E_HTTP_URL"), os.Getenv("CKOM_E2E_USER")
	password, hasPassword := os.LookupEnv("CKOM_E2E_PASSWORD")
	if host == "" || user == "" || !hasPassword {
		t.Fatal("CKOM_E2E_HTTP_URL, CKOM_E2E_USER and CKOM_E2E_PASSWORD are required")
	}
	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP, Host: host, Database: "default",
		Auth: ckom.Auth{Username: user, Password: password}, RequestTimeout: 30 * time.Second,
	}
	admin := openClient(t, cfg)
	dbName := fmt.Sprintf("ckom_ex_usage_metering_%d", time.Now().UnixNano())
	database := cksql.Identifier(dbName)
	if err := admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", database)); err != nil {
		t.Fatal(err)
	}
	// Registered after admin.Close so the database is dropped first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", database, " SYNC")); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = dbName
	return cfg
}
