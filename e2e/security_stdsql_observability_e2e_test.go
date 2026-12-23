//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

//go:embed testdata/embed_probe.sql
var embedProbeFS embed.FS

type dispatchCountPlugin struct{ starts atomic.Int64 }

func (p *dispatchCountPlugin) Start(context.Context, ckexec.QueryStartEvent) ckexec.QueryScope {
	p.starts.Add(1)
	return ckexec.QueryScope{}
}

func TestSecuritySQLInjectionAndEmbedLive(t *testing.T) {
	type secTable struct {
		schema.Table[secTable, schema.CapFinalizable]
		ID, Ver schema.Col[uint64]
		Name    schema.Col[string]
		Metric  schema.Col[int64]
		Status  schema.Col[int16]
		TS      schema.Col[time.Time]
	}
	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		tbl := schema.Define(uniqueIdent("sec_probe"), func(t *secTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID, t.Name, t.Metric = d.Col("id", schema.UInt64()), d.Col("name", schema.String()), d.Col("metric", schema.Int64())
			t.Status, t.TS, t.Ver = d.Col("status", schema.Int16()), d.Col("ts", schema.DateTime64(3, "UTC")), d.Col("ver", schema.UInt64())
			d.Engine(schema.ReplacingMergeTree(t.Ver))
			d.OrderBy(t.ID)
		})
		createTable(t, drv, tbl)
		baseTS := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
		execQ(t, drv, query.InsertInto(tbl).
			Row(tbl.ID.Set(1), tbl.Name.Set("alice"), tbl.Metric.Set(10), tbl.Status.Set(200), tbl.TS.Set(baseTS), tbl.Ver.Set(1)).
			Row(tbl.ID.Set(1), tbl.Name.Set("alice"), tbl.Metric.Set(42), tbl.Status.Set(200), tbl.TS.Set(baseTS), tbl.Ver.Set(2)).
			Row(tbl.ID.Set(2), tbl.Name.Set("bob"), tbl.Metric.Set(7), tbl.Status.Set(404), tbl.TS.Set(baseTS), tbl.Ver.Set(1)))

		for _, p := range []string{"alice'", "alice' OR '1'='1", "alice; DROP TABLE " + tbl.TableName(), "alice' -- comment", `alice\`, "hello\u2028world", "null\x00byte"} {
			assert(t, scalarQ[uint64](t, drv, query.From(tbl).Pipe(query.Final).Select(expr.Count()).Where(tbl.Name.In(p, "alice"))) == 1 &&
				scalarQ[uint64](t, drv, query.From(tbl).Pipe(query.Final).Select(expr.Count()).Where(expr.Contains(tbl.Name, p))) == 0, "SQLi %q", p)
		}
		counter := new(dispatchCountPlugin)
		guarded := openKind(t, kind, "", "", "", nil, counter)
		mustCheckConn(t, guarded)
		assert(t, counter.starts.Swap(0) > 0, "dispatch counter did not increment")
		checkReject := func(label string, err error, wantKind ckexec.ErrorKind) {
			ce, ok := ckexec.AsClickHouseError(err)
			assert(t, ok && ce.ExecutionState == ckexec.ExecutionStateNotSent && ce.Kind == wantKind && counter.starts.Swap(0) == 0, "%s = (%#v, %v)", label, ce, err)
		}
		for _, frag := range []cksql.Fragment{
			cksql.SQL("SELECT 1 FROM ?", cksql.Ident(tbl.TableName()+"; DROP TABLE x")),
			cksql.SQL("SELECT ?", cksql.IdentParam("metric--bad")),
			cksql.SQL("SELECT 1; DROP TABLE ?", tbl),
		} {
			_, err := frag.ToSQL(query.WithTarget(guarded.CompileTarget()))
			assert(t, err != nil, "expected ToSQL validation error")
		}
		_, err := guarded.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1; SELECT 2"})
		checkReject("multi_stmt_plan", err, ckexec.ErrorKindClientValidation)
		_, err = ckexec.Scalar[int32](t.Context(), guarded, query.From(tbl.As("bad--alias")).Select(expr.Lit(schema.Int32(), 1)))
		checkReject("bad_alias", err, ckexec.ErrorKindClientValidation)
		_, err = guarded.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"}, ckexec.WithQueryID("bad query id"))
		checkReject("bad_query_id", err, ckexec.ErrorKindClientValidation)
		checkReject("bad_temp_name", inSession(t.Context(), guarded, func(ctx context.Context, s *ckexec.Session) error {
			return s.CreateTemporaryTableRaw(ctx, "tmp; DROP TABLE x", "CREATE TEMPORARY TABLE tmp_unused (id UInt64)")
		}), ckexec.ErrorKindSession)

		embedPlan := must(cksql.Embed(embedProbeFS, "testdata/embed_probe.sql", cksql.IdentParam("metric"), schema.Final(tbl), int16(200), baseTS, uint64(10)).ToSQL(query.WithTarget(drv.CompileTarget())))(t)
		assert(t, strings.Contains(embedPlan.Statement, "FINAL") && strings.Contains(embedPlan.Statement, "{ckp_1:Identifier}"), "embed SQL: %s", embedPlan.Statement)
		type embedRow struct {
			ID     uint64 `ch:"id"`
			Metric int64  `ch:"metric"`
		}
		eRes := must(ckexec.ScanPlanStructs[embedRow](t.Context(), drv, embedPlan))(t)
		assert(t, slices.Equal(eRes.Rows, []embedRow{{1, 42}}), "embed = %+v", eRes.Rows)

		secretPass := uniqueIdent("sec_bad_pwd")
		_, authErr := openKind(t, kind, "", uniqueIdent("sec_bad_user"), secretPass, nil).ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})
		ce, ok := ckexec.AsClickHouseError(authErr)
		assert(t, ok && ce.Kind == ckexec.ErrorKindRequestFailed && ce.ExecutionState == ckexec.ExecutionStateRejected && ce.ClickHouseCode == 516, "bad creds = (%#v, %v)", ce, authErr)
		assert(t, !strings.Contains(authErr.Error()+fmt.Sprintf("%+v", ce), secretPass), "leaked secret password")
		assert(t, scalarQ[uint64](t, drv, query.From(tbl).Pipe(query.Final).Select(expr.Count())) == 2, "canary table corrupted")
	})
}

type obsLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *obsLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *obsLogBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

type obsRecorder struct {
	mu       sync.Mutex
	tc       ckexec.TraceContext
	starts   []ckexec.QueryStartEvent
	finishes []ckexec.QueryFinishEvent
}

func (r *obsRecorder) Start(ctx context.Context, start ckexec.QueryStartEvent) ckexec.QueryScope {
	r.mu.Lock()
	r.starts = append(r.starts, start)
	r.mu.Unlock()
	return ckexec.QueryScope{
		Context: ckexec.ContextWithTrace(ctx, r.tc),
		Finish:  func(end ckexec.QueryFinishEvent) { r.mu.Lock(); r.finishes = append(r.finishes, end); r.mu.Unlock() },
	}
}

type traceHeaderSpyRT struct {
	base                         http.RoundTripper
	mu                           sync.Mutex
	seenTraceparents, seenStates []string
}

func (s *traceHeaderSpyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if tp := req.Header.Get("Traceparent"); tp != "" {
		s.mu.Lock()
		s.seenTraceparents = append(s.seenTraceparents, tp)
		s.seenStates = append(s.seenStates, req.Header.Get("Tracestate"))
		s.mu.Unlock()
	}
	return s.base.RoundTrip(req)
}

func TestObservabilitySlogAndCKOtelLive(t *testing.T) {
	const (
		traceHex, spanHex = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
		traceparent       = "00-" + traceHex + "-" + spanHex + "-01"
		tracestate        = "ckom=v2"
		secretToken       = "CKOM_OBS_SECRET_BOUND_TOKEN_98765"
	)
	tc := must(ckexec.ParseTraceparent(traceparent, tracestate))(t)

	forEachTransport(t, func(t *testing.T, kind transportKind, _ e2eExec) {
		var logBuf obsLogBuffer
		rec := &obsRecorder{tc: tc}
		slogPlug := ckexec.NewSlogPlugin(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		var spyRT *traceHeaderSpyRT
		var drv e2eExec
		if kind == transportNative {
			drv = openNativeClient(t, func(c *native.Config) { c.Plugins = []ckexec.QueryPlugin{rec, slogPlug} })
		} else {
			baseRT := http.DefaultTransport.(*http.Transport).Clone()
			baseRT.Proxy = nil
			t.Cleanup(baseRT.CloseIdleConnections)
			spyRT = &traceHeaderSpyRT{base: baseRT}
			drv = openHTTPClient(t, func(c *ckhttp.Config) { c.RoundTripper, c.Plugins = spyRT, []ckexec.QueryPlugin{rec, slogPlug} })
		}

		logSettings := ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1))
		okID, errID := uniqueIdent("obs_ok"), uniqueIdent("obs_err")
		okPlan := must(cksql.SQL("SELECT ? AS val", secretToken).ToSQL(query.WithTarget(drv.CompileTarget())))(t)
		assert(t, must(ckexec.ScalarPlan[string](t.Context(), drv, okPlan, ckexec.WithQueryID(okID), logSettings))(t) == secretToken, "scalar != secretToken")
		_, err := drv.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT count() FROM " + uniqueIdent("obs_missing")}, ckexec.WithQueryID(errID), logSettings)
		ce, ok := ckexec.AsClickHouseError(err)
		assert(t, ok && ce.ClickHouseCode == 60 && ce.ExecutionState == ckexec.ExecutionStateRejected, "missing table = (%#v, %v)", ce, err)
		if spyRT != nil {
			spyRT.mu.Lock()
			tp, ts := slices.Clone(spyRT.seenTraceparents), slices.Clone(spyRT.seenStates)
			spyRT.mu.Unlock()
			assert(t, len(tp) >= 2 && tp[0] == traceparent && ts[0] == tracestate, "HTTP trace headers = (%v, %v)", tp, ts)
		}
		if e2eCapabilities.QueryLog {
			admin := openKind(t, kind, "default", "", "", nil)
			okLog := must(waitQueryLog(t.Context(), admin, okID, 10*time.Second))(t)
			assert(t, okLog.Type == "QueryFinish" && okLog.QueryID == okID, "query_log ok = %+v", okLog)
			assert(t, must(waitQueryLog(t.Context(), admin, errID, 10*time.Second))(t).ExceptionCode == 60, "query_log err code != 60")
			for _, col := range []string{"opentelemetry_trace_id", "trace_id"} {
				if !e2eCapabilities.QueryLogColumns[col] {
					continue
				}
				tracePlan := must(cksql.SQL("SELECT ifNull(toString(?), '') FROM system.query_log WHERE query_id = ? AND type != 'QueryStart' ORDER BY event_time_microseconds DESC LIMIT 1", cksql.Ident(col), okID).ToSQL(query.WithTarget(admin.CompileTarget())))(t)
				norm := strings.ToLower(strings.ReplaceAll(must(ckexec.ScalarPlan[string](t.Context(), admin, tracePlan))(t), "-", ""))
				assert(t, norm == "" || strings.Trim(norm, "0") == "" || norm == traceHex, "query_log %s = %q", col, norm)
			}
		}

		rec.mu.Lock()
		starts, finishes := slices.Clone(rec.starts), slices.Clone(rec.finishes)
		rec.mu.Unlock()
		assert(t, len(starts) == 2 && len(finishes) == 2 && finishes[0].Error.ErrorType == "" && finishes[1].Error.ErrorType == "UNKNOWN_TABLE" && finishes[1].Error.StatusCode == "60", "plugin events: %+v", finishes)
		logText := logBuf.String()
		for _, want := range []string{`"trace_id":"` + traceHex + `"`, `"span_id":"` + spanHex + `"`, `"query_id":"` + okID + `"`, `"query_id":"` + errID + `"`, `"ch_code":60`, `"error_kind":"request_failed"`, `"execution_state":"rejected"`} {
			assert(t, strings.Contains(logText, want), "slog missing %s", want)
		}
		encodedObs := fmt.Sprintf("%#v %#v", starts, finishes)
		authMarker := base64.StdEncoding.EncodeToString([]byte(os.Getenv("CKOM_E2E_USER") + ":" + os.Getenv("CKOM_E2E_PASSWORD")))
		for _, bad := range []string{secretToken, "SELECT ? AS val", "SELECT count() FROM", authMarker} {
			assert(t, !strings.Contains(logText, bad) && !strings.Contains(encodedObs, bad), "leaked %q", bad)
		}
	})
}

func TestStdSQLOpenDBWrapCompileAndTotalsLive(t *testing.T) {
	type ordersTable struct {
		schema.Table[ordersTable, schema.CapMergeTree]
		Region schema.Col[string]
		Amount schema.Col[int64]
	}
	type regionAgg struct {
		Region string `ch:"region"`
		Total  int64  `ch:"total"`
	}
	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		ctx := t.Context()
		tbl := schema.Define(uniqueIdent("stdsql_orders"), func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
			t.Region, t.Amount = d.Col("region", schema.String()), d.Col("amount", schema.Int64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Region)
		})
		createTable(t, drv, tbl)

		db := must(stdsql.OpenDB(drv))(t)
		defer func() { _ = db.Close() }()
		mustOK(t, db.PingContext(ctx))

		insCall := must(stdsql.Compile(must(query.InsertInto(tbl).Row(tbl.Region.Set("us"), tbl.Amount.Set(15)).Row(tbl.Region.Set("eu"), tbl.Amount.Set(25)).ToSQL(query.WithTarget(stdsql.Target())))(t)))(t)
		must(db.ExecContext(ctx, insCall.SQL, insCall.Args...))(t)

		insertStmt := "INSERT INTO " + tbl.TableName() + " (region, amount) VALUES (?, ?)"
		if kind == transportNative {
			btx := must(db.BeginTx(ctx, nil))(t)
			stmt := must(btx.PrepareContext(ctx, insertStmt))(t)
			_, execErr := stmt.ExecContext(ctx, "us", int64(10))
			_ = stmt.Close()
			mustOK(t, execErr)
			mustOK(t, btx.Commit())
		} else {
			must(db.ExecContext(ctx, insertStmt, "us", int64(10)))(t)
		}

		dbTotals := db
		if kind == transportHTTP {
			dbTotals = must(stdsql.OpenDB(drv, stdsql.WithExecOptions(ckexec.WithFormat("JSON"))))(t)
			defer func() { _ = dbTotals.Close() }()
		}
		q := query.From(tbl).Select(tbl.Region, expr.Sum(tbl.Amount).As("total")).Where(tbl.Amount.Gt(0)).GroupBy(tbl.Region).WithTotals().OrderBy(tbl.Region.Asc())
		call := must(stdsql.Compile(must(q.ToSQL(query.WithTarget(stdsql.Target())))(t)))(t)
		rows := must(dbTotals.QueryContext(ctx, call.SQL, call.Args...))(t)
		defer func() { _ = rows.Close() }()
		var got []regionAgg
		for rows.Next() {
			var r regionAgg
			mustOK(t, rows.Scan(&r.Region, &r.Total))
			got = append(got, r)
		}
		var tot regionAgg
		assert(t, rows.Err() == nil && rows.NextResultSet() && rows.Next() && rows.Scan(&tot.Region, &tot.Total) == nil, "NextResultSet: %v", rows.Err())
		_ = rows.Close()
		want := []regionAgg{{"eu", 25}, {"us", 25}}
		assert(t, slices.Equal(got, want) && tot.Total == 50, "stdsql TOTALS = (%+v, %+v)", got, tot)
		wRes := scanQ[regionAgg](t, stdsql.Wrap(dbTotals), q)
		assert(t, slices.Equal(wRes.Rows, want) && len(wRes.Totals) == 1 && wRes.Totals[0].Total == 50, "stdsql.Wrap = (%+v, %+v)", wRes.Rows, wRes.Totals)
		if e2eCapabilities.Transactions {
			txDB := must(stdsql.OpenDB(drv, stdsql.WithSessionTransactions()))(t)
			defer func() { _ = txDB.Close() }()
			tx := must(txDB.BeginTx(ctx, nil))(t)
			must(tx.ExecContext(ctx, insertStmt, "apac", int64(5)))(t)
			mustOK(t, tx.Commit())
			assert(t, scalarQ[uint64](t, drv, query.From(tbl).Select(expr.Count())) == 4, "post-session-tx count != 4")
		}
	})
}

func TestProxyAndTLSSmoke(t *testing.T) {
	requireE2E(t)
	proxyRaw := os.Getenv("CKOM_E2E_PROXY_URL")
	if proxyRaw == "" {
		t.Skip("ClickHouse proxy/TLS endpoints unavailable; run e2e/run-proxy.sh.")
	}
	proxyURL := must(url.Parse(proxyRaw))(t)
	db, user, pass := os.Getenv("CKOM_E2E_DATABASE"), os.Getenv("CKOM_E2E_USER"), os.Getenv("CKOM_E2E_PASSWORD")
	caFile, serverName, httpsURL := os.Getenv("CKOM_E2E_TLS_CA_FILE"), os.Getenv("CKOM_E2E_TLS_SERVER_NAME"), os.Getenv("CKOM_E2E_HTTPS_URL")
	basicAuth := ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: user, Password: pass}
	baseTLS := ckhttp.TLSConfig{Enabled: true, CAFile: caFile, ServerName: serverName}

	checkUser := func(t *testing.T, drv e2eExec, wantUser string) {
		t.Helper()
		t.Cleanup(func() { _ = drv.Close() })
		mustCheckConn(t, drv)
		if got := scalarSQL[string](t, drv, "SELECT currentUser()"); got != wantUser {
			t.Fatalf("currentUser() = %q, want %q", got, wantUser)
		}
	}
	mtlsUser, mtlsTLS := os.Getenv("CKOM_E2E_MTLS_USER"), baseTLS
	mtlsTLS.CertFile, mtlsTLS.KeyFile = os.Getenv("CKOM_E2E_TLS_CERT_FILE"), os.Getenv("CKOM_E2E_TLS_KEY_FILE")
	prefix := os.Getenv("CKOM_E2E_PROXY_PREFIX")
	for _, tc := range []struct {
		name, want string
		open       func(*testing.T) e2eExec
	}{
		{"https", user, func(t *testing.T) e2eExec {
			return must(ckhttp.Open(ckhttp.Config{Endpoints: []string{httpsURL}, Database: db, Auth: basicAuth, TLS: baseTLS, DisableProxy: true}))(t)
		}},
		{"native-tls", user, func(t *testing.T) e2eExec {
			return must(native.Open(t.Context(), native.Config{Addrs: []string{os.Getenv("CKOM_E2E_NATIVE_TLS_ADDR")}, Database: db, Username: user, Password: pass, TLS: native.TLSConfig{Enabled: true, CAFile: caFile, ServerName: serverName}}))(t)
		}},
		{"mtls", mtlsUser, func(t *testing.T) e2eExec {
			return must(ckhttp.Open(ckhttp.Config{Endpoints: []string{httpsURL}, Database: db, Auth: ckhttp.Auth{Mode: ckhttp.AuthMTLS, Username: mtlsUser}, TLS: mtlsTLS, DisableProxy: true}))(t)
		}},
		{"connect", user, func(t *testing.T) e2eExec {
			return must(ckhttp.Open(ckhttp.Config{
				Endpoints: []string{httpsURL}, Database: db, Auth: basicAuth, TLS: baseTLS, ProxyURL: proxyURL,
				DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
					if address != proxyURL.Host {
						return nil, fmt.Errorf("CONNECT dialed %s instead of %s", address, proxyURL.Host)
					}
					return (&net.Dialer{}).DialContext(ctx, network, address)
				},
			}))(t)
		}},
		{"reverse", user, func(t *testing.T) e2eExec {
			return must(ckhttp.Open(ckhttp.Config{Endpoints: []string{strings.TrimRight(proxyRaw, "/") + prefix}, Database: db, Auth: basicAuth, DisableProxy: true}))(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkUser(t, tc.open(t), tc.want) })
	}
	t.Run("untrusted-client-certificate", func(t *testing.T) {
		cert := must(tls.LoadX509KeyPair(os.Getenv("CKOM_E2E_TLS_UNTRUSTED_CERT_FILE"), os.Getenv("CKOM_E2E_TLS_UNTRUSTED_KEY_FILE")))(t)
		tlsCfg := baseTLS
		tlsCfg.Config = &tls.Config{MinVersion: tls.VersionTLS12, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }}
		c := must(ckhttp.Open(ckhttp.Config{Endpoints: []string{httpsURL}, Database: db, Auth: ckhttp.Auth{Mode: ckhttp.AuthMTLS, Username: mtlsUser}, TLS: tlsCfg, DisableProxy: true}))(t)
		defer func() { _ = c.Close() }()
		if c.Ping(t.Context()) == nil {
			t.Fatal("HTTPS accepted untrusted client certificate")
		}
	})
	t.Run("reverse-raw-get", func(t *testing.T) {
		req := must(http.NewRequestWithContext(t.Context(), http.MethodGet, proxyRaw+prefix+"?query="+url.QueryEscape("SELECT 'prefix query' FORMAT TabSeparated"), nil))(t)
		req.SetBasicAuth(user, pass)
		resp := must((&http.Client{Timeout: 10 * time.Second}).Do(req))(t)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "prefix query" {
			t.Fatalf("reverse proxy GET = (%d, %q, %v)", resp.StatusCode, body, readErr)
		}
	})
}
