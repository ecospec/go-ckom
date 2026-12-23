//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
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
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

//go:embed testdata/embed_probe.sql
var embedProbeFS embed.FS

type dispatchCountPlugin struct {
	starts atomic.Int64
}

func (p *dispatchCountPlugin) Start(context.Context, ckexec.QueryStartEvent) ckexec.QueryScope {
	p.starts.Add(1)
	return ckexec.QueryScope{}
}

func TestSecuritySQLInjectionAndEmbedLive(t *testing.T) {
	type secTable struct {
		schema.Table[secTable, schema.CapFinalizable]
		ID     schema.Col[uint64]
		Name   schema.Col[string]
		Metric schema.Col[int64]
		Status schema.Col[int16]
		TS     schema.Col[time.Time]
		Ver    schema.Col[uint64]
	}

	forEachTransport(t, func(t *testing.T, kind transportKind, drv e2eExec) {
		ctx := t.Context()

		tbl := schema.Define(uniqueIdent("sec_probe"), func(t *secTable, d *schema.Def[schema.CapFinalizable]) {
			t.ID = d.Col("id", schema.UInt64())
			t.Name = d.Col("name", schema.String())
			t.Metric = d.Col("metric", schema.Int64())
			t.Status = d.Col("status", schema.Int16())
			t.TS = d.Col("ts", schema.DateTime64(3, "UTC"))
			t.Ver = d.Col("ver", schema.UInt64())
			d.Engine(schema.ReplacingMergeTree(t.Ver))
			d.OrderBy(t.ID)
		})
		createManagedTable(t, ctx, drv, tbl)

		baseTS := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
		ins, err := query.InsertInto(tbl).
			Row(tbl.ID.Set(1), tbl.Name.Set("alice"), tbl.Metric.Set(10), tbl.Status.Set(200), tbl.TS.Set(baseTS), tbl.Ver.Set(1)).
			Row(tbl.ID.Set(1), tbl.Name.Set("alice"), tbl.Metric.Set(42), tbl.Status.Set(200), tbl.TS.Set(baseTS), tbl.Ver.Set(2)).
			Row(tbl.ID.Set(2), tbl.Name.Set("bob"), tbl.Metric.Set(7), tbl.Status.Set(404), tbl.TS.Set(baseTS), tbl.Ver.Set(1)).
			ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ckexec.Run(ctx, drv, ins); err != nil {
			t.Fatal(err)
		}

		// 1. Adversarial value payloads stay cleanly isolated as bound parameters.
		for _, payload := range []string{
			"alice'",
			"alice' OR '1'='1",
			"alice; DROP TABLE " + tbl.TableName(),
			"alice' -- comment",
			`alice\`,
			"hello\u2028world",
			"null\x00byte",
		} {
			cnt, err := ckexec.Scalar[uint64](ctx, drv,
				query.From(tbl).
					Pipe(query.Final).
					Select(expr.Count()).
					Where(tbl.Name.In(payload, "alice")),
			)
			if err != nil || cnt != 1 {
				t.Fatalf("parameterized IN(%q) = (%d, %v), want 1", payload, cnt, err)
			}
			eqCnt, err := ckexec.Scalar[uint64](ctx, drv,
				query.From(tbl).
					Pipe(query.Final).
					Select(expr.Count()).
					Where(expr.Contains(tbl.Name, payload)),
			)
			if err != nil || eqCnt != 0 {
				t.Fatalf("Contains(%q) = (%d, %v), want 0", payload, eqCnt, err)
			}
		}

		// 2. Identifier, queryID, sessionID, and multi-statement rejection BEFORE dispatch.
		counter := new(dispatchCountPlugin)
		guarded := openTransport(t, kind, counter)
		mustCheckConn(t, ctx, guarded)
		if starts := counter.starts.Swap(0); starts == 0 {
			t.Fatal("expected dispatch counter to increment on Ping/SELECT 1")
		}

		checkPreSendReject := func(label string, err error, wantKind ckexec.ErrorKind) {
			t.Helper()
			ce, ok := ckexec.AsClickHouseError(err)
			if !ok || ce.ExecutionState != ckexec.ExecutionStateNotSent || ce.Kind != wantKind {
				t.Fatalf("%s error = (%#v, %v), want pre-send %s / %s", label, ce, err, wantKind, ckexec.ExecutionStateNotSent)
			}
			if starts := counter.starts.Swap(0); starts != 0 {
				t.Fatalf("%s dispatched %d queries, want 0", label, starts)
			}
		}

		// Invalid Ident / IdentParam / multi-stmt cksql.SQL fail at ToSQL() before driver dispatch.
		for _, tc := range []struct {
			name string
			frag cksql.Fragment
		}{
			{"bad_ident", cksql.SQL("SELECT 1 FROM ?", cksql.Ident(tbl.TableName()+"; DROP TABLE x"))},
			{"bad_ident_param", cksql.SQL("SELECT ?", cksql.IdentParam("metric--bad"))},
			{"multi_stmt", cksql.SQL("SELECT 1; DROP TABLE ?", tbl)},
		} {
			if _, err := tc.frag.ToSQL(query.WithTarget(guarded.CompileTarget())); err == nil {
				t.Fatalf("%s expected ToSQL validation error", tc.name)
			}
		}

		// Multi-statement raw plan caught before dispatch.
		_, multiErr := guarded.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1; SELECT 2"})
		checkPreSendReject("multi_stmt_plan", multiErr, ckexec.ErrorKindClientValidation)

		// Invalid alias caught before dispatch.
		_, aliasErr := ckexec.Scalar[int32](ctx, guarded,
			query.From(tbl.As("bad--alias")).Select(expr.Lit(schema.Int32(), 1)),
		)
		checkPreSendReject("bad_alias", aliasErr, ckexec.ErrorKindClientValidation)

		// Invalid QueryID caught before dispatch.
		_, qidErr := guarded.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"}, ckexec.WithQueryID("bad query id"))
		checkPreSendReject("bad_query_id", qidErr, ckexec.ErrorKindClientValidation)

		// Invalid temp table name caught before dispatch inside session.
		_, sessErr := ckexec.RunInSession(ctx, guarded, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
			return struct{}{}, s.CreateTemporaryTableRaw(ctx, "tmp; DROP TABLE x", "CREATE TEMPORARY TABLE tmp_unused (id UInt64)")
		})
		checkPreSendReject("bad_temp_name", sessErr, ckexec.ErrorKindSession)

		// 3. Real //go:embed SQL preserving schema.Final(tbl) and {ckp_1:Identifier}.
		embedPlan, err := cksql.Embed(
			embedProbeFS,
			"testdata/embed_probe.sql",
			cksql.IdentParam("metric"),
			schema.Final(tbl),
			int16(200),
			baseTS,
			uint64(10),
		).ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatalf("cksql.Embed ToSQL: %v", err)
		}
		if !strings.Contains(embedPlan.Statement, "FINAL") || !strings.Contains(embedPlan.Statement, "{ckp_1:Identifier}") {
			t.Fatalf("cksql.Embed lost FINAL or Identifier placeholder:\n%s", embedPlan.Statement)
		}
		type embedRow struct {
			ID     uint64 `ch:"id"`
			Metric int64  `ch:"metric"`
		}
		eRes, err := ckexec.ScanPlanStructs[embedRow](ctx, drv, embedPlan)
		if err != nil || len(eRes.Rows) != 1 || eRes.Rows[0] != (embedRow{ID: 1, Metric: 42}) {
			t.Fatalf("cksql.Embed live result = (%+v, %v), want single FINAL deduplicated row (1, 42)", eRes.Rows, err)
		}

		// 4. Invalid credentials return ClickHouse 516 without leaking the secret password.
		secretPass := uniqueIdent("sec_bad_pwd")
		var badDrv e2eExec
		if kind == transportNative {
			badDrv = openNativeClient(t, func(cfg *native.Config) {
				cfg.Username = uniqueIdent("sec_bad_user")
				cfg.Password = secretPass
			})
		} else {
			badDrv = openHTTPClient(t, func(cfg *ckhttp.Config) {
				cfg.Auth = ckhttp.Auth{
					Mode:     ckhttp.AuthBasic,
					Username: uniqueIdent("sec_bad_user"),
					Password: secretPass,
				}
			})
		}
		_, authErr := badDrv.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"})
		ce, ok := ckexec.AsClickHouseError(authErr)
		if !ok || ce.Kind != ckexec.ErrorKindRequestFailed || ce.ExecutionState != ckexec.ExecutionStateRejected || ce.ClickHouseCode != 516 {
			t.Fatalf("invalid credentials error = (%#v, %v), want code 516 rejected", ce, authErr)
		}
		if strings.Contains(authErr.Error()+fmt.Sprintf("%+v", ce), secretPass) {
			t.Fatal("invalid credentials leaked secret password")
		}

		// Canary table intact.
		canaryCnt, err := ckexec.Scalar[uint64](ctx, drv, query.From(tbl).Pipe(query.Final).Select(expr.Count()))
		if err != nil || canaryCnt != 2 {
			t.Fatalf("canary final count = (%d, %v), want 2", canaryCnt, err)
		}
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

func (b *obsLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type obsTestSpan struct {
	tc  ckotel.TraceContext
	end func(ckotel.SpanResult)
}

func (s *obsTestSpan) TraceContext() ckotel.TraceContext { return s.tc }
func (s *obsTestSpan) End(res ckotel.SpanResult)         { s.end(res) }

type obsRecorder struct {
	mu      sync.Mutex
	tc      ckotel.TraceContext
	starts  []ckotel.SpanStart
	results []ckotel.SpanResult
	metrics []ckotel.MetricObservation
}

func (r *obsRecorder) Start(ctx context.Context, start ckotel.SpanStart) (context.Context, ckotel.Span) {
	r.mu.Lock()
	r.starts = append(r.starts, start)
	r.mu.Unlock()
	return ctx, &obsTestSpan{
		tc: r.tc,
		end: func(res ckotel.SpanResult) {
			r.mu.Lock()
			r.results = append(r.results, res)
			r.mu.Unlock()
		},
	}
}

func (r *obsRecorder) RecordQuery(_ context.Context, obs ckotel.MetricObservation) {
	r.mu.Lock()
	r.metrics = append(r.metrics, obs)
	r.mu.Unlock()
}

type traceHeaderSpyRT struct {
	base             http.RoundTripper
	mu               sync.Mutex
	seenTraceparents []string
	seenTracestates  []string
}

func (s *traceHeaderSpyRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if tp := req.Header.Get("Traceparent"); tp != "" {
		s.mu.Lock()
		s.seenTraceparents = append(s.seenTraceparents, tp)
		s.seenTracestates = append(s.seenTracestates, req.Header.Get("Tracestate"))
		s.mu.Unlock()
	}
	return s.base.RoundTrip(req)
}

func TestObservabilitySlogAndCKOtelLive(t *testing.T) {
	const (
		traceHex    = "4bf92f3577b34da6a3ce929d0e0e4736"
		spanHex     = "00f067aa0ba902b7"
		traceparent = "00-" + traceHex + "-" + spanHex + "-01"
		tracestate  = "ckom=v2"
		secretToken = "CKOM_OBS_SECRET_BOUND_TOKEN_98765"
	)
	tc, err := ckotel.ParseTraceparent(traceparent, tracestate)
	if err != nil {
		t.Fatalf("ParseTraceparent: %v", err)
	}

	forEachTransport(t, func(t *testing.T, kind transportKind, _ e2eExec) {
		ctx := t.Context()
		var logBuf obsLogBuffer
		rec := &obsRecorder{tc: tc}

		slogPlug := ckexec.NewSlogPlugin(
			slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		)
		tracePlug := ckotel.NewTracingPlugin(rec)
		metricsPlug := ckotel.NewMetricsPlugin(rec)

		var spyRT *traceHeaderSpyRT
		var drv e2eExec
		if kind == transportNative {
			drv = openNativeClient(t, func(cfg *native.Config) {
				cfg.Plugins = []ckexec.QueryPlugin{tracePlug, metricsPlug, slogPlug}
			})
		} else {
			baseRT := http.DefaultTransport.(*http.Transport).Clone()
			baseRT.Proxy = nil
			t.Cleanup(baseRT.CloseIdleConnections)
			spyRT = &traceHeaderSpyRT{base: baseRT}
			drv = openHTTPClient(t, func(cfg *ckhttp.Config) {
				cfg.RoundTripper = spyRT
				cfg.Plugins = []ckexec.QueryPlugin{tracePlug, metricsPlug, slogPlug}
			})
		}

		// 1. Successful parameterized query carrying W3C TraceContext + secret bound param.
		okID := uniqueIdent("obs_ok")
		logOpts := []ckexec.ExecOption{
			ckexec.WithQueryID(okID),
			ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)),
		}
		okPlan, err := cksql.SQL("SELECT ? AS val", secretToken).ToSQL(query.WithTarget(drv.CompileTarget()))
		if err != nil {
			t.Fatal(err)
		}
		got, err := ckexec.ScalarPlan[string](ctx, drv, okPlan, logOpts...)
		if err != nil || got != secretToken {
			t.Fatalf("secret control query = (%q, %v)", got, err)
		}

		// 2. Failing query (UNKNOWN_TABLE 60).
		errID := uniqueIdent("obs_err")
		_, err = drv.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT count() FROM " + uniqueIdent("obs_missing")},
			ckexec.WithQueryID(errID),
			ckexec.WithSettings(query.Setting("log_queries", 1), query.Setting("log_queries_probability", 1)),
		)
		ce, ok := ckexec.AsClickHouseError(err)
		if !ok || ce.ClickHouseCode != 60 || ce.ExecutionState != ckexec.ExecutionStateRejected {
			t.Fatalf("missing table error = (%#v, %v), want code 60", ce, err)
		}

		// Verify W3C TraceContext outbound wire propagation on HTTP and query_log on ClickHouse.
		if spyRT != nil {
			spyRT.mu.Lock()
			seenTP := slices.Clone(spyRT.seenTraceparents)
			seenTS := slices.Clone(spyRT.seenTracestates)
			spyRT.mu.Unlock()
			if len(seenTP) < 2 || seenTP[0] != traceparent || seenTS[0] != tracestate {
				t.Fatalf("HTTP Traceparent/Tracestate wire headers = (%v, %v), want (%s, %s)", seenTP, seenTS, traceparent, tracestate)
			}
		}

		if e2eCapabilities.QueryLog {
			admin := openAdminClient(t, kind)
			okLog, err := waitQueryLog(ctx, admin, okID, 10*time.Second)
			if err != nil || okLog.Type != "QueryFinish" || okLog.QueryID != okID {
				t.Fatalf("query_log success = (%+v, %v)", okLog, err)
			}
			errLog, err := waitQueryLog(ctx, admin, errID, 10*time.Second)
			if err != nil || errLog.ExceptionCode != 60 {
				t.Fatalf("query_log failure = (%+v, %v)", errLog, err)
			}
			for _, col := range []string{"opentelemetry_trace_id", "trace_id"} {
				if !e2eCapabilities.QueryLogColumns[col] {
					continue
				}
				tracePlan, _ := cksql.SQL(
					"SELECT ifNull(toString(?), '') FROM system.query_log WHERE query_id = ? AND type != 'QueryStart' ORDER BY event_time_microseconds DESC LIMIT 1",
					cksql.Ident(col), okID,
				).ToSQL(query.WithTarget(admin.CompileTarget()))
				loggedTrace, err := ckexec.ScalarPlan[string](ctx, admin, tracePlan)
				if err != nil {
					t.Fatalf("read query_log %s: %v", col, err)
				}
				norm := strings.ToLower(strings.ReplaceAll(loggedTrace, "-", ""))
				if norm != "" && strings.Trim(norm, "0") != "" && norm != traceHex {
					t.Fatalf("query_log %s = %q, want %q", col, loggedTrace, traceHex)
				}
			}
		}

		// Verify ckotel spans & metrics.
		rec.mu.Lock()
		starts := slices.Clone(rec.starts)
		results := slices.Clone(rec.results)
		metrics := slices.Clone(rec.metrics)
		rec.mu.Unlock()
		if len(starts) != 2 || len(results) != 2 || len(metrics) != 2 {
			t.Fatalf("ckotel counts: starts=%d results=%d metrics=%d", len(starts), len(results), len(metrics))
		}
		if results[0].Status != ckotel.StatusOK || metrics[0].Status != ckotel.StatusOK ||
			results[1].Status != ckotel.StatusError || results[1].ErrorType != "UNKNOWN_TABLE" ||
			results[1].StatusCode != "60" || metrics[1].Status != ckotel.StatusError {
			t.Fatalf("ckotel results/metrics mismatch: results=%+v metrics=%+v", results, metrics)
		}

		// Verify NewSlogPlugin safe fields, trace_id/span_id correlation, and ZERO secret/SQL leakage.
		logText := logBuf.String()
		for _, want := range []string{
			`"trace_id":"` + traceHex + `"`,
			`"span_id":"` + spanHex + `"`,
			`"query_id":"` + okID + `"`,
			`"query_id":"` + errID + `"`,
			`"ch_code":60`,
			`"error_kind":"request_failed"`,
			`"execution_state":"rejected"`,
		} {
			if !strings.Contains(logText, want) {
				t.Fatalf("slog output missing %s:\n%s", want, logText)
			}
		}
		encodedOtel := fmt.Sprintf("%#v %#v %#v", starts, results, metrics)
		authMarker := base64.StdEncoding.EncodeToString([]byte(os.Getenv("CKOM_E2E_USER") + ":" + os.Getenv("CKOM_E2E_PASSWORD")))
		for _, bad := range []string{secretToken, "SELECT ? AS val", "SELECT count() FROM", authMarker} {
			if strings.Contains(logText, bad) || strings.Contains(encodedOtel, bad) {
				t.Fatalf("observability channel leaked unsafe content %q", bad)
			}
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
			t.Region = d.Col("region", schema.String())
			t.Amount = d.Col("amount", schema.Int64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.Region)
		})
		createManagedTable(t, ctx, drv, tbl)

		db, err := stdsql.OpenDB(drv)
		if err != nil {
			t.Fatalf("stdsql.OpenDB: %v", err)
		}
		defer func() { _ = db.Close() }()
		if err := db.PingContext(ctx); err != nil {
			t.Fatalf("db.PingContext: %v", err)
		}

		// 1. stdsql.Compile + *sql.DB.ExecContext insert, plus BeginTx batch insert on Native.
		insPlan, err := query.InsertInto(tbl).
			Row(tbl.Region.Set("us"), tbl.Amount.Set(15)).
			Row(tbl.Region.Set("eu"), tbl.Amount.Set(25)).
			ToSQL(query.WithTarget(stdsql.Target()))
		if err != nil {
			t.Fatal(err)
		}
		insCall, err := stdsql.Compile(insPlan)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, insCall.SQL, insCall.Args...); err != nil {
			t.Fatalf("db.ExecContext(stdsql.Compile): %v", err)
		}

		if kind == transportNative {
			btx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("db.BeginTx batch: %v", err)
			}
			execBatch := func() error {
				stmt, err := btx.PrepareContext(ctx, "INSERT INTO "+tbl.TableName()+" (region, amount) VALUES (?, ?)")
				if err != nil {
					return err
				}
				defer func() { _ = stmt.Close() }()
				_, err = stmt.ExecContext(ctx, "us", int64(10))
				return err
			}
			if err := execBatch(); err != nil {
				_ = btx.Rollback()
				t.Fatalf("native stdsql batch: %v", err)
			}
			if err := btx.Commit(); err != nil {
				t.Fatalf("btx.Commit: %v", err)
			}
		} else {
			if _, err := db.ExecContext(ctx, "INSERT INTO "+tbl.TableName()+" (region, amount) VALUES (?, ?)", "us", int64(10)); err != nil {
				t.Fatalf("HTTP db.ExecContext insert: %v", err)
			}
		}

		// 2. stdsql.Compile WITH TOTALS + *sql.Rows.NextResultSet() AND stdsql.Wrap(*sql.DB).
		var dbTotals *sql.DB
		if kind == transportHTTP {
			dbTotals, err = stdsql.OpenDB(drv, stdsql.WithExecOptions(ckexec.WithFormat("JSON")))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dbTotals.Close() }()
		} else {
			dbTotals = db
		}

		q := query.From(tbl).
			Select(tbl.Region, expr.Sum(tbl.Amount).As("total")).
			Where(tbl.Amount.Gt(0)).
			GroupBy(tbl.Region).
			WithTotals().
			OrderBy(tbl.Region.Asc())

		sqlPlan, err := q.ToSQL(query.WithTarget(stdsql.Target()))
		if err != nil {
			t.Fatal(err)
		}
		call, err := stdsql.Compile(sqlPlan)
		if err != nil {
			t.Fatal(err)
		}

		rows, err := dbTotals.QueryContext(ctx, call.SQL, call.Args...)
		if err != nil {
			t.Fatalf("dbTotals.QueryContext: %v", err)
		}
		defer func() { _ = rows.Close() }()

		var got []regionAgg
		for rows.Next() {
			var r regionAgg
			if err := rows.Scan(&r.Region, &r.Total); err != nil {
				t.Fatalf("rows.Scan: %v", err)
			}
			got = append(got, r)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows.Err: %v", err)
		}
		if !rows.NextResultSet() {
			t.Fatalf("expected WITH TOTALS second result set, err=%v", rows.Err())
		}
		if !rows.Next() {
			t.Fatalf("missing WITH TOTALS row, err=%v", rows.Err())
		}
		var tot regionAgg
		if err := rows.Scan(&tot.Region, &tot.Total); err != nil {
			t.Fatalf("totals rows.Scan: %v", err)
		}
		_ = rows.Close()

		want := []regionAgg{{Region: "eu", Total: 25}, {Region: "us", Total: 25}}
		if !slices.Equal(got, want) || tot.Total != 50 {
			t.Fatalf("stdsql WITH TOTALS = (rows=%+v, totals=%+v), want rows=%+v total=50", got, tot, want)
		}

		// 3. stdsql.Wrap(*sql.DB) roundtrip.
		wrapped := stdsql.Wrap(dbTotals)
		wRes, err := ckexec.ScanStructs[regionAgg](ctx, wrapped, q)
		if err != nil || !slices.Equal(wRes.Rows, want) || len(wRes.Totals) != 1 || wRes.Totals[0].Total != 50 {
			t.Fatalf("stdsql.Wrap ScanStructs = (rows=%+v, totals=%+v, err=%v)", wRes.Rows, wRes.Totals, err)
		}

		// 4. Optional WithSessionTransactions roundtrip when enabled on server.
		if e2eCapabilities.Transactions {
			txDB, err := stdsql.OpenDB(drv, stdsql.WithSessionTransactions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = txDB.Close() }()

			tx, err := txDB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("WithSessionTransactions BeginTx: %v", err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO "+tbl.TableName()+" (region, amount) VALUES (?, ?)", "apac", int64(5)); err != nil {
				_ = tx.Rollback()
				t.Fatalf("session tx ExecContext: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("session tx Commit: %v", err)
			}
			cnt, err := ckexec.Scalar[uint64](ctx, drv, query.From(tbl).Select(expr.Count()))
			if err != nil || cnt != 4 {
				t.Fatalf("post-session-tx count = (%d, %v), want 4", cnt, err)
			}
		}
	})
}

func TestProxyAndTLSSmoke(t *testing.T) {
	requireE2E(t)
	proxyRaw := os.Getenv("CKOM_E2E_PROXY_URL")
	if proxyRaw == "" {
		t.Skip("ClickHouse proxy/TLS endpoints unavailable; run e2e/run-proxy.sh.")
	}
	proxyURL, err := url.Parse(proxyRaw)
	if err != nil {
		t.Fatal(err)
	}
	db := os.Getenv("CKOM_E2E_DATABASE")
	user := os.Getenv("CKOM_E2E_USER")
	pass := os.Getenv("CKOM_E2E_PASSWORD")
	caFile := os.Getenv("CKOM_E2E_TLS_CA_FILE")
	serverName := os.Getenv("CKOM_E2E_TLS_SERVER_NAME")

	checkUser := func(t *testing.T, drv e2eExec, wantUser string) {
		t.Helper()
		mustCheckConn(t, t.Context(), drv)
		got, err := ckexec.ScalarPlan[string](t.Context(), drv, query.CompiledPlan{Statement: "SELECT currentUser()"})
		if err != nil || got != wantUser {
			t.Fatalf("currentUser() = (%q, %v), want %q", got, err, wantUser)
		}
	}

	t.Run("https", func(t *testing.T) {
		c, err := ckhttp.Open(ckhttp.Config{
			Endpoints:    []string{os.Getenv("CKOM_E2E_HTTPS_URL")},
			Database:     db,
			Auth:         ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: user, Password: pass},
			TLS:          ckhttp.TLSConfig{Enabled: true, CAFile: caFile, ServerName: serverName},
			DisableProxy: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		checkUser(t, c, user)
	})

	t.Run("native-tls", func(t *testing.T) {
		c, err := native.Open(t.Context(), native.Config{
			Addrs:    []string{os.Getenv("CKOM_E2E_NATIVE_TLS_ADDR")},
			Database: db,
			Username: user,
			Password: pass,
			TLS:      native.TLSConfig{Enabled: true, CAFile: caFile, ServerName: serverName},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		checkUser(t, c, user)
	})

	t.Run("mtls", func(t *testing.T) {
		mtlsUser := os.Getenv("CKOM_E2E_MTLS_USER")
		c, err := ckhttp.Open(ckhttp.Config{
			Endpoints: []string{os.Getenv("CKOM_E2E_HTTPS_URL")},
			Database:  db,
			Auth:      ckhttp.Auth{Mode: ckhttp.AuthMTLS, Username: mtlsUser},
			TLS: ckhttp.TLSConfig{
				Enabled:    true,
				CAFile:     caFile,
				ServerName: serverName,
				CertFile:   os.Getenv("CKOM_E2E_TLS_CERT_FILE"),
				KeyFile:    os.Getenv("CKOM_E2E_TLS_KEY_FILE"),
			},
			DisableProxy: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		checkUser(t, c, mtlsUser)
	})

	t.Run("untrusted-client-certificate", func(t *testing.T) {
		cert, err := tls.LoadX509KeyPair(os.Getenv("CKOM_E2E_TLS_UNTRUSTED_CERT_FILE"), os.Getenv("CKOM_E2E_TLS_UNTRUSTED_KEY_FILE"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := ckhttp.Open(ckhttp.Config{
			Endpoints: []string{os.Getenv("CKOM_E2E_HTTPS_URL")},
			Database:  db,
			Auth:      ckhttp.Auth{Mode: ckhttp.AuthMTLS, Username: os.Getenv("CKOM_E2E_MTLS_USER")},
			TLS: ckhttp.TLSConfig{
				Enabled:    true,
				CAFile:     caFile,
				ServerName: serverName,
				Config: &tls.Config{
					MinVersion: tls.VersionTLS12,
					GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
						return &cert, nil
					},
				},
			},
			DisableProxy: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if err := c.Ping(t.Context()); err == nil {
			t.Fatal("HTTPS accepted untrusted client certificate")
		}
	})

	t.Run("connect", func(t *testing.T) {
		c, err := ckhttp.Open(ckhttp.Config{
			Endpoints: []string{os.Getenv("CKOM_E2E_HTTPS_URL")},
			Database:  db,
			Auth:      ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: user, Password: pass},
			TLS:       ckhttp.TLSConfig{Enabled: true, CAFile: caFile, ServerName: serverName},
			ProxyURL:  proxyURL,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != proxyURL.Host {
					return nil, fmt.Errorf("CONNECT dialed %s instead of proxy %s", address, proxyURL.Host)
				}
				return (&net.Dialer{}).DialContext(ctx, network, address)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		checkUser(t, c, user)
	})

	t.Run("reverse", func(t *testing.T) {
		prefix := os.Getenv("CKOM_E2E_PROXY_PREFIX")
		c, err := ckhttp.Open(ckhttp.Config{
			Endpoints:    []string{strings.TrimRight(proxyRaw, "/") + prefix},
			Database:     db,
			Auth:         ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: user, Password: pass},
			DisableProxy: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		checkUser(t, c, user)

		addr := proxyRaw + prefix + "?query=" + url.QueryEscape("SELECT 'prefix query' FORMAT TabSeparated")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, addr, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(user, pass)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "prefix query" {
			t.Fatalf("reverse proxy GET = (%d, %q, %v)", resp.StatusCode, body, readErr)
		}
	})
}
