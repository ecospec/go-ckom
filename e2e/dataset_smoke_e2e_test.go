//go:build e2e

package e2e_test

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestDatasetSmoke(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		assertProtectedCanary(t, client)
		checkCount := func(table ckom.AnyTable, want int) {
			t.Helper()
			var count uint64
			query := cksql.Build("SELECT count() FROM ", table)
			if err := scanOne(ctx, client, query, &count); err != nil || count != uint64(want) {
				t.Fatalf("%v count = %d, want %d (error: %v)", table.(interface{ Name() string }).Name(), count, want, err)
			}
		}
		for _, fixture := range []struct {
			table ckom.AnyTable
			count int
		}{
			{petsTable.Table, datasetCounts.Pets},
			{webEventsTable.Table, datasetCounts.WebEvents},
			{tradeFillsTable.Table, datasetCounts.TradeFills},
			{quoteSnapshotsTable.Table, datasetCounts.QuoteSnapshots},
			{userDailySummaryTable.Table, 0},
			{auditEventsTable.Table, 0},
			{writePathBigIntsTable.Table, 0},
			{schemaPrimitivesTable.Table, 1},
			{schemaCompoundTable.Table, 1},
			{schemaAggregatesTable.Table, 1},
			{schemaGeoTable.Table, 1},
			{schemaJSONAdvancedTable.Table, 2},
			{scenarioClickhouseLogPlatformTable.Table, 2},
			{scenarioCDPUserEventsTable.Table, 4},
			{scenarioCDPOrdersTable.Table, 3},
			{scenarioNewJSONEventsTable.Table, 0},
		} {
			checkCount(fixture.table, fixture.count)
		}
		if e2eCapabilities.QBit {
			checkCount(schemaQBitTable.Table, 1)
		}

		rewards := ckom.From(rewardEventsTable.Table)
		physical, err := rewards.CountRows().One(ctx, client)
		if err != nil || physical > uint64(datasetCounts.RewardEventsPhysicalRows) || physical <= uint64(datasetCounts.RewardEventsLogicalRows) {
			t.Fatalf("reward_events physical rows = %d, want (%d, %d] (error: %v)",
				physical, datasetCounts.RewardEventsLogicalRows, datasetCounts.RewardEventsPhysicalRows, err)
		}
		logical, err := ckom.Final(rewards).Where(ckom.Eq(rewardEventsTable.IsDeleted, 0)).CountRows().One(ctx, client)
		if err != nil || logical != uint64(datasetCounts.RewardEventsLogicalRows) {
			t.Fatalf("reward_events live FINAL rows = %d, want %d (error: %v)", logical, datasetCounts.RewardEventsLogicalRows, err)
		}

		p := petsTable
		owners, err := ckom.From(p.Table).Select2(fn.UniqExact(p.OwnerID), fn.Max(p.OwnerID)).One(ctx, client)
		if err != nil || owners.V1 != 4000 || owners.V2 != 4000 {
			t.Fatalf("distinct and max pet owner IDs = %+v, want 4000 and 4000 (error: %v)", owners, err)
		}
		pet, err := ckom.From(p.Table).Where(ckom.Eq(p.ID, 101)).Select3(p.ID, p.OwnerID, p.PetName).One(ctx, client)
		if err != nil || pet != (ckom.Row3[int32, int32, string]{V1: 101, V2: 1, V3: "milo"}) {
			t.Fatalf("pet 101 = %+v, want (101, 1, milo) (error: %v)", pet, err)
		}

		w := webEventsTable
		event, err := ckom.From(w.Table).Where(ckom.Eq(w.EventID, 1)).
			Select4(w.EventID, w.UserID, w.Country, w.DeviceType).One(ctx, client)
		if err != nil || event != (ckom.Row4[uint64, int32, string, string]{V1: 1, V2: 1, V3: "US", V4: "ios"}) {
			t.Fatalf("event 1 = %+v, want (1, 1, US, ios) (error: %v)", event, err)
		}

		if analyst := os.Getenv("CKOM_E2E_ROLE_ANALYST"); analyst != "" && os.Getenv("CKOM_E2E_ROLE_USER") != "" {
			roleClient := newRoleClient(t, protocol, []string{analyst})
			var active []string
			if err := scanOne(ctx, roleClient, cksql.Raw("SELECT currentRoles()"), &active); err != nil ||
				len(active) != 1 || active[0] != analyst {
				t.Fatalf("active roles = %v, want [%s] (error: %v)", active, analyst, err)
			}
			assertProtectedCanary(t, roleClient)
		}

		queryID := uniqueTempName("dataset_smoke")
		if err := client.Exec(ctx, "SELECT 1", ckom.WithQueryID(queryID)); err != nil {
			t.Fatal(err)
		}
		row, err := waitQueryLog(ctx, newAdminClient(t, protocol), queryID, 10*time.Second)
		if err != nil || row.Type != "QueryFinish" || row.QueryID != queryID {
			t.Fatalf("query log entry = %+v, want QueryFinish for %s (error: %v)", row, queryID, err)
		}
	})
}

func TestProxyAndTLSSmoke(t *testing.T) {
	skipIfNoProxy(t)
	for _, lane := range []struct {
		name      string
		newClient func(testing.TB, ...ckom.Option) *ckom.Client
		user      string
	}{
		{"https", newHTTPSClient, os.Getenv("CKOM_E2E_USER")},
		{"native-tls", newNativeTLSClient, os.Getenv("CKOM_E2E_USER")},
		{"mtls", newMTLSHTTPClient, os.Getenv("CKOM_E2E_MTLS_USER")},
		{"connect", newProxyConnectClient, os.Getenv("CKOM_E2E_USER")},
		{"reverse", newReverseProxyClient, os.Getenv("CKOM_E2E_USER")},
	} {
		t.Run(lane.name, func(t *testing.T) {
			client := lane.newClient(t)
			if err := checkConnection(t.Context(), client); err != nil {
				t.Fatal(err)
			}
			var user string
			if err := scanOne(t.Context(), client, cksql.Raw("SELECT currentUser()"), &user); err != nil || user != lane.user {
				t.Fatalf("currentUser() = %q, want %q (error: %v)", user, lane.user, err)
			}
			assertProtectedCanary(t, client)
		})
	}

	t.Run("untrusted-client-certificate", func(t *testing.T) {
		cert, err := tls.LoadX509KeyPair(os.Getenv("CKOM_E2E_TLS_UNTRUSTED_CERT_FILE"), os.Getenv("CKOM_E2E_TLS_UNTRUSTED_KEY_FILE"))
		if err != nil {
			t.Fatal(err)
		}
		client := newMTLSHTTPClient(t, func(cfg *ckom.Config) {
			cfg.TLS.CertFile, cfg.TLS.KeyFile = "", ""
			cfg.TLS.Config = &tls.Config{
				MinVersion: tls.VersionTLS12,
				// Force presentation even though the issuing CA is absent from the server's list.
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil },
			}
		})
		if err := client.Ping(t.Context()); err == nil {
			t.Fatal("HTTPS accepted the untrusted client certificate")
		}
	})

	t.Run("reverse-routing", func(t *testing.T) {
		prefix := os.Getenv("CKOM_E2E_PROXY_PREFIX")
		for _, route := range []struct {
			method, path, wantBody string
			status                 int
		}{
			{http.MethodGet, prefix, "prefix query", http.StatusOK},
			{http.MethodGet, prefix + "/", "prefix query", http.StatusOK},
			{http.MethodGet, prefix + "other", "", http.StatusMethodNotAllowed},
			{http.MethodPut, prefix, "", http.StatusMethodNotAllowed},
		} {
			addr := os.Getenv("CKOM_E2E_PROXY_URL") + route.path +
				"?query=" + url.QueryEscape("SELECT 'prefix query' FORMAT TabSeparated")
			req, err := http.NewRequestWithContext(t.Context(), route.method, addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.SetBasicAuth(os.Getenv("CKOM_E2E_USER"), os.Getenv("CKOM_E2E_PASSWORD"))
			httpClient := &http.Client{Timeout: 10 * time.Second}
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if err != nil || resp.StatusCode != route.status || (route.wantBody != "" && strings.TrimSpace(string(body)) != route.wantBody) {
				t.Fatalf("%s %s returned status %d and body %q (error: %v)", route.method, route.path, resp.StatusCode, body, err)
			}
		}
	})
}
