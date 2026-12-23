//go:build e2e

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type transportKind string

const transportHTTP, transportNative transportKind = "http", "native"

type e2eExec interface {
	ckexec.Executor
	ckexec.BatchExecutor
	ckexec.SessionExecutor
	Ping(context.Context) error
	Close() error
}

var e2eCapabilities struct {
	Version                                                                                     string
	CoalescingMergeTree, JSON, QBit, TextIndex, VectorIndex, PartOffsetProjection, Transactions bool
	QueryLog, SupportsRoleFixture                                                               bool
	QueryLogColumns                                                                             map[string]bool
}

var (
	defaultExecSettings []query.SettingKV
	identSeq            atomic.Uint64
)

func TestMain(m *testing.M) {
	if !e2eEnabled() {
		log.Print("ClickHouse E2E disabled. Set CKOM_E2E=1 or CKOM_E2E_HTTP_URL with endpoints to run live E2E tests.")
	} else if err := prepareE2E(); err != nil {
		log.Fatalf("ClickHouse E2E setup failed: %v", err)
	}
	os.Exit(m.Run())
}
func e2eEnabled() bool { return os.Getenv("CKOM_E2E") == "1" || os.Getenv("CKOM_E2E_HTTP_URL") != "" }
func requireE2E(t testing.TB) {
	if !e2eEnabled() {
		t.Skip("ClickHouse E2E disabled. Set CKOM_E2E=1 or run e2e/run.sh.")
	}
}
func baseHTTPConfig(db string) ckhttp.Config {
	return ckhttp.Config{
		Endpoints: []string{os.Getenv("CKOM_E2E_HTTP_URL")}, Database: db,
		Auth:         ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
		DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: slices.Clone(defaultExecSettings),
	}
}
func baseNativeConfig(db string) native.Config {
	return native.Config{
		Addrs: []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")}, Database: db,
		Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD"),
		RequestTimeout: 30 * time.Second, Settings: slices.Clone(defaultExecSettings),
	}
}

func prepareE2E() error {
	for _, k := range []string{"HTTP_URL", "NATIVE_ADDR", "DATABASE", "USER"} {
		if os.Getenv("CKOM_E2E_"+k) == "" {
			return fmt.Errorf("missing CKOM_E2E_%s", k)
		}
	}
	db := os.Getenv("CKOM_E2E_DATABASE")
	if db == "" || slices.Contains([]string{"default", "system", "information_schema", "INFORMATION_SCHEMA"}, db) ||
		strings.ContainsFunc(db, func(r rune) bool {
			return !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_')
		}) {
		return fmt.Errorf("CKOM_E2E_DATABASE=%q must name a disposable fixture database", db)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	hc, err := ckhttp.Open(baseHTTPConfig("default"))
	if err != nil {
		return err
	}
	defer func() { _ = hc.Close() }()
	nc, err := native.Open(ctx, baseNativeConfig("default"))
	if err != nil {
		return err
	}
	defer func() { _ = nc.Close() }()
	for _, drv := range []e2eExec{hc, nc} {
		if err := drv.Ping(ctx); err != nil {
			return err
		}
		if got, err := ckexec.ScalarPlan[uint8](ctx, drv, query.CompiledPlan{Statement: "SELECT 1"}); err != nil || got != 1 {
			return fmt.Errorf("SELECT 1 failed: got=%d err=%w", got, err)
		}
	}
	plan, err := cksql.SQL("CREATE DATABASE IF NOT EXISTS ?", cksql.Ident(db)).ToSQL()
	if err != nil {
		return err
	}
	if _, createErr := ckexec.Run(ctx, nc, plan); createErr != nil {
		probe, probeErr := native.Open(ctx, baseNativeConfig(db))
		if probeErr != nil {
			return fmt.Errorf("create database %s (%v) and probe failed (%w)", db, createErr, probeErr)
		}
		_ = probe.Close()
	}

	caps := &e2eCapabilities
	probeRes, err := ckexec.ScanPlanStructs[struct {
		Ver      string `ch:"v"`
		Coal     uint64 `ch:"coal"`
		JSON     uint64 `ch:"json"`
		QBit     uint64 `ch:"qbit"`
		HasToken uint64 `ch:"tok"`
	}](ctx, nc, query.CompiledPlan{Statement: `SELECT version() AS v,
		(SELECT count() FROM system.table_engines WHERE name = 'CoalescingMergeTree') AS coal,
		(SELECT count() FROM system.data_type_families WHERE name = 'JSON') AS json,
		(SELECT count() FROM system.data_type_families WHERE name = 'QBit') AS qbit,
		(SELECT count() FROM system.functions WHERE name = 'hasAnyTokens') AS tok`})
	if err != nil || len(probeRes.Rows) != 1 {
		return fmt.Errorf("probe capabilities: %w", err)
	}
	pr := probeRes.Rows[0]
	caps.Version, caps.CoalescingMergeTree, caps.JSON, caps.QBit = pr.Ver, pr.Coal > 0, pr.JSON > 0, pr.QBit > 0

	sRes, err := ckexec.ScanPlanStructs[struct {
		Name string `ch:"name"`
	}](ctx, nc, query.CompiledPlan{Statement: "SELECT name FROM system.settings"})
	if err != nil {
		return err
	}
	avail := make(map[string]bool, len(sRes.Rows))
	for _, r := range sRes.Rows {
		avail[r.Name] = true
	}
	defaultExecSettings = []query.SettingKV{query.Setting("async_insert", 0)}
	for _, name := range []string{"allow_experimental_json_type", "enable_json_type", "allow_experimental_dynamic_type", "enable_dynamic_type", "enable_full_text_index", "allow_experimental_full_text_index", "enable_vector_similarity_index", "allow_experimental_vector_similarity_index"} {
		if avail[name] {
			defaultExecSettings = append(defaultExecSettings, query.Setting(name, 1))
		}
	}

	_, _ = ckexec.ScalarPlan[uint8](ctx, nc, query.CompiledPlan{Statement: "SELECT 1"}, ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)))
	_, _ = ckexec.Run(ctx, nc, query.CompiledPlan{Statement: "SYSTEM FLUSH LOGS"})
	if ex, err := ckexec.ScalarPlan[uint64](ctx, nc, query.CompiledPlan{Statement: "EXISTS TABLE system.query_log"}); err == nil && ex == 1 {
		caps.QueryLog, caps.QueryLogColumns = true, map[string]bool{}
		if cRes, err := ckexec.ScanPlanStructs[struct {
			Name string `ch:"name"`
		}](ctx, nc, query.CompiledPlan{Statement: "SELECT name FROM system.columns WHERE database = 'system' AND table = 'query_log'"}); err == nil {
			for _, r := range cRes.Rows {
				caps.QueryLogColumns[r.Name] = true
			}
		}
	}

	dbClient, err := native.Open(ctx, baseNativeConfig(db))
	if err != nil {
		return err
	}
	defer func() { _ = dbClient.Close() }()
	probeDDL := func(prefix, body string) bool {
		name := uniqueIdent(prefix)
		if _, err := ckexec.Run(ctx, dbClient, query.CompiledPlan{Statement: "CREATE TABLE " + name + " " + body}); err != nil {
			return false
		}
		_, _ = ckexec.Run(ctx, dbClient, query.CompiledPlan{Statement: "DROP TABLE IF EXISTS " + name + " SYNC"})
		return true
	}
	caps.TextIndex = pr.HasToken > 0 && probeDDL("probe_text_idx", "(id UInt64, body String, INDEX idx_body body TYPE text(tokenizer = 'splitByNonAlpha')) ENGINE = MergeTree ORDER BY id")
	caps.VectorIndex = probeDDL("probe_vec_idx", "(id UInt64, vec Array(Float32), INDEX idx_vec vec TYPE vector_similarity('hnsw', 'cosineDistance', 4, 'f32')) ENGINE = MergeTree ORDER BY id")
	caps.PartOffsetProjection = probeDDL("probe_part_off", "(id UInt64, device_id String, PROJECTION p_off (SELECT device_id, _part_offset ORDER BY device_id)) ENGINE = MergeTree ORDER BY id")
	caps.Transactions = inTx(ctx, dbClient, func(ctx context.Context, tx *ckexec.Tx) error {
		_, err := ckexec.ScalarPlan[uint8](ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
		return err
	}) == nil
	if u, r := os.Getenv("CKOM_E2E_ROLE_USER"), os.Getenv("CKOM_E2E_ROLE_ANALYST"); u != "" && r != "" {
		cfg := baseNativeConfig(db)
		cfg.Username, cfg.Password, cfg.Roles, cfg.RequestTimeout = u, os.Getenv("CKOM_E2E_ROLE_PASSWORD"), []string{r}, 10*time.Second
		if rc, err := native.Open(ctx, cfg); err == nil {
			caps.SupportsRoleFixture = rc.Ping(ctx) == nil
			_ = rc.Close()
		}
	}
	log.Printf("ClickHouse %s (Coalescing=%t JSON=%t QBit=%t TextIdx=%t VecIdx=%t PartOffsetProj=%t Tx=%t QueryLog=%t RBAC=%t)",
		caps.Version, caps.CoalescingMergeTree, caps.JSON, caps.QBit, caps.TextIndex, caps.VectorIndex, caps.PartOffsetProjection, caps.Transactions, caps.QueryLog, caps.SupportsRoleFixture)
	return nil
}

func openHTTPClient(t testing.TB, custom ...func(*ckhttp.Config)) *ckhttp.Client {
	requireE2E(t)
	cfg := baseHTTPConfig(os.Getenv("CKOM_E2E_DATABASE"))
	for _, fn := range custom {
		fn(&cfg)
	}
	c := must(ckhttp.Open(cfg))(t)
	t.Cleanup(func() { mustOK(t, c.Close()) })
	return c
}
func openNativeClient(t testing.TB, custom ...func(*native.Config)) *native.Client {
	requireE2E(t)
	cfg := baseNativeConfig(os.Getenv("CKOM_E2E_DATABASE"))
	for _, fn := range custom {
		fn(&cfg)
	}
	c := must(native.Open(t.Context(), cfg))(t)
	t.Cleanup(func() { mustOK(t, c.Close()) })
	return c
}
func openKind(t testing.TB, kind transportKind, db, user, pass string, roles []string, plugins ...ckexec.QueryPlugin) e2eExec {
	if kind == transportNative {
		return openNativeClient(t, func(c *native.Config) {
			if db != "" {
				c.Database = db
			}
			if user != "" {
				c.Username, c.Password = user, pass
			}
			c.Roles, c.Plugins = append(c.Roles, roles...), append(c.Plugins, plugins...)
		})
	}
	return openHTTPClient(t, func(c *ckhttp.Config) {
		if db != "" {
			c.Database = db
		}
		if user != "" {
			c.Auth = ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: user, Password: pass}
		}
		c.Roles, c.Plugins = append(c.Roles, roles...), append(c.Plugins, plugins...)
	})
}
func forEachTransport(t *testing.T, fn func(t *testing.T, kind transportKind, drv e2eExec)) {
	requireE2E(t)
	t.Run(string(transportHTTP), func(t *testing.T) { fn(t, transportHTTP, openHTTPClient(t)) })
	t.Run(string(transportNative), func(t *testing.T) { fn(t, transportNative, openNativeClient(t)) })
}
func uniqueIdent(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, identSeq.Add(1), hex.EncodeToString(b[:]))
}

type managedTable interface {
	TableName() string
	Validate() error
	CreateDDL(ifNotExists ...bool) (string, error)
	DropDDL(ifExists ...bool) (string, error)
}
type compilable interface {
	ToSQL(...query.CompileOption) (query.CompiledPlan, error)
}

func must[T any](v T, err error) func(testing.TB) T {
	return func(t testing.TB) T { t.Helper(); mustOK(t, err); return v }
}
func mustOK(t testing.TB, err error) {
	if err != nil {
		t.Helper()
		t.Fatal(err)
	}
}
func assert(t testing.TB, ok bool, format string, args ...any) {
	if !ok {
		t.Helper()
		t.Fatalf(format, args...)
	}
}
func execSQL(t testing.TB, drv ckexec.Executor, stmt string, opts ...ckexec.ExecOption) {
	must(ckexec.Run(t.Context(), drv, query.CompiledPlan{Statement: stmt}, opts...))(t)
}
func execQ(t testing.TB, drv ckexec.Executor, c compilable, opts ...ckexec.ExecOption) {
	must(ckexec.Run(t.Context(), drv, must(c.ToSQL(query.WithTarget(drv.CompileTarget())))(t), opts...))(t)
}
func scanQ[T any](t testing.TB, drv ckexec.Executor, q query.AnyQuery, opts ...ckexec.ExecOption) ckexec.Result[T] {
	return must(ckexec.ScanStructs[T](t.Context(), drv, q, opts...))(t)
}
func scalarQ[T any](t testing.TB, drv ckexec.Executor, q query.AnyQuery, opts ...ckexec.ExecOption) T {
	return must(ckexec.Scalar[T](t.Context(), drv, q, opts...))(t)
}
func scalarSQL[T any](t testing.TB, drv ckexec.Executor, stmt string, opts ...ckexec.ExecOption) T {
	return must(ckexec.ScalarPlan[T](t.Context(), drv, query.CompiledPlan{Statement: stmt}, opts...))(t)
}
func inSession(ctx context.Context, drv ckexec.SessionExecutor, fn func(context.Context, *ckexec.Session) error, opts ...ckexec.SessionOption) error {
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) { return struct{}{}, fn(ctx, s) }, opts...)
	return err
}
func inTx(ctx context.Context, drv ckexec.SessionExecutor, fn func(context.Context, *ckexec.Tx) error) error {
	return inSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) error { return s.RunInTx(ctx, fn) })
}
func newInsert(t testing.TB, drv ckexec.BatchExecutor, spec query.InsertSpec, err error) *ckexec.InsertBlock {
	ib := must(ckexec.NewInsertBlock(t.Context(), drv, must(spec, err)(t)))(t)
	t.Cleanup(func() { _ = ib.Close() })
	return ib
}
func createTable(t testing.TB, drv ckexec.Executor, tbl managedTable, opts ...ckexec.ExecOption) {
	mustOK(t, tbl.Validate())
	ddl, dropSQL := must(tbl.CreateDDL())(t), must(tbl.DropDDL(true))(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: dropSQL + " SYNC"}); err != nil {
			t.Errorf("cleanup drop %s: %v", tbl.TableName(), err)
		}
	})
	execSQL(t, drv, ddl, opts...)
}
func mustCheckConn(t testing.TB, drv e2eExec) {
	mustOK(t, drv.Ping(t.Context()))
	assert(t, scalarSQL[uint8](t, drv, "SELECT 1") == 1, "SELECT 1 != 1")
}

type queryLogRow struct {
	Type          string `ch:"type"`
	QueryID       string `ch:"query_id"`
	ExceptionCode int32  `ch:"exception_code"`
}

func waitQueryLog(ctx context.Context, drv ckexec.Executor, queryID string, timeout time.Duration) (queryLogRow, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	plan, err := cksql.SQL(`SELECT toString(type) AS type, query_id, exception_code FROM system.query_log WHERE query_id = ? AND type != 'QueryStart' ORDER BY event_time_microseconds DESC LIMIT 1`, queryID).ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return queryLogRow{}, err
	}
	rp, err := ckexec.ScanPlan[queryLogRow]()
	if err != nil {
		return queryLogRow{}, err
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, _ = ckexec.Run(ctx, drv, query.CompiledPlan{Statement: "SYSTEM FLUSH LOGS"})
		if res, err := ckexec.QueryPlanMapped(ctx, drv, plan, rp); err != nil {
			return queryLogRow{}, err
		} else if len(res.Rows) > 0 {
			return res.Rows[0], nil
		}
		select {
		case <-ctx.Done():
			return queryLogRow{}, fmt.Errorf("query_log %q: %w", queryID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestDatasetSmoke(t *testing.T) {
	type smokeTable struct {
		schema.Table[smokeTable, schema.CapMergeTree]
		ID         schema.Col[uint32]
		Name, Tier schema.Col[string]
	}
	type smokeRow struct {
		ID   uint32 `ch:"id"`
		Name string `ch:"name"`
		Tier string `ch:"tier"`
	}
	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		mustCheckConn(t, drv)
		users := schema.Define(uniqueIdent("smoke_users"), func(t *smokeTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID, t.Name, t.Tier = d.Col("id", schema.UInt32()), d.Col("name", schema.String()), d.Col("tier", schema.LowCardinality(schema.String()))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createTable(t, drv, users)
		execQ(t, drv, query.InsertInto(users).Row(users.ID.Set(1), users.Name.Set("alice"), users.Tier.Set("pro")).Row(users.ID.Set(2), users.Name.Set("bob"), users.Tier.Set("free")).Row(users.ID.Set(3), users.Name.Set("carol"), users.Tier.Set("enterprise")))
		assert(t, scalarQ[uint64](t, drv, query.From(users).Select(expr.Count())) == 3, "count != 3")
		res := scanQ[smokeRow](t, drv, query.From(users).Select(users.ID, users.Name, users.Tier).Where(users.ID.Eq(1)))
		assert(t, slices.Equal(res.Rows, []smokeRow{{1, "alice", "pro"}}), "alice row = %+v", res.Rows)
		if e2eCapabilities.QueryLog {
			qid := uniqueIdent("smoke_log")
			execSQL(t, drv, "SELECT 1", ckexec.WithQueryID(qid), ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)))
			row := must(waitQueryLog(t.Context(), openKind(t, kind, "default", "", "", nil), qid, 10*time.Second))(t)
			assert(t, row.Type == "QueryFinish" && row.QueryID == qid, "query_log = %+v", row)
		}
		if e2eCapabilities.SupportsRoleFixture {
			role := os.Getenv("CKOM_E2E_ROLE_ANALYST")
			rRes := must(ckexec.ScanPlanStructs[struct {
				Roles []any `ch:"roles"`
			}](t.Context(), openKind(t, kind, "", os.Getenv("CKOM_E2E_ROLE_USER"), os.Getenv("CKOM_E2E_ROLE_PASSWORD"), []string{role}), query.CompiledPlan{Statement: "SELECT currentRoles() AS roles"}))(t)
			assert(t, len(rRes.Rows) == 1 && len(rRes.Rows[0].Roles) == 1 && rRes.Rows[0].Roles[0] == role, "currentRoles() = %+v", rRes.Rows)
		}
	})
}
