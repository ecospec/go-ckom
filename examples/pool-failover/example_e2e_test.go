//go:build e2e

package main

import (
	"context"
	"fmt"
	"net"
	"net/http/httptrace"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestPoolFailoverE2E(t *testing.T) {
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 and CKOM_E2E_HTTP_URL to run")
	}
	endpoint := os.Getenv("CKOM_E2E_HTTP_URL")
	if endpoint == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	base := ckom.Config{
		Endpoints: []string{endpoint}, Database: "default", DisableProxy: true,
		Auth: ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	}
	admin := testClient(t, base)
	database := fmt.Sprintf("ckom_ex_pool_failover_%d", time.Now().UnixNano())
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
	base.Database = database

	t.Run("in_order", func(t *testing.T) {
		bad, err := closedEndpoint()
		if err != nil {
			t.Fatal(err)
		}
		cfg := poolConfig(base, ckom.FailoverInOrder)
		cfg.Endpoints = []string{bad, endpoint}
		client := testClient(t, cfg)
		if err := client.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := queryNode(ctx, client)
		if err != nil || got.Database != database {
			t.Fatalf("automatic failover returned %+v, want database %q (error %v)", got, database, err)
		}
	})

	t.Run("round_robin", func(t *testing.T) {
		primary, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		alias := primary.Clone()
		if primary.Hostname() == "127.0.0.1" {
			alias.Host = "localhost"
			if port := primary.Port(); port != "" {
				alias.Host = net.JoinHostPort("localhost", port)
			}
		}
		cfg := poolConfig(base, ckom.FailoverRoundRobin)
		cfg.Endpoints = []string{endpoint, alias.String()}
		client := testClient(t, cfg)
		var first nodeResult
		for i, want := range []*url.URL{primary, alias} {
			var attempted []string
			trace := &httptrace.ClientTrace{GetConn: func(host string) {
				attempted = append(attempted, host)
			}}
			got, err := queryNode(httptrace.WithClientTrace(ctx, trace), client)
			wantHost := want.Host
			if want.Port() == "" {
				port := "80"
				if want.Scheme == "https" {
					port = "443"
				}
				wantHost = net.JoinHostPort(want.Hostname(), port)
			}
			if err != nil || got.Database != database || len(attempted) != 1 || attempted[0] != wantHost {
				t.Fatalf("endpoint %d returned %+v through %v, want %s (error %v)", i, got, attempted, wantHost, err)
			}
			if i == 0 {
				first = got
			} else if got != first {
				t.Fatalf("endpoint alias returned %+v, want %+v", got, first)
			}
		}
	})
}
