package stdsql_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ordersTable struct {
	schema.Table[ordersTable, schema.CapMergeTree]
	OrderID   schema.Col[string]
	Amount    schema.Col[cktype.Decimal]
	CreatedAt schema.Col[time.Time]
	Count     schema.Col[int64]
	Day       schema.Col[cktype.Date32]
	Created   schema.Col[cktype.Date]
	Clock     schema.Col[cktype.Time64]
	Meta      schema.Col[cktype.JSONDoc]
}

var orders = schema.Define("orders", func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
	t.OrderID, t.Amount = d.Col("order_id", schema.String()), d.Col("amount", schema.Decimal(20, 5))
	t.CreatedAt, t.Count = d.Col("created_at", schema.DateTime64(3, "UTC")), d.Col("count", schema.Int64())
	t.Day, t.Created = d.Col("day", schema.Date32()), d.Col("created", schema.Date())
	t.Clock, t.Meta = d.Col("clock", cktype.NewType[cktype.Time64]("Time64(3)")), d.Col("meta", schema.JSON())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.OrderID)
})

func check(t *testing.T, cond bool, msg string) {
	t.Helper()
	if !cond {
		t.Fatal(msg)
	}
}

type memStream struct {
	blocks []ckexec.ColumnBlock
	totals ckexec.ColumnBlock
	idx    int
}

func (s *memStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.idx >= len(s.blocks) {
		return nil, io.EOF
	}
	s.idx++
	return s.blocks[s.idx-1], nil
}
func (s *memStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}
func (s *memStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *memStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{} }
func (s *memStream) Close() error                         { return nil }

type mockExec struct {
	mu        sync.Mutex
	sessID    string
	queries   []query.CompiledPlan
	spec      query.InsertSpec
	cols      map[int][]any
	committed bool
	sessLog   []string
	queryFn   func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error)
}

func (m *mockExec) SessionID() string                             { return m.sessID }
func (m *mockExec) Retire() error                                 { return nil }
func (m *mockExec) Close() error                                  { return nil }
func (m *mockExec) CompileTarget() query.CompileTarget            { return query.DefaultTarget() }
func (m *mockExec) AppendColumnTicks(int, []int64) error          { return nil }
func (m *mockExec) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (m *mockExec) Flush(context.Context) error                   { return nil }
func (m *mockExec) Reset()                                        {}
func (m *mockExec) Commit(context.Context) error                  { m.committed = true; return nil }
func (m *mockExec) Abort(context.Context) error                   { return nil }
func (m *mockExec) Capabilities() ckexec.DriverCap {
	return ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapExtremes | ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapStreaming
}
func (m *mockExec) AppendColumnSlice(i int, sl any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if vals, ok := sl.([]any); ok {
		m.cols[i] = append(m.cols[i], vals...)
	}
	return nil
}
func (m *mockExec) QueryBlocks(ctx context.Context, p query.CompiledPlan, o ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	m.mu.Lock()
	m.queries = append(m.queries, p)
	if m.sessID != "" {
		m.sessLog = append(m.sessLog, "Q:"+p.Statement)
	}
	fn := m.queryFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, p, o...)
	}
	mk := func(ids []string, amts []cktype.Decimal, cnts []int64) *ckexec.MemBlock {
		return &ckexec.MemBlock{RowCount: len(ids), Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("order_id", ids), {ColInfo: ckexec.ColumnInfo{Name: "amount", Type: "Decimal(20, 5)"}, Slice: amts}, {ColInfo: ckexec.ColumnInfo{Name: "count", Type: "Int64"}, Slice: cnts},
		}}
	}
	return &memStream{blocks: []ckexec.ColumnBlock{mk([]string{"o1", "o2"}, []cktype.Decimal{cktype.MustParseDecimal("10.50000"), cktype.MustParseDecimal("20.25000")}, []int64{1, 2})},
		totals: mk([]string{"ALL"}, []cktype.Decimal{cktype.MustParseDecimal("30.75000")}, []int64{3})}, nil
}
func (m *mockExec) ExecPlan(_ context.Context, p query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	m.mu.Lock()
	if m.sessID != "" {
		m.sessLog = append(m.sessLog, "E:"+p.Statement)
	}
	m.mu.Unlock()
	return ckexec.ExecSummary{WrittenRows: 2}, nil
}
func (m *mockExec) OpenInsert(_ context.Context, spec query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spec, m.cols, m.committed = spec, make(map[int][]any), false
	return m, nil
}
func (m *mockExec) OpenSession(_ context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	m.mu.Lock()
	m.sessID = cfg.ID
	m.mu.Unlock()
	return m, nil
}

func TestStdSQLRoundTripBatchSessionAndTypes(t *testing.T) {
	tgt := stdsql.Target()
	plan, e1 := query.From(orders).Select(orders.OrderID).Where(orders.Amount.Eq(cktype.MustParseDecimal("42.50000")), orders.OrderID.Eq("o1")).ToSQL(query.WithTarget(tgt))
	call, e2 := stdsql.Compile(plan)
	na := call.Args[0].(sql.NamedArg)
	v, e3 := na.Value.(driver.Valuer).Value()
	_, e4 := stdsql.Compile(query.CompiledPlan{Statement: "SELECT {ckp_1:String}", OrderedParams: []query.BoundParam{{Name: "ckp_1", Value: cktype.None[string]()}}})
	check(t, e1 == nil && e2 == nil && e3 == nil && tgt.SettingsMode == query.SettingsInlineForced && tgt.ParamDialect == query.ParamClickHouseNamedStd &&
		len(call.Args) == 2 && na.Name == "ckp_1" && v == "42.50000" && errors.Is(e4, stdsql.ErrUnsupportedValue), "Target/Compile")

	mock := &mockExec{}
	sqlDB, err := stdsql.OpenDB(mock)
	check(t, err == nil && sqlDB.PingContext(t.Context()) == nil, "OpenDB/Ping")
	defer sqlDB.Close()
	wrapped := stdsql.Wrap(sqlDB)
	res, err := ckexec.ScanStructs[struct {
		OrderID string         `ch:"order_id"`
		Amount  cktype.Decimal `ch:"amount"`
		Count   int64          `ch:"count"`
	}](t.Context(), wrapped, query.From(orders).Select(orders.OrderID, expr.Sum(orders.Amount).As("amount"), expr.Sum(orders.Count).As("count")).Where(orders.Count.Gt(int64(0))).GroupBy(orders.OrderID).WithTotals())
	spec, _ := query.InsertInto(orders).Columns(orders.OrderID, orders.Count).BatchSpec()
	ib, _ := ckexec.NewInsertBlock(t.Context(), wrapped, spec)
	idW, _ := ib.Col(orders.OrderID)
	cntW, _ := ib.Col(orders.Count)
	idW.AppendSlice([]string{"ord_a", "ord_b"})
	cntW.AppendSlice([]int64{10, 20})
	conn, _ := sqlDB.Conn(t.Context())
	defer conn.Close()
	val, e2 := ckexec.Scalar[string](t.Context(), stdsql.Wrap(conn), query.From(orders).Select(orders.OrderID))
	check(t, err == nil && len(res.Rows) == 2 && res.Rows[0].Amount.String() == "10.50000" && len(res.Totals) == 1 && res.Totals[0].Count == 3 &&
		ib.Commit(t.Context()) == nil && mock.committed && mock.cols[0][1] == "ord_b" && ib.Close() == nil && e2 == nil && val == "o1", "Totals/batch/Conn")

	sessDB, _ := stdsql.OpenDB(mock, stdsql.WithSessionTransactions())
	defer sessDB.Close()
	tx, _ := sessDB.BeginTx(t.Context(), nil)
	_, e1 = tx.ExecContext(t.Context(), "INSERT INTO orders (order_id) VALUES (?)", "tx1")
	_, e2 = ckexec.Scalar[string](t.Context(), stdsql.Wrap(tx), query.From(orders).Select(orders.OrderID))
	e3 = tx.Commit()
	tx2, _ := sessDB.BeginTx(t.Context(), nil)
	log := strings.Join(mock.sessLog, "|")
	check(t, e1 == nil && e2 == nil && e3 == nil && tx2.Rollback() == nil && strings.Contains(log, "E:BEGIN TRANSACTION") && strings.Contains(log, "E:COMMIT"), "session tx")

	mock.queryFn = func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
		return &memStream{blocks: []ckexec.ColumnBlock{&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "u64_ok", Type: "UInt64"}, Slice: []uint64{123}},
			{ColInfo: ckexec.ColumnInfo{Name: "u64_big", Type: "UInt64"}, Slice: []uint64{uint64(1)<<63 + 5}},
			{ColInfo: ckexec.ColumnInfo{Name: "opt_str", Type: "Nullable(String)"}, Slice: []any{nil}},
			{ColInfo: ckexec.ColumnInfo{Name: "ts", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}},
		}}}}, nil
	}
	exRes, e1 := sqlDB.ExecContext(t.Context(), "OPTIMIZE TABLE orders")
	_, idErr := exRes.LastInsertId()
	n, e2 := exRes.RowsAffected()
	rows, e3 := sqlDB.QueryContext(t.Context(), "SELECT u64_ok, u64_big, opt_str, ts FROM t")
	check(t, e1 == nil && idErr != nil && e2 == nil && n == 2 && e3 == nil, "Exec/Query")
	defer rows.Close()
	cts, _ := rows.ColumnTypes()
	var u1 int64
	var u2 string
	var opt sql.NullString
	var ts time.Time
	nul, ok := cts[2].Nullable()
	pw := stdsql.Wrap(sqlDB, stdsql.WithPositional(), stdsql.WithBlockSize(128))
	_, e4 = pw.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})
	check(t, len(cts) == 4 && cts[0].DatabaseTypeName() == "UInt64" && ok && nul && cts[3].ScanType() != nil &&
		rows.Next() && rows.Scan(&u1, &u2, &opt, &ts) == nil && u1 == 123 && u2 == "9223372036854775813" && !opt.Valid && ts.Year() == 2026 &&
		pw.CompileTarget().ParamDialect == query.ParamPositionalQMark && e4 == nil, "ColumnTypes/Positional")

	mock.queries = nil
	d32, _ := cktype.NewDate32(2026, 3, 15)
	d16, _ := cktype.NewDate(2026, 3, 15)
	t64, _ := cktype.ParseTime64("12:30:45.123", 3)
	jdoc, _ := cktype.ParseJSONDoc([]byte(`{"env":"prod"}`))
	for _, pos := range []bool{false, true} {
		func() {
			plan, _ := query.From(orders).Select(orders.OrderID).Where(orders.OrderID.In("a", "b"), orders.Day.Eq(d32), orders.Created.Eq(d16), orders.Clock.Eq(t64), orders.Meta.Eq(jdoc)).ToSQL(query.WithTarget(stdsql.Target(pos)))
			call, err := stdsql.Compile(plan, pos)
			rawArg := call.Args[0]
			if na, ok := rawArg.(sql.NamedArg); ok {
				rawArg = na.Value
			}
			fv, e2 := rawArg.(driver.Valuer).Value()
			r, e3 := sqlDB.QueryContext(t.Context(), call.SQL, call.Args...)
			if r != nil {
				defer func() { _ = r.Close() }()
			}
			check(t, err == nil && e2 == nil && fv == "['a','b']" && e3 == nil, "rich param roundtrip")
		}()
	}
	for _, run := range []struct {
		s string
		a []any
	}{
		{"SELECT order_id FROM t WHERE order_id IN ? AND day IN ? AND empty_arr IN ?", []any{[]string{"x", "y"}, []cktype.Date32{d32}, []int32{}}},
		{"SELECT order_id FROM t GROUP BY order_id WITH TOTALS", nil},
		{"WITH totals AS (SELECT 1 AS order_id) SELECT order_id FROM totals WHERE order_id != 'with totals'", nil},
	} {
		func() {
			r, err := sqlDB.QueryContext(t.Context(), run.s, run.a...)
			if r != nil {
				defer func() { _ = r.Close() }()
			}
			check(t, err == nil, run.s)
		}()
	}
	for i := range 2 {
		ps := mock.queries[i].OrderedParams
		check(t, ps[0].Type.Kind() == chtype.Array && reflect.DeepEqual(ps[0].Value, []string{"a", "b"}) &&
			ps[1].Type.Kind() == chtype.Date32 && ps[2].Type.Kind() == chtype.Date && ps[3].Type.Kind() == chtype.Time64 && ps[4].Type.Kind() == chtype.JSON, "plan params")
	}
	ps := mock.queries[2].OrderedParams
	btx, _ := sqlDB.BeginTx(t.Context(), nil)
	stmt, _ := btx.PrepareContext(t.Context(), "INSERT INTO batch_items (id, opt_day, uid) VALUES (?, ?, ?)")
	defer stmt.Close()
	uid := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	_, e1 = stmt.ExecContext(t.Context(), int64(1), nil, uid)
	_, e2 = stmt.ExecContext(t.Context(), int64(2), d32, uid.String())
	check(t, ps[0].Type.Format() == "Array(String)" && ps[1].Type.Format() == "Array(Date32)" && ps[2].Type.Format() == "Array(Int32)" &&
		mock.queries[3].WithTotals && mock.queries[3].RequiredCaps&query.CapTotals != 0 && !mock.queries[4].WithTotals &&
		e1 == nil && e2 == nil && btx.Commit() == nil && len(mock.spec.Columns) == 3 &&
		mock.spec.Columns[0].TypeSQL == "Int64" && mock.spec.Columns[1].TypeSQL == "Nullable(Date32)" &&
		mock.spec.Columns[2].TypeSQL == "UUID" && mock.cols[2][1] == uid, "slices/totals/batch")
}
