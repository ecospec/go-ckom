//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func openExampleClient(t *testing.T) *ckom.Client {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host := os.Getenv("CKOM_E2E_HTTP_URL")
	if host == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}

	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP, Host: host, Database: "default",
		Auth:           ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
	}
	admin, err := ckom.Open(cfg)
	if err != nil {
		t.Fatalf("open admin client: %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Errorf("close admin client: %v", err)
		}
	})

	dbName := fmt.Sprintf("ckom_ex_%s_%d", strings.ReplaceAll(name, "-", "_"), time.Now().UnixNano())
	if err := admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", cksql.Identifier(dbName))); err != nil {
		t.Fatalf("create database %s: %v", dbName, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", cksql.Identifier(dbName), " SYNC")); err != nil {
			t.Errorf("drop database %s: %v", dbName, err)
		}
	})

	cfg.Database = dbName
	cfg.Settings = ckom.Settings{"async_insert": 0}
	client, err := ckom.Open(cfg)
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
	matched := cktype.Some(uint8(1))
	if got := rows[0]; got.ProbeID != "alpha" || got.Mission != cktype.Some("Voyager") || got.Matched != matched {
		t.Errorf("Voyager row = %+v", got)
	}
	if got := rows[1]; got.ProbeID != "beta" || got.Mission.State() != cktype.NullState || got.Matched.State() != cktype.NullState {
		t.Errorf("unmatched row = %+v, want NULL mission and marker", got)
	}
	if got := rows[2]; got.ProbeID != "gamma" || got.Mission != cktype.Some("") || got.Matched != matched {
		t.Errorf("matched empty mission row = %+v, want an empty string and marker 1", got)
	}
}
