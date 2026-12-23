//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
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

const (
	transportHTTP   transportKind = "http"
	transportNative transportKind = "native"
)

// e2eExec is satisfied by both *ckhttp.Client and *native.Client.
type e2eExec interface {
	ckexec.Executor
	ckexec.BatchExecutor
	ckexec.SessionExecutor
	Ping(context.Context) error
	Close() error
}

var (
	_ e2eExec = (*ckhttp.Client)(nil)
	_ e2eExec = (*native.Client)(nil)
)

var e2eCapabilities struct {
	Version              string
	Major                int
	Minor                int
	DefaultSettings      map[string]string
	CoalescingMergeTree  bool
	JSON                 bool
	QBit                 bool
	TextIndex            bool
	VectorIndex          bool
	PartOffsetProjection bool
	Transactions         bool
	TxProbeErr           string
	QueryLog             bool
	QueryLogColumns      map[string]bool
	SupportsRoleFixture  bool
}

var defaultExecSettings []query.SettingKV

func TestMain(m *testing.M) {
	if !e2eEnabled() {
		log.Print("ClickHouse E2E disabled. Set CKOM_E2E=1 or CKOM_E2E_HTTP_URL with endpoints to run live E2E tests.")
	} else if err := prepareE2E(); err != nil {
		log.Fatalf("ClickHouse E2E setup failed: %v", err)
	}
	os.Exit(m.Run())
}

func e2eEnabled() bool {
	return os.Getenv("CKOM_E2E") == "1" || os.Getenv("CKOM_E2E_HTTP_URL") != ""
}

func requireE2E(t testing.TB) {
	t.Helper()
	if !e2eEnabled() {
		t.Skip("ClickHouse E2E disabled. Set CKOM_E2E=1 or run e2e/run.sh.")
	}
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

func prepareE2E() error {
	for _, key := range []string{"HTTP_URL", "NATIVE_ADDR", "DATABASE", "USER"} {
		if os.Getenv("CKOM_E2E_"+key) == "" {
			return fmt.Errorf("required environment variable CKOM_E2E_%s is missing", key)
		}
	}
	database := os.Getenv("CKOM_E2E_DATABASE")
	if !isSimpleIdent(database) {
		return fmt.Errorf("invalid E2E database identifier %q", database)
	}
	switch database {
	case "default", "system", "information_schema", "INFORMATION_SCHEMA":
		return fmt.Errorf("CKOM_E2E_DATABASE=%q must name a disposable fixture database", database)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	httpClient, err := ckhttp.Open(baseHTTPConfig("default"))
	if err != nil {
		return fmt.Errorf("open default http client: %w", err)
	}
	defer func() { _ = httpClient.Close() }()

	nativeClient, err := native.Open(ctx, baseNativeConfig("default"))
	if err != nil {
		return fmt.Errorf("open default native client: %w", err)
	}
	defer func() { _ = nativeClient.Close() }()

	for _, drv := range []e2eExec{httpClient, nativeClient} {
		if err := drv.Ping(ctx); err != nil {
			return fmt.Errorf("ping default db: %w", err)
		}
		got, err := ckexec.ScalarPlan[uint8](ctx, drv, query.CompiledPlan{Statement: "SELECT 1"})
		if err != nil || got != 1 {
			return fmt.Errorf("SELECT 1 failed: got=%d err=%w", got, err)
		}
	}

	createDBPlan, err := cksql.SQL("CREATE DATABASE IF NOT EXISTS ?", cksql.Ident(database)).ToSQL()
	if err != nil {
		return err
	}
	if _, createErr := ckexec.Run(ctx, nativeClient, createDBPlan); createErr != nil {
		// External servers with pre-provisioned databases might restrict CREATE DATABASE.
		dbProbe, probeErr := native.Open(ctx, baseNativeConfig(database))
		if probeErr != nil {
			return fmt.Errorf("create database %s (%v) and probe open failed (%w)", database, createErr, probeErr)
		}
		_ = dbProbe.Close()
	}

	if err := probeCapabilities(ctx, nativeClient, database); err != nil {
		return err
	}
	log.Printf(
		"ClickHouse %s (Coalescing=%t JSON=%t QBit=%t TextIdx=%t VecIdx=%t PartOffsetProj=%t Tx=%t QueryLog=%t RBAC=%t)",
		e2eCapabilities.Version,
		e2eCapabilities.CoalescingMergeTree,
		e2eCapabilities.JSON,
		e2eCapabilities.QBit,
		e2eCapabilities.TextIndex,
		e2eCapabilities.VectorIndex,
		e2eCapabilities.PartOffsetProjection,
		e2eCapabilities.Transactions,
		e2eCapabilities.QueryLog,
		e2eCapabilities.SupportsRoleFixture,
	)
	return nil
}

func probeCapabilities(ctx context.Context, client *native.Client, database string) error {
	caps := &e2eCapabilities
	ver, err := ckexec.ScalarPlan[string](ctx, client, query.CompiledPlan{Statement: "SELECT version()"})
	if err != nil {
		return fmt.Errorf("probe version(): %w", err)
	}
	caps.Version = ver
	parts := strings.Split(ver, ".")
	if len(parts) >= 1 {
		caps.Major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) >= 2 {
		caps.Minor, _ = strconv.Atoi(parts[1])
	}

	type settingRow struct {
		Name  string `ch:"name"`
		Value string `ch:"value"`
	}
	sRes, err := ckexec.ScanPlanStructs[settingRow](ctx, client, query.CompiledPlan{Statement: "SELECT name, value FROM system.settings"})
	if err != nil {
		return fmt.Errorf("probe system.settings: %w", err)
	}
	caps.DefaultSettings = make(map[string]string, len(sRes.Rows))
	for _, r := range sRes.Rows {
		caps.DefaultSettings[r.Name] = r.Value
	}

	defaultExecSettings = []query.SettingKV{query.Setting("async_insert", 0)}
	for _, name := range []string{
		"allow_experimental_json_type",
		"enable_json_type",
		"allow_experimental_dynamic_type",
		"enable_dynamic_type",
		"enable_full_text_index",
		"allow_experimental_full_text_index",
		"enable_vector_similarity_index",
		"allow_experimental_vector_similarity_index",
	} {
		if _, ok := caps.DefaultSettings[name]; ok {
			defaultExecSettings = append(defaultExecSettings, query.Setting(name, 1))
		}
	}

	for _, p := range []struct {
		sql string
		dst *bool
	}{
		{"SELECT count() FROM system.table_engines WHERE name = 'CoalescingMergeTree'", &caps.CoalescingMergeTree},
		{"SELECT count() FROM system.data_type_families WHERE name = 'JSON'", &caps.JSON},
		{"SELECT count() FROM system.data_type_families WHERE name = 'QBit'", &caps.QBit},
	} {
		cnt, err := ckexec.ScalarPlan[uint64](ctx, client, query.CompiledPlan{Statement: p.sql})
		if err != nil {
			return fmt.Errorf("probe %q: %w", p.sql, err)
		}
		*p.dst = cnt > 0
	}

	// Materialize system.query_log when enabled before probing its schema.
	_, _ = ckexec.ScalarPlan[uint8](ctx, client, query.CompiledPlan{Statement: "SELECT 1"},
		ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)))
	_, _ = ckexec.Run(ctx, client, query.CompiledPlan{Statement: "SYSTEM FLUSH LOGS"})
	if qlExists, err := ckexec.ScalarPlan[uint64](ctx, client, query.CompiledPlan{
		Statement: "EXISTS TABLE system.query_log",
	}); err == nil && qlExists == 1 {
		caps.QueryLog = true
		type colNameRow struct {
			Name string `ch:"name"`
		}
		if cRes, err := ckexec.ScanPlanStructs[colNameRow](ctx, client, query.CompiledPlan{
			Statement: "SELECT name FROM system.columns WHERE database = 'system' AND table = 'query_log'",
		}); err == nil {
			caps.QueryLogColumns = make(map[string]bool, len(cRes.Rows))
			for _, r := range cRes.Rows {
				caps.QueryLogColumns[r.Name] = true
			}
		}
	}

	// Probe TextIndex DDL, VectorIndex DDL, and _part_offset projection against real ClickHouse.
	dbClient, err := native.Open(ctx, native.Config{
		Addrs:          []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")},
		Database:       database,
		Username:       os.Getenv("CKOM_E2E_USER"),
		Password:       os.Getenv("CKOM_E2E_PASSWORD"),
		RequestTimeout: 30 * time.Second,
		Settings:       slices.Clone(defaultExecSettings),
	})
	if err != nil {
		return err
	}
	defer func() { _ = dbClient.Close() }()

	caps.TextIndex = probeDDL(ctx, dbClient, "probe_text_idx", func(name string) (string, string) {
		type probeText struct {
			schema.Table[probeText, schema.CapMergeTree]
			ID   schema.Col[uint64]
			Body schema.Col[string]
		}
		tbl := schema.Define(name, func(t *probeText, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Body = d.Col("body", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
			d.Index(schema.TextIndex("idx_body", t.Body, schema.TextIndexConfig{
				Tokenizer: "splitByNonAlpha",
			}))
		})
		c, _ := tbl.CreateDDL()
		dr, _ := tbl.DropDDL(true)
		return c, dr
	}) && hasFunction(ctx, dbClient, "hasAnyTokens")

	caps.VectorIndex = probeDDL(ctx, dbClient, "probe_vec_idx", func(name string) (string, string) {
		type probeVec struct {
			schema.Table[probeVec, schema.CapMergeTree]
			ID  schema.Col[uint64]
			Vec schema.Col[[]float32]
		}
		tbl := schema.Define(name, func(t *probeVec, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Vec = d.Col("vec", schema.Array(schema.Float32()))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
			d.Index(schema.VectorIndex("idx_vec", t.Vec, schema.VectorIndexConfig{
				Method:       "hnsw",
				Metric:       "cosineDistance",
				Dim:          4,
				Quantization: "f32",
			}))
		})
		c, _ := tbl.CreateDDL()
		dr, _ := tbl.DropDDL(true)
		return c, dr
	})

	caps.PartOffsetProjection = probeDDL(ctx, dbClient, "probe_part_off", func(name string) (string, string) {
		type probeProj struct {
			schema.Table[probeProj, schema.CapMergeTree]
			ID       schema.Col[uint64]
			DeviceID schema.Col[string]
		}
		tbl := schema.Define(name, func(t *probeProj, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt64())
			t.DeviceID = d.Col("device_id", schema.String())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
			d.Projection(schema.Projection("p_off", t.DeviceID, schema.PartOffset()).OrderBy(t.DeviceID))
		})
		c, _ := tbl.CreateDDL()
		dr, _ := tbl.DropDDL(true)
		return c, dr
	})

	// Probe experimental transactions inside a pinned session.
	_, txErr := ckexec.RunInSession(ctx, dbClient, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		return struct{}{}, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.ScalarPlan[uint8](ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
			return err
		})
	})
	if txErr == nil {
		caps.Transactions = true
	} else {
		caps.TxProbeErr = txErr.Error()
	}

	// Probe optional RBAC fixture user.
	if os.Getenv("CKOM_E2E_ROLE_USER") != "" && os.Getenv("CKOM_E2E_ROLE_ANALYST") != "" {
		rc, err := native.Open(ctx, native.Config{
			Addrs:          []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")},
			Database:       database,
			Username:       os.Getenv("CKOM_E2E_ROLE_USER"),
			Password:       os.Getenv("CKOM_E2E_ROLE_PASSWORD"),
			Roles:          []string{os.Getenv("CKOM_E2E_ROLE_ANALYST")},
			RequestTimeout: 10 * time.Second,
		})
		if err == nil {
			if pingErr := rc.Ping(ctx); pingErr == nil {
				caps.SupportsRoleFixture = true
			}
			_ = rc.Close()
		}
	}

	return nil
}

func hasFunction(ctx context.Context, drv ckexec.Executor, name string) bool {
	plan, err := cksql.SQL("SELECT count() FROM system.functions WHERE name = ?", name).ToSQL(query.WithTarget(drv.CompileTarget()))
	if err != nil {
		return false
	}
	cnt, err := ckexec.ScalarPlan[uint64](ctx, drv, plan)
	return err == nil && cnt > 0
}

func probeDDL(ctx context.Context, drv ckexec.Executor, prefix string, build func(name string) (createDDL, dropDDL string)) bool {
	name := uniqueIdent(prefix)
	c, dr := build(name)
	if c == "" {
		return false
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: c}); err != nil {
		return false
	}
	if dr != "" {
		_, _ = ckexec.Run(ctx, drv, query.CompiledPlan{Statement: dr + " SYNC"})
	}
	return true
}

func baseHTTPConfig(database string) ckhttp.Config {
	return ckhttp.Config{
		Endpoints: []string{os.Getenv("CKOM_E2E_HTTP_URL")},
		Database:  database,
		Auth: ckhttp.Auth{
			Mode:     ckhttp.AuthBasic,
			Username: os.Getenv("CKOM_E2E_USER"),
			Password: os.Getenv("CKOM_E2E_PASSWORD"),
		},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
		Settings:       slices.Clone(defaultExecSettings),
	}
}

func baseNativeConfig(database string) native.Config {
	return native.Config{
		Addrs:          []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")},
		Database:       database,
		Username:       os.Getenv("CKOM_E2E_USER"),
		Password:       os.Getenv("CKOM_E2E_PASSWORD"),
		RequestTimeout: 30 * time.Second,
		Settings:       slices.Clone(defaultExecSettings),
	}
}

func openHTTPClient(t testing.TB, custom ...func(*ckhttp.Config)) *ckhttp.Client {
	t.Helper()
	requireE2E(t)
	cfg := baseHTTPConfig(os.Getenv("CKOM_E2E_DATABASE"))
	for _, fn := range custom {
		if fn != nil {
			fn(&cfg)
		}
	}
	c, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatalf("ckhttp.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close ckhttp client: %v", err)
		}
	})
	return c
}

func openNativeClient(t testing.TB, custom ...func(*native.Config)) *native.Client {
	t.Helper()
	requireE2E(t)
	cfg := baseNativeConfig(os.Getenv("CKOM_E2E_DATABASE"))
	for _, fn := range custom {
		if fn != nil {
			fn(&cfg)
		}
	}
	c, err := native.Open(t.Context(), cfg)
	if err != nil {
		t.Fatalf("native.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close native client: %v", err)
		}
	})
	return c
}

func openTransport(t testing.TB, kind transportKind, plugins ...ckexec.QueryPlugin) e2eExec {
	t.Helper()
	if kind == transportNative {
		return openNativeClient(t, func(cfg *native.Config) {
			cfg.Plugins = append(cfg.Plugins, plugins...)
		})
	}
	return openHTTPClient(t, func(cfg *ckhttp.Config) {
		cfg.Plugins = append(cfg.Plugins, plugins...)
	})
}

func openAdminClient(t testing.TB, kind transportKind) e2eExec {
	t.Helper()
	requireE2E(t)
	if kind == transportNative {
		c, err := native.Open(t.Context(), baseNativeConfig("default"))
		if err != nil {
			t.Fatalf("native admin open: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	c, err := ckhttp.Open(baseHTTPConfig("default"))
	if err != nil {
		t.Fatalf("http admin open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func forEachTransport(t *testing.T, fn func(t *testing.T, kind transportKind, drv e2eExec)) {
	t.Helper()
	requireE2E(t)
	t.Run(string(transportHTTP), func(t *testing.T) {
		fn(t, transportHTTP, openHTTPClient(t))
	})
	t.Run(string(transportNative), func(t *testing.T) {
		fn(t, transportNative, openNativeClient(t))
	})
}

var identSeq atomic.Uint64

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

func runExec(t testing.TB, ctx context.Context, drv ckexec.Executor, stmt string, opts ...ckexec.ExecOption) {
	t.Helper()
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: stmt}, opts...); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

func createManagedTable(t testing.TB, ctx context.Context, drv ckexec.Executor, tbl managedTable, opts ...ckexec.ExecOption) {
	t.Helper()
	if err := tbl.Validate(); err != nil {
		t.Fatalf("table %s validate: %v", tbl.TableName(), err)
	}
	ddl, err := tbl.CreateDDL()
	if err != nil {
		t.Fatalf("table %s CreateDDL: %v", tbl.TableName(), err)
	}
	dropSQL, err := tbl.DropDDL(true)
	if err != nil {
		t.Fatalf("table %s DropDDL: %v", tbl.TableName(), err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, derr := ckexec.Run(cctx, drv, query.CompiledPlan{Statement: dropSQL + " SYNC"}); derr != nil {
			t.Errorf("cleanup drop %s: %v", tbl.TableName(), derr)
		}
	})
	runExec(t, ctx, drv, ddl, opts...)
}

func mustCheckConn(t testing.TB, ctx context.Context, drv e2eExec) {
	t.Helper()
	if err := drv.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	got, err := ckexec.ScalarPlan[uint8](ctx, drv, query.CompiledPlan{Statement: "SELECT 1"})
	if err != nil || got != 1 {
		t.Fatalf("SELECT 1 = (%d, %v), want (1, nil)", got, err)
	}
}

type queryLogRow struct {
	Type            string `ch:"type"`
	QueryID         string `ch:"query_id"`
	Query           string `ch:"query"`
	Exception       string `ch:"exception"`
	ExceptionCode   int32  `ch:"exception_code"`
	HTTPMethod      uint8  `ch:"http_method"`
	Interface       uint8  `ch:"iface"`
	QueryDurationMS uint64 `ch:"query_duration_ms"`
	ReadRows        uint64 `ch:"read_rows"`
	WrittenRows     uint64 `ch:"written_rows"`
}

func waitQueryLog(ctx context.Context, drv ckexec.Executor, queryID string, timeout time.Duration) (queryLogRow, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	frag := cksql.SQL(`
SELECT
	toString(type) AS type,
	query_id,
	query,
	exception,
	exception_code,
	toUInt8(http_method) AS http_method,
	toUInt8(interface) AS iface,
	query_duration_ms,
	read_rows,
	written_rows
FROM system.query_log
WHERE query_id = ? AND type != 'QueryStart'
ORDER BY event_time_microseconds DESC
LIMIT 1`, queryID)
	plan, err := frag.ToSQL(query.WithTarget(drv.CompileTarget()))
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
		if _, flushErr := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: "SYSTEM FLUSH LOGS"}); flushErr != nil {
			// Continue polling if SYSTEM FLUSH LOGS lacks permission on external clusters.
			if ce, ok := ckexec.AsClickHouseError(flushErr); !ok || ce.ClickHouseCode != 497 {
				if ctx.Err() != nil {
					return queryLogRow{}, fmt.Errorf("flush query_log for %q: %w", queryID, flushErr)
				}
			}
		}
		res, err := ckexec.QueryPlanMapped(ctx, drv, plan, rp)
		if err != nil {
			return queryLogRow{}, err
		}
		if len(res.Rows) > 0 {
			return res.Rows[0], nil
		}
		select {
		case <-ctx.Done():
			return queryLogRow{}, fmt.Errorf("query_log entry for %q: %w", queryID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestDatasetSmoke(t *testing.T) {
	type smokeUsersTable struct {
		schema.Table[smokeUsersTable, schema.CapMergeTree]
		ID   schema.Col[uint32]
		Name schema.Col[string]
		Tier schema.Col[string]
	}
	type smokeUserRow struct {
		ID   uint32 `ch:"id"`
		Name string `ch:"name"`
		Tier string `ch:"tier"`
	}

	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		ctx := t.Context()
		mustCheckConn(t, ctx, drv)

		users := schema.Define(uniqueIdent("smoke_users"), func(t *smokeUsersTable, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.UInt32())
			t.Name = d.Col("name", schema.String())
			t.Tier = d.Col("tier", schema.LowCardinality(schema.String()))
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, users)

		insPlan, err := query.InsertInto(users).
			Row(users.ID.Set(1), users.Name.Set("alice"), users.Tier.Set("pro")).
			Row(users.ID.Set(2), users.Name.Set("bob"), users.Tier.Set("free")).
			Row(users.ID.Set(3), users.Name.Set("carol"), users.Tier.Set("enterprise")).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatalf("compile insert: %v", err)
		}
		if _, err := ckexec.Run(ctx, drv, insPlan); err != nil {
			t.Fatalf("insert smoke rows: %v", err)
		}

		cnt, err := ckexec.Scalar[uint64](ctx, drv, query.From(users).Select(expr.Count()))
		if err != nil || cnt != 3 {
			t.Fatalf("smoke users count = (%d, %v), want (3, nil)", cnt, err)
		}

		res, err := ckexec.ScanStructs[smokeUserRow](ctx, drv,
			query.From(users).
				Select(users.ID, users.Name, users.Tier).
				Where(users.ID.Eq(1)),
		)
		if err != nil || len(res.Rows) != 1 || res.Rows[0] != (smokeUserRow{ID: 1, Name: "alice", Tier: "pro"}) {
			t.Fatalf("alice row = (%+v, %v)", res.Rows, err)
		}

		if e2eCapabilities.QueryLog {
			admin := openAdminClient(t, kind)
			qid := uniqueIdent("smoke_log")
			runExec(t, ctx, drv, "SELECT 1",
				ckexec.WithQueryID(qid),
				ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)),
			)
			row, err := waitQueryLog(ctx, admin, qid, 10*time.Second)
			if err != nil || row.Type != "QueryFinish" || row.QueryID != qid {
				t.Fatalf("query_log entry = (%+v, %v), want QueryFinish for %s", row, err, qid)
			}
		}

		if e2eCapabilities.SupportsRoleFixture {
			analyst := os.Getenv("CKOM_E2E_ROLE_ANALYST")
			var roleDrv e2eExec
			if kind == transportNative {
				roleDrv = openNativeClient(t, func(cfg *native.Config) {
					cfg.Username = os.Getenv("CKOM_E2E_ROLE_USER")
					cfg.Password = os.Getenv("CKOM_E2E_ROLE_PASSWORD")
					cfg.Roles = []string{analyst}
				})
			} else {
				roleDrv = openHTTPClient(t, func(cfg *ckhttp.Config) {
					cfg.Auth = ckhttp.Auth{
						Mode:     ckhttp.AuthBasic,
						Username: os.Getenv("CKOM_E2E_ROLE_USER"),
						Password: os.Getenv("CKOM_E2E_ROLE_PASSWORD"),
					}
					cfg.Roles = []string{analyst}
				})
			}
			type rolesRow struct {
				Roles []any `ch:"roles"`
			}
			rRes, err := ckexec.ScanPlanStructs[rolesRow](ctx, roleDrv, query.CompiledPlan{
				Statement: "SELECT currentRoles() AS roles",
			})
			if err != nil || len(rRes.Rows) != 1 || len(rRes.Rows[0].Roles) != 1 || rRes.Rows[0].Roles[0] != analyst {
				t.Fatalf("currentRoles() = (%+v, %v), want [%s]", rRes.Rows, err, analyst)
			}
		}
		_ = cmp.Or(kind, transportHTTP)
	})
}
