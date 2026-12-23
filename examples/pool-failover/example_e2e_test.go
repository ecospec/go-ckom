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
	base := ckhttp.Config{
		Endpoints: []string{endpoint}, Database: "default", DisableProxy: true,
		Auth: ckhttp.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	}
	admin := testClient(t, base)
	database := fmt.Sprintf("ckom_ex_pool_failover_%d", time.Now().UnixNano())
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
	base.Database = database

	t.Run("in_order", func(t *testing.T) {
		bad, err := closedEndpoint()
		if err != nil {
			t.Fatal(err)
		}
		cfg := poolConfig(base, ckhttp.FailoverInOrder)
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
		alias := *primary
		if primary.Hostname() == "127.0.0.1" {
			alias.Host = "localhost"
			if port := primary.Port(); port != "" {
				alias.Host = net.JoinHostPort("localhost", port)
			}
		}
		cfg := poolConfig(base, ckhttp.FailoverRoundRobin)
		cfg.Endpoints = []string{endpoint, alias.String()}
		client := testClient(t, cfg)
		var first nodeResult
		for i, want := range []*url.URL{primary, &alias} {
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
