//go:build e2e

package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestLiveReadings(t *testing.T) {
	cfg := liveDatabase(t)
	ctx, export, err := setupTracing(t.Context(), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	var headers []string
	cfg.RoundTripper = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		headers = append(headers, req.Header.Get("traceparent"))
		return http.DefaultTransport.RoundTrip(req)
	})
	client := openClient(t, cfg)
	rows, err := fetchRows(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	if want := []readingAverage{{"alpha", 2}, {"beta", 4}}; !slices.Equal(rows, want) {
		t.Errorf("average readings = %+v, want %+v", rows, want)
	}
	assertTracing(t, export, headers, false)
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
	dbName := fmt.Sprintf("ckom_ex_otel_tracing_%d", time.Now().UnixNano())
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
