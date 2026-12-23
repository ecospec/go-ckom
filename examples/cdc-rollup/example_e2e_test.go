//go:build e2e

package main

import (
	"testing"

	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	client, _ := examplee2e.OpenHTTP(t, "cdc")
	rows, err := fetchRows(t.Context(), client)
	if err != nil {
		t.Fatalf("fetchRows: %v", err)
	}
	if len(rows) != 2 ||
		rows[0].Day.String() != "2026-02-01" || rows[0].Orders != 1 || rows[0].Revenue.String() != "120.00" ||
		rows[1].Day.String() != "2026-02-02" || rows[1].Orders != 1 || rows[1].Revenue.String() != "10.00" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
}
