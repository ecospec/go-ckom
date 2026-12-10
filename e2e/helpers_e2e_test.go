//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

var e2eCapabilities struct {
	Version                   string
	DefaultSettings           map[string]string
	QBit                      bool
	ArrayExcept               bool
	ArrayRemove               bool
	KQLArraySort              bool
	DateTimeINAllowsSubsecond bool
	BareTime64JSON            bool
}

var datasetCounts = struct {
	Users, Pets, WebEvents, RewardEventsPhysicalRows, RewardEventsLogicalRows, TradeFills, QuoteSnapshots int
}{5_000, 8_000, 100_000, 24_000, 19_000, 20_000, 40_000}

var experimentalSettings ckom.Settings

func TestMain(m *testing.M) {
	if !e2eEnabled() {
		log.Print("ClickHouse E2E disabled. Set CKOM_E2E=1 with the endpoint manifest or run make e2e.")
	} else if err := prepareE2E(); err != nil {
		log.Fatalf("ClickHouse E2E setup: %v", err)
	}
	os.Exit(m.Run())
}

func e2eEnabled() bool {
	return os.Getenv("CKOM_E2E") == "1" || os.Getenv("CKOM_E2E_HTTP_URL") != ""
}

func prepareE2E() error {
	for _, key := range []string{"HTTP_URL", "NATIVE_ADDR", "DATABASE", "USER", "PASSWORD"} {
		if os.Getenv("CKOM_E2E_"+key) == "" {
			return fmt.Errorf("required environment variable CKOM_E2E_%s is missing", key)
		}
	}
	database := os.Getenv("CKOM_E2E_DATABASE")
	if err := ckom.ValidateIdentifier(database); err != nil {
		return fmt.Errorf("invalid E2E database: %w", err)
	}
	switch database {
	case "default", "system", "information_schema", "INFORMATION_SCHEMA":
		return errors.New("CKOM_E2E_DATABASE must name a disposable fixture database")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	httpClient, err := ckom.Open(baseConfig(ckom.ProtocolHTTP, "default"))
	if err != nil {
		return err
	}
	defer httpClient.Close()
	nativeClient, err := ckom.Open(baseConfig(ckom.ProtocolNative, "default"))
	if err != nil {
		return err
	}
	defer nativeClient.Close()
	for _, client := range []*ckom.Client{httpClient, nativeClient} {
		if err := checkConnection(ctx, client); err != nil {
			return err
		}
	}

	if err := probeCapabilities(ctx, nativeClient); err != nil {
		return err
	}
	log.Printf("ClickHouse %s (QBit=%t, arrayExcept=%t, arrayRemove=%t, bare Time64 JSON=%t)",
		e2eCapabilities.Version, e2eCapabilities.QBit, e2eCapabilities.ArrayExcept,
		e2eCapabilities.ArrayRemove, e2eCapabilities.BareTime64JSON)

	cfg := baseConfig(ckom.ProtocolNative, database)
	cfg.Settings, err = ckom.MergeSettings(experimentalSettings, ckom.Settings{"async_insert": 0})
	if err != nil {
		return err
	}
	if os.Getenv("CKOM_E2E_SKIP_SEED") == "1" {
		var exists uint8
		existsSQL := cksql.Build("EXISTS TABLE ", cksql.QualifiedIdentifier(database, usersTable.Table.Name()))
		if err := scanOne(ctx, nativeClient, existsSQL, &exists); err != nil {
			return err
		}
		if exists == 1 {
			var count uint64
			countSQL := cksql.Build("SELECT count() FROM ", cksql.QualifiedIdentifier(database, usersTable.Table.Name()))
			if err := scanOne(ctx, nativeClient, countSQL, &count); err != nil {
				return err
			}
			if count == uint64(datasetCounts.Users) {
				return nil
			}
		}
	}
	return seedDataset(ctx, nativeClient, cfg)
}

func probeCapabilities(ctx context.Context, client *ckom.Client) error {
	caps := &e2eCapabilities
	if err := scanOne(ctx, client, cksql.Raw("SELECT version()"), &caps.Version); err != nil {
		return err
	}
	rows, err := client.QueryRaw(ctx, "SELECT name, value FROM system.settings")
	if err != nil {
		return err
	}
	defer rows.Close()
	caps.DefaultSettings = make(map[string]string)
	for rows.Next() {
		var name, value string
		if err := rows.ScanRow(&name, &value); err != nil {
			return err
		}
		caps.DefaultSettings[name] = value
	}
	if err := rows.Err(); err != nil {
		return err
	}
	experimentalSettings = make(ckom.Settings)
	for _, name := range []string{"allow_experimental_json_type", "allow_experimental_dynamic_type", "enable_time_time64_type"} {
		if _, ok := caps.DefaultSettings[name]; ok {
			experimentalSettings[name] = 1
		}
	}
	for _, probe := range []struct {
		sql string
		dst *bool
	}{
		{"SELECT count() FROM system.data_type_families WHERE name = 'QBit'", &caps.QBit},
		{"SELECT count() FROM system.functions WHERE name = 'arrayExcept'", &caps.ArrayExcept},
		{"SELECT count() FROM system.functions WHERE name = 'arrayRemove'", &caps.ArrayRemove},
		{"SELECT count() FROM system.functions WHERE name = 'kql_array_sort_asc'", &caps.KQLArraySort},
	} {
		var count uint64
		if err := scanOne(ctx, client, cksql.Raw(probe.sql), &count); err != nil {
			return err
		}
		*probe.dst = count != 0
	}
	var dtInCount uint64
	if err := scanOne(ctx, client, cksql.Raw("SELECT count() FROM (SELECT toDateTime('2026-06-15 00:00:00', 'UTC') AS ts) WHERE ts IN (toDateTime64('2026-06-15 00:00:01.999', 3, 'UTC'))"), &dtInCount); err == nil {
		caps.DateTimeINAllowsSubsecond = true
	}
	// Read the wire JSON so temporal decoding cannot normalize the suffix.
	if _, ok := caps.DefaultSettings["enable_time_time64_type"]; ok {
		endpoint, err := url.Parse(os.Getenv("CKOM_E2E_HTTP_URL"))
		if err != nil {
			return err
		}
		params := endpoint.Query()
		params.Set("query", "SELECT toTime64('12:34:56.789123', 6) AS t FORMAT JSONEachRow")
		params.Set("date_time_output_format", "iso")
		params.Set("enable_time_time64_type", "1")
		endpoint.RawQuery = params.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
		if err != nil {
			return err
		}
		auth := baseConfig(ckom.ProtocolHTTP, "default").Auth
		req.SetBasicAuth(auth.Username, auth.Password)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = nil
		defer transport.CloseIdleConnections()
		resp, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return fmt.Errorf("Time64 JSON probe: %s: %s", resp.Status, body)
		}
		var result struct {
			Time string `json:"t"`
		}
		if err := json.UnmarshalRead(io.LimitReader(resp.Body, 4096), &result); err != nil {
			return err
		}
		caps.BareTime64JSON = result.Time == "12:34:56.789123"
	}
	return nil
}

func checkConnection(ctx context.Context, client *ckom.Client) error {
	if err := client.Ping(ctx); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	var got uint8
	if err := scanOne(ctx, client, cksql.Raw("SELECT 1"), &got); err != nil {
		return fmt.Errorf("authenticated SELECT 1: %w", err)
	}
	if got != 1 {
		return fmt.Errorf("SELECT 1 returned %d", got)
	}
	return nil
}

func scanOne(ctx context.Context, client *ckom.Client, query ckom.Fragment, destinations ...any) error {
	rows, err := client.RawQueryFragment(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return cmp.Or(rows.Err(), ckom.ErrNoRows)
	}
	if err := rows.ScanRow(destinations...); err != nil {
		return err
	}
	if rows.Next() {
		return ckom.ErrMultipleRows
	}
	return rows.Err()
}

func requireE2E(t testing.TB) {
	t.Helper()
	if !e2eEnabled() {
		t.Skip("ClickHouse E2E disabled. Run make e2e.")
	}
}

func skipIfNoProxy(t testing.TB) {
	t.Helper()
	requireE2E(t)
	if os.Getenv("CKOM_E2E_PROXY_URL") == "" {
		t.Skip("ClickHouse proxy and TLS endpoints are unavailable. Run make e2e-proxy.")
	}
}

func baseConfig(protocol ckom.Protocol, database string) ckom.Config {
	cfg := ckom.Config{
		Protocol: protocol, Database: database,
		Auth:         ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
		DisableProxy: true, RequestTimeout: 30 * time.Second,
	}
	if protocol == ckom.ProtocolNative {
		cfg.Addrs = []string{os.Getenv("CKOM_E2E_NATIVE_ADDR")}
	} else {
		cfg.Host = os.Getenv("CKOM_E2E_HTTP_URL")
	}
	return cfg
}

func openClient(t testing.TB, cfg ckom.Config, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	requireE2E(t)
	cfg.Settings = experimentalSettings.Clone()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	client, err := ckom.Open(cfg)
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

func forEachTransport(t *testing.T, fn func(t *testing.T, protocol ckom.Protocol, client *ckom.Client)) {
	t.Helper()
	requireE2E(t)
	t.Run("http", func(t *testing.T) { fn(t, ckom.ProtocolHTTP, newHTTPClient(t)) })
	t.Run("native", func(t *testing.T) { fn(t, ckom.ProtocolNative, newNativeClient(t)) })
}

func newHTTPClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	return openClient(t, baseConfig(ckom.ProtocolHTTP, os.Getenv("CKOM_E2E_DATABASE")), opts...)
}

func newNativeClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	return openClient(t, baseConfig(ckom.ProtocolNative, os.Getenv("CKOM_E2E_DATABASE")), opts...)
}

func newAdminClient(t testing.TB, protocol ckom.Protocol, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	return openClient(t, baseConfig(protocol, "default"), opts...)
}

func newRoleClient(t testing.TB, protocol ckom.Protocol, roles []string, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
	cfg.Auth = ckom.Auth{Username: os.Getenv("CKOM_E2E_ROLE_USER"), Password: os.Getenv("CKOM_E2E_ROLE_PASSWORD")}
	cfg.Roles = roles
	return openClient(t, cfg, opts...)
}

func tlsConfig() ckom.TLSConfig {
	return ckom.TLSConfig{
		Enabled: true, CAFile: os.Getenv("CKOM_E2E_TLS_CA_FILE"),
		ServerName: os.Getenv("CKOM_E2E_TLS_SERVER_NAME"),
	}
}

func httpsConfig() ckom.Config {
	cfg := baseConfig(ckom.ProtocolHTTP, os.Getenv("CKOM_E2E_DATABASE"))
	cfg.Host = os.Getenv("CKOM_E2E_HTTPS_URL")
	cfg.TLS = tlsConfig()
	return cfg
}

func newHTTPSClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	skipIfNoProxy(t)
	return openClient(t, httpsConfig(), opts...)
}

func newNativeTLSClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	skipIfNoProxy(t)
	cfg := baseConfig(ckom.ProtocolNative, os.Getenv("CKOM_E2E_DATABASE"))
	cfg.Addrs = []string{os.Getenv("CKOM_E2E_NATIVE_TLS_ADDR")}
	cfg.TLS = tlsConfig()
	return openClient(t, cfg, opts...)
}

func newMTLSHTTPClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	skipIfNoProxy(t)
	cfg := httpsConfig()
	cfg.Auth = ckom.Auth{Mode: ckom.AuthMTLS, Username: os.Getenv("CKOM_E2E_MTLS_USER")}
	cfg.TLS.CertFile = os.Getenv("CKOM_E2E_TLS_CERT_FILE")
	cfg.TLS.KeyFile = os.Getenv("CKOM_E2E_TLS_KEY_FILE")
	return openClient(t, cfg, opts...)
}

func newProxyConnectClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	skipIfNoProxy(t)
	cfg := httpsConfig()
	var err error
	cfg.ProxyURL, err = url.Parse(os.Getenv("CKOM_E2E_PROXY_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DisableProxy = false
	return openClient(t, cfg, opts...)
}

func newReverseProxyClient(t testing.TB, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	skipIfNoProxy(t)
	cfg := baseConfig(ckom.ProtocolHTTP, os.Getenv("CKOM_E2E_DATABASE"))
	cfg.Host, cfg.Pathname = os.Getenv("CKOM_E2E_PROXY_URL"), os.Getenv("CKOM_E2E_PROXY_PREFIX")
	return openClient(t, cfg, opts...)
}

func uniqueTempName(prefix string) string {
	return prefix + "_" + strings.ReplaceAll(uuid.New().String(), "-", "")
}

type QueryLogRow struct {
	Type, QueryID, Query, Exception        string
	ExceptionCode                          int32
	HTTPMethod, Interface                  uint8
	QueryDurationMS, ReadRows, WrittenRows uint64
}

func waitQueryLog(ctx context.Context, client *ckom.Client, queryID string, timeout time.Duration) (QueryLogRow, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	query := cksql.Format(`SELECT toString(type), query_id, query, exception, exception_code,
		toUInt8(http_method), toUInt8(interface), query_duration_ms, read_rows, written_rows
		FROM system.query_log WHERE query_id = ? AND type != 'QueryStart'
		ORDER BY event_time_microseconds DESC LIMIT 1`, queryID)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		var row QueryLogRow
		if err := client.Exec(ctx, "SYSTEM FLUSH LOGS"); err != nil {
			return row, err
		}
		err := scanOne(ctx, client, query, &row.Type, &row.QueryID, &row.Query, &row.Exception, &row.ExceptionCode,
			&row.HTTPMethod, &row.Interface, &row.QueryDurationMS, &row.ReadRows, &row.WrittenRows)
		if !errors.Is(err, ckom.ErrNoRows) {
			return row, err
		}
		select {
		case <-ctx.Done():
			return row, fmt.Errorf("query log for %q: %w", queryID, ctx.Err())
		case <-ticker.C:
		}
	}
}

func assertProtectedCanary(t testing.TB, client *ckom.Client) {
	t.Helper()
	q := ckom.From(usersTable.Table)
	count, err := q.CountRows().One(t.Context(), client)
	if err != nil || count != uint64(datasetCounts.Users) {
		t.Fatalf("users count = %d, want %d (error: %v)", count, datasetCounts.Users, err)
	}
	name, err := q.Where(ckom.Eq(usersTable.ID, 1)).Select1(usersTable.Name).One(t.Context(), client)
	if err != nil || name != "alice" {
		t.Fatalf("user 1 = %q, want alice (error: %v)", name, err)
	}
}

func withClientSettings(settings ckom.Settings) ckom.Option {
	return func(cfg *ckom.Config) {
		if len(settings) == 0 {
			return
		}
		merged, err := ckom.MergeSettings(cfg.Settings, settings)
		if err != nil {
			panic(err)
		}
		cfg.Settings = merged
	}
}

func openClientWithSettings(t testing.TB, protocol ckom.Protocol, settings ckom.Settings, opts ...ckom.Option) *ckom.Client {
	t.Helper()
	allOpts := make([]ckom.Option, 0, len(opts)+1)
	allOpts = append(allOpts, withClientSettings(settings))
	allOpts = append(allOpts, opts...)
	return openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")), allOpts...)
}

func scanOneWithSettings(ctx context.Context, client *ckom.Client, query ckom.Fragment, settings ckom.Settings, destinations ...any) error {
	var opts []ckom.ExecOption
	if len(settings) > 0 {
		opts = append(opts, ckom.WithExecSettings(settings))
	}
	rows, err := client.RawQueryFragment(ctx, query, opts...)
	if err != nil {
		return err
	}
	defer rows.Close()
	if !rows.Next() {
		return cmp.Or(rows.Err(), ckom.ErrNoRows)
	}
	if err := rows.ScanRow(destinations...); err != nil {
		return err
	}
	if rows.Next() {
		return ckom.ErrMultipleRows
	}
	return rows.Err()
}

func execWithSettings(ctx context.Context, client *ckom.Client, sql string, settings ckom.Settings) error {
	if len(settings) == 0 {
		return client.Exec(ctx, sql)
	}
	return client.Exec(ctx, sql, ckom.WithExecSettings(settings))
}

func execCleanup(t testing.TB, client *ckom.Client, sql string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.Exec(ctx, sql); err != nil {
			t.Errorf("cleanup %q: %v", sql, err)
		}
	})
}

func execCleanupFragment(t testing.TB, client *ckom.Client, query ckom.Fragment) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.ExecFragment(ctx, query); err != nil {
			t.Errorf("cleanup fragment: %v", err)
		}
	})
}

func createTempTableWithCleanup(t testing.TB, client *ckom.Client, prefix, ddlSuffix string) string {
	t.Helper()
	name := uniqueTempName(prefix)
	if err := ckom.ValidateIdentifier(name); err != nil {
		t.Fatal(err)
	}
	execCleanupFragment(t, client, cksql.Build("DROP TABLE IF EXISTS ", cksql.Identifier(name), " SYNC"))
	if err := client.ExecFragment(t.Context(), cksql.Build("CREATE TABLE ", cksql.Identifier(name), " ", ddlSuffix)); err != nil {
		t.Fatal(err)
	}
	return name
}

type dictFixtures struct {
	SourceTable      string
	FlatDict         string
	HierarchicalDict string
	RegexpDict       string
	NaiveBayesDict   string
}

func setupDictFixtures(t testing.TB, client *ckom.Client) dictFixtures {
	t.Helper()
	srcName := createTempTableWithCleanup(t, client, "dict_src",
		`(id UInt64, parent_id UInt64, label String, score Float64,
		  i8 Int8, i16 Int16, i32 Int32, i64 Int64,
		  u8 UInt8, u16 UInt16, u32 UInt32, u64 UInt64,
		  f32 Float32, d Date, dt DateTime('UTC'),
		  uid UUID, ip4 IPv4, ip6 IPv6) ENGINE = Memory`)
	if err := client.ExecFragment(t.Context(), cksql.Build(
		"INSERT INTO ", cksql.Identifier(srcName),
		` VALUES
		(1, 0, 'root', 10.5, 1, 2, 3, 4, 1, 2, 3, 4, 1.5, '2026-01-01', '2026-01-01 00:00:00', '11111111-1111-1111-1111-111111111111', '127.0.0.1', '::1'),
		(2, 1, 'child', 20.25, 2, 3, 4, 5, 2, 3, 4, 5, 2.5, '2026-01-02', '2026-01-02 00:00:00', '22222222-2222-2222-2222-222222222222', '127.0.0.2', '::2'),
		(3, 2, 'leaf', 30.75, 3, 4, 5, 6, 3, 4, 5, 6, 3.5, '2026-01-03', '2026-01-03 00:00:00', '33333333-3333-3333-3333-333333333333', '127.0.0.3', '::3')`,
	)); err != nil {
		t.Fatal(err)
	}

	db := os.Getenv("CKOM_E2E_DATABASE")
	user := os.Getenv("CKOM_E2E_USER")
	password := os.Getenv("CKOM_E2E_PASSWORD")

	flatName := uniqueTempName("flat_dict")
	if err := ckom.ValidateIdentifier(flatName); err != nil {
		t.Fatal(err)
	}
	execCleanupFragment(t, client, cksql.Build("DROP DICTIONARY IF EXISTS ", cksql.Identifier(flatName)))
	flatDDL := cksql.Build(
		"CREATE DICTIONARY ", cksql.Identifier(flatName), ` (
		id UInt64,
		parent_id UInt64,
		label String DEFAULT 'missing',
		score Float64 DEFAULT 0,
		i8 Int8 DEFAULT 0,
		i16 Int16 DEFAULT 0,
		i32 Int32 DEFAULT 0,
		i64 Int64 DEFAULT 0,
		u8 UInt8 DEFAULT 0,
		u16 UInt16 DEFAULT 0,
		u32 UInt32 DEFAULT 0,
		u64 UInt64 DEFAULT 0,
		f32 Float32 DEFAULT 0,
		d Date DEFAULT '1970-01-01',
		dt DateTime('UTC') DEFAULT '1970-01-01 00:00:00',
		uid UUID DEFAULT '00000000-0000-0000-0000-000000000000',
		ip4 IPv4 DEFAULT '0.0.0.0',
		ip6 IPv6 DEFAULT '::'
	) PRIMARY KEY id
	SOURCE(CLICKHOUSE(HOST '127.0.0.1' PORT 9000 USER `, cksql.Literal(user), ` PASSWORD `, cksql.Literal(password),
		` DB `, cksql.Literal(db), ` TABLE `, cksql.Literal(srcName), `))
	LAYOUT(FLAT())
	LIFETIME(MIN 0 MAX 0)`,
	)
	if err := client.ExecFragment(t.Context(), flatDDL); err != nil {
		t.Fatal(err)
	}

	hierName := uniqueTempName("hier_dict")
	if err := ckom.ValidateIdentifier(hierName); err != nil {
		t.Fatal(err)
	}
	execCleanupFragment(t, client, cksql.Build("DROP DICTIONARY IF EXISTS ", cksql.Identifier(hierName)))
	hierDDL := cksql.Build(
		"CREATE DICTIONARY ", cksql.Identifier(hierName), ` (
		id UInt64,
		parent_id UInt64 HIERARCHICAL,
		label String DEFAULT 'missing',
		score Float64 DEFAULT 0
	) PRIMARY KEY id
	SOURCE(CLICKHOUSE(HOST '127.0.0.1' PORT 9000 USER `, cksql.Literal(user), ` PASSWORD `, cksql.Literal(password),
		` DB `, cksql.Literal(db), ` TABLE `, cksql.Literal(srcName), `))
	LAYOUT(HASHED())
	LIFETIME(MIN 0 MAX 0)`,
	)
	if err := client.ExecFragment(t.Context(), hierDDL); err != nil {
		t.Fatal(err)
	}

	rtSrc := createTempTableWithCleanup(t, client, "rt_src",
		"(id UInt64, parent_id UInt64, regexp String, keys Array(String), values Array(String)) ENGINE = Memory")
	if err := client.ExecFragment(t.Context(), cksql.Build(
		"INSERT INTO ", cksql.Identifier(rtSrc),
		" VALUES (1, 0, 'foo', ['label'], ['matched_foo'])",
	)); err != nil {
		t.Fatal(err)
	}
	rtName := uniqueTempName("rt_dict")
	if err := ckom.ValidateIdentifier(rtName); err != nil {
		t.Fatal(err)
	}
	execCleanupFragment(t, client, cksql.Build("DROP DICTIONARY IF EXISTS ", cksql.Identifier(rtName)))
	rtDDL := cksql.Build(
		"CREATE DICTIONARY ", cksql.Identifier(rtName), ` (
		regexp String,
		label String
	) PRIMARY KEY regexp
	SOURCE(CLICKHOUSE(HOST '127.0.0.1' PORT 9000 USER `, cksql.Literal(user), ` PASSWORD `, cksql.Literal(password),
		` DB `, cksql.Literal(db), ` TABLE `, cksql.Literal(rtSrc), `))
	LAYOUT(REGEXP_TREE())
	LIFETIME(MIN 0 MAX 0)`,
	)
	if err := client.ExecFragment(t.Context(), rtDDL); err != nil {
		t.Fatal(err)
	}

	nbSrc := createTempTableWithCleanup(t, client, "nb_src",
		"(word String, class UInt32, cnt UInt64) ENGINE = Memory")
	if err := client.ExecFragment(t.Context(), cksql.Build(
		"INSERT INTO ", cksql.Identifier(nbSrc),
		" VALUES ('hello', 1, 5), ('bye', 2, 5)",
	)); err != nil {
		t.Fatal(err)
	}
	nbName := uniqueTempName("nb_dict")
	if err := ckom.ValidateIdentifier(nbName); err != nil {
		t.Fatal(err)
	}
	execCleanupFragment(t, client, cksql.Build("DROP DICTIONARY IF EXISTS ", cksql.Identifier(nbName)))
	nbDDL := cksql.Build(
		"CREATE DICTIONARY ", cksql.Identifier(nbName), ` (
		word String,
		class UInt32,
		cnt UInt64
	) PRIMARY KEY word
	SOURCE(CLICKHOUSE(HOST '127.0.0.1' PORT 9000 USER `, cksql.Literal(user), ` PASSWORD `, cksql.Literal(password),
		` DB `, cksql.Literal(db), ` TABLE `, cksql.Literal(nbSrc), `))
	LAYOUT(NAIVE_BAYES(n 1 mode 'token' class_attribute 'class'))
	LIFETIME(MIN 0 MAX 0)`,
	)
	if err := client.ExecFragment(t.Context(), nbDDL); err != nil {
		t.Fatal(err)
	}

	return dictFixtures{
		SourceTable:      srcName,
		FlatDict:         flatName,
		HierarchicalDict: hierName,
		RegexpDict:       rtName,
		NaiveBayesDict:   nbName,
	}
}

type systemFunctionInfo struct {
	Name            string
	IsAggregate     uint8
	CaseInsensitive uint8
	AliasTo         string
	Categories      string
}

type systemDataTypeInfo struct {
	Name            string
	CaseInsensitive uint8
	AliasTo         string
}

type systemFormatInfo struct {
	Name     string
	IsInput  uint8
	IsOutput uint8
}

func fetchSystemFunctions(ctx context.Context, client *ckom.Client) ([]systemFunctionInfo, error) {
	rows, err := client.QueryRaw(ctx, "SELECT name, is_aggregate, case_insensitive, alias_to, categories FROM system.functions ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemFunctionInfo
	for rows.Next() {
		var item systemFunctionInfo
		if err := rows.ScanRow(&item.Name, &item.IsAggregate, &item.CaseInsensitive, &item.AliasTo, &item.Categories); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func fetchSystemNames(ctx context.Context, client *ckom.Client, query string) ([]string, error) {
	rows, err := client.QueryRaw(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.ScanRow(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func fetchSystemKeywords(ctx context.Context, client *ckom.Client) ([]string, error) {
	return fetchSystemNames(ctx, client, "SELECT keyword FROM system.keywords ORDER BY keyword")
}

func fetchSystemTableFunctions(ctx context.Context, client *ckom.Client) ([]string, error) {
	return fetchSystemNames(ctx, client, "SELECT name FROM system.table_functions ORDER BY name")
}

func fetchSystemTableEngines(ctx context.Context, client *ckom.Client) ([]string, error) {
	return fetchSystemNames(ctx, client, "SELECT name FROM system.table_engines ORDER BY name")
}

func fetchSystemDataTypeFamilies(ctx context.Context, client *ckom.Client) ([]systemDataTypeInfo, error) {
	rows, err := client.QueryRaw(ctx, "SELECT name, case_insensitive, alias_to FROM system.data_type_families ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemDataTypeInfo
	for rows.Next() {
		var item systemDataTypeInfo
		if err := rows.ScanRow(&item.Name, &item.CaseInsensitive, &item.AliasTo); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func fetchSystemFormats(ctx context.Context, client *ckom.Client) ([]systemFormatInfo, error) {
	rows, err := client.QueryRaw(ctx, "SELECT name, is_input, is_output FROM system.formats ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemFormatInfo
	for rows.Next() {
		var item systemFormatInfo
		if err := rows.ScanRow(&item.Name, &item.IsInput, &item.IsOutput); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}
