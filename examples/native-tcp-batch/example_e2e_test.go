//go:build e2e

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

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
	cfg := ckom.Config{
		Protocol: ckom.ProtocolNative, Addrs: []string{addr}, Database: "default",
		Auth: ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
		Pool: ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
	}
	admin, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	})
	database := fmt.Sprintf("ckom_ex_native_tcp_batch_%d", time.Now().UnixNano())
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
	var dials atomic.Int32
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	cfg.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return dialer.DialContext(ctx, network, address)
	}
	transport, err := ckom.NewNativeTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ckom.WithTransport(transport)(&cfg)
	ckom.WithProtocol(ckom.ProtocolNative)(&cfg)
	client, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(errors.Join(err, transport.(io.Closer).Close()))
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
		t.Fatalf("Native dial count after Stream, aggregate query and ping = %d, want one reused socket", got)
	}
}
