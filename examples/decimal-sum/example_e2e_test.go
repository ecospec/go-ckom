//go:build e2e

package main

import (
	"testing"

	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	client, _ := examplee2e.OpenHTTP(t, "decimal")
	rows, err := queryTotals(t.Context(), client)
	if err != nil {
		t.Fatalf("queryTotals: %v", err)
	}
	if len(rows) != 1 || rows[0].ProbeID != "alpha" || rows[0].Total.String() != "3.30003" || rows[0].TotalType != "Decimal(38, 5)" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
}
