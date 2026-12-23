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

	dbName := fmt.Sprintf("ckom_ex_asof_price_%d", time.Now().UnixNano())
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

	rows, err := tradePrices(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		symbol string
		price  string
	}{
		{"BTCUSD", "65000.00001"},
		{"BTCUSD", "65000.00001"},
		{"BTCUSD", "65010.00002"},
		{"ETHUSD", "3500.12345"},
		{"DOGEUSD", ""},
		{"BTCUSD", ""},
		{"BTCUSD", "65010.00002"},
		{"ETHUSD", "3510.54321"},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d trades, want %d: %+v", len(rows), len(want), rows)
	}
	for i, row := range rows {
		expected := want[i]
		matched := expected.price != ""
		if row.TradeID != uint32(i+1) || row.Symbol != expected.symbol || row.Matched != matched {
			t.Errorf("trade %d = %+v, want symbol %s and matched=%t", i+1, row, expected.symbol, matched)
		}
		price, present := row.Price.Get()
		if matched {
			if !present || price.String() != expected.price {
				t.Errorf("trade %d price = %v, want %s", i+1, row.Price, expected.price)
			}
		} else if !row.Price.IsNull() {
			t.Errorf("trade %d price = %v, want NULL", i+1, row.Price)
		}
	}
}
