//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
)

func openExampleClient(t *testing.T) *ckhttp.Client {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host := os.Getenv("CKOM_E2E_HTTP_URL")
	if host == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}

	cfg := ckhttp.Config{
		Endpoints:      []string{host},
		Database:       "default",
		Auth:           ckhttp.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
	}
	admin, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatalf("open admin client: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Errorf("close admin client: %v", err)
		}
	})

	dbName := fmt.Sprintf("ckom_ex_%s_%d", strings.ReplaceAll(name, "-", "_"), time.Now().UnixNano())
	createPlan, err := cksql.SQL("CREATE DATABASE ?", cksql.Ident(dbName)).ToSQL()
	if err != nil {
		t.Fatalf("compile create database %s: %v", dbName, err)
	}
	if _, err := ckexec.Run(t.Context(), admin, createPlan); err != nil {
		t.Fatalf("create database %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		dropPlan, err := cksql.SQL("DROP DATABASE IF EXISTS ? SYNC", cksql.Ident(dbName)).ToSQL()
		if err != nil {
			t.Errorf("compile drop database %s: %v", dbName, err)
			return
		}
		if _, err := ckexec.Run(ctx, admin, dropPlan); err != nil {
			t.Errorf("drop database %s: %v", dbName, err)
		}
	})

	cfg.Database = dbName
	cfg.Settings = []query.SettingKV{query.Setting("async_insert", 0)}
	client, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatalf("open example client: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close example client: %v", err)
		}
	})
	return client
}

func TestExampleE2E(t *testing.T) {
	client := openExampleClient(t)
	ctx := t.Context()
	if err := run(ctx, client); err != nil {
		t.Fatal(err)
	}

	rows, err := queryMissions(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	if got := rows[0]; got.ProbeID != "alpha" || got.Mission != cktype.SomeNullable("Voyager") || !got.Matched {
		t.Errorf("Voyager row = %+v", got)
	}
	if got := rows[1]; got.ProbeID != "beta" || !got.Mission.IsNull() || got.Matched {
		t.Errorf("unmatched row = %+v, want NULL mission and matched=false", got)
	}
	if got := rows[2]; got.ProbeID != "gamma" || got.Mission != cktype.SomeNullable("") || !got.Matched {
		t.Errorf("matched empty mission row = %+v, want an empty string and matched=true", got)
	}
}
