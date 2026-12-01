//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
)

func TestErrorContractsServerRejections(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		admin := newAdminClient(t, protocol)
		check := func(t *testing.T, err error, queryID, sessionID, phase string, code int, name string, status int) {
			t.Helper()
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindRequestFailed || e.ExecutionState != ckom.ExecutionStateRejected ||
				e.QueryID != queryID || e.SessionID != sessionID || e.ClickHouseCode <= 0 || e.ClickHouseName == "" {
				t.Fatalf("incorrect structured error for %s: %#v (error: %v)", queryID, e, err)
			}
			if code != 0 && (e.ClickHouseCode != code || e.ClickHouseName != name) {
				t.Fatalf("ClickHouse error = %d %s, want %d %s", e.ClickHouseCode, e.ClickHouseName, code, name)
			}
			if protocol == ckom.ProtocolNative {
				if e.HTTPStatus != 0 || e.Exception == nil || e.Exception.Code != e.ClickHouseCode ||
					e.Exception.Name != e.ClickHouseName {
					t.Fatalf("incorrect Native exception: %#v", e)
				}
			} else if status != 0 && e.HTTPStatus != status {
				t.Fatalf("HTTP status = %d, want %d", e.HTTPStatus, status)
			}
			if want := ckom.ClassifyError(err); want.ClickHouseCode != e.ClickHouseCode || want.ErrorType != e.ClickHouseName {
				t.Errorf("safe error classification = %+v, error = %#v", want, e)
			}
			row, err := waitQueryLog(t.Context(), admin, queryID, 10*time.Second)
			if err != nil || (phase != "" && row.Type != phase) ||
				(phase == "" && row.Type != "ExceptionBeforeStart" && row.Type != "ExceptionWhileProcessing") ||
				row.QueryID != queryID || row.ExceptionCode != int32(e.ClickHouseCode) ||
				!strings.Contains(row.Exception, e.ClickHouseName) {
				t.Fatalf("query log for %s = %+v, want %s with %d %s (error: %v)",
					queryID, row, phase, e.ClickHouseCode, e.ClickHouseName, err)
			}
			if protocol == ckom.ProtocolHTTP && (row.Interface != 2 || row.HTTPMethod == 0) ||
				protocol == ckom.ProtocolNative && (row.Interface != 1 || row.HTTPMethod != 0) {
				t.Errorf("query log interface=%d http_method=%d for %s", row.Interface, row.HTTPMethod, protocol)
			}
		}
		logSettings := ckom.WithExecSettings(ckom.Settings{"log_queries": 1, "log_queries_probability": 1})
		t.Run("syntax_error", func(t *testing.T) {
			queryID := uniqueTempName("ec_syntax")
			err := client.Exec(t.Context(), "SELCT 1", ckom.WithQueryID(queryID), logSettings)
			check(t, err, queryID, "", "ExceptionBeforeStart", 62, "SYNTAX_ERROR", http.StatusBadRequest)
		})
		t.Run("unknown_table", func(t *testing.T) {
			queryID := uniqueTempName("ec_unknown_table")
			err := client.Exec(t.Context(), "SELECT count() FROM "+uniqueTempName("ec_missing_table"),
				ckom.WithQueryID(queryID), logSettings)
			check(t, err, queryID, "", "ExceptionBeforeStart", 60, "UNKNOWN_TABLE", http.StatusNotFound)
		})
		t.Run("query_param_type_mismatch", func(t *testing.T) {
			queryID := uniqueTempName("ec_param_mismatch")
			err := client.Exec(t.Context(), "SELECT {bad_id:Int32} AS bad_id",
				ckom.WithExecParams(map[string]any{"bad_id": "not-an-int"}),
				ckom.WithQueryID(queryID), logSettings)
			check(t, err, queryID, "", "", 0, "", 0)
		})
		t.Run("expired_temporary_table", func(t *testing.T) {
			name := uniqueTempName("ec_expired_temp")
			ref := ckom.TableRef{Name: name}
			sessionID := ckom.CreateSessionID()
			_, err := ckom.RunInSession(t.Context(), client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
				t.Run("create", func(t *testing.T) {
					t.Cleanup(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						if err := session.DropTableRef(ctx, ref, ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
							t.Error(err)
						}
					})
					if err := session.CreateTemporaryTableRaw(ctx, name, "CREATE TEMPORARY TABLE "+name+" (id UInt32)"); err != nil {
						t.Fatal(err)
					}
					if err := ckom.InsertJSONEachRow(ctx, session, ref, []map[string]any{{"id": 1}}); err != nil {
						t.Fatal(err)
					}
				})
				return struct{}{}, nil
			}, ckom.WithSessionName(sessionID), ckom.WithSessionSettings(ckom.Settings{"async_insert": 0}),
				ckom.WithSessionCleanupTimeout(10*time.Second))
			if err != nil {
				t.Fatal(err)
			}
			queryID := uniqueTempName("ec_expired_query")
			err = client.Exec(t.Context(), "SELECT count() FROM "+name, ckom.WithQueryID(queryID),
				ckom.WithExecSessionID(sessionID), logSettings)
			check(t, err, queryID, sessionID, "ExceptionBeforeStart", 60, "UNKNOWN_TABLE", http.StatusNotFound)
		})

		for _, test := range []struct {
			label     string
			validRows int64
		}{
			{"json_parse", 0},
			{"partial_upload", 32},
		} {
			t.Run(test.label, func(t *testing.T) {
				ctx := t.Context()
				name := uniqueTempName("ec_" + test.label)
				ref := ckom.TableRef{Name: name}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := client.DropTableRef(ctx, ref, ckom.DropOptions{IfExists: true}); err != nil {
						t.Error(err)
					}
				})
				if err := client.Exec(ctx, "CREATE TABLE "+name+" (id UInt32, label String, created_at DateTime64(3, 'UTC')) ENGINE Memory"); err != nil {
					t.Fatal(err)
				}
				writeSettings := ckom.WithExecSettings(ckom.Settings{
					"async_insert": 0, "input_format_parallel_parsing": 0, "log_queries": 1, "log_queries_probability": 1,
				})
				sessionID := ""
				if protocol == ckom.ProtocolHTTP {
					sessionID = ckom.CreateSessionID()
				}
				session := ckom.WithExecSessionID(sessionID)
				queryID := uniqueTempName("ec_bad_json")
				var yielded atomic.Int64
				err := ckom.InsertJSONEachRowSeq(ctx, client, ref, func(yield func(map[string]any) bool) {
					payload := strings.Repeat("uploaded_", 1024)
					for i := range test.validRows {
						if !yield(map[string]any{"id": i + 1, "label": payload, "created_at": "2026-04-24 01:02:03.456"}) {
							return
						}
						yielded.Add(1)
					}
					yield(map[string]any{"id": 99, "label": "invalid-row", "created_at": "not-a-datetime"})
				}, writeSettings, session, ckom.WithQueryID(queryID))
				check(t, err, queryID, sessionID, "ExceptionWhileProcessing", 0, "", 0)
				if got := yielded.Load(); got != test.validRows {
					t.Fatalf("producer supplied %d valid rows, want %d before failure", got, test.validRows)
				}

				err = ckom.InsertJSONEachRow(ctx, client, ref, []map[string]any{
					{"id": 100, "label": "still usable", "created_at": "2026-04-24 01:02:03.456"},
				}, writeSettings, session)
				if err != nil {
					t.Fatalf("write after failure: %v", err)
				}
				rows, err := client.QueryRaw(ctx, "SELECT id, label FROM "+name+" ORDER BY id", session)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var saved int64
				var recovered bool
				for rows.Next() {
					var id int64
					var label string
					if err := rows.ScanRow(&id, &label); err != nil {
						t.Fatal(err)
					}
					if id == 100 && label == "still usable" && !recovered {
						recovered = true
						continue
					}
					if recovered || id != saved+1 || id > test.validRows || label != strings.Repeat("uploaded_", 1024) {
						t.Fatalf("unexpected row %d after failed upload", id)
					}
					saved++
				}
				if err := rows.Err(); err != nil || !recovered {
					t.Fatalf("recovery insert missing after %d saved prefix rows: %v", saved, err)
				}
				t.Logf("ClickHouse retained %d of %d valid rows before rejecting the upload", saved, test.validRows)
				if err := checkConnection(ctx, client); err != nil {
					t.Fatal(err)
				}
			})
		}
		assertProtectedCanary(t, client)
	})
}
