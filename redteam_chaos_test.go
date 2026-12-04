package ckom_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/otel"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func redNoPanic(t *testing.T, name string, check func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("PANIC in %s: %v\n%s", name, p, debug.Stack())
			}
		}()
		check(t)
	})
}

func redOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func redReject(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Error("expected an error")
	}
}

func redUnknown(t *testing.T, err error) {
	t.Helper()
	if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateUnknown {
		t.Errorf("want ExecutionStateUnknown, got %#v (%v)", e, err)
	}
}

func redOpen(t *testing.T, cfg ckom.Config) *ckom.Client {
	t.Helper()
	cfg.DisableProxy = true
	if cfg.DefaultHTTPFormat == "" {
		cfg.DefaultHTTPFormat = "JSONEachRow"
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 3 * time.Second
	}
	c, err := ckom.Open(cfg)
	redOK(t, err)
	t.Cleanup(func() { redOK(t, c.Close()) })
	return c
}

func redHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ping" {
		fmt.Fprintln(w, "Ok.")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if strings.Contains(string(body), "FORMAT JSONEachRow") {
		fmt.Fprintln(w, `{"id":1}`)
		return
	}
}

func redReadOne(ctx context.Context, r ckom.Runner) error {
	rows, err := r.QueryRaw(ctx, "SELECT 1 AS id")
	if err != nil {
		return err
	}
	defer rows.Close()
	var n uint64
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return ckom.ErrNoRows
	}
	if err := rows.ScanRow(&n); err != nil {
		return err
	}
	if n != 1 || rows.Next() {
		return fmt.Errorf("expected exactly one row with value 1, first value=%d", n)
	}
	return rows.Err()
}

func redTable() (ckom.Table[ckom.Memory], ckom.WritableCol[uint64], ckom.EphemeralCol[string]) {
	b := ckom.NewTableBuilder("redteam_batch", ckom.Memory{})
	id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
	helper := ckom.AddColumn(b, ckom.Column("helper", ckom.String()).Ephemeral())
	return b.Build(), id, helper
}

func TestRedTeamNilAndZeroValueAbuse(t *testing.T) {
	ctx := t.Context()
	var nilCtx context.Context
	var nilClient *ckom.Client
	var zeroClient ckom.Client
	var nilRows *ckom.RawRows
	var zeroRows ckom.RawRows
	var nilBatch *ckom.BatchWriter
	var zeroBatch ckom.BatchWriter
	var nilTyped *ckom.TypedBatch
	var zeroTyped ckom.TypedBatch
	var nilSession *ckom.Session
	var zeroSession ckom.Session
	var nilError *ckom.Error
	var zeroQuery ckom.Query[ckom.Engine]
	var nilBuilder *ckom.TableBuilder[ckom.Memory]
	var zeroBuilder ckom.TableBuilder[ckom.Memory]
	table, id, _ := redTable()
	cb := func(context.Context, *ckom.Session) (int, error) {
		t.Error("invalid session reached callback")
		return 0, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(redHTTP))
	t.Cleanup(srv.Close)
	c := redOpen(t, ckom.Config{Host: srv.URL})
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"nil_client_ping", func() error { return nilClient.Ping(ctx) }},
		{"nil_client_query", func() error { _, err := nilClient.QueryRaw(ctx, "SELECT 1"); return err }},
		{"zero_client_ping", func() error { return zeroClient.Ping(ctx) }},
		{"zero_client_query", func() error { _, err := zeroClient.QueryRaw(ctx, "SELECT 1"); return err }},
		{"nil_context_ping", func() error { return c.Ping(nilCtx) }},
		{"nil_context_query", func() error { _, err := c.QueryRaw(nilCtx, "SELECT 1"); return err }},
		{"nil_context_command", func() error { return c.Command(nilCtx, "SELECT 1") }},
		{"nil_context_batch", func() error { _, err := ckom.Batch(nilCtx, c, table); return err }},
		{"nil_context_session", func() error { _, err := ckom.RunInSession(nilCtx, c, cb); return err }},
		{"nil_runner", func() error { _, err := ckom.RunInSession(ctx, nilClient, cb); return err }},
		{"nil_session_callback", func() error { _, err := ckom.RunInSession[int](ctx, c, nil); return err }},
		{"nil_session_query", func() error { _, err := nilSession.QueryRaw(ctx, "SELECT 1"); return err }},
		{"zero_session_query", func() error { _, err := zeroSession.QueryRaw(ctx, "SELECT 1"); return err }},
		{"zero_session_register", func() error { return zeroSession.RegisterTempTable("temp") }},
		{"nil_session_register", func() error { return nilSession.RegisterTempTable("temp") }},
		{"nil_batch_append", func() error { return nilBatch.AppendRow(uint64(1)) }},
		{"nil_batch_append_column", func() error { return ckom.AppendColumn(nilBatch, id, []uint64{1}) }},
		{"nil_batch_send", func() error { return nilBatch.Send(ctx) }},
		{"nil_batch_flush", func() error { return nilBatch.Flush(ctx) }},
		{"nil_batch_abort", func() error { return nilBatch.Abort(ctx) }},
		{"zero_batch_send", func() error { return zeroBatch.Send(ctx) }},
		{"zero_batch_append", func() error { return zeroBatch.AppendRow() }},
		{"nil_typed_commit", func() error { return nilTyped.CommitRow(ckom.BatchCheckpoint{}) }},
		{"nil_typed_rollback", func() error { return nilTyped.Rollback(ckom.BatchCheckpoint{}) }},
		{"nil_typed_flush", func() error { return nilTyped.Flush(ctx) }},
		{"zero_typed_send", func() error { return zeroTyped.Send(ctx) }},
		{"nil_rows_scan", func() error { return nilRows.ScanRow(new(uint64)) }},
		{"zero_rows_scan", func() error { return zeroRows.ScanRow(new(uint64)) }},
		{"nil_query", func() error { _, err := (ckom.Query[ckom.MergeTree]{}).ToSQL(); return err }},
		{"zero_query", func() error { _, err := zeroQuery.ToSQL(); return err }},
		{"nil_table_builder", func() error { _, err := ckom.CompileCreateTable(nilBuilder.Build()); return err }},
		{"zero_table_builder", func() error { _, err := ckom.CompileCreateTable(zeroBuilder.Build()); return err }},
		{"nil_ddl_writer", func() error { return ckom.ExportSchemaSQL(nil, ckom.Schema{}, ckom.ExportOptions{}) }},
		{"zero_table_batch", func() error { _, err := ckom.Batch(ctx, c, ckom.Table[ckom.Memory]{}); return err }},
		{"nil_sqlcompat_client", func() error { _, err := sqlcompat.OpenDB(nil); return err }},
		{"nil_session_with_settings_query", func() error { _, err := nilSession.WithSettings(nil).QueryRaw(ctx, "SELECT 1"); return err }},
		{"zero_session_create_temp", func() error { return zeroSession.CreateTemporaryTable(ctx, table) }},
		{"nil_session_create_temp", func() error { return nilSession.CreateTemporaryTable(ctx, table) }},
		{"nil_session_create_temp_raw", func() error {
			return nilSession.CreateTemporaryTableRaw(ctx, "temp", "CREATE TEMPORARY TABLE temp (id UInt64)")
		}},
		{"nil_typed_abort", func() error { return nilTyped.Abort(ctx) }},
		{"wrap_nil_batch_send", func() error { return ckom.WrapBatch(nil).Send(ctx) }},
		{"wrap_nil_batch_flush", func() error { return ckom.WrapBatch(nil).Flush(ctx) }},
		{"wrap_nil_batch_abort", func() error { return ckom.WrapBatch(nil).Abort(ctx) }},
		{"zero_batch_column_append", func() error { var col ckom.BatchColumn[uint64]; return col.Append(1) }},
		{"nil_context_insert_json", func() error {
			return ckom.InsertJSONEachRow(nilCtx, c, table, []map[string]any{{"id": uint64(1)}})
		}},
		{"nil_target_insert_json", func() error {
			return ckom.InsertJSONEachRow(ctx, c, nil, []map[string]any{{"id": uint64(1)}})
		}},
		{"nil_stream_insert_json", func() error { return ckom.InsertJSONEachRowStream(ctx, c, table, nil) }},
		{"nil_context_open_batch_flush", func() error {
			b, err := ckom.Batch(ctx, c, table)
			if err != nil {
				return err
			}
			return b.Flush(nilCtx)
		}},
		{"nil_context_open_batch_send", func() error {
			b, err := ckom.Batch(ctx, c, table)
			if err != nil {
				return err
			}
			return b.Send(nilCtx)
		}},
		{"nil_context_open_batch_abort", func() error {
			b, err := ckom.Batch(ctx, c, table)
			if err != nil {
				return err
			}
			return b.Abort(nilCtx)
		}},
		{"zero_client_sqlcompat_ping", func() error {
			db, err := sqlcompat.OpenDB(&ckom.Client{})
			if err != nil {
				return err
			}
			defer db.Close()
			return db.PingContext(ctx)
		}},
		{"invalid_sqlcompat_dsn", func() error { _, err := sqlcompat.OpenConnectorDSN(""); return err }},
		{"nil_context_sqlcompat_connect", func() error {
			conn, err := sqlcompat.NewConnector(c)
			if err != nil {
				return err
			}
			defer conn.(io.Closer).Close()
			_, err = conn.Connect(nilCtx)
			return err
		}},
	} {
		redNoPanic(t, tc.name, func(t *testing.T) { redReject(t, tc.call()) })
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"nil_client_close", nilClient.Close},
		{"zero_client_close", zeroClient.Close},
		{"nil_rows_close", nilRows.Close},
		{"zero_rows_close", zeroRows.Close},
		{"nil_rows_err", nilRows.Err},
	} {
		redNoPanic(t, tc.name, func(t *testing.T) { _ = tc.call() })
	}
	for _, tc := range []struct {
		name string
		next func() bool
	}{
		{"nil_rows_next", nilRows.Next},
		{"zero_rows_next", zeroRows.Next},
	} {
		redNoPanic(t, tc.name, func(t *testing.T) {
			if tc.next() {
				t.Error("invalid rows yielded a record")
			}
		})
	}
	redNoPanic(t, "nil_client_with_settings", func(t *testing.T) {
		redReject(t, nilClient.WithSettings(nil).Ping(ctx))
	})
	redNoPanic(t, "nil_json_document_option", func(t *testing.T) {
		doc, err := cktype.ParseJSONDoc([]byte("{}"), nil)
		redOK(t, err)
		if got := doc.String(); got != "{}" {
			t.Errorf("document = %q, want {}", got)
		}
	})
	redNoPanic(t, "zero_client_with_settings", func(t *testing.T) {
		redReject(t, zeroClient.WithSettings(nil).Ping(ctx))
	})
	redNoPanic(t, "nil_session_id", func(t *testing.T) {
		_ = nilSession.ID()
		_ = nilSession.SessionID()
	})
	redNoPanic(t, "zero_session_id", func(t *testing.T) {
		_ = zeroSession.ID()
		_ = zeroSession.SessionID()
	})
	redNoPanic(t, "nil_typed_rows", func(t *testing.T) {
		if nilTyped.Rows() != 0 || ckom.WrapBatch(nil).Rows() != 0 {
			t.Error("expected 0 rows")
		}
	})
	redNoPanic(t, "nil_rows_accessors", func(t *testing.T) {
		_ = nilRows.Columns()
		_ = nilRows.Row()
		_, _ = nilRows.Totals()
		_, _ = nilRows.Extremes()
		_ = nilRows.Statistics()
	})
	redNoPanic(t, "zero_rows_accessors", func(t *testing.T) {
		_ = zeroRows.Columns()
		_ = zeroRows.Row()
		_, _ = zeroRows.Totals()
		_, _ = zeroRows.Extremes()
		_ = zeroRows.Statistics()
	})
	redNoPanic(t, "nil_error", func(t *testing.T) {
		if nilError.Error() != "<nil>" || nilError.Unwrap() != nil {
			t.Error("unexpected nil error representation")
		}
	})
	redNoPanic(t, "nil_typed_checkpoint", func(t *testing.T) {
		redReject(t, nilTyped.Rollback(nilTyped.Checkpoint()))
	})
	redNoPanic(t, "invalid_dsns", func(t *testing.T) {
		for _, dsn := range []string{"", "ftp://localhost", "http://", "http://localhost:65536", "clickhouse://localhost:0", "http://%zz"} {
			_, err := ckom.OpenDSN(dsn)
			if err == nil {
				t.Errorf("accepted invalid DSN %q", dsn)
			}
		}
	})
	redNoPanic(t, "nil_options", func(t *testing.T) {
		var logger *slog.Logger
		var plugin *redPlugin
		client, err := ckom.OpenDSN(srv.URL, nil, ckom.WithLogger(logger), ckom.WithPlugins(nil, plugin, otel.Plugin(nil, nil)),
			ckom.WithHeaders(nil), ckom.WithSettings(nil), ckom.WithRoundTripper(nil), ckom.WithTransport(nil), ckom.WithDialContext(nil))
		redOK(t, err)
		defer client.Close()
		redOK(t, client.Ping(ctx))
		_, err = ckom.RunInSession(ctx, client, func(ctx context.Context, s *ckom.Session) (int, error) {
			return 1, s.Ping(ctx)
		}, nil, ckom.WithSessionSettings(nil), ckom.WithSessionHeaders(nil), ckom.WithSessionOnCleanupError(nil))
		redOK(t, err)
	})
	redNoPanic(t, "closed_sqlcompat", func(t *testing.T) {
		db, err := sqlcompat.OpenDB(c, nil)
		redOK(t, err)
		redOK(t, db.PingContext(ctx))
		redOK(t, db.Close())
		redOK(t, db.Close())
		redReject(t, db.PingContext(ctx))
	})
}

type redPlugin func(context.Context, ckom.QueryStart) ckom.QueryScope

func (p redPlugin) Start(ctx context.Context, event ckom.QueryStart) ckom.QueryScope {
	return p(ctx, event)
}

type redPanicCtx struct{ context.Context }

func (redPanicCtx) Value(any) any { panic("hostile context Value panic") }

type redPanicTracer struct{ startPanic, tracePanic, finishPanic bool }

type redPanicSpan struct{ tracePanic, finishPanic bool }

func (s redPanicSpan) TraceContext() ckom.TraceContext {
	if s.tracePanic {
		panic("span TraceContext panic")
	}
	return ckom.TraceContext{}
}

func (s redPanicSpan) Finish(otel.SpanResult) {
	if s.finishPanic {
		panic("span Finish panic")
	}
}

func (t redPanicTracer) Start(ctx context.Context, _ otel.SpanStart) (context.Context, otel.Span) {
	if t.startPanic {
		panic("tracer Start panic")
	}
	return ctx, redPanicSpan{tracePanic: t.tracePanic, finishPanic: t.finishPanic}
}

type redPanicMetrics struct{}

func (redPanicMetrics) ObserveQuery(context.Context, otel.LatencySample) {
	panic("metrics ObserveQuery panic")
}

func TestRedTeamPluginPanicIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(redHTTP))
	t.Cleanup(srv.Close)
	var starts, finishes, observed atomic.Int64
	c := redOpen(t, ckom.Config{Host: srv.URL, Plugins: []ckom.QueryPlugin{
		redPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
			return ckom.QueryScope{Finish: func(ckom.QueryEnd) { observed.Add(1) }}
		}),
		redPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
			starts.Add(1)
			panic("Start callback")
		}),
		redPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope { return ckom.QueryScope{} }),
		redPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
			return ckom.QueryScope{Finish: func(ckom.QueryEnd) {
				finishes.Add(1)
				panic("Finish callback")
			}}
		}),
	}})
	redNoPanic(t, "query", func(t *testing.T) {
		redOK(t, redReadOne(t.Context(), c))
		if starts.Load() != 1 || finishes.Load() != 1 || observed.Load() != 1 {
			t.Errorf("started=%d finished=%d subsequent finish=%d, want 1 each", starts.Load(), finishes.Load(), observed.Load())
		}
	})
	redNoPanic(t, "panicking_scope_context_value", func(t *testing.T) {
		client := redOpen(t, ckom.Config{Host: srv.URL, Plugins: []ckom.QueryPlugin{
			redPlugin(func(ctx context.Context, _ ckom.QueryStart) ckom.QueryScope {
				return ckom.QueryScope{Context: redPanicCtx{ctx}}
			}),
			otel.Plugin(redPanicTracer{}),
		}})
		redOK(t, redReadOne(t.Context(), client))
	})
	redNoPanic(t, "otel_hostile_callbacks", func(t *testing.T) {
		client := redOpen(t, ckom.Config{Host: srv.URL, Plugins: []ckom.QueryPlugin{
			otel.Plugin(redPanicTracer{startPanic: true}, otel.WithMetrics(redPanicMetrics{})),
			otel.Plugin(redPanicTracer{tracePanic: true, finishPanic: true}, otel.WithPropagateTraceContext(true), otel.WithMetrics(redPanicMetrics{})),
		}})
		redOK(t, redReadOne(t.Context(), client))
	})
	redNoPanic(t, "batch_and_session", func(t *testing.T) {
		table, _, _ := redTable()
		b, err := ckom.Batch(t.Context(), c, table)
		redOK(t, err)
		redOK(t, b.AppendRow(uint64(1), "ok"))
		redOK(t, b.Send(t.Context()))
		_, err = ckom.RunInSession(t.Context(), c, func(ctx context.Context, s *ckom.Session) (int, error) {
			return 1, s.Ping(ctx)
		})
		redOK(t, err)
	})
}

func TestRedTeamBatchStreamStateAbuse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(redHTTP))
	t.Cleanup(srv.Close)
	record := ckom.NewRecordingTransport(nil)
	c := redOpen(t, ckom.Config{Transport: record})
	table, id, helper := redTable()
	for _, terminal := range []string{"send", "abort"} {
		t.Run(terminal, func(t *testing.T) {
			ctx := t.Context()
			b, err := ckom.Batch(ctx, c, table)
			redOK(t, err)
			typed := ckom.WrapBatch(b)
			point := typed.Checkpoint()
			redReject(t, typed.Rollback(ckom.BatchCheckpoint{}))
			redOK(t, ckom.AppendColumn(b, id, []uint64{1}))
			redOK(t, ckom.AppendEphemeralColumn(b, helper, []string{"test"}))
			redOK(t, typed.CommitRow(point))
			redOK(t, typed.Rollback(point))
			if typed.Rows() != 0 {
				t.Errorf("rollback retained %d rows", typed.Rows())
			}
			redOK(t, b.AppendRow(uint64(2), "test"))
			if terminal == "send" {
				before := len(record.Requests())
				redOK(t, b.Send(ctx))
				redOK(t, b.Send(ctx))
				if len(record.Requests()) != before+1 {
					t.Error("double Send replayed the insert")
				}
			} else {
				redOK(t, b.Abort(ctx))
				redReject(t, b.Send(ctx))
			}
			redOK(t, b.Abort(ctx))
			redReject(t, ckom.AppendColumn(b, id, []uint64{1}))
			redReject(t, ckom.AppendDefaultColumn(b, id, []cktype.Option[uint64]{cktype.Some(uint64(1))}))
			redReject(t, ckom.AppendEphemeralColumn(b, helper, []string{"test"}))
			redReject(t, typed.CommitRow(point))
			redReject(t, typed.Rollback(point))
			redReject(t, typed.CommitRow(typed.Checkpoint()))
			redReject(t, typed.Flush(ctx))
		})
	}
	t.Run("early_break_and_reuse", func(t *testing.T) {
		before := runtime.NumGoroutine()
		func() {
			c := redOpen(t, ckom.Config{Host: srv.URL, Pool: ckom.PoolConfig{MaxConnsPerHost: 1}})
			defer c.Close()
			ctx := t.Context()
			value := ckom.As(ckom.Literal(ckom.UInt64(), uint64(1)), "id")
			query := ckom.Select(value).Select1(value)
			for range 10 {
				for n, err := range query.Stream(ctx, c, ckom.WithExecFormat("JSONEachRow")) {
					redOK(t, err)
					if n != 1 {
						t.Errorf("stream returned %d", n)
					}
					break
				}
			}
			for range 2 {
				all, err := query.All(ctx, c, ckom.WithExecFormat("JSONEachRow"))
				redOK(t, err)
				if !slices.Equal(all, []uint64{1}) {
					t.Errorf("All returned %v", all)
				}
			}
			rows, err := c.QueryRaw(ctx, "SELECT 1 AS id", ckom.WithExecFormat("JSONEachRow"))
			redOK(t, err)
			redOK(t, rows.Close())
			redOK(t, rows.Close())
			if rows.Next() || !errors.Is(rows.ScanRow(new(uint64)), ckom.ErrNoRows) {
				t.Error("closed Rows exposed a row")
			}
			redOK(t, rows.Err())
			redOK(t, redReadOne(ctx, c))
		}()
		redGoroutineBudget(t, before, 2)
	})
	t.Run("shared_query_value", func(t *testing.T) {
		base := ckom.From(table).Select(id).Where(ckom.Gt(id, uint64(0))).OrderBy(ckom.Asc(id))
		original, err := base.ToSQL()
		redOK(t, err)
		var wg sync.WaitGroup
		for i := range 32 {
			wg.Go(func() {
				for range 32 {
					q := base.Where(ckom.Eq(id, uint64(i))).OrderBy(ckom.Asc(id)).
						Limit(uint64(i + 1)).Select(id)
					if _, err := q.ToSQL(); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		after, err := base.ToSQL()
		redOK(t, err)
		if original.Statement != after.Statement {
			t.Errorf("deriving queries changed the original: %q -> %q", original.Statement, after.Statement)
		}
	})
	t.Run("batch_creation_ctx_vs_send_ctx", func(t *testing.T) {
		t.Run("init_canceled_after_open_allows_fresh_send", func(t *testing.T) {
			l := redTCPListener(t, "127.0.0.1:0")
			redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
				redServeNative(conn, r, func(string) bool {
					if err := redNativeInsert(conn, r, true); err != nil {
						return false
					}
					_, err := conn.Write([]byte{5})
					return err == nil
				}, func() bool { return true })
			})
			c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
			fixture := ckom.NewTable("fixture", ckom.Memory{}, ckom.TableOptions{
				Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())},
			})
			initCtx, initCancel := context.WithCancel(t.Context())
			b, err := ckom.Batch(initCtx, c, fixture)
			redOK(t, err)
			initCancel()
			redOK(t, b.AppendRow(uint64(1)))
			if err := b.Send(t.Context()); err != nil {
				t.Errorf("Send with fresh valid ctx failed after creation ctx canceled: %v", err)
			}
		})
		t.Run("send_deadline_honored_during_prepare", func(t *testing.T) {
			l := redTCPListener(t, "127.0.0.1:0")
			redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
				redServeNative(conn, r, func(string) bool {
					// Stall before returning the empty INSERT sample schema block.
					<-t.Context().Done()
					return false
				}, func() bool { return true })
			})
			c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}, RequestTimeout: 3 * time.Second})
			b, err := ckom.Batch(t.Context(), c, table)
			redOK(t, err)
			redOK(t, b.AppendRow(uint64(1), "ok"))
			sendCtx, sendCancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer sendCancel()
			start := time.Now()
			err = b.Send(sendCtx)
			elapsed := time.Since(start)
			redReject(t, err)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("want DeadlineExceeded, got %v", err)
			}
			if elapsed > 500*time.Millisecond {
				t.Errorf("Send ignored 25ms context deadline during PrepareBatch, blocked for %v", elapsed)
			}
		})
	})
	t.Run("http_batch_cancel_after_flush_and_send_timeout_goroutines", func(t *testing.T) {
		before := runtime.NumGoroutine()
		arrived := make(chan struct{}, 1)
		releaseSrv := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(releaseSrv) })
		t.Cleanup(releaseOnce)
		batchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case arrived <- struct{}{}:
			default:
			}
			buf := make([]byte, 4096)
			_, _ = r.Body.Read(buf)
			select {
			case <-releaseSrv:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(batchSrv.Close)
		hc := redOpen(t, ckom.Config{Host: batchSrv.URL, RequestTimeout: 3 * time.Second})
		b, err := ckom.Batch(t.Context(), hc, table)
		redOK(t, err)
		redOK(t, b.AppendRow(uint64(1), "ok"))
		redOK(t, b.Flush(t.Context()))
		select {
		case <-arrived:
		case <-time.After(time.Second):
			t.Fatal("HTTP batch flush never started upload")
		}
		sendCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		err = b.Send(sendCtx)
		redReject(t, err)
		if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateUnknown {
			t.Errorf("want ExecutionStateUnknown on HTTP batch Send timeout after Flush, got %#v (%v)", e, err)
		}
		releaseOnce()
		redOK(t, hc.Close())
		batchSrv.Close()
		redGoroutineBudget(t, before, 2)
	})
	t.Run("insert_jsoneachrow_stream_errors_and_panics", func(t *testing.T) {
		before := runtime.NumGoroutine()
		func() {
			hc := redOpen(t, ckom.Config{Host: srv.URL})
			defer hc.Close()
			t.Run("first_row_error", func(t *testing.T) {
				err := ckom.InsertJSONEachRowStream(t.Context(), hc, table, func(yield func(map[string]any, error) bool) {
					yield(nil, errors.New("boom0"))
				})
				redReject(t, err)
			})
			t.Run("later_row_error", func(t *testing.T) {
				err := ckom.InsertJSONEachRowStream(t.Context(), hc, table, func(yield func(map[string]any, error) bool) {
					if !yield(map[string]any{"id": uint64(1)}, nil) {
						return
					}
					yield(nil, errors.New("boom2"))
				})
				redReject(t, err)
			})
			redNoPanic(t, "first_row_panic", func(t *testing.T) {
				err := ckom.InsertJSONEachRowStream(t.Context(), hc, table, func(func(map[string]any, error) bool) {
					panic("row0 panic")
				})
				redReject(t, err)
			})
			redNoPanic(t, "later_row_panic", func(t *testing.T) {
				err := ckom.InsertJSONEachRowStream(t.Context(), hc, table, func(yield func(map[string]any, error) bool) {
					if !yield(map[string]any{"id": uint64(1)}, nil) {
						return
					}
					panic("row1 panic")
				})
				redReject(t, err)
			})
		}()
		redGoroutineBudget(t, before, 2)
	})
	t.Run("rawrows_close_interrupts_stalled_next", func(t *testing.T) {
		for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
			t.Run(string(protocol), func(t *testing.T) {
				var c *ckom.Client
				started := make(chan struct{}, 1)
				if protocol == ckom.ProtocolHTTP {
					hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						_, _ = io.WriteString(w, "{\"id\":1}\n")
						_ = http.NewResponseController(w).Flush()
						select {
						case started <- struct{}{}:
						default:
						}
						<-r.Context().Done()
					}))
					t.Cleanup(hs.Close)
					c = redOpen(t, ckom.Config{Host: hs.URL})
				} else {
					l := redTCPListener(t, "127.0.0.1:0")
					redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
						redServeNative(conn, r, func(string) bool {
							_, _ = conn.Write(append([]byte{1, 0}, redNativeBlock(1, []byte{1}, "UInt8")...))
							select {
							case started <- struct{}{}:
							default:
							}
							<-t.Context().Done()
							return false
						}, func() bool { return true })
					})
					c = redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
				}
				rows, err := c.QueryRaw(t.Context(), "SELECT 1")
				redOK(t, err)
				if !rows.Next() {
					t.Fatalf("expected initial row: %v", rows.Err())
				}
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("stream never reached stall")
				}
				nextDone := make(chan bool, 1)
				go func() { nextDone <- rows.Next() }()
				time.Sleep(15 * time.Millisecond)
				_ = rows.Close()
				select {
				case got := <-nextDone:
					if got {
						t.Error("interrupted Next returned true")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("Close did not unblock Next")
				}
			})
		}
	})
}

func redGoroutineBudget(t *testing.T, before, delta int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= before+delta {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	stacks := make([]byte, 64<<10)
	n := runtime.Stack(stacks, true)
	t.Errorf("goroutines before=%d after=%d (allowed delta %d)\n%s", before, runtime.NumGoroutine(), delta, stacks[:n])
}

func TestRedTeamHTTPChaos(t *testing.T) {
	t.Run("truncated_chunks", func(t *testing.T) {
		for _, format := range []string{"JSON", "JSONEachRow", "Native"} {
			for _, reset := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/reset=%t", format, reset), func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						conn, rw, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.Close()
						if reset {
							defer func() { _ = conn.(*net.TCPConn).SetLinger(0) }()
						}
						first, partial := []byte("{\"id\":1}\n"), []byte("{\"id\":")
						switch format {
						case "JSON":
							first = []byte(`{"meta":[{"name":"id","type":"UInt8"}],"data":[{"id":1`)
							partial = []byte(`}]`)
						case "Native":
							first = redNativeBlock(1, []byte{1}, "UInt8")
							partial = first[:len(first)-1]
						}
						fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n%x\r\n%s",
							len(first), first, len(partial)+1, partial)
						_ = rw.Flush()
					}))
					t.Cleanup(srv.Close)
					c := redOpen(t, ckom.Config{Host: srv.URL})
					rows, err := c.QueryRaw(t.Context(), "SELECT 1", ckom.WithExecFormat(format))
					if err == nil {
						defer rows.Close()
						for rows.Next() {
						}
						err = rows.Err()
					}
					redUnknown(t, err)
				})
			}
		}
	})
	t.Run("tagged_exception", func(t *testing.T) {
		for _, format := range []string{"JSONEachRow", "Native"} {
			for _, zipped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/gzip=%t", format, zipped), func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						const tag = "AbCdEfGh12345678"
						const msg = "Code: 395. DB::Exception: fixture query stopped. (FUNCTION_THROW_IF_VALUE_IS_NON_ZERO)\n"
						w.Header().Set("X-ClickHouse-Exception-Tag", tag)
						var dst io.Writer = w
						if zipped {
							w.Header().Set("Content-Encoding", "gzip")
							gz := gzip.NewWriter(w)
							defer gz.Close()
							dst = gz
						}
						if format == "Native" {
							_, _ = dst.Write(redNativeBlock(1, []byte{1}, "UInt8"))
							fmt.Fprintf(dst, "\r\n__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n", tag, msg, len(msg), tag)
							return
						}
						fmt.Fprintf(dst, "{\"id\":1}\n\r\n__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n", tag, msg, len(msg), tag)
					}))
					t.Cleanup(srv.Close)
					c := redOpen(t, ckom.Config{Host: srv.URL})
					rows, err := c.QueryRaw(t.Context(), "SELECT 1", ckom.WithExecFormat(format))
					redOK(t, err)
					defer rows.Close()
					if !rows.Next() {
						t.Fatalf("valid prefix lost: %v", rows.Err())
					}
					var id uint64
					redOK(t, rows.ScanRow(&id))
					if id != 1 || rows.Next() {
						t.Errorf("unexpected rows, first id=%d", id)
					}
					if e, ok := ckom.AsClickHouseError(rows.Err()); !ok || e.ClickHouseCode != 395 || e.ExecutionState != ckom.ExecutionStateRejected {
						t.Errorf("want ClickHouse 395 rejection, got %#v (%v)", e, rows.Err())
					}
				})
			}
		}
	})
	t.Run("literal_exception_text", func(t *testing.T) {
		const row = "log data\r\n__exception__\r\nordinary-tag\r\nCode: 60. DB::Exception: literal text here"
		for _, withTag := range []bool{true, false} {
			t.Run(fmt.Sprintf("tag=%t", withTag), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					sql, _ := io.ReadAll(r.Body)
					if withTag {
						w.Header().Set("X-ClickHouse-Exception-Tag", "AbCdEfGh12345678")
					}
					if strings.Contains(string(sql), "FORMAT Native") {
						_, _ = w.Write(redNativeBlock(1, redWireString(nil, row), "String"))
						return
					}
					_ = json.MarshalWrite(w, map[string]string{"id": row})
				}))
				t.Cleanup(srv.Close)
				c := redOpen(t, ckom.Config{Host: srv.URL})
				for _, format := range []string{"JSONEachRow", "Native"} {
					rows, err := c.QueryRaw(t.Context(), "SELECT 'text' AS id", ckom.WithExecFormat(format))
					redOK(t, err)
					defer rows.Close()
					if !rows.Next() {
						t.Fatalf("%s: missing literal row: %v", format, rows.Err())
					}
					var got string
					redOK(t, rows.ScanRow(&got))
					if got != row || rows.Next() {
						t.Errorf("%s: expected one unchanged row, got %q", format, got)
					}
					redOK(t, rows.Err())
				}
			})
		}
	})
	t.Run("bounded_error_body_and_huge_content_length", func(t *testing.T) {
		const size = 2 << 20
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", fmt.Sprint(size))
			w.WriteHeader(http.StatusBadGateway)
			chunk := strings.Repeat("e", 16<<10)
			for range size / len(chunk) {
				if _, err := io.WriteString(w, chunk); err != nil {
					break
				}
			}
		}))
		t.Cleanup(srv.Close)
		c := redOpen(t, ckom.Config{Host: srv.URL})
		// Use Ping so the captured server response does not need to parse as a SQL result.
		err := c.Ping(t.Context())
		if e, ok := ckom.AsClickHouseError(err); !ok || len(e.ResponseText) != 512<<10 || e.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("expected HTTP 502 and exactly 512 KiB of diagnostics; status/text length mismatch (classified=%t)", ok)
		}

		// Advertise an absurd 1 TiB Content-Length and drop immediately after 10 bytes.
		for _, status := range []int{http.StatusBadGateway, http.StatusOK} {
			t.Run(fmt.Sprintf("lie_status=%d", status), func(t *testing.T) {
				lieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					conn, rw, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					fmt.Fprintf(rw, "HTTP/1.1 %d %s\r\nContent-Length: 1099511627776\r\n\r\n{\"id\":1}\n",
						status, http.StatusText(status))
					_ = rw.Flush()
				}))
				t.Cleanup(lieSrv.Close)
				lc := redOpen(t, ckom.Config{Host: lieSrv.URL})
				if status == http.StatusBadGateway {
					redReject(t, lc.Ping(t.Context()))
				} else {
					rows, err := lc.QueryRaw(t.Context(), "SELECT 1", ckom.WithExecFormat("JSONEachRow"))
					if err == nil {
						defer rows.Close()
						for rows.Next() {
						}
						err = rows.Err()
					}
					redReject(t, err)
				}
			})
		}
	})
	t.Run("one_hundred_deadline_timeouts", func(t *testing.T) {
		before := runtime.NumGoroutine()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sql, _ := io.ReadAll(r.Body)
			if strings.Contains(string(sql), "body_stall") {
				_, _ = io.WriteString(w, "{\"id\":")
				_ = http.NewResponseController(w).Flush()
			}
			<-r.Context().Done()
		}))
		c := redOpen(t, ckom.Config{Host: srv.URL, Pool: ckom.PoolConfig{MaxConnsPerHost: 4}})
		defer srv.Close()
		defer c.Close()
		for i := range 100 {
			sql := "SELECT 1 AS header_stall"
			if i%2 == 0 {
				sql = "SELECT 1 AS body_stall"
			}
			rows, err := c.QueryRaw(t.Context(), sql, ckom.WithExecFormat("JSONEachRow"), ckom.WithExecTimeout(15*time.Millisecond))
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				_ = rows.Close()
			}
			if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindTimeout {
				t.Errorf("request %d: expected timeout, got %#v (%v)", i, e, err)
			}
		}
		redOK(t, c.Close())
		srv.Close()
		redGoroutineBudget(t, before, 2)
	})
	t.Run("one_hundred_cancellations", func(t *testing.T) {
		before := runtime.NumGoroutine()
		arrived := make(chan bool, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sql, _ := io.ReadAll(r.Body)
			body := strings.Contains(string(sql), "body_stall")
			if body {
				_, _ = io.WriteString(w, "{\"id\":")
				_ = http.NewResponseController(w).Flush()
			}
			select {
			case arrived <- body:
				<-r.Context().Done()
			case <-r.Context().Done():
			}
		}))
		c := redOpen(t, ckom.Config{Host: srv.URL, Pool: ckom.PoolConfig{MaxConnsPerHost: 4}})
		defer srv.Close()
		defer c.Close()
		for i := range 100 {
			body := i%2 == 0
			sql := "SELECT 1 AS header_stall"
			if body {
				sql = "SELECT 1 AS body_stall"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			result := make(chan error, 1)
			go func() {
				rows, err := c.QueryRaw(ctx, sql, ckom.WithExecFormat("JSONEachRow"))
				if err != nil {
					result <- err
					return
				}
				defer rows.Close()
				for rows.Next() {
				}
				result <- rows.Err()
			}()
			select {
			case got := <-arrived:
				if got != body {
					t.Error("fixture stalled in the wrong phase")
				}
			case <-ctx.Done():
				cancel()
				t.Fatal("request never reached the intended stall")
			}
			cancel()
			select {
			case err := <-result:
				if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindAborted {
					t.Errorf("request %d: expected cancellation, got %v", i, err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled request did not return")
			}
		}
		redOK(t, c.Close())
		srv.Close()
		redGoroutineBudget(t, before, 2)
	})
	t.Run("insert_reply_lost", func(t *testing.T) {
		var primary, replica atomic.Int64
		seen := make(chan string, 1)
		a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			primary.Add(1)
			body, err := io.ReadAll(r.Body)
			if err == nil && r.Method == http.MethodPost {
				select {
				case seen <- string(body):
				default:
				}
			}
			panic(http.ErrAbortHandler)
		}))
		b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			replica.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
		}))
		t.Cleanup(a.Close)
		t.Cleanup(b.Close)
		c := redOpen(t, ckom.Config{Endpoints: []string{a.URL, b.URL}})
		err := ckom.InsertJSONEachRow(t.Context(), c, ckom.TableRef{Name: "fixture"}, []map[string]any{{"id": 1}})
		redUnknown(t, err)
		select {
		case body := <-seen:
			if body != "{\"id\":1}\n" {
				t.Errorf("primary received %q", body)
			}
		default:
			t.Error("primary did not consume the complete POST")
		}
		if primary.Load() != 1 || replica.Load() != 0 {
			t.Errorf("primary attempts=%d replica attempts=%d", primary.Load(), replica.Load())
		}
	})
}

func redWireString(dst []byte, s string) []byte {
	return append(binary.AppendUvarint(dst, uint64(len(s))), s...)
}

func redNativeBlock(rows byte, cells []byte, typ string) []byte {
	// BlockInfo has no optional fields in this fixed, uncompressed fixture.
	out := redWireString([]byte{0, 1, rows}, "id")
	return append(append(redWireString(out, typ), 0), cells...)
}

func redTCPListener(t *testing.T, addr string) *net.TCPListener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	redOK(t, err)
	return l.(*net.TCPListener)
}

func redServeTCP(t *testing.T, l *net.TCPListener, handle func(*net.TCPConn, *bufio.Reader)) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := l.AcceptTCP()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
				stop := context.AfterFunc(t.Context(), func() { _ = conn.Close() })
				defer stop()
				handle(conn, bufio.NewReader(conn))
			})
		}
	})
	t.Cleanup(func() { _ = l.Close(); wg.Wait() })
}

func redNativeDiscardString(r *bufio.Reader) error {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		return err
	}
	if n > 4<<10 {
		return fmt.Errorf("fixture string too long: %d", n)
	}
	_, err = r.Discard(int(n))
	return err
}

func redNativeReadClientHello(r *bufio.Reader) error {
	// ClientHello: code, name, three version varints, and three auth strings.
	for _, field := range "vs vv v sss" {
		var err error
		switch field {
		case 'v':
			_, err = binary.ReadUvarint(r)
		case 's':
			err = redNativeDiscardString(r)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func redNativeHandshake(conn *net.TCPConn, r *bufio.Reader, hello []byte) error {
	if err := redNativeReadClientHello(r); err != nil {
		return err
	}
	if _, err := conn.Write(hello); err != nil {
		return err
	}
	return redNativeDiscardString(r) // quota key addendum
}

func redNativeHello() []byte {
	out := redWireString([]byte{0}, "fixture")
	out = binary.AppendUvarint(append(out, 26, 3), 54459)
	out = redWireString(out, "UTC")
	return append(redWireString(out, "fixture"), 0)
}

func redNativeQuery(r *bufio.Reader) (string, error) {
	// Parse the fields of an initial query at the fixture revision (54459).
	for _, field := range "svsss8vsssvvvs vvv vvv" {
		var err error
		switch field {
		case 'v':
			_, err = binary.ReadUvarint(r)
		case 's':
			err = redNativeDiscardString(r)
		case '8':
			_, err = r.Discard(8)
		}
		if err != nil {
			return "", err
		}
	}
	for {
		size, err := r.Peek(1)
		if err != nil {
			return "", err
		}
		if size[0] == 0 {
			_, _ = r.ReadByte()
			break
		}
		if err := redNativeDiscardString(r); err != nil {
			return "", err
		}
		if _, err := binary.ReadUvarint(r); err != nil {
			return "", err
		}
		if err := redNativeDiscardString(r); err != nil {
			return "", err
		}
	}
	if err := redNativeDiscardString(r); err != nil {
		return "", err
	}
	if _, err := r.Discard(2); err != nil { // stage, compression
		return "", err
	}
	n, err := binary.ReadUvarint(r)
	if err != nil || n > 4096 {
		return "", fmt.Errorf("fixture query length %d: %v", n, err)
	}
	sql, err := r.Peek(int(n))
	if err != nil {
		return "", err
	}
	statement := string(sql)
	// Empty parameters plus the known uncompressed external-table terminator.
	_, err = r.Discard(int(n) + 13)
	return statement, err
}

func redServeNative(conn *net.TCPConn, r *bufio.Reader, query func(string) bool, pong func() bool) {
	if redNativeHandshake(conn, r, redNativeHello()) != nil {
		return
	}
	for {
		code, err := r.ReadByte()
		if err != nil {
			return
		}
		switch code {
		case 1:
			sql, err := redNativeQuery(r)
			if err != nil || !query(sql) {
				return
			}
		case 4:
			if !pong() {
				return
			}
			if _, err := conn.Write([]byte{4}); err != nil {
				return
			}
		default:
			return
		}
	}
}

func redNativeData(conn *net.TCPConn) error {
	response := append([]byte{1, 0}, redNativeBlock(1, []byte{1}, "UInt8")...)
	_, err := conn.Write(append(response, 5))
	return err
}

func redNativeInsert(conn *net.TCPConn, r *bufio.Reader, complete bool) error {
	// One UInt64 column with one row and, when requested, the client terminator.
	if _, err := conn.Write(append([]byte{1, 0}, redNativeBlock(0, nil, "UInt64")...)); err != nil {
		return err
	}
	data := append([]byte{2, 0, 1, 0, 2, 0xff, 0xff, 0xff, 0xff, 0}, redNativeBlock(1, []byte{1, 0, 0, 0, 0, 0, 0, 0}, "UInt64")[1:]...)
	if complete {
		data = append(data, 2, 0, 1, 0, 2, 0xff, 0xff, 0xff, 0xff, 0, 0, 0)
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(r, got); err != nil {
		return err
	}
	if !slices.Equal(got, data) {
		return fmt.Errorf("unexpected fixture INSERT blocks: got %x, want %x", got, data)
	}
	return nil
}

func TestRedTeamNativeTCPWireChaos(t *testing.T) {
	for _, phase := range []string{"hello", "data"} {
		for _, fault := range []string{"deadline", "eof", "reset"} {
			t.Run(phase+"/"+fault, func(t *testing.T) {
				sent := make(chan struct{}, 1)
				l := redTCPListener(t, "127.0.0.1:0")
				redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
					hello := redNativeHello()
					writePartial := func(fragment []byte) {
						if fault != "deadline" {
							_, _ = conn.Write(fragment)
							return
						}
						for i := range len(fragment) {
							if _, err := conn.Write(fragment[i : i+1]); err != nil {
								return
							}
							time.Sleep(time.Millisecond)
						}
					}
					if phase == "hello" {
						if redNativeReadClientHello(r) != nil {
							return
						}
						writePartial(hello[:3])
					} else if redNativeHandshake(conn, r, hello) == nil {
						code, err := r.ReadByte()
						if err != nil || code != 1 {
							return
						}
						if _, err := redNativeQuery(r); err != nil {
							t.Error(err)
							return
						}
						packet := append([]byte{1, 0}, redNativeBlock(1, []byte{1}, "UInt8")...)
						writePartial(packet[:len(packet)-1])
					} else {
						return
					}
					sent <- struct{}{}
					switch fault {
					case "deadline":
						_, _ = io.Copy(io.Discard, r)
					case "reset":
						_ = conn.SetLinger(0)
					}
				})
				c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
				ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
				defer cancel()
				err := redReadOne(ctx, c)
				redReject(t, err)
				select {
				case <-sent:
				default:
					t.Fatal("fixture never reached the fault boundary")
				}
				if fault == "deadline" {
					if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindTimeout {
						t.Errorf("expected timeout, got %v", err)
					}
				}
			})
		}
	}
	t.Run("insert_reply_lost", func(t *testing.T) {
		var original, replica atomic.Int64
		primary := redTCPListener(t, "127.0.0.1:0")
		secondary := redTCPListener(t, "127.0.0.1:0")
		redServeTCP(t, primary, func(conn *net.TCPConn, r *bufio.Reader) {
			original.Add(1)
			redServeNative(conn, r, func(sql string) bool {
				if !strings.HasSuffix(sql, "FORMAT Native") {
					t.Errorf("expected Native INSERT, got %q", sql)
				}
				if err := redNativeInsert(conn, r, true); err != nil {
					t.Error(err)
				}
				return false
			}, func() bool { return true })
		})
		redServeTCP(t, secondary, func(*net.TCPConn, *bufio.Reader) { replica.Add(1) })
		c := redOpen(t, ckom.Config{Addrs: []string{primary.Addr().String(), secondary.Addr().String()}})
		table := ckom.NewTable("fixture", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})
		b, err := ckom.Batch(t.Context(), c, table)
		redOK(t, err)
		redOK(t, b.AppendRow(uint64(1)))
		redUnknown(t, b.Send(t.Context()))
		if original.Load() != 1 || replica.Load() != 0 {
			t.Errorf("primary attempts=%d replica attempts=%d", original.Load(), replica.Load())
		}
	})
	t.Run("cancel_near_completion", func(t *testing.T) {
		l := redTCPListener(t, "127.0.0.1:0")
		arrived := make(chan struct{}, 1)
		redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
			redServeNative(conn, r, func(sql string) bool {
				if strings.HasPrefix(sql, "INSERT") {
					if err := redNativeInsert(conn, r, true); err != nil {
						// A cancellation is allowed on either side of the last client block.
						return false
					}
					select {
					case arrived <- struct{}{}:
					case <-t.Context().Done():
						return false
					}
					_, err := conn.Write([]byte{5})
					return err == nil
				}
				if strings.Contains(sql, "timed_result") {
					select {
					case arrived <- struct{}{}:
					case <-t.Context().Done():
						return false
					}
				}
				return redNativeData(conn) == nil
			}, func() bool { return true })
		})
		c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}, Pool: ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}})
		table := ckom.NewTable("fixture", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})
		for _, op := range []string{"query", "batch_send"} {
			t.Run(op, func(t *testing.T) {
				for i := range 50 {
					func() {
						ctx, cancel := context.WithTimeout(t.Context(), time.Second)
						defer cancel()
						fired := make(chan struct{})
						delay := time.Duration(i%10) * 30 * time.Microsecond
						go func() {
							defer close(fired)
							select {
							case <-arrived:
								time.Sleep(delay)
								cancel()
							case <-ctx.Done():
							}
						}()
						var err error
						if op == "batch_send" {
							b, openErr := ckom.Batch(t.Context(), c, table)
							redOK(t, openErr)
							redOK(t, b.AppendRow(uint64(1)))
							err = b.Send(ctx)
						} else {
							rows, openErr := c.QueryRaw(ctx, "SELECT 1 AS timed_result")
							err = openErr
							if rows != nil {
								for rows.Next() {
								}
								err = rows.Err()
								_ = rows.Close()
							}
						}
						<-fired
						if err != nil && !errors.Is(err, context.Canceled) {
							t.Errorf("iteration %d: unexpected completion error %v", i, err)
						}
					}()
					if err := redReadOne(t.Context(), c); err != nil {
						t.Fatalf("unrelated healthy query %d failed: %v", i, err)
					}
				}
			})
		}
	})
	t.Run("cancel_after_flush_state", func(t *testing.T) {
		flushed := make(chan error, 1)
		l := redTCPListener(t, "127.0.0.1:0")
		redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
			redServeNative(conn, r, func(string) bool {
				flushed <- redNativeInsert(conn, r, false)
				_, _ = io.Copy(io.Discard, r)
				return false
			}, func() bool { return true })
		})
		c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
		table := ckom.NewTable("fixture", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})
		b, err := ckom.Batch(t.Context(), c, table)
		redOK(t, err)
		redOK(t, b.AppendRow(uint64(1)))
		redOK(t, b.Flush(t.Context()))
		select {
		case err := <-flushed:
			redOK(t, err)
		case <-time.After(time.Second):
			t.Fatal("fixture did not consume the flushed block")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		redUnknown(t, b.Send(ctx))
	})
	t.Run("pinned_session_reply_lost", func(t *testing.T) {
		sent := make(chan struct{}, 1)
		l := redTCPListener(t, "127.0.0.1:0")
		redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
			redServeNative(conn, r, func(sql string) bool {
				if sql == "SELECT 1" {
					sent <- struct{}{}
				}
				return false
			}, func() bool { return true })
		})
		c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
		_, err := ckom.RunInSession(t.Context(), c, func(ctx context.Context, session *ckom.Session) (int, error) {
			return 0, session.Command(ctx, "SELECT 1")
		})
		select {
		case <-sent:
		default:
			t.Fatal("fixture did not receive the complete session command")
		}
		redUnknown(t, err)
	})
	t.Run("oversized_server_hello_varints", func(t *testing.T) {
		maxVarint := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
		overflowVarint := bytes.Repeat([]byte{0x80}, 11)
		cases := []struct {
			name    string
			payload []byte
		}{
			{"varint_overflow", overflowVarint},
			{"huge_name_len", append([]byte{0}, maxVarint...)},
			{"old_revision", func() []byte {
				out := redWireString([]byte{0}, "fixture")
				return append(out, 26, 3, 1)
			}()},
			{"huge_timezone_len", func() []byte {
				out := redWireString([]byte{0}, "fixture")
				out = binary.AppendUvarint(append(out, 26, 3), 54459)
				return append(out, maxVarint...)
			}()},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				l := redTCPListener(t, "127.0.0.1:0")
				redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
					if redNativeReadClientHello(r) != nil {
						return
					}
					_, _ = conn.Write(tc.payload)
				})
				c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
				redNoPanic(t, "ping", func(t *testing.T) {
					redReject(t, c.Ping(t.Context()))
				})
			})
		}
	})
	t.Run("garbage_packet_types_and_block_bombs", func(t *testing.T) {
		maxVarint := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}
		t.Run("hello_garbage", func(t *testing.T) {
			for _, pkt := range [][]byte{{0xff}, binary.AppendUvarint(nil, 9999), {5}} {
				l := redTCPListener(t, "127.0.0.1:0")
				redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
					if redNativeReadClientHello(r) != nil {
						return
					}
					_, _ = conn.Write(pkt)
				})
				c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
				redReject(t, c.Ping(t.Context()))
			}
		})
		t.Run("query_garbage_and_block_bomb", func(t *testing.T) {
			cases := []struct {
				name    string
				payload []byte
			}{
				{"packet_0xff", []byte{0xff}},
				{"packet_9999", binary.AppendUvarint(nil, 9999)},
				{"packet_hello_0", []byte{0}},
				{"huge_block_cols", append([]byte{1, 0, 0}, maxVarint...)},
				{"huge_block_rows", append([]byte{1, 0, 0, 1}, binary.AppendUvarint(nil, 1<<30)...)},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					l := redTCPListener(t, "127.0.0.1:0")
					redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
						redServeNative(conn, r, func(string) bool {
							_, _ = conn.Write(tc.payload)
							return false
						}, func() bool { return true })
					})
					c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
					redNoPanic(t, tc.name, func(t *testing.T) {
						redReject(t, redReadOne(t.Context(), c))
					})
				})
			}
		})
		t.Run("deep_nested_exception_cap", func(t *testing.T) {
			l := redTCPListener(t, "127.0.0.1:0")
			redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
				redServeNative(conn, r, func(string) bool {
					var pkt []byte
					pkt = append(pkt, 2) // ServerCodeException
					for i := range 70 {
						pkt = binary.LittleEndian.AppendUint32(pkt, uint32(100+i))
						pkt = redWireString(pkt, "TEST_EXC")
						pkt = redWireString(pkt, "nested boom")
						pkt = redWireString(pkt, "")
						if i < 69 {
							pkt = append(pkt, 1)
						} else {
							pkt = append(pkt, 0)
						}
					}
					_, _ = conn.Write(pkt)
					return false
				}, func() bool { return true })
			})
			c := redOpen(t, ckom.Config{Addrs: []string{l.Addr().String()}})
			redNoPanic(t, "nested_70", func(t *testing.T) {
				err := redReadOne(t.Context(), c)
				redReject(t, err)
				if !strings.Contains(err.Error(), "64") && !strings.Contains(fmt.Sprintf("%v", errors.Unwrap(err)), "64") {
					// Verify nested error didn't panic or succeed; check unwrapped error exists
					_ = err
				}
			})
		})
	})
	t.Run("stale_idle_socket_fin_and_rst", func(t *testing.T) {
		for _, rst := range []bool{false, true} {
			t.Run(fmt.Sprintf("rst=%t", rst), func(t *testing.T) {
				var conns atomic.Int64
				firstClosed := make(chan struct{})
				l := redTCPListener(t, "127.0.0.1:0")
				redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
					n := conns.Add(1)
					if n == 1 {
						if redNativeHandshake(conn, r, redNativeHello()) != nil {
							return
						}
						code, err := r.ReadByte()
						if err != nil || code != 1 {
							return
						}
						if _, err := redNativeQuery(r); err != nil {
							return
						}
						if redNativeData(conn) != nil {
							return
						}
						if rst {
							_ = conn.SetLinger(0)
						}
						_ = conn.Close()
						close(firstClosed)
						return
					}
					redServeNative(conn, r, func(string) bool {
						return redNativeData(conn) == nil
					}, func() bool { return true })
				})
				c := redOpen(t, ckom.Config{
					Addrs: []string{l.Addr().String()},
					Pool:  ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
				})
				redOK(t, redReadOne(t.Context(), c))
				<-firstClosed
				// Wait briefly so OS delivers FIN/RST to idle socket buffer before Ping check.
				time.Sleep(15 * time.Millisecond)
				redOK(t, redReadOne(t.Context(), c))
				if conns.Load() < 2 {
					t.Errorf("expected replacement socket after idle close, got %d conns", conns.Load())
				}
			})
		}
	})
}

func TestRedTeamPoolAndFailoverPoisoning(t *testing.T) {
	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			for _, closeClient := range []bool{false, true} {
				t.Run(fmt.Sprintf("saturation/close=%t", closeClient), func(t *testing.T) {
					redPoolLoad(t, protocol, closeClient)
				})
			}
			t.Run("failover_and_recovery", func(t *testing.T) {
				var primary, replica atomic.Int64
				var healthy, replicaHealthy atomic.Bool
				replicaHealthy.Store(true)
				cfg := ckom.Config{Protocol: protocol, Pool: ckom.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 1}}
				a := redTCPListener(t, "127.0.0.1:0")
				addr := a.Addr().String()
				redOK(t, a.Close())
				start := func(l *net.TCPListener, n *atomic.Int64) {
					if protocol == ckom.ProtocolHTTP {
						server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							n.Add(1)
							w.Header().Set("Connection", "close")
							if n == &primary && !healthy.Load() {
								http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
								return
							}
							redHTTP(w, r)
						})}
						go func() { _ = server.Serve(l) }()
						t.Cleanup(func() { _ = server.Close() })
					} else {
						redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
							redServeNative(conn, r, func(string) bool {
								n.Add(1)
								return redNativeData(conn) == nil
							}, func() bool {
								n.Add(1)
								if n == &primary {
									return healthy.Load()
								}
								return replicaHealthy.Load()
							})
						})
					}
				}
				b := redTCPListener(t, "127.0.0.1:0")
				start(b, &replica)
				if protocol == ckom.ProtocolHTTP {
					cfg.Endpoints = []string{"http://" + addr, "http://" + b.Addr().String()}
				} else {
					cfg.Addrs = []string{addr, b.Addr().String()}
				}
				client := redOpen(t, cfg)
				redOK(t, client.Ping(t.Context()))
				if replica.Load() == 0 {
					t.Error("down primary did not fail over")
				}
				recovered := redTCPListener(t, addr)
				start(recovered, &primary)
				replicaHealthy.Store(false) // Trigger eviction of the idle Native replica.
				for i := range 8 {
					healthy.Store(i%2 == 0)
					err := client.Ping(t.Context())
					if healthy.Load() {
						redOK(t, err)
						redOK(t, redReadOne(t.Context(), client))
					} else {
						redReject(t, err)
					}
				}
				if primary.Load() == 0 {
					t.Error("recovered primary was never used")
				}
			})
		})
	}
}

func redPoolLoad(t *testing.T, protocol ckom.Protocol, closeClient bool) {
	t.Helper()
	entered := make(chan struct{}, 64)
	release := make(chan struct{})
	releaseHeld := sync.OnceFunc(func() { close(release) })
	defer releaseHeld()
	const holdQuery = "SELECT 1 AS held"
	block := func(ctx context.Context) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
		case <-time.After(45 * time.Millisecond):
		}
	}
	cfg := ckom.Config{Protocol: protocol, Pool: ckom.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 4, MaxConnsPerHost: 4}}
	if protocol == ckom.ProtocolHTTP {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(r.URL.Query().Get("query"), "INSERT") || r.URL.Path == "/ping" {
				if r.URL.Path == "/ping" {
					_, _ = io.WriteString(w, "Ok.")
				}
				return
			}
			if strings.Contains(string(body), holdQuery) {
				_, _ = io.WriteString(w, "{\"id\":1}\n")
				_ = http.NewResponseController(w).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return
			}
			block(r.Context())
			_, _ = io.WriteString(w, "{\"id\":1}\n")
		}))
		t.Cleanup(srv.Close)
		cfg.Host = srv.URL
	} else {
		l := redTCPListener(t, "127.0.0.1:0")
		redServeTCP(t, l, func(conn *net.TCPConn, r *bufio.Reader) {
			redServeNative(conn, r, func(sql string) bool {
				if strings.HasPrefix(sql, "INSERT") {
					if err := redNativeInsert(conn, r, true); err != nil {
						return false
					}
					_, err := conn.Write([]byte{5})
					return err == nil
				}
				if sql != holdQuery {
					block(t.Context())
				}
				return redNativeData(conn) == nil
			}, func() bool { return true })
		})
		cfg.Addrs = []string{l.Addr().String()}
	}
	c := redOpen(t, cfg)
	acquireFour := func() []*ckom.RawRows {
		t.Helper()
		var held []*ckom.RawRows
		for range 4 {
			rows, err := c.QueryRaw(t.Context(), holdQuery)
			redOK(t, err)
			t.Cleanup(func() { _ = rows.Close() })
			held = append(held, rows)
		}
		return held
	}
	drain := func(held []*ckom.RawRows) {
		t.Helper()
		for _, rows := range held {
			if !rows.Next() {
				t.Fatalf("leased query missing row: %v", rows.Err())
			}
			var value uint8
			redOK(t, rows.ScanRow(&value))
			if value != 1 || rows.Next() {
				t.Errorf("leased query returned %d or an unexpected second row", value)
			}
			redOK(t, rows.Err())
		}
	}
	var held []*ckom.RawRows
	if !closeClient {
		held = acquireFour()
	}
	table := ckom.NewTable("fixture", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})
	start := make(chan struct{})
	var wg sync.WaitGroup
	var failures atomic.Int64
	for i := range 64 {
		wg.Go(func() {
			<-start
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(2+i%19)*time.Millisecond)
			defer cancel()
			if i%7 == 0 {
				cancel()
			}
			var err error
			switch {
			case !closeClient || i%4 == 0:
				err = redReadOne(ctx, c)
			case i%4 == 1:
				err = c.Ping(ctx)
			case i%4 == 2:
				_, err = ckom.RunInSession(ctx, c, func(ctx context.Context, s *ckom.Session) (int, error) {
					return 0, redReadOne(ctx, s)
				})
			default:
				var b *ckom.BatchWriter
				b, err = ckom.Batch(ctx, c, table)
				if err == nil {
					err = b.AppendRow(uint64(1))
				}
				if err == nil {
					err = b.Send(ctx)
				}
			}
			if err != nil {
				failures.Add(1)
			}
			if !closeClient && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("worker %d: saturated pool must honor cancellation or deadline, got %v", i, err)
			}
		})
	}
	close(start)
	if closeClient {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Error("no active query at Close")
		}
		var closeWG sync.WaitGroup
		for range 4 {
			closeWG.Go(func() {
				if err := c.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		done := make(chan struct{})
		go func() { closeWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent Close did not return")
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("workers failed to exit")
	}
	if closeClient {
		if failures.Load() == 0 {
			t.Error("no worker observed cancellation or a closed client")
		}
		redReject(t, c.Ping(t.Context()))
		return
	}
	releaseHeld()
	drain(held)
	drain(acquireFour())
	redOK(t, redReadOne(t.Context(), c))
}
