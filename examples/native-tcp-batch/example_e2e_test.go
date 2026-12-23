//go:build e2e

package main

import (
	"testing"

	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	client, _ := examplee2e.OpenNative(t, "native")
	if err := run(t.Context(), client); err != nil {
		t.Fatalf("run: %v", err)
	}
}
