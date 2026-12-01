//go:build e2e

package e2e_test

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

type tc_roundTripper func(*http.Request) (*http.Response, error)

func (rt tc_roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func TestTransportContractsHTTPDSNHeadersAndGzip(t *testing.T) {
	requireE2E(t)
	base := baseConfig(ckom.ProtocolHTTP, os.Getenv("CKOM_E2E_DATABASE"))
	endpoint, err := url.Parse(base.Host)
	if err != nil {
		t.Fatal("invalid HTTP fixture endpoint")
	}
	endpoint.User = url.UserPassword(base.Auth.Username, base.Auth.Password)
	endpoint.Path, endpoint.RawPath = "/"+base.Database, ""
	dsn := endpoint.String()
	parsed, err := ckom.ParseDSN(dsn)
	if err != nil || parsed.Auth.Username != base.Auth.Username || parsed.Auth.Password != base.Auth.Password || parsed.Database != base.Database || len(parsed.Endpoints) != 1 {
		t.Fatal("HTTP DSN did not preserve authentication and database configuration")
	}
	parsedURL, err := url.Parse(parsed.Endpoints[0])
	if err != nil || parsedURL.User != nil {
		t.Fatal("parsed endpoint retained DSN userinfo")
	}

	wire := http.DefaultTransport.(*http.Transport).Clone()
	wire.Proxy = nil
	wire.DisableCompression = true
	t.Cleanup(wire.CloseIdleConnections)
	var requests int
	var authOK, urlOK, headersOK, gzipRequested, gzipReceived bool
	rt := tc_roundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		user, password, ok := req.BasicAuth()
		authOK = ok && user == base.Auth.Username && password == base.Auth.Password &&
			len(req.Header.Values("Authorization")) == 1
		urlOK = req.URL.User == nil && req.URL.Query().Get("database") == base.Database &&
			!req.URL.Query().Has("user") && !req.URL.Query().Has("password")
		headersOK = req.Header.Get("X-Client-Header") == "client" &&
			req.Header.Get("X-Request-Header") == "request" && req.Header.Get("X-Shared-Header") == "request"
		gzipRequested = req.Header.Get("Accept-Encoding") == "gzip"
		resp, err := wire.RoundTrip(req)
		gzipReceived = resp != nil && resp.Header.Get("Content-Encoding") == "gzip" && !resp.Uncompressed
		return resp, err
	})
	client := openClient(t, ckom.Config{DatabaseURL: dsn, RequestTimeout: 30 * time.Second}, ckom.WithRoundTripper(rt),
		ckom.WithCompression(ckom.CompressionGzip), ckom.WithHeaders(http.Header{
			"Authorization": {"Bearer client-override"}, "X-Client-Header": {"client"}, "X-Shared-Header": {"client"},
		}))
	rows, err := client.QueryRaw(t.Context(), `SELECT number, repeat('transport_payload_', 32),
		toUInt8(getSetting('enable_http_compression')), currentUser(), currentDatabase()
		FROM numbers(4096) ORDER BY number`, ckom.WithExecHeaders(http.Header{
		"Authorization": {"Bearer request-override"}, "X-Request-Header": {"request"}, "X-Shared-Header": {"request"},
	}))
	if err != nil {
		t.Fatal("authenticated compressed query failed")
	}
	defer rows.Close()
	wantPayload := strings.Repeat("transport_payload_", 32)
	var count uint64
	for rows.Next() {
		var number uint64
		var payload, user, database string
		var enabled uint8
		if err := rows.ScanRow(&number, &payload, &enabled, &user, &database); err != nil {
			t.Fatalf("decode gzip row %d: %v", count, err)
		}
		if number != count || payload != wantPayload || enabled != 1 || user != base.Auth.Username || database != base.Database {
			t.Fatalf("row %d has incorrect payload, settings, or connection identity", count)
		}
		count++
	}
	if err := rows.Err(); err != nil || count != 4096 {
		t.Fatalf("gzip response returned %d rows: %v", count, err)
	}
	if requests != 1 || !authOK || !urlOK || !headersOK || !gzipRequested || !gzipReceived {
		t.Errorf("wire checks: requests=%d auth=%t url=%t headers=%t gzip_request=%t gzip_response=%t",
			requests, authOK, urlOK, headersOK, gzipRequested, gzipReceived)
	}

	sentinel := uniqueTempName("dsn_secret")
	endpoint.User = url.UserPassword("dsn_user", sentinel)
	endpoint.RawQuery = ""
	for _, badDSN := range []string{endpoint.String() + "#invalid", endpoint.String() + "?max_block_size=1&max_block_size=2"} {
		_, err := ckom.ParseDSN(badDSN)
		e, ok := errors.AsType[*ckom.Error](err)
		if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
			t.Fatal("malformed DSN did not fail preflight")
		}
		if strings.Contains(e.Error()+e.Message+e.ResponseText, sentinel) || e.Cause != nil {
			t.Error("DSN diagnostics retained userinfo")
		}
	}
}

func TestTransportContractsNativeDSN(t *testing.T) {
	requireE2E(t)
	base := baseConfig(ckom.ProtocolNative, os.Getenv("CKOM_E2E_DATABASE"))
	dsn := url.URL{Scheme: "clickhouse", Host: base.Addrs[0], Path: "/" + base.Database,
		User: url.UserPassword(base.Auth.Username, base.Auth.Password)}
	parsed, err := ckom.ParseDSN(dsn.String())
	if err != nil || parsed.Protocol != ckom.ProtocolNative || !slices.Equal(parsed.Addrs, base.Addrs) ||
		parsed.Database != base.Database || parsed.Auth.Username != base.Auth.Username || parsed.Auth.Password != base.Auth.Password {
		t.Fatal("Native DSN did not separate dial address, database, and credentials")
	}
	client := openClient(t, ckom.Config{DatabaseURL: dsn.String(), RequestTimeout: 30 * time.Second})
	var user, database string
	err = scanOne(t.Context(), client, cksql.Raw("SELECT currentUser(), currentDatabase()"), &user, &database)
	if err != nil || user != base.Auth.Username || database != base.Database {
		t.Fatal("Native DSN did not authenticate against the configured database")
	}
}

func TestTransportContractsSettingsPrecedence(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, base *ckom.Client) {
		ctx := t.Context()
		const sql = "SELECT toString(getSetting('max_block_size'))"
		check := func(client *ckom.Client, want string, opts ...ckom.ExecOption) {
			t.Helper()
			rows, err := client.QueryRaw(ctx, sql, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var got string
			if !rows.Next() {
				t.Fatalf("no setting returned: %v", rows.Err())
			}
			if err := rows.ScanRow(&got); err != nil || got != want {
				t.Fatalf("max_block_size = %q, want %q (error: %v)", got, want, err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected settings result tail: %v", rows.Err())
			}
		}
		profile := e2eCapabilities.DefaultSettings["max_block_size"]
		check(base, profile)
		settings := experimentalSettings.Clone()
		settings["max_block_size"] = 2
		client := openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")), ckom.WithSettings(settings))
		check(client, "2")
		derived := client.WithSettings(ckom.Settings{"max_block_size": 3})
		check(derived, "3")
		check(derived, "4", ckom.WithExecSettings(ckom.Settings{"max_block_size": 4}))
		check(derived, "3")
		check(client, "2")
	})
}

func TestTransportContractsRoles(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, _ *ckom.Client) {
		analyst, auditor := os.Getenv("CKOM_E2E_ROLE_ANALYST"), os.Getenv("CKOM_E2E_ROLE_AUDITOR")
		if analyst == "" || auditor == "" || os.Getenv("CKOM_E2E_ROLE_USER") == "" || os.Getenv("CKOM_E2E_ROLE_PASSWORD") == "" {
			t.Skip("analyst and auditor role fixtures are unavailable")
		}
		ctx := t.Context()
		checkRoles := func(client *ckom.Client, roles []string) {
			t.Helper()
			var actual []string
			err := scanOne(ctx, client, cksql.Raw("SELECT arraySort(currentRoles())"), &actual)
			want := slices.Clone(roles)
			slices.Sort(want)
			if err != nil || !slices.Equal(actual, want) {
				t.Fatalf("currentRoles() = %v, want %v (error: %v)", actual, want, err)
			}
		}
		roles := []string{auditor, analyst}
		var options []ckom.Option
		var sentRoles []string
		if protocol == ckom.ProtocolHTTP {
			wire := http.DefaultTransport.(*http.Transport).Clone()
			wire.Proxy = nil
			t.Cleanup(wire.CloseIdleConnections)
			options = append(options, ckom.WithRoundTripper(tc_roundTripper(func(req *http.Request) (*http.Response, error) {
				sentRoles = req.URL.Query()["role"]
				return wire.RoundTrip(req)
			})))
		}
		checkRoles(newRoleClient(t, protocol, roles, options...), roles)
		if protocol == ckom.ProtocolHTTP && !slices.Equal(sentRoles, roles) {
			t.Errorf("HTTP role parameters = %v, want %v", sentRoles, roles)
		}

		systemQuery := "SELECT count() FROM system.query_log"
		database := os.Getenv("CKOM_E2E_DATABASE")
		usersQuery := cksql.Build("SELECT count() FROM ", cksql.QualifiedIdentifier(database, usersTable.Table.Name()))
		analystClient := newRoleClient(t, protocol, []string{analyst})
		checkRoles(analystClient, []string{analyst})
		var count uint64
		if err := scanOne(ctx, analystClient, usersQuery, &count); err != nil {
			t.Fatalf("analyst fixture SELECT: %v", err)
		}
		if count != uint64(datasetCounts.Users) {
			t.Errorf("analyst fixture user count = %d, want %d", count, datasetCounts.Users)
		}
		assertDenied := func(err error) {
			t.Helper()
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.ExecutionState != ckom.ExecutionStateRejected ||
				e.ClickHouseCode != 497 || e.ClickHouseName != "ACCESS_DENIED" {
				t.Errorf("expected ACCESS_DENIED (497), got %v", err)
			}
		}
		assertDenied(analystClient.Exec(ctx, systemQuery))

		auditorClient := newRoleClient(t, protocol, []string{auditor})
		checkRoles(auditorClient, []string{auditor})
		if err := scanOne(ctx, auditorClient, cksql.Raw(systemQuery), &count); err != nil {
			t.Fatalf("auditor system SELECT: %v", err)
		}
		assertDenied(auditorClient.ExecFragment(ctx, usersQuery))
	})
}
