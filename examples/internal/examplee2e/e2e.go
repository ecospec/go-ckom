//go:build e2e

package examplee2e

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
)

func OpenHTTP(t *testing.T, prefix string) (*ckhttp.Client, string) {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" && os.Getenv("CKOM_E2E_HTTP_URL") == "" {
		t.Skip("set CKOM_E2E=1 or CKOM_E2E_HTTP_URL to run live ClickHouse example tests")
	}
	url := cmp.Or(os.Getenv("CKOM_E2E_HTTP_URL"), "http://127.0.0.1:18123")
	auth := ckhttp.Auth{Username: cmp.Or(os.Getenv("CKOM_E2E_USER"), "e2e"), Password: cmp.Or(os.Getenv("CKOM_E2E_PASSWORD"), "e2e_password")}
	admin, err := ckhttp.Open(ckhttp.Config{Endpoints: []string{url}, Database: "default", Auth: auth, DefaultFormat: "JSON"})
	if err != nil {
		t.Fatalf("open admin HTTP client: %v", err)
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	db := fmt.Sprintf("ckom_ex_%s_%s", prefix, hex.EncodeToString(rnd[:]))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	plan, err := cksql.SQL("CREATE DATABASE ?", cksql.Ident(db)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ckexec.Run(ctx, admin, plan); err != nil {
		_ = admin.Close()
		t.Fatalf("create database %s: %v", db, err)
	}
	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dropCancel()
		if p, err := cksql.SQL("DROP DATABASE IF EXISTS ? SYNC", cksql.Ident(db)).ToSQL(); err == nil {
			_, _ = ckexec.Run(dropCtx, admin, p)
		}
		_ = admin.Close()
	})
	client, err := ckhttp.Open(ckhttp.Config{Endpoints: []string{url}, Database: db, Auth: auth, DefaultFormat: "JSON"})
	if err != nil {
		t.Fatalf("open scoped HTTP client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, db
}

func OpenNative(t *testing.T, prefix string) (*native.Client, string) {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" && os.Getenv("CKOM_E2E_NATIVE_ADDR") == "" {
		t.Skip("set CKOM_E2E=1 or CKOM_E2E_NATIVE_ADDR to run live ClickHouse example tests")
	}
	_, db := OpenHTTP(t, prefix)
	client, err := native.Open(t.Context(), native.Config{
		Addrs:    []string{cmp.Or(os.Getenv("CKOM_E2E_NATIVE_ADDR"), "127.0.0.1:19000")},
		Database: db,
		Username: cmp.Or(os.Getenv("CKOM_E2E_USER"), "e2e"),
		Password: cmp.Or(os.Getenv("CKOM_E2E_PASSWORD"), "e2e_password"),
	})
	if err != nil {
		t.Fatalf("open native client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, db
}
