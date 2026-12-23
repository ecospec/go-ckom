//go:build e2e

package main

import (
	"testing"

	"github.com/ecospec/go-ckom/examples/internal/examplee2e"
)

func TestExampleE2E(t *testing.T) {
	client, _ := examplee2e.OpenHTTP(t, "leftjoin")
	rows, err := queryMissions(t.Context(), client)
	if err != nil {
		t.Fatalf("queryMissions: %v", err)
	}
	if len(rows) != 3 ||
		rows[0].ProbeID != "alpha" || !rows[0].Mission.Valid || rows[0].Mission.Val != "Voyager" || !rows[0].Matched ||
		rows[1].ProbeID != "beta" || rows[1].Mission.Valid || rows[1].Matched ||
		rows[2].ProbeID != "gamma" || !rows[2].Mission.Valid || rows[2].Mission.Val != "" || !rows[2].Matched {
		t.Fatalf("unexpected rows: %+v", rows)
	}
}
