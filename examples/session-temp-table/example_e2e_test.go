//go:build e2e

package main

import (
	"testing"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	client, _ := examplee2e.OpenHTTP(t, "session")
	if err := runSession(t.Context(), client, client, ckexec.CreateSessionID()); err != nil {
		t.Fatalf("runSession: %v", err)
	}
}
