package main

import (
	"cmp"
	"os"
	"strings"
	"testing"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ecospec/go-ckom/ckexec/chgo"
)

func TestSessionAnalyticsDDLAndLive(t *testing.T) {
	ddl, err := stage.CreateDDL()
	if err != nil || !strings.Contains(ddl, "CREATE TEMPORARY TABLE") {
		t.Fatalf("CreateDDL = (%q, %v)", ddl, err)
	}
	addr := os.Getenv("CKOM_E2E_NATIVE_ADDR")
	if addr == "" {
		return
	}
	drv, err := chgo.Open(t.Context(), chpool.Options{ClientOptions: ch.Options{
		Address: addr, Database: cmp.Or(os.Getenv("CKOM_E2E_DATABASE"), "default"), User: cmp.Or(os.Getenv("CKOM_E2E_USER"), "default"), Password: os.Getenv("CKOM_E2E_PASSWORD"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drv.Close() }()
	if sum, err := runSession(t.Context(), drv); err != nil || sum != 60 {
		t.Fatalf("runSession = (%d, %v)", sum, err)
	}
}
