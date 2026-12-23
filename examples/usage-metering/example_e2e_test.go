//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/query"
)

func openClient(t *testing.T, cfg ckhttp.Config) *ckhttp.Client {
	t.Helper()
	client, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}

func execDDL(ctx context.Context, exec ckexec.Executor, frag cksql.Fragment) error {
	plan, err := frag.ToSQL()
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, exec, plan)
	return err
}

type hookExecutor struct {
	inner  ckexec.Executor
	before func(ctx context.Context, op string, opts *[]ckexec.ExecOption) error
}

func (h *hookExecutor) Capabilities() ckexec.DriverCap     { return h.inner.Capabilities() }
func (h *hookExecutor) CompileTarget() query.CompileTarget { return h.inner.CompileTarget() }
func (h *hookExecutor) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	op := strings.ToUpper(strings.Fields(plan.Statement)[0])
	if err := h.before(ctx, op, &opts); err != nil {
		return ckexec.ExecSummary{}, err
	}
	return h.inner.ExecPlan(ctx, plan, opts...)
}
func (h *hookExecutor) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if err := h.before(ctx, "SELECT", &opts); err != nil {
		return nil, err
	}
	return h.inner.QueryBlocks(ctx, plan, opts...)
}

func TestLiveMinuteTotals(t *testing.T) {
	cfg := liveDatabase(t)
	cfg.Settings = []query.SettingKV{query.Setting("session_timezone", "America/Los_Angeles")}
	observer := openClient(t, cfg)
	var parts uint64
	paused := false
	client := &hookExecutor{
		inner: openClient(t, cfg),
		before: func(ctx context.Context, op string, _ *[]ckexec.ExecOption) error {
			switch op {
			case "INSERT":
				if !paused {
					paused = true
					return execDDL(ctx, observer, cksql.SQL("SYSTEM STOP MERGES ?", cksql.Ident(minutesName)))
				}
			case "SELECT":
				plan, err := cksql.SQL(
					"SELECT uniqExact(_part) FROM ? WHERE tenant_id = 'alpha' AND user_id = 'alex' AND meter = 'api_tokens' AND minute = toDateTime64('2026-01-01 00:00:00', 3, 'UTC')",
					cksql.Ident(minutesName),
				).ToSQL()
				if err != nil {
					return err
				}
				parts, err = ckexec.ScalarPlan[uint64](ctx, observer, plan)
				return err
			}
			return nil
		},
	}
	got, err := fetchRows(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	if parts != 2 {
		t.Errorf("parts for the shared minute key = %d, want 2", parts)
	}
	first := mustParseUTC("2026-01-01T00:00:00Z")
	second := mustParseUTC("2026-01-01T00:01:00Z")
	want := []usageTotal{
		{"alpha", "alex", first, 10, 3},
		{"alpha", "alex", second, 23, 1},
		{"alpha", "blair", first, 7, 1},
		{"alpha", "blair", second, 17, 1},
		{"beta", "alex", first, 11, 1},
		{"beta", "alex", second, 19, 1},
	}
	if !slices.EqualFunc(got, want, func(a, b usageTotal) bool {
		if !a.Minute.Equal(b.Minute) || a.Minute.Location().String() != "UTC" {
			return false
		}
		return a.Tenant == b.Tenant && a.User == b.User && a.Usage == b.Usage && a.Events == b.Events
	}) {
		t.Errorf("minute totals = %+v, want %+v", got, want)
	}
	assertObjects(t, observer)
}

func TestLiveCleanupAfterSelectFailure(t *testing.T) {
	cfg := liveDatabase(t)
	client := &hookExecutor{
		inner: openClient(t, cfg),
		before: func(_ context.Context, op string, opts *[]ckexec.ExecOption) error {
			if op == "SELECT" {
				*opts = append(*opts, ckexec.WithSettings(
					query.Setting("max_result_rows", 1),
					query.Setting("result_overflow_mode", "throw"),
				))
			}
			return nil
		},
	}
	_, err := fetchRows(t.Context(), client)
	if ch, ok := ckexec.AsClickHouseError(err); !ok || ch.ClickHouseName != "TOO_MANY_ROWS_OR_BYTES" {
		t.Fatalf("SELECT error = %v, want TOO_MANY_ROWS_OR_BYTES", err)
	}
	assertObjects(t, openClient(t, cfg))
}

func assertObjects(t *testing.T, client ckexec.Executor, want ...string) {
	t.Helper()
	plan, err := cksql.SQL("SELECT arraySort(groupArray(name)) FROM system.tables WHERE database = currentDatabase()").ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	names, err := ckexec.ScalarPlan[[]string](t.Context(), client, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, want) {
		t.Errorf("objects in example database = %v, want %v", names, want)
	}
}

func TestLivePreserveExistingTable(t *testing.T) {
	cfg := liveDatabase(t)
	client := openClient(t, cfg)
	// The events table is already owned by the example when this later CREATE collides.
	identifier := cksql.Ident(minutesName)
	if err := execDDL(t.Context(), client, cksql.SQL("CREATE TABLE ? (marker String) ENGINE = Memory", identifier)); err != nil {
		t.Fatal(err)
	}
	if err := execDDL(t.Context(), client, cksql.SQL("INSERT INTO ? VALUES ('keep-me')", identifier)); err != nil {
		t.Fatal(err)
	}
	_, err := fetchRows(t.Context(), client)
	if ch, ok := ckexec.AsClickHouseError(err); !ok || ch.ClickHouseName != "TABLE_ALREADY_EXISTS" {
		t.Fatalf("CREATE error = %v, want TABLE_ALREADY_EXISTS", err)
	}
	assertObjects(t, client, minutesName)
	plan, err := cksql.SQL("SELECT marker FROM ?", identifier).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	marker, err := ckexec.ScalarPlan[string](t.Context(), client, plan)
	if err != nil {
		t.Fatal(err)
	}
	if marker != "keep-me" {
		t.Errorf("pre-existing row = %q, want keep-me", marker)
	}
}

func liveDatabase(t *testing.T) ckhttp.Config {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host, user := os.Getenv("CKOM_E2E_HTTP_URL"), os.Getenv("CKOM_E2E_USER")
	password, hasPassword := os.LookupEnv("CKOM_E2E_PASSWORD")
	if host == "" || user == "" || !hasPassword {
		t.Fatal("CKOM_E2E_HTTP_URL, CKOM_E2E_USER and CKOM_E2E_PASSWORD are required")
	}
	cfg := ckhttp.Config{
		Endpoints: []string{host}, Database: "default", DisableProxy: true,
		Auth: ckhttp.Auth{Username: user, Password: password}, RequestTimeout: 30 * time.Second,
	}
	admin := openClient(t, cfg)
	dbName := fmt.Sprintf("ckom_ex_usage_metering_%d", time.Now().UnixNano())
	if err := execDDL(t.Context(), admin, cksql.SQL("CREATE DATABASE ?", cksql.Ident(dbName))); err != nil {
		t.Fatal(err)
	}
	// Registered after admin.Close so the database is dropped first.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := execDDL(ctx, admin, cksql.SQL("DROP DATABASE IF EXISTS ? SYNC", cksql.Ident(dbName))); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = dbName
	return cfg
}
