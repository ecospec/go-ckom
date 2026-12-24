package stdsql_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"testing"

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
}
