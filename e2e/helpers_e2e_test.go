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
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

var e2eCapabilities struct {
	Version         string
	DefaultSettings map[string]string
	QBit            bool
	ArrayExcept     bool
	ArrayRemove     bool
	BareTime64JSON  bool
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
	} {
		var count uint64
		if err := scanOne(ctx, client, cksql.Raw(probe.sql), &count); err != nil {
			return err
		}
		*probe.dst = count != 0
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
	if protocol != ckom.ProtocolNative || roles == nil {
		return openClient(t, cfg, opts...)
	}

	// Native SET ROLE is connection-scoped. Fail closed if that connection is lost.
	opts = append(opts, func(cfg *ckom.Config) {
		cfg.Pool.MaxOpenConns, cfg.Pool.MaxIdleConns = 1, 1
		cfg.Pool.ConnMaxLifetime, cfg.Pool.ConnMaxIdleTime = 0, 0
		dial := cfg.DialContext
		if dial == nil {
			dial = (&net.Dialer{}).DialContext
		}
		var connected atomic.Bool
		cfg.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if connected.Load() {
				return nil, errors.New("Native role fixture connection was lost")
			}
			conn, err := dial(ctx, network, addr)
			if err == nil {
				connected.Store(true)
			}
			return conn, err
		}
	})
	client := openClient(t, cfg, opts...)
	roleList := make([]ckom.Fragment, 0, len(roles))
	for _, role := range roles {
		roleList = append(roleList, cksql.Identifier(role))
	}
	statement := cksql.Raw("SET ROLE NONE")
	if len(roleList) != 0 {
		statement = cksql.Build("SET ROLE ", cksql.Join(", ", roleList...))
	}
	if err := client.ExecFragment(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
	return client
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
