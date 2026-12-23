//go:build e2e

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/native"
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

func TestNativeTCPBatchE2E(t *testing.T) {
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 and CKOM_E2E_NATIVE_ADDR to run")
	}
	addr := os.Getenv("CKOM_E2E_NATIVE_ADDR")
	if addr == "" {
		t.Fatal("CKOM_E2E_NATIVE_ADDR is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := native.Config{
		Addrs:        []string{addr},
		Database:     "default",
		Username:     os.Getenv("CKOM_E2E_USER"),
		Password:     os.Getenv("CKOM_E2E_PASSWORD"),
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	}
	admin, err := native.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	})
	database := fmt.Sprintf("ckom_ex_native_tcp_batch_%d", time.Now().UnixNano())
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
	var dials atomic.Int32
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	cfg.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return dialer.DialContext(ctx, network, address)
	}
	client, err := native.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})

	// The workflow checks all streamed rows, then count and sum on the same pool.
	if err := run(ctx, client); err != nil {
		t.Fatal(err)
	}
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("Native dial count after StreamMapped, aggregate query and ping = %d, want one reused socket", got)
	}
}
