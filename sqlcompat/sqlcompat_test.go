package sqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	ckom "github.com/MunMunMiao/go-ckom"
)

type mockTransport struct {
	run      func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error)
	closes   atomic.Int32
	closeErr error
}

func (m *mockTransport) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	return m.run(ctx, req)
}

func (m *mockTransport) Close() error {
	m.closes.Add(1)
	return m.closeErr
}

func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mockClient(t *testing.T, m *mockTransport) *ckom.Client {
	t.Helper()
	c := must[*ckom.Client](t)(ckom.Open(ckom.Config{Transport: m}))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestGooseWorkflow(t *testing.T) {
	var version int64
	m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		if req.Settings["max_threads"] != "2" || req.QueryID != "goose" {
			return ckom.TransportResponse{}, errors.New("Goose defaults missing")
		}
		switch req.Operation {
		case "CREATE":
			if !strings.Contains(req.SQL, "goose_db_version") || !strings.Contains(req.SQL, "-- +goose NO TRANSACTION") {
				t.Fatal(req.SQL)
			}
		case "INSERT":
			v, ok := req.Params["cksql_p1"].(int64)
			if !ok || req.SQL != "INSERT INTO goose_db_version (version_id, is_applied) VALUES ({cksql_p1:Int64}, {cksql_p2:Bool})" || req.Params["cksql_p2"] != true {
				return ckom.TransportResponse{}, fmt.Errorf("wrong INSERT binding: %s %#v", req.SQL, req.Params)
			}
			version = v
			return ckom.TransportResponse{Headers: http.Header{"X-Clickhouse-Summary": {`{"written_rows":"1"}`}}}, nil
		case "SELECT":
			if len(req.Params) != 0 && req.Params["applied"] != true {
				return ckom.TransportResponse{}, fmt.Errorf("wrong SELECT binding: %#v", req.Params)
			}
			return ckom.TransportResponse{
				Columns: []ckom.ColumnMeta{{Name: "version_id", Type: ckom.Int64().TypeInfo()}},
				Rows:    [][]any{{version}},
			}, nil
		default:
			return ckom.TransportResponse{}, fmt.Errorf("unexpected operation %q", req.Operation)
		}
		return ckom.TransportResponse{}, nil
	}}
	settings := ckom.Settings{"max_threads": 2}
	db := must[*sql.DB](t)(OpenDB(mockClient(t, m), WithSettings(settings), WithExecOptions(ckom.WithQueryID("goose"))))
	t.Cleanup(func() { check(t, db.Close()) })
	settings["max_threads"] = 8
	ctx := t.Context()
	must[sql.Result](t)(db.ExecContext(ctx, "-- +goose NO TRANSACTION\nCREATE TABLE IF NOT EXISTS goose_db_version (version_id Int64, is_applied UInt8, date Date DEFAULT now(), tstamp DateTime DEFAULT now()) ENGINE = MergeTree() ORDER BY (version_id);"))
	must[sql.Result](t)(db.ExecContext(ctx, "INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, $2)", int64(0), true))
	res := must[sql.Result](t)(db.ExecContext(ctx, "INSERT INTO goose_db_version (version_id, is_applied) VALUES (?, ?)", int64(42), true))
	if n := must[int64](t)(res.RowsAffected()); n != 1 {
		t.Fatal(n)
	}
	if _, err := res.LastInsertId(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	var got int64
	check(t, db.QueryRowContext(ctx, "SELECT max(version_id) AS version_id FROM goose_db_version").Scan(&got))
	if got != 42 {
		t.Fatal(got)
	}
	stmt := must[*sql.Stmt](t)(db.PrepareContext(ctx, "SELECT version_id FROM goose_db_version WHERE is_applied = {applied:Bool}"))
	defer stmt.Close()
	rows := must[*sql.Rows](t)(stmt.QueryContext(ctx, sql.Named("applied", true)))
	defer rows.Close()
	ct := must[[]*sql.ColumnType](t)(rows.ColumnTypes())
	if len(ct) != 1 || ct[0].Name() != "version_id" || ct[0].DatabaseTypeName() != "Int64" || !rows.Next() {
		t.Fatalf("unexpected columns or rows: %v, %v", ct, rows.Err())
	}
	check(t, rows.Scan(&got))
	if got != 42 {
		t.Fatal(got)
	}
}

func TestRetryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state ckom.ExecutionState
		kind  ckom.ErrorKind
		retry bool
	}{
		{"unsent", ckom.ExecutionStateNotSent, ckom.ErrorKindRequestFailed, true},
		{"unknown", ckom.ExecutionStateUnknown, ckom.ErrorKindTimeout, false},
		{"rejected", ckom.ExecutionStateRejected, ckom.ErrorKindRequestFailed, false},
		{"validation", ckom.ExecutionStateNotSent, ckom.ErrorKindClientValidation, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				attempts++
				if attempts == 1 {
					return ckom.TransportResponse{}, &ckom.Error{Kind: tc.kind, ExecutionState: tc.state}
				}
				return ckom.TransportResponse{}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			_, err := db.ExecContext(t.Context(), "INSERT INTO sink VALUES (1)")
			if tc.retry {
				if err != nil || attempts != 2 {
					t.Fatalf("%d attempts, %v", attempts, err)
				}
			} else if e, ok := ckom.AsClickHouseError(err); attempts != 1 || !ok || e.ExecutionState != tc.state || errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("%d attempts, %v", attempts, err)
			}
		})
	}
}

func TestUInt64Scan(t *testing.T) {
	m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		return ckom.TransportResponse{
			Columns: []ckom.ColumnMeta{{Name: "n", Type: ckom.UInt64().TypeInfo()}},
			Rows:    [][]any{{uint64(math.MaxUint64)}},
		}, nil
	}}
	client := mockClient(t, m)
	db := must[*sql.DB](t)(OpenDB(client))
	defer db.Close()
	var u uint64
	check(t, db.QueryRowContext(t.Context(), "SELECT n").Scan(&u))
	if u != math.MaxUint64 {
		t.Fatal(u)
	}
	var s string
	check(t, db.QueryRowContext(t.Context(), "SELECT n").Scan(&s))
	if s != "18446744073709551615" {
		t.Fatal(s)
	}
	var i int64
	if err := db.QueryRowContext(t.Context(), "SELECT n").Scan(&i); err == nil {
		t.Fatal("UInt64 truncated to Int64")
	}
	strict := must[*sql.DB](t)(OpenDB(client, WithUInt64OverflowError(true)))
	defer strict.Close()
	if err := strict.QueryRowContext(t.Context(), "SELECT n").Scan(&u); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatal(err)
	}
}
