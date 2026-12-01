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
)

func TestSessionTempTableE2E(t *testing.T) {
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 and CKOM_E2E_HTTP_URL to run")
	}
	endpoint := os.Getenv("CKOM_E2E_HTTP_URL")
	if endpoint == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := ckom.Config{
		Endpoints: []string{endpoint}, Database: "default", DisableProxy: true,
		Auth: ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	}
	admin := openExampleClient(t, cfg)
	database := fmt.Sprintf("ckom_ex_session_temp_table_%d", time.Now().UnixNano())
	if err := admin.ExecFragment(ctx, cksql.Build("CREATE DATABASE ", cksql.Identifier(database))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := admin.ExecFragment(cleanup, cksql.Build("DROP DATABASE ", cksql.Identifier(database), " SYNC")); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = database
	client, independent := openExampleClient(t, cfg), openExampleClient(t, cfg)
	// An independent transport probes visibility during the callback and the original session after DROP.
	if err := runSession(ctx, client, independent, ckom.CreateSessionID()); err != nil {
		t.Fatal(err)
	}
}

func openExampleClient(t *testing.T, cfg ckom.Config) *ckom.Client {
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
