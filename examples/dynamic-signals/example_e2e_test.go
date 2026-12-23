//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
)

func TestClickHouse(t *testing.T) {
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to test against ClickHouse")
	}
	endpoint := os.Getenv("CKOM_E2E_HTTP_URL")
	if endpoint == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}
	cfg := ckhttp.Config{
		Endpoints: []string{endpoint},
		Database:  "default",
		Auth: ckhttp.Auth{
			Username: os.Getenv("CKOM_E2E_USER"),
			Password: os.Getenv("CKOM_E2E_PASSWORD"),
		},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
	}
	admin, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Errorf("close admin client: %v", err)
		}
	})

	dbName := fmt.Sprintf("ckom_ex_dynamic_signals_%d", time.Now().UnixNano())
	createPlan, err := cksql.SQL("CREATE DATABASE ?", cksql.Ident(dbName)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ckexec.Run(t.Context(), admin, createPlan); err != nil {
		t.Fatal(err)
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
	cfg.Settings = exampleSettings()
	client, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close example client: %v", err)
		}
	})
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, signal string
		threshold    float64
		want         []signalScore
	}{
		{"threshold equality", "new_model", 0.8, []signalScore{{"above", 0.9}, {"boundary", 0.8}}},
		{"zero versus absent", "new_model", 0, []signalScore{{"above", 0.9}, {"below", 0.79}, {"boundary", 0.8}, {"zero", 0}}},
		{"alternate signal", "legacy_model", 0.8, []signalScore{{"missing", 0.99}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := matchingSignals(t.Context(), client, tc.signal, tc.threshold)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(rows, tc.want) {
				t.Fatalf("scores = %+v, want %+v", rows, tc.want)
			}
		})
	}
}
