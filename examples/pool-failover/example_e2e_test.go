//go:build e2e

package main

import (
	"cmp"
	"os"
	"testing"

	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	_, db := examplee2e.OpenHTTP(t, "failover")
	cfg := poolConfig(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_E2E_HTTP_URL"), "http://127.0.0.1:18123")},
		Database:  db,
		Auth:      ckhttp.Auth{Username: cmp.Or(os.Getenv("CKOM_E2E_USER"), "e2e"), Password: cmp.Or(os.Getenv("CKOM_E2E_PASSWORD"), "e2e_password")},
	}, ckhttp.FailoverInOrder)
	if _, err := demonstrate(t.Context(), cfg); err != nil {
		t.Fatalf("demonstrate: %v", err)
	}
}
