//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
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

	dbName := fmt.Sprintf("ckom_ex_website_analytics_%d", time.Now().UnixNano())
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

func TestWebsiteAnalyticsE2E(t *testing.T) {
	client := openE2E(t)
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	from, to := analyticsWindow()
	err := withEvents(t.Context(), client, func(ctx context.Context, session *ckom.Session) error {
		for _, tc := range []struct {
			site     string
			from, to time.Time
			want     []pageStats
		}{
			{"example.com", from, to, []pageStats{{"/", 3, 2}, {"/pricing", 1, 1}}},
			{"other.example", from, to, []pageStats{{"/", 1, 1}}},
			{"example.com", to, to.Add(time.Millisecond), []pageStats{{"/", 1, 1}}},
		} {
			got, err := queryAnalytics(ctx, session, tc.site, tc.from, tc.to)
			if err != nil {
				return err
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("site %q at [%s, %s) = %+v, want %+v", tc.site, tc.from, tc.to, got, tc.want)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
