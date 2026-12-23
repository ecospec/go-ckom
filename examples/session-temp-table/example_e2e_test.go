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

func execDDL(ctx context.Context, exec ckexec.Executor, frag cksql.Fragment) error {
	plan, err := frag.ToSQL()
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, exec, plan)
	return err
}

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
	cfg := ckhttp.Config{
		Endpoints: []string{endpoint}, Database: "default", DisableProxy: true,
		Auth: ckhttp.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	}
	admin := openExampleClient(t, cfg)
	database := fmt.Sprintf("ckom_ex_session_temp_table_%d", time.Now().UnixNano())
	if err := execDDL(ctx, admin, cksql.SQL("CREATE DATABASE ?", cksql.Ident(database))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := execDDL(cleanup, admin, cksql.SQL("DROP DATABASE IF EXISTS ? SYNC", cksql.Ident(database))); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = database
	client, independent := openExampleClient(t, cfg), openExampleClient(t, cfg)
	// An independent client probes visibility during the callback and the original session after LIFO DROP.
	if err := runSession(ctx, client, independent, ckexec.CreateSessionID()); err != nil {
		t.Fatal(err)
	}
}

func openExampleClient(t *testing.T, cfg ckhttp.Config) *ckhttp.Client {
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
