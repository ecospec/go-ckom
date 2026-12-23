//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/query"
)

func openClient(t *testing.T, cfg ckhttp.Config) *ckhttp.Client {
	t.Helper()
	client, err := ckhttp.Open(cfg)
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

func TestLiveDailyRevenue(t *testing.T) {
	cfg := liveDatabase(t)
	client := openClient(t, cfg)
	want := []struct{ day, revenue string }{{"2026-02-01", "120.00"}, {"2026-02-02", "10.00"}}
	for _, zone := range []string{"UTC", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) {
			rows, err := fetchRows(t.Context(), client, ckexec.WithSessionSettings(query.Setting("session_timezone", zone)))
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != len(want) {
				t.Fatalf("daily revenue = %+v, want two rows", rows)
			}
			for i, row := range rows {
				if row.Day.String() != want[i].day || row.Orders != 1 || row.Revenue.String() != want[i].revenue {
					t.Errorf("daily row %d = %+v, want %+v with 1 order", i, row, want[i])
				}
			}
		})
	}
}

func liveDatabase(t *testing.T) ckhttp.Config {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host, user := os.Getenv("CKOM_E2E_HTTP_URL"), os.Getenv("CKOM_E2E_USER")
	password, hasPassword := os.LookupEnv("CKOM_E2E_PASSWORD")
	if host == "" || user == "" || !hasPassword {
		t.Fatal("CKOM_E2E_HTTP_URL, CKOM_E2E_USER and CKOM_E2E_PASSWORD are required")
	}
	cfg := ckhttp.Config{
		Endpoints:      []string{host},
		Database:       "default",
		Auth:           ckhttp.Auth{Username: user, Password: password},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
	}
	admin := openClient(t, cfg)
	dbName := fmt.Sprintf("ckom_ex_cdc_rollup_%d", time.Now().UnixNano())
	createPlan, err := cksql.SQL("CREATE DATABASE ?", cksql.Ident(dbName)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ckexec.Run(t.Context(), admin, createPlan); err != nil {
		t.Fatal(err)
	}
	// Registered after admin.Close so the database is dropped first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		dropPlan, err := cksql.SQL("DROP DATABASE IF EXISTS ? SYNC", cksql.Ident(dbName)).ToSQL()
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := ckexec.Run(ctx, admin, dropPlan); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = dbName
	return cfg
}
