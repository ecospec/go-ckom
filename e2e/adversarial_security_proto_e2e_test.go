//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/otel"
)

type secProto_otelRecorder struct {
	mu      sync.Mutex
	starts  []otel.SpanStart
	results []otel.SpanResult
	metrics []otel.LatencySample
}

type secProto_otelSpan struct {
	rec *secProto_otelRecorder
}

func (r *secProto_otelRecorder) Start(ctx context.Context, start otel.SpanStart) (context.Context, otel.Span) {
	r.mu.Lock()
	r.starts = append(r.starts, start)
	r.mu.Unlock()
	return ctx, secProto_otelSpan{rec: r}
}

func (s secProto_otelSpan) TraceContext() ckom.TraceContext { return ckom.TraceContext{} }

func (s secProto_otelSpan) Finish(res otel.SpanResult) {
	s.rec.mu.Lock()
	s.rec.results = append(s.rec.results, res)
	s.rec.mu.Unlock()
}

func (r *secProto_otelRecorder) ObserveQuery(_ context.Context, sample otel.LatencySample) {
	r.mu.Lock()
	r.metrics = append(r.metrics, sample)
	r.mu.Unlock()
}

func (r *secProto_otelRecorder) dump() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	writeAttrs := func(attrs []otel.Attribute) {
		for _, a := range attrs {
			fmt.Fprintf(&b, " attr(%s=%v)", a.Key, a.Value())
		}
	}
	for _, s := range r.starts {
		fmt.Fprintf(&b, "start(op=%q fp=%q db=%q tbl=%q)", s.Operation, s.Fingerprint, s.Database, s.Table)
		writeAttrs(s.Attributes)
		b.WriteByte('\n')
	}
	for _, res := range r.results {
		fmt.Fprintf(&b, "result(status=%q msg=%q errType=%q errKind=%q)", res.Status, res.StatusMessage, res.ErrorType, res.ErrorKind)
		if res.Error != nil {
			fmt.Fprintf(&b, " err=%q", res.Error.Error())
		}
		writeAttrs(res.Attributes)
		b.WriteByte('\n')
	}
	for _, m := range r.metrics {
		fmt.Fprintf(&b, "metric(op=%q db=%q errType=%q)", m.Operation, m.Database, m.ErrorType)
		writeAttrs(m.Attributes)
		b.WriteByte('\n')
	}
	return b.String()
}

type secProto_syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *secProto_syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *secProto_syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func secProto_assertNoSecrets(t *testing.T, where string, err error, logOut, otelOut string, includeResponseText bool, secrets ...string) {
	t.Helper()
	var errText, respText, msgText string
	if err != nil {
		errText = err.Error()
		if ckErr, ok := ckom.AsClickHouseError(err); ok {
			respText = ckErr.ResponseText
			msgText = ckErr.Message
		}
	}
	channels := map[string]string{
		"err.Error()":          errText,
		"ckErr.Message":        msgText,
		"slog_output":          logOut,
		"otel_span_or_metrics": otelOut,
	}
	if includeResponseText {
		channels["ckErr.ResponseText"] = respText
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for label, haystack := range channels {
			if strings.Contains(haystack, secret) {
				t.Errorf("%s leaked secret %q in %s: %s", where, secret, label, haystack)
			}
		}
	}
}

func TestAdversarialSecProtoSecretAndCredentialLeakage(t *testing.T) {
	requireE2E(t)

	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			const (
				secretBasicPass = "RedTeam_BasicSecret_9182"
				secretBearer    = "RedTeam_BearerJWT_Secret_7731"
				secretHeaderKey = "RedTeam_HeaderKey_Secret_4412"
				secretAuthHdr   = "RedTeam_AuthHeader_Secret_4413"
				secretDSNPass   = "RedTeam_DSN_Secret_5544"
				secretQueryLit  = "RedTeam_QueryLiteral_Secret_6613"
				secretParamVal  = "RedTeam_ParamValue_Secret_6612"
			)

			t.Run("auth_basic_wrong_password_redacted", func(t *testing.T) {
				var logBuf secProto_syncBuffer
				rec := &secProto_otelRecorder{}
				cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
				cfg.Auth = ckom.Auth{
					Mode:     ckom.AuthBasic,
					Username: cfg.Auth.Username,
					Password: secretBasicPass,
				}
				logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
				client, err := ckom.Open(cfg)
				if err != nil {
					secProto_assertNoSecrets(t, "open", err, "", "", true, secretBasicPass)
					return
				}
				defer client.Close()
				_ = logger

				// Re-open with logger + otel plugin wired so failed queries emit full telemetry.
				client2 := openClient(t, cfg,
					ckom.WithLogger(logger),
					ckom.WithLogLevel(slog.LevelDebug),
					ckom.WithPlugins(otel.Plugin(rec, otel.WithMetrics(rec), otel.WithIncludeErrorDiagnostics(true))),
				)
				err = client2.Exec(ctx, "SELECT 1")
				if err == nil {
					t.Fatal("expected authentication error with wrong password")
				}
				secProto_assertNoSecrets(t, "auth_basic", err, logBuf.String(), rec.dump(), true, secretBasicPass)
			})

			if protocol == ckom.ProtocolHTTP {
				t.Run("auth_bearer_secret_redacted", func(t *testing.T) {
					var logBuf secProto_syncBuffer
					rec := &secProto_otelRecorder{}
					cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
					cfg.Auth = ckom.Auth{Mode: ckom.AuthBearer, BearerToken: secretBearer}
					logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
					c := openClient(t, cfg,
						ckom.WithLogger(logger),
						ckom.WithLogLevel(slog.LevelDebug),
						ckom.WithPlugins(otel.Plugin(rec, otel.WithMetrics(rec), otel.WithIncludeErrorDiagnostics(true))),
					)
					err := c.Exec(ctx, "SELECT 1")
					if err == nil {
						t.Fatal("expected invalid bearer token to fail")
					}
					secProto_assertNoSecrets(t, "auth_bearer", err, logBuf.String(), rec.dump(), true, secretBearer)
				})
			}

			t.Run("dsn_password_and_query_secret_not_leaked", func(t *testing.T) {
				scheme := "http"
				if protocol == ckom.ProtocolNative {
					scheme = "clickhouse"
				}
				dsn := fmt.Sprintf("%s://redteam_user:%s@127.0.0.1:1/default?password=%s", scheme, secretDSNPass, secretDSNPass)
				c, err := ckom.OpenDSN(dsn)
				if err != nil {
					secProto_assertNoSecrets(t, "open_dsn", err, "", "", true, secretDSNPass)
					return
				}
				defer c.Close()
				err = c.Exec(ctx, "SELECT 1")
				if err == nil {
					t.Fatal("expected unreachable DSN port 1 to fail")
				}
				secProto_assertNoSecrets(t, "unreachable_dsn", err, "", "", true, secretDSNPass)
			})

			t.Run("custom_headers_and_sql_secrets_not_leaked_in_errors_slog_otel", func(t *testing.T) {
				var logBuf secProto_syncBuffer
				rec := &secProto_otelRecorder{}
				logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

				cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
				hdrs := http.Header{
					"X-ClickHouse-Key": {secretHeaderKey},
					"Authorization":    {"Bearer " + secretAuthHdr},
					"X-RedTeam-Secret": {secretHeaderKey},
				}
				c := openClient(t, cfg,
					ckom.WithHeaders(hdrs),
					ckom.WithLogger(logger),
					ckom.WithLogLevel(slog.LevelDebug),
					ckom.WithPlugins(otel.Plugin(
						rec,
						otel.WithMetrics(rec),
						otel.WithIncludeStatement(false),
						otel.WithIncludeErrorDiagnostics(true),
					)),
				)

				execHdrs := http.Header{"X-Per-Query-Secret": {secretAuthHdr}}
				err := c.Exec(
					ctx,
					"SELECT '"+secretQueryLit+"', {tok:String} FROM nonexistent_redteam_table_888",
					ckom.WithExecHeaders(execHdrs),
					ckom.WithExecParams(map[string]any{"tok": secretParamVal}),
				)
				if err == nil {
					t.Fatal("expected query against nonexistent table to fail")
				}

				logStr := logBuf.String()
				otelStr := rec.dump()
				// Credential / header secrets must never leak anywhere.
				secProto_assertNoSecrets(t, "header_secrets", err, logStr, otelStr, true, secretHeaderKey, secretAuthHdr)
				// With default unsafe-statement logging disabled and otel IncludeStatement=false,
				// SQL literals and bound parameter values must NOT leak via logs, OTel diagnostics, or Error.Error().
				secProto_assertNoSecrets(t, "sql_and_param_secrets", err, logStr, otelStr, false, secretQueryLit, secretParamVal)
			})
		})
	}
}

func TestAdversarialSecProtoCRLFControlAndRoleParity(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()

		t.Run("crlf_nul_utf8_in_query_id_session_id_replica_tag", func(t *testing.T) {
			badTokens := []string{"x\r\nX-Evil: 1", "x\nfoo", "x\rfoo", "x\x00y", "x\xffy"}
			for _, bad := range badTokens {
				if err := client.Exec(ctx, "SELECT 1", ckom.WithQueryID(bad)); err == nil {
					t.Errorf("WithQueryID(%q) succeeded, want rejection", bad)
				}
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecSessionID(bad)); err == nil {
					t.Errorf("WithExecSessionID(%q) succeeded, want rejection", bad)
				}
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecReplicaTag(bad)); err == nil {
					t.Errorf("WithExecReplicaTag(%q) succeeded, want rejection", bad)
				}
			}
		})

		t.Run("crlf_nul_utf8_in_headers_and_settings", func(t *testing.T) {
			for _, bad := range []string{"val\r\nX-Evil: 1", "val\n", "val\r", "val\x00", "val\xff"} {
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecHeaders(http.Header{"X-Test": {bad}})); err == nil {
					t.Errorf("WithExecHeaders value %q succeeded, want error", bad)
				}
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecSettings(ckom.Settings{"custom_redteam": bad})); err == nil {
					t.Errorf("WithExecSettings string value %q succeeded, want control/UTF-8 error", bad)
				}
			}
			for _, badKey := range []string{"", "bad\r\nkey", "bad;key", "bad key", "bad\x00key"} {
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecSettings(ckom.Settings{badKey: 1})); err == nil {
					t.Errorf("WithExecSettings key %q succeeded, want error", badKey)
				}
			}
		})

		t.Run("crlf_and_injection_in_roles_application_quotakey", func(t *testing.T) {
			db := os.Getenv("CKOM_E2E_DATABASE")
			badControl := []string{"x\r\nX-Evil: 1", "x\n", "x\r", "x\x00", "x\xff"}
			for _, bad := range badControl {
				if c, err := ckom.Open(func() ckom.Config {
					cfg := baseConfig(protocol, db)
					cfg.Application = bad
					return cfg
				}()); err == nil {
					err = c.Exec(ctx, "SELECT 1")
					_ = c.Close()
					if err == nil {
						t.Errorf("Config.Application=%q executed without control/UTF-8 error", bad)
					}
				}
				if c, err := ckom.Open(func() ckom.Config {
					cfg := baseConfig(protocol, db)
					cfg.QuotaKey = bad
					return cfg
				}()); err == nil {
					err = c.Exec(ctx, "SELECT 1")
					_ = c.Close()
					if err == nil {
						t.Errorf("Config.QuotaKey=%q executed without control/UTF-8 error", bad)
					}
				}
			}
			for _, bad := range append(badControl, "x'; DROP TABLE users; --", "bad role", "x`y") {
				cfg := baseConfig(protocol, db)
				ckom.WithRoles(bad)(&cfg)
				if c, err := ckom.Open(cfg); err == nil {
					_ = c.Close()
					t.Errorf("WithRoles(%q) opened without validation error", bad)
				}
				if err := client.Exec(ctx, "SELECT 1", ckom.WithExecRoles(bad)); err == nil {
					t.Errorf("WithExecRoles(%q) executed without validation error", bad)
				}
			}
		})

		if analyst := os.Getenv("CKOM_E2E_ROLE_ANALYST"); analyst != "" {
			t.Run("with_roles_rbac_parity_http_and_native", func(t *testing.T) {
				db := os.Getenv("CKOM_E2E_DATABASE")
				// Open using the admin credentials from baseConfig, restricted ONLY via WithRoles(analyst).
				// Both HTTP and Native TCP must enforce the restricted role rather than silently dropping it!
				roledClient := openClient(t, baseConfig(protocol, db), ckom.WithRoles(analyst))

				var count uint64
				err := scanOne(ctx, roledClient, cksql.Raw("SELECT count() FROM system.query_log"), &count)
				if err == nil {
					t.Fatalf("protocol=%s WithRoles(%q) bypassed RBAC restriction and queried system.query_log (count=%d)", protocol, analyst, count)
				}
				errExec := scanOne(ctx, client, cksql.Raw("SELECT count() FROM system.query_log"), &count)
				_ = errExec
				if err2 := client.Exec(ctx, "SELECT count() FROM system.query_log", ckom.WithExecRoles(analyst)); err2 == nil {
					t.Fatalf("protocol=%s WithExecRoles(%q) bypassed RBAC restriction on system.query_log", protocol, analyst)
				}
			})
		}
	})
}

func TestAdversarialSecProtoSQLSmugglingBuildersAndSession(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx := t.Context()

		t.Run("raw_sql_dollar_quotes_comments_and_nul", func(t *testing.T) {
			okSQLs := []string{
				"SELECT $q$; DROP TABLE users; $q$",
				"SELECT /* outer /* inner ; DROP TABLE users; */ ; */ 1",
			}
			for _, sql := range okSQLs {
				rows, err := client.RawQuery(ctx, sql)
				if err != nil {
					t.Fatalf("valid single-statement %q failed: %v", sql, err)
				}
				_ = rows.Close()
			}

			badSQLs := []string{
				"SELECT $q$; DROP TABLE users; $q$; SELECT 2",
				"SELECT /* a */ */ 1; DROP TABLE users",
				"SELECT 1 -- c\r/*\n; DROP TABLE users; -- \n*/",
				"SELECT 1\x00; DROP TABLE users",
				"SELECT '\xff'",
			}
			for _, sql := range badSQLs {
				if _, err := cksql.ValidateSingleStatement(sql); err == nil {
					t.Errorf("cksql.ValidateSingleStatement(%q) succeeded, want rejection", sql)
				}
				if err := client.Exec(ctx, sql); err == nil {
					t.Errorf("client.Exec(%q) succeeded, want rejection", sql)
				}
			}
		})

		t.Run("cksql_format_digit_heredoc_and_placeholder_smuggling", func(t *testing.T) {
			// The lexer must find the placeholder even when the adjacent literals make the SQL invalid.
			frag := cksql.Format("SELECT 1$q$' $q$, ?", "safe_val")
			compiled, err := ckom.Select(cksql.Expr(frag, ckom.String())).ToSQL()
			if err != nil {
				t.Fatalf("compile digit-prefixed heredoc: %v", err)
			}
			if got := compiled.Params["orm_param1"]; got != "safe_val" {
				t.Errorf("orm_param1 = %v, want safe_val", got)
			}

			var n uint64
			var heredoc, param string
			frag = cksql.Format("SELECT 1,$q$' $q$, ?", "safe_val")
			if err := scanOne(ctx, client, frag, &n, &heredoc, &param); err != nil {
				t.Fatal(err)
			}
			if n != 1 || heredoc != "' " || param != "safe_val" {
				t.Errorf("heredoc after comma returned (%d, %q, %q), want (1, %q, %q)", n, heredoc, param, "' ", "safe_val")
			}
			frag = cksql.Format("SELECT 1+length($q$' $q$), ?", "safe_val")
			if err := scanOne(ctx, client, frag, &n, &param); err != nil {
				t.Fatal(err)
			}
			if n != 3 || param != "safe_val" {
				t.Errorf("heredoc in arithmetic expression returned (%d, %q), want (3, %q)", n, param, "safe_val")
			}
		})

		t.Run("builder_order_by_alias_table_insert_batch_ddl_injection", func(t *testing.T) {
			if _, err := ckom.From(usersTable.Table).
				Select(ckom.As(usersTable.ID, "id INTO OUTFILE '/tmp/pwn'")).
				ToSQL(); err == nil {
				t.Error("Select As with INTO OUTFILE compiled without error")
			}

			if _, err := ckom.From(usersTable.Table).
				OrderBy(ckom.Asc(ckom.RawExpr[int32](cksql.Identifier("id; DROP TABLE users")))).
				ToSQL(); err == nil {
				t.Error("OrderBy with semicolon identifier compiled without error")
			}

			badTbl := ckom.NewTableBuilder("users; DROP TABLE users", ckom.NewMergeTree()).Build()
			if _, err := ckom.From(badTbl).ToSQL(); err == nil {
				t.Error("From malicious table name compiled without error")
			}

			if err := ckom.Insert(usersTable.Table).
				Values(ckom.Value(ckom.Column("name`--", ckom.String()), "x")).
				Exec(ctx, client); err == nil {
				t.Error("Insert with backtick-comment column name succeeded")
			}

			if bw, err := ckom.Batch(ctx, client, usersTable.Table, ckom.Column("name; DROP TABLE users", ckom.String())); err == nil {
				_ = bw.Abort(ctx)
				t.Error("Batch with malicious column name succeeded")
			}

			badDDLTable := ckom.NewTableBuilder("bad`table\r\n", ckom.NewMergeTree())
			_ = ckom.AddColumn(badDDLTable, ckom.Column("col\x00", ckom.Int32()))
			schema := ckom.NewSchema()
			if err := schema.RegisterTable(badDDLTable.Build()); err == nil {
				if ddl, err := ckom.ExportDDL(schema, ckom.ExportOptions{}); err == nil {
					t.Errorf("ExportDDL succeeded on malicious table/column names: %s", ddl)
				}
			}
		})

		t.Run("empty_in_safe_and_session_temp_table_payload_roundtrip", func(t *testing.T) {
			emptyIDs, err := ckom.From(usersTable.Table).
				Where(ckom.In(usersTable.Name, []string{})).
				Select1(usersTable.ID).
				All(ctx, client)
			if err != nil {
				t.Fatalf("empty IN query failed: %v", err)
			}
			if len(emptyIDs) != 0 {
				t.Fatalf("empty IN returned %d rows, want 0", len(emptyIDs))
			}

			sessID := ckom.CreateSessionID()
			if strings.ContainsAny(sessID, "\r\n\x00; ") || len(sessID) < 8 {
				t.Fatalf("CreateSessionID() returned unsafe/weak session id: %q", sessID)
			}

			payload := "'; DROP TABLE users; -- $q$ /* /* */ */ \\"
			got, err := ckom.RunInSession(ctx, client, func(sctx context.Context, sess *ckom.Session) (string, error) {
				tb := ckom.NewTableBuilder(uniqueTempName("adv_sess"), ckom.NewMemory())
				idCol := ckom.AddColumn(tb, ckom.Column("id", ckom.Int32()))
				txtCol := ckom.AddColumn(tb, ckom.Column("txt", ckom.String()))
				tmp := tb.Build(ckom.TableOptions{Temporary: true})

				if err := sess.CreateTemporaryTable(sctx, tmp); err != nil {
					return "", err
				}
				if err := ckom.Insert(tmp).Values(
					ckom.Value(idCol, int32(1)),
					ckom.Value(txtCol, payload),
				).Exec(sctx, sess); err != nil {
					return "", err
				}
				bw, err := ckom.Batch(sctx, sess, tmp, idCol, txtCol)
				if err != nil {
					return "", err
				}
				if err := bw.AppendRow(int32(2), payload); err != nil {
					_ = bw.Abort(sctx)
					return "", err
				}
				if err := bw.Send(sctx); err != nil {
					return "", err
				}
				rows, err := ckom.From(tmp).
					Where(ckom.Eq(txtCol, payload)).
					Select1(txtCol).
					All(sctx, sess)
				if err != nil {
					return "", err
				}
				if len(rows) != 2 {
					return "", fmt.Errorf("got %d rows, want 2", len(rows))
				}
				return rows[0], nil
			}, ckom.WithSessionName(sessID))
			if err != nil {
				t.Fatalf("RunInSession payload round-trip failed: %v", err)
			}
			if got != payload {
				t.Fatalf("round-tripped payload = %q, want %q", got, payload)
			}
		})
	})

	_ = errors.New // keep errors package ready if assertions expand
}
