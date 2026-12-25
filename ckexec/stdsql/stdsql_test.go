package stdsql_test

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type stubConn struct{ rows [][]driver.Value }

func (c *stubConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *stubConn) Driver() driver.Driver                        { return nil }
func (c *stubConn) Prepare(string) (driver.Stmt, error)          { return c, nil }
func (c *stubConn) Close() error                                 { return nil }
func (c *stubConn) Begin() (driver.Tx, error)                    { return nil, nil }
func (c *stubConn) NumInput() int                                { return -1 }
func (c *stubConn) Exec(args []driver.Value) (driver.Result, error) {
	c.rows = append(c.rows, append([]driver.Value(nil), args...))
	return driver.RowsAffected(1), nil
}
func (c *stubConn) Query([]driver.Value) (driver.Rows, error) { return &stubRows{rows: c.rows}, nil }

type stubRows struct {
	rows [][]driver.Value
	idx  int
}

func (*stubRows) Columns() []string { return []string{"id", "label"} }
func (*stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func TestWrapCompileExecAndQuery(t *testing.T) {
	type tblDef struct {
		schema.Table[tblDef, schema.CapPlain]
		ID    schema.Col[uint64]
		Label schema.Col[string]
	}
	tbl := schema.Define("items", func(t *tblDef, d *schema.Def[schema.CapPlain]) {
		t.ID, t.Label = d.Col("id", schema.UInt64()), d.Col("label", schema.String())
		d.Engine(schema.Memory())
	})
	plan, _ := query.From(tbl).Select(tbl.ID, tbl.Label).Where(tbl.ID.Eq(1)).ToSQL(query.WithTarget(stdsql.Target(true)))
	if call, err := stdsql.Compile(plan, true); err != nil || len(call.Args) != 1 {
		t.Fatalf("Compile = (%+v, %v)", call, err)
	}
	if _, err := stdsql.Compile(query.CompiledPlan{Statement: "SELECT 1; DROP TABLE x"}, false); err == nil {
		t.Fatal("expected multi-statement error")
	}
	db := sql.OpenDB(&stubConn{})
	defer func() { _ = db.Close() }()
	w := stdsql.Wrap(db, stdsql.WithPositional(), stdsql.WithBlockSize(2))
	ins1, _ := query.InsertInto(tbl).Columns(tbl.ID, tbl.Label).Row(tbl.ID.Set(1), tbl.Label.Set("a")).ToSQL(query.WithTarget(w.CompileTarget()))
	ins2, _ := query.InsertInto(tbl).Columns(tbl.ID, tbl.Label).Row(tbl.ID.Set(2), tbl.Label.Set("b")).ToSQL(query.WithTarget(w.CompileTarget()))
	if sum, err := w.ExecPlan(t.Context(), ins1); err != nil || sum.WrittenRows != 1 {
		t.Fatalf("ExecPlan = (%+v, %v)", sum, err)
	}
	if _, err := w.ExecPlan(t.Context(), ins2); err != nil {
		t.Fatal(err)
	}
	type row struct {
		ID    uint64 `ch:"id"`
		Label string `ch:"label"`
	}
	if res, err := ckexec.ScanStructs[row](t.Context(), w, query.From(tbl).Select(tbl.ID, tbl.Label)); err != nil || len(res.Rows) != 2 || res.Rows[1].Label != "b" {
		t.Fatalf("ScanStructs = (%+v, %v)", res.Rows, err)
	}

	// Verify pre-compiled DefaultTarget plan rewriting, DateTime64 sub-second preservation, Settings inlining, honest QueryID, and SEC-005 error mapping.
	type tsTblDef struct {
		schema.Table[tsTblDef, schema.CapPlain]
		ID        schema.Col[uint64]
		CreatedAt schema.Col[time.Time]
	}
	tsTbl := schema.Define("ts_items", func(t *tsTblDef, d *schema.Def[schema.CapPlain]) {
		t.ID, t.CreatedAt = d.Col("id", schema.UInt64()), d.Col("created_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.Memory())
	})
	ts := time.Date(2026, 3, 10, 14, 20, 30, 456_000_000, time.UTC)
	precompiled, err := query.From(tsTbl).Select(tsTbl.ID).Where(tsTbl.CreatedAt.Eq(ts)).Settings(query.Setting("max_threads", 1)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	posCall, err := stdsql.Compile(precompiled, true)
	if err != nil || !strings.Contains(posCall.SQL, "= ?") || len(posCall.Args) != 1 || posCall.Args[0] != "2026-03-10 14:20:30.456" {
		t.Fatalf("positional precompiledDateTime64 mismatch: call=%+v err=%v", posCall, err)
	}

	rec := &recordingDBTX{}
	recWrap := stdsql.Wrap(rec, stdsql.WithPositional())
	sum, err := ckexec.Run(t.Context(), recWrap,
		query.From(tsTbl).Select(tsTbl.ID).Settings(query.Setting("max_threads", 1)),
		ckexec.WithQueryID("qid_123"),
		ckexec.WithSettings(query.Setting("max_threads", 1), query.Setting("max_execution_time", 5)),
	)
	if err != nil || sum.QueryID != "" || strings.Count(rec.lastSQL, "SETTINGS") != 1 || !strings.Contains(rec.lastSQL, "max_threads = 1") || !strings.Contains(rec.lastSQL, "max_execution_time = 5") {
		t.Fatalf("settings/queryID mismatch: sum=%+v sql=%q err=%v", sum, rec.lastSQL, err)
	}

	rec.nextErr = &mockCHException{Code: 497, Name: "DB::Exception", Message: "user_ro: Not enough privileges for 'TOP_SECRET_VALUE'"}
	_, pErr := ckexec.Run(t.Context(), recWrap, query.CompiledPlan{Statement: "SELECT 1"})
	ce, ok := ckexec.AsClickHouseError(pErr)
	if !ok || ce.ClickHouseCode != 497 || strings.Contains(pErr.Error(), "TOP_SECRET_VALUE") || ce.Exception == nil || !strings.Contains(ce.Exception.Message, "user_ro") {
		t.Fatalf("SEC-005 driver exception mapping failed: ok=%v ce=%+v err=%q", ok, ce, pErr)
	}

	rec.nextErr = errors.New("Cannot parse string 'SECRET_TOKEN_XYZ_12345' as UInt64")
	_, rawErr := ckexec.Run(t.Context(), recWrap, query.CompiledPlan{Statement: "SELECT 1"})
	ceRaw, okRaw := ckexec.AsClickHouseError(rawErr)
	if !okRaw || strings.Contains(rawErr.Error(), "SECRET_TOKEN_XYZ_12345") || ceRaw.Exception == nil {
		t.Fatalf("SEC-005 plain error redaction failed: ok=%v ce=%+v err=%q", okRaw, ceRaw, rawErr)
	}
}

type mockCHException struct {
	Code    int32
	Name    string
	Message string
}

func (e *mockCHException) Error() string { return e.Message }

type recordingDBTX struct {
	lastSQL  string
	lastArgs []any
	nextErr  error
}

func (r *recordingDBTX) QueryContext(_ context.Context, q string, args ...any) (*sql.Rows, error) {
	r.lastSQL, r.lastArgs = q, args
	return nil, cmp.Or(r.nextErr, errors.New("no rows"))
}
func (r *recordingDBTX) ExecContext(_ context.Context, q string, args ...any) (sql.Result, error) {
	r.lastSQL, r.lastArgs = q, args
	if r.nextErr != nil {
		return nil, r.nextErr
	}
	return driver.RowsAffected(1), nil
}
