package main

import (
	"cmp"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/query"
)

func TestQuickstartSQLAndLive(t *testing.T) {
	plan, err := buildQuery()
	if err != nil || !strings.Contains(plan.Statement, "sum(`ledger`.`amount`) AS `total`") {
		t.Fatalf("buildQuery = (%q, %v)", plan.Statement, err)
	}
	addr := os.Getenv("CKOM_E2E_NATIVE_ADDR")
	if addr == "" {
		return
	}
	drv, err := clickhousev2.Open(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: cmp.Or(os.Getenv("CKOM_E2E_DATABASE"), "default"), Username: cmp.Or(os.Getenv("CKOM_E2E_USER"), "default"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drv.Close() }()
	drop, _ := ledger.DropDDL(true)
	_, _ = ckexec.Run(t.Context(), drv, query.CompiledPlan{Statement: drop})
	defer func() { _, _ = ckexec.Run(context.Background(), drv, query.CompiledPlan{Statement: drop}) }()
	rows, err := run(t.Context(), drv)
	if err != nil || len(rows) != 2 || rows[0].Total.String() != "16.0000" {
		t.Fatalf("run = (%+v, %v)", rows, err)
	}
}
