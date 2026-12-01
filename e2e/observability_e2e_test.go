//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/otel"
)

type obs_logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *obs_logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *obs_logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type obs_queryPlugin func(context.Context, ckom.QueryStart) ckom.QueryScope

func (p obs_queryPlugin) Start(ctx context.Context, start ckom.QueryStart) ckom.QueryScope {
	return p(ctx, start)
}

type obs_span func(otel.SpanResult)

func (s obs_span) TraceContext() ckom.TraceContext { return ckom.TraceContext{} }
func (s obs_span) Finish(result otel.SpanResult)   { s(result) }

type obs_exports struct {
	Starts  []otel.SpanStart
	Results []otel.SpanResult
	Metrics []otel.LatencySample
}

func (e *obs_exports) Start(ctx context.Context, start otel.SpanStart) (context.Context, otel.Span) {
	e.Starts = append(e.Starts, start)
	return ctx, obs_span(func(result otel.SpanResult) { e.Results = append(e.Results, result) })
}

func (e *obs_exports) ObserveQuery(_ context.Context, sample otel.LatencySample) {
	e.Metrics = append(e.Metrics, sample)
}

func TestObservabilityQueryLifecycle(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, _ *ckom.Client) {
		var logs obs_logBuffer
		var exports obs_exports
		var starts []ckom.QueryStart
		var ends []ckom.QueryEnd
		var lifecycle []string
		probe := obs_queryPlugin(func(_ context.Context, start ckom.QueryStart) ckom.QueryScope {
			starts = append(starts, start)
			lifecycle = append(lifecycle, "start")
			return ckom.QueryScope{Finish: func(end ckom.QueryEnd) {
				ends = append(ends, end)
				if end.ErrorKind != "" {
					lifecycle = append(lifecycle, "error")
					return
				}
				lifecycle = append(lifecycle, "finish")
			}}
		})
		client := openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")),
			ckom.WithPlugins(probe, ckom.NewSlogPlugin(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
				otel.Plugin(&exports, otel.WithMetrics(&exports), otel.WithIncludeStatement(true))),
			func(cfg *ckom.Config) { cfg.UnsafeIncludeStatement = true },
		)

		ctx := t.Context()
		const statement = "SELECT id FROM users WHERE id > 0 ORDER BY id LIMIT 2"
		successID, failureID := uniqueTempName("obs_success"), uniqueTempName("obs_failure")
		rows, err := client.QueryRaw(ctx, statement, ckom.WithQueryID(successID))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []int32
		for rows.Next() {
			var id int32
			if err := rows.ScanRow(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil || !slices.Equal(ids, []int32{1, 2}) {
			t.Fatalf("query rows = %v, error = %v", ids, err)
		}
		err = client.Exec(ctx, "SELECT * FROM "+uniqueTempName("obs_missing"), ckom.WithQueryID(failureID))
		server, ok := errors.AsType[*ckom.Error](err)
		if !ok || server.ClickHouseCode != 60 || server.QueryID != failureID || server.ExecutionState != ckom.ExecutionStateRejected {
			t.Fatalf("missing-table query returned %v", err)
		}

		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		err = client.Exec(ctx, "SELECT 1")
		closed, ok := errors.AsType[*ckom.Error](err)
		if !ok || closed.Kind != ckom.ErrorKindClientValidation || closed.ExecutionState != ckom.ExecutionStateNotSent ||
			!strings.Contains(closed.Error(), "client is closed") {
			t.Fatalf("closed client returned %v", err)
		}
		if !slices.Equal(lifecycle, []string{"start", "finish", "start", "error"}) {
			t.Fatalf("plugin lifecycle = %v", lifecycle)
		}
		for i, id := range []string{successID, failureID} {
			start, end := starts[i], ends[i]
			if start.QueryID != id || start.Operation != "SELECT" || start.Kind != string(protocol) ||
				start.Database != os.Getenv("CKOM_E2E_DATABASE") || start.ServerAddress == "" || start.ServerPort == 0 ||
				start.ExecutionID == "" || start.Fingerprint == "" || start.FingerprintHash == "" ||
				start.StartTime.IsZero() || end.Duration <= 0 {
				t.Fatalf("query %d start = %+v, end = %+v", i, start, end)
			}
		}
		if start, end := starts[0], ends[0]; start.UnsafeStatement != statement || start.Mode != "query" ||
			!end.HasRows || end.Rows != 2 || end.Statistics.RowsRead < 2 || end.Statistics.BytesRead == 0 {
			t.Fatalf("success start = %+v, end = %+v", start, end)
		}
		if end := ends[1]; end.ErrorKind != ckom.ErrorKindRequestFailed || end.ExecutionState != ckom.ExecutionStateRejected ||
			end.Error.ErrorType != "UNKNOWN_TABLE" || end.Error.StatusCode != "60" || end.UnsafeErr != nil {
			t.Fatalf("error end = %+v", end)
		}

		if len(exports.Starts) != 2 || len(exports.Results) != 2 || len(exports.Metrics) != 2 {
			t.Fatalf("export counts: starts=%d results=%d metrics=%d", len(exports.Starts), len(exports.Results), len(exports.Metrics))
		}
		for i, status := range []otel.SpanStatus{otel.StatusOK, otel.StatusError} {
			start, end, sample := exports.Starts[i], exports.Results[i], exports.Metrics[i]
			if start.Name != "clickhouse QUERY" || start.QueryID != starts[i].QueryID || start.Kind != string(protocol) ||
				!slices.Contains(start.Attributes, otel.StringAttr("db.system.name", "clickhouse")) ||
				end.Status != status || sample.Status != status || end.Duration != ends[i].Duration ||
				sample.Duration != end.Duration || sample.Statistics != end.Statistics {
				t.Fatalf("export %d: start=%+v result=%+v metric=%+v", i, start, end, sample)
			}
		}
		if !slices.Contains(exports.Starts[0].Attributes, otel.StringAttr("db.query.text", statement)) ||
			!slices.Contains(exports.Results[0].Attributes, otel.Int64Attr("db.response.returned_rows", 2)) ||
			exports.Results[1].ErrorType != "UNKNOWN_TABLE" || exports.Results[1].Error != nil {
			t.Fatalf("unexpected span metadata: %+v", exports)
		}

		log := logs.String()
		if strings.Count(log, "\n") != 4 || strings.Count(log, successID) != 2 || strings.Count(log, failureID) != 2 ||
			!strings.Contains(log, `"msg":"ClickHouse request started"`) ||
			!strings.Contains(log, `"msg":"ClickHouse request completed"`) ||
			!strings.Contains(log, `"msg":"ClickHouse request failed"`) ||
			!strings.Contains(log, `"rows":2`) || !strings.Contains(log, `"error_type":"UNKNOWN_TABLE"`) {
			t.Fatalf("unexpected lifecycle log: %s", log)
		}
	})
}

func TestObservabilitySEC005SecretExclusion(t *testing.T) {
	const (
		password = "CKOM_E2E_SEC005_PASSWORD_BE7D"
		secret   = "CKOM_E2E_SEC005_BOUND_SECRET_30FC"
	)
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, _ *ckom.Client) {
		var logs obs_logBuffer
		var exports obs_exports
		cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
		cfg.Plugins = []ckom.QueryPlugin{
			ckom.NewSlogPlugin(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
			otel.Plugin(&exports, otel.WithIncludeStatement(false), otel.WithMetrics(&exports)),
		}
		client := openClient(t, cfg)
		auth := cfg.Auth
		auth.Mode, auth.Password = ckom.AuthBasic, password
		rejected := openClient(t, cfg, ckom.WithAuth(auth))
		ctx := t.Context()

		err := rejected.Exec(ctx, "SELECT 1")
		authErr, ok := errors.AsType[*ckom.Error](err)
		if !ok || authErr.Kind != ckom.ErrorKindRequestFailed || authErr.ClickHouseCode != 516 {
			t.Fatalf("wrong password returned %v", err)
		}

		err = scanOne(ctx, client, cksql.Format("SELECT toUInt32(?)", secret), new(uint32))
		conversion, ok := errors.AsType[*ckom.Error](err)
		if !ok || conversion.Kind != ckom.ErrorKindRequestFailed ||
			conversion.ExecutionState != ckom.ExecutionStateRejected || conversion.ClickHouseCode == 0 {
			t.Fatalf("conversion did not reach the server: %v", err)
		}
		detail := conversion.ResponseText
		if protocol == ckom.ProtocolNative && conversion.Exception != nil {
			detail = conversion.Exception.Message
		}
		if !strings.Contains(detail, secret) {
			t.Fatal("conversion error hid the bound value from the caller's server diagnostics")
		}
		var got string
		if err := scanOne(ctx, client, cksql.Format("SELECT ? AS value", secret), &got); err != nil || got != secret {
			t.Fatal("bound-data control did not return the original value")
		}

		if len(exports.Starts) != 3 || len(exports.Results) != 3 || len(exports.Metrics) != 3 {
			t.Fatalf("export counts: starts=%d results=%d metrics=%d", len(exports.Starts), len(exports.Results), len(exports.Metrics))
		}
		for i, status := range []otel.SpanStatus{otel.StatusError, otel.StatusError, otel.StatusOK} {
			if result, sample := exports.Results[i], exports.Metrics[i]; result.Status != status ||
				sample.Status != status || result.StatusMessage != "" || result.Error != nil {
				t.Fatalf("unexpected status or raw diagnostics in export %d", i)
			}
			for _, attr := range exports.Starts[i].Attributes {
				if attr.Key == "db.statement" || attr.Key == "db.query.text" {
					t.Fatalf("export %d included statement text", i)
				}
			}
		}
		log := logs.String()
		if strings.Count(log, "\n") != 6 || strings.Count(log, "ClickHouse request failed") != 2 {
			t.Fatal("expected two logged failures and one logged success")
		}
		exported, err := json.Marshal(exports)
		if err != nil {
			t.Fatal(err)
		}
		basic := base64.StdEncoding.EncodeToString([]byte(auth.Username + ":" + password))
		for _, channel := range []struct{ name, data string }{{"slog", log}, {"traces and metrics", string(exported)}} {
			for i, marker := range []string{password, secret, basic, "basic "} {
				if strings.Contains(strings.ToLower(channel.data), strings.ToLower(marker)) {
					t.Errorf("%s exposed credential marker %d", channel.name, i)
				}
			}
		}
	})
}
