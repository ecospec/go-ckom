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
}

var orders = schema.Define("orders", func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
	t.OrderID = d.Col("order_id", schema.String())
	t.Amount = d.Col("amount", schema.Decimal(20, 5))
	t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
	t.Count = d.Col("count", schema.Int64())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.OrderID)
})

type memStream struct {
	blocks   []ckexec.ColumnBlock
	totals   ckexec.ColumnBlock
	extremes ckexec.ColumnBlock
	idx      int
}

func (s *memStream) NextBlock(_ context.Context) (ckexec.ColumnBlock, error) {
	if s.idx >= len(s.blocks) {
		return nil, io.EOF
	}
	b := s.blocks[s.idx]
	s.idx++
	return b, nil
}
func (s *memStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}
func (s *memStream) Extremes() (ckexec.ColumnBlock, bool) {
	return s.extremes, s.extremes != nil && s.extremes.Rows() > 0
}
func (s *memStream) Stats() ckexec.QueryStats { return ckexec.QueryStats{} }
func (s *memStream) Close() error             { return nil }

type recordingSink struct {
	mu        sync.Mutex
	cols      map[int][]any
	committed bool
	aborted   bool
}

func (s *recordingSink) AppendColumnSlice(colIdx int, slice any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cols == nil {
		s.cols = make(map[int][]any)
	}
	if vals, ok := slice.([]any); ok {
		s.cols[colIdx] = append(s.cols[colIdx], vals...)
	}
	return nil
}
func (s *recordingSink) AppendColumnTicks(int, []int64) error          { return nil }
func (s *recordingSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (s *recordingSink) Flush(context.Context) error                   { return nil }
func (s *recordingSink) Reset()                                        {}
func (s *recordingSink) Commit(context.Context) error                  { s.committed = true; return nil }
func (s *recordingSink) Abort(context.Context) error                   { s.aborted = true; return nil }
func (s *recordingSink) Close() error                                  { return nil }

type mockExec struct {
	mu          sync.Mutex
	queries     []query.CompiledPlan
	execs       []query.CompiledPlan
	sink        *recordingSink
	sessionLogs []string
	queryFn     func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error)
}

func (m *mockExec) Capabilities() ckexec.DriverCap {
	return ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapExtremes | ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapStreaming
}
func (m *mockExec) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

func (m *mockExec) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	m.mu.Lock()
	m.queries = append(m.queries, plan)
	fn := m.queryFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, plan, opts...)
	}

	d1, _ := cktype.ParseDecimal("10.50000")
	d2, _ := cktype.ParseDecimal("20.25000")
	dtot, _ := cktype.ParseDecimal("30.75000")
	blk := &ckexec.MemBlock{
		RowCount: 2,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("order_id", []string{"o1", "o2"}),
			{ColInfo: ckexec.ColumnInfo{Name: "amount", Type: "Decimal(20, 5)"}, Slice: []cktype.Decimal{d1, d2}},
			{ColInfo: ckexec.ColumnInfo{Name: "count", Type: "Int64"}, Slice: []int64{1, 2}},
		},
	}
	tot := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			ckexec.NewStringColumn("order_id", []string{"ALL"}),
			{ColInfo: ckexec.ColumnInfo{Name: "amount", Type: "Decimal(20, 5)"}, Slice: []cktype.Decimal{dtot}},
			{ColInfo: ckexec.ColumnInfo{Name: "count", Type: "Int64"}, Slice: []int64{3}},
		},
	}
	return &memStream{blocks: []ckexec.ColumnBlock{blk}, totals: tot}, nil
}

func (m *mockExec) ExecPlan(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	m.mu.Lock()
	m.execs = append(m.execs, plan)
	m.mu.Unlock()
	return ckexec.ExecSummary{WrittenRows: 2}, nil
}

func (m *mockExec) OpenInsert(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sink = &recordingSink{}
	return m.sink, nil
}

func (m *mockExec) OpenSession(_ context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	return &mockSessHandle{id: cfg.ID, parent: m}, nil
}

type mockSessHandle struct {
	id     string
	parent *mockExec
}

func (h *mockSessHandle) SessionID() string               { return h.id }
func (h *mockSessHandle) Capabilities() ckexec.DriverCap  { return h.parent.Capabilities() }
func (h *mockSessHandle) CompileTarget() query.CompileTarget { return h.parent.CompileTarget() }
func (h *mockSessHandle) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	h.parent.mu.Lock()
	h.parent.sessionLogs = append(h.parent.sessionLogs, "Q:"+plan.Statement)
	h.parent.mu.Unlock()
	return h.parent.QueryBlocks(ctx, plan, opts...)
}
func (h *mockSessHandle) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	h.parent.mu.Lock()
	h.parent.sessionLogs = append(h.parent.sessionLogs, "E:"+plan.Statement)
	h.parent.mu.Unlock()
	return h.parent.ExecPlan(ctx, plan, opts...)
}
func (h *mockSessHandle) Retire() error { return nil }
func (h *mockSessHandle) Close() error  { return nil }

func TestCompileAndTarget(t *testing.T) {
	tgt := stdsql.Target()
	if tgt.SettingsMode != query.SettingsInlineForced || tgt.ParamPrefix != "ckp_" || tgt.ParamDialect != query.ParamClickHouseNamedStd {
		t.Fatalf("unexpected Target(): %+v", tgt)
	}

	dec, _ := cktype.ParseDecimal("42.12500")
	q := query.From(orders).
		Select(orders.OrderID, orders.Amount).
		Where(orders.Amount.Gt(dec), orders.OrderID.Eq("o1"))
	plan, err := q.ToSQL(query.WithTarget(stdsql.Target()))
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	call, err := stdsql.Compile(plan)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if len(call.Args) != 2 {
		t.Fatalf("expected 2 named args, got %d", len(call.Args))
	}
	if na, ok := call.Args[0].(sql.NamedArg); !ok || na.Name != "ckp_1" {
		t.Fatalf("expected sql.NamedArg ckp_1, got %#v", call.Args[0])
	}

	// Unset 3-state Optional must fail fast in Compile
	badPlan := query.CompiledPlan{
		Statement: "SELECT {ckp_1:String}",
		OrderedParams: []query.BoundParam{
			{Name: "ckp_1", Value: cktype.None[string]()},
		},
	}
	if _, err := stdsql.Compile(badPlan); !errors.Is(err, stdsql.ErrUnsupportedValue) {
		t.Fatalf("expected ErrUnsupportedValue for unset Optional, got %v", err)
	}
}

func TestOpenDBAndWrapFullRoundTripWithTotalsAndBatch(t *testing.T) {
	mock := &mockExec{}
	sqlDB, err := stdsql.OpenDB(mock)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer sqlDB.Close()

	if err := sqlDB.PingContext(t.Context()); err != nil {
		t.Fatalf("PingContext: %v", err)
	}

	// 1. Wrap(*sql.DB) -> ScanStructs with WITH TOTALS roundtrip via driver.RowsNextResultSet!
	wrapped := stdsql.Wrap(sqlDB)
	type OrderRow struct {
		OrderID string         `ch:"order_id"`
		Amount  cktype.Decimal `ch:"amount"`
		Count   int64          `ch:"count"`
	}
	q := query.From(orders).
		Select(orders.OrderID, expr.Sum(orders.Amount).As("amount"), expr.Sum(orders.Count).As("count")).
		Where(orders.Count.Gt(int64(0))).
		GroupBy(orders.OrderID).
		WithTotals()

	res, err := ckexec.ScanStructs[OrderRow](t.Context(), wrapped, q)
	if err != nil {
		t.Fatalf("ScanStructs over wrapped *sql.DB: %v", err)
	}
	if len(res.Rows) != 2 || res.Rows[0].OrderID != "o1" || res.Rows[0].Amount.String() != "10.50000" {
		t.Fatalf("unexpected rows: %+v", res.Rows)
	}
	if len(res.Totals) != 1 || res.Totals[0].OrderID != "ALL" || res.Totals[0].Amount.String() != "30.75000" || res.Totals[0].Count != 3 {
		t.Fatalf("WITH TOTALS roundtrip via NextResultSet failed: %+v", res.Totals)
	}

	// 2. Wrap(*sql.DB) BatchExecutor -> OpenDB default Native insert-batch BeginTx!
	spec, err := query.InsertInto(orders).Columns(orders.OrderID, orders.Count).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}
	ib, err := ckexec.NewInsertBlock(t.Context(), wrapped, spec)
	if err != nil {
		t.Fatalf("NewInsertBlock via stdsql.Wrap(*sql.DB): %v", err)
	}
	idW, _ := ib.Col(orders.OrderID)
	cntW, _ := ib.Col(orders.Count)
	idW.AppendSlice([]string{"ord_a", "ord_b"})
	cntW.AppendSlice([]int64{10, 20})
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatalf("InsertBlock Commit via stdsql.Wrap: %v", err)
	}
	_ = ib.Close()

	mock.mu.Lock()
	if mock.sink == nil || !mock.sink.committed || len(mock.sink.cols[0]) != 2 || mock.sink.cols[0][1] != "ord_b" {
		t.Fatalf("unexpected batch sink state: %+v", mock.sink)
	}
	mock.mu.Unlock()

	// 3. Wrap(*sql.Conn) works cleanly
	conn, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	val, err := ckexec.Scalar[string](t.Context(), stdsql.Wrap(conn), query.From(orders).Select(orders.OrderID))
	if err != nil || val != "o1" {
		t.Fatalf("Wrap(*sql.Conn) Scalar failed: (%q, %v)", val, err)
	}
}

func TestOpenDBWithSessionTransactions(t *testing.T) {
	mock := &mockExec{}
	sqlDB, err := stdsql.OpenDB(mock, stdsql.WithSessionTransactions())
	if err != nil {
		t.Fatalf("OpenDB(WithSessionTransactions): %v", err)
	}
	defer sqlDB.Close()

	// Commit flow
	tx, err := sqlDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(t.Context(), "INSERT INTO orders (order_id) VALUES (?)", "tx1"); err != nil {
		t.Fatalf("tx.ExecContext: %v", err)
	}
	// Wrap(*sql.Tx) works inside an explicit session transaction!
	if _, err := ckexec.Scalar[string](t.Context(), stdsql.Wrap(tx), query.From(orders).Select(orders.OrderID)); err != nil {
		t.Fatalf("Wrap(*sql.Tx) query failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("tx.Commit: %v", err)
	}

	// Rollback flow
	tx2, err := sqlDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx 2: %v", err)
	}
	if err := tx2.Rollback(); err != nil {
		t.Fatalf("tx2.Rollback: %v", err)
	}

	mock.mu.Lock()
	logStr := strings.Join(mock.sessionLogs, " | ")
	mock.mu.Unlock()
	if !strings.Contains(logStr, "E:BEGIN TRANSACTION") ||
		!strings.Contains(logStr, "E:COMMIT") ||
		!strings.Contains(logStr, "E:ROLLBACK") {
		t.Fatalf("unexpected session transaction log: %s", logStr)
	}
}

func TestStdSQLColumnTypesValuerAndPositionalWrap(t *testing.T) {
	// Verify driver.Valuer wrapping for cktype.SQLValue() values in Compile().
	dec := cktype.MustParseDecimal("42.50000")
	q := query.From(orders).Select(orders.OrderID).Where(orders.Amount.Eq(dec))
	plan, err := q.ToSQL(query.WithTarget(stdsql.Target()))
	if err != nil {
		t.Fatalf("ToSQL: %v", err)
	}
	call, err := stdsql.Compile(plan)
	if err != nil {
		t.Fatalf("stdsql.Compile: %v", err)
	}
	if len(call.Args) != 1 {
		t.Fatalf("expected 1 named arg, got %d", len(call.Args))
	}
	na, ok := call.Args[0].(sql.NamedArg)
	if !ok {
		t.Fatalf("expected sql.NamedArg, got %T", call.Args[0])
	}
	dv, ok := na.Value.(driver.Valuer)
	if !ok {
		t.Fatalf("expected driver.Valuer wrapper, got %T", na.Value)
	}
	gotVal, err := dv.Value()
	if err != nil || gotVal != "42.50000" {
		t.Fatalf("driver.Valuer.Value() = (%v, %v), want 42.50000", gotVal, err)
	}

	// Verify ColumnTypes (DatabaseTypeName, Nullable, ScanType), UInt64 normal & >MaxInt64,
	// PingContext, ExecContext Result, and Wrap with WithPositional/ExecPlan.
	u64Big := uint64(1)<<63 + 5
	richBlk := &ckexec.MemBlock{
		RowCount: 1,
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "u64_ok", Type: "UInt64"}, Slice: []uint64{123}},
			{ColInfo: ckexec.ColumnInfo{Name: "u64_big", Type: "UInt64"}, Slice: []uint64{u64Big}},
			{ColInfo: ckexec.ColumnInfo{Name: "opt_str", Type: "Nullable(String)"}, Slice: []any{nil}},
			{ColInfo: ckexec.ColumnInfo{Name: "ts", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}},
		},
	}
	mock := &mockExec{
		queryFn: func(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			return &memStream{blocks: []ckexec.ColumnBlock{richBlk}}, nil
		},
	}
	sqlDB, err := stdsql.OpenDB(mock)
	if err != nil {
		t.Fatalf("OpenDB: %v", err)
	}
	defer sqlDB.Close()

	if err := sqlDB.PingContext(t.Context()); err != nil {
		t.Fatalf("PingContext: %v", err)
	}
	execRes, err := sqlDB.ExecContext(t.Context(), "OPTIMIZE TABLE orders")
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if _, err := execRes.LastInsertId(); err == nil {
		t.Fatal("expected unsupported LastInsertId error")
	}
	if n, err := execRes.RowsAffected(); err != nil || n != 2 {
		t.Fatalf("expected RowsAffected()=2, got (%d, %v)", n, err)
	}

	rows, err := sqlDB.QueryContext(t.Context(), "SELECT u64_ok, u64_big, opt_str, ts FROM t")
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer rows.Close()

	colTypes, err := rows.ColumnTypes()
	if err != nil || len(colTypes) != 4 {
		t.Fatalf("ColumnTypes: len=%d err=%v", len(colTypes), err)
	}
	if colTypes[0].DatabaseTypeName() != "UInt64" {
		t.Fatalf("expected UInt64 type name, got %q", colTypes[0].DatabaseTypeName())
	}
	if nul, ok := colTypes[2].Nullable(); !ok || !nul {
		t.Fatalf("expected Nullable(String) to report nullable=true, got (%v, %v)", nul, ok)
	}
	if colTypes[3].ScanType() == nil {
		t.Fatal("expected non-nil ScanType for DateTime64")
	}
	if !rows.Next() {
		t.Fatal("expected 1 row")
	}
	var u1 int64
	var u2 string
	var opt sql.NullString
	var ts time.Time
	if err := rows.Scan(&u1, &u2, &opt, &ts); err != nil {
		t.Fatalf("rows.Scan: %v", err)
	}
	if u1 != 123 || u2 != "9223372036854775813" || opt.Valid || ts.Year() != 2026 {
		t.Fatalf("unexpected scanned values: u1=%d u2=%q opt=%+v ts=%v", u1, u2, opt, ts)
	}

	// Wrap with WithPositional + WithBlockSize + ExecPlan.
	wrapped := stdsql.Wrap(sqlDB, stdsql.WithPositional(), stdsql.WithBlockSize(128))
	if wrapped.CompileTarget().ParamDialect != query.ParamPositionalQMark {
		t.Fatalf("expected ParamPositionalQMark, got %v", wrapped.CompileTarget().ParamDialect)
	}
	if _, err := wrapped.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"}); err != nil {
		t.Fatalf("wrapped.ExecPlan: %v", err)
	}
}

type richParamTable struct {
	schema.Table[richParamTable, schema.CapMergeTree]
	OrderID schema.Col[string]
	Day     schema.Col[cktype.Date32]
	Created schema.Col[cktype.Date]
	Clock   schema.Col[cktype.Time64]
	Meta    schema.Col[cktype.JSONDoc]
}

var richParamsTbl = schema.Define("rich_params", func(t *richParamTable, d *schema.Def[schema.CapMergeTree]) {
	t.OrderID = d.Col("order_id", schema.String())
	t.Day = d.Col("day", schema.Date32())
	t.Created = d.Col("created", schema.Date())
	t.Clock = d.Col("clock", cktype.NewType[cktype.Time64]("Time64(3)"))
	t.Meta = d.Col("meta", schema.JSON())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.OrderID)
})

type capturingBatchSink struct {
	spec query.InsertSpec
	cols map[int][]any
}

func (s *capturingBatchSink) AppendColumnSlice(colIdx int, slice any) error {
	if s.cols == nil {
		s.cols = make(map[int][]any)
	}
	if vals, ok := slice.([]any); ok {
		s.cols[colIdx] = append(s.cols[colIdx], vals...)
	}
	return nil
}
func (s *capturingBatchSink) AppendColumnTicks(int, []int64) error          { return nil }
func (s *capturingBatchSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (s *capturingBatchSink) Flush(context.Context) error                   { return nil }
func (s *capturingBatchSink) Reset()                                        {}
func (s *capturingBatchSink) Commit(context.Context) error                  { return nil }
func (s *capturingBatchSink) Abort(context.Context) error                   { return nil }
func (s *capturingBatchSink) Close() error                                  { return nil }

func TestWave2BArrayParamsDate32WithTotalsAndBatchTxTypes(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []query.CompiledPlan
		batchSin *capturingBatchSink
	)
	mock := &mockExec{
		queryFn: func(_ context.Context, plan query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
			mu.Lock()
			captured = append(captured, plan)
			mu.Unlock()
			blk := &ckexec.MemBlock{
				RowCount: 1,
				Cols: []*ckexec.MemColumn{
					ckexec.NewStringColumn("order_id", []string{"ok"}),
				},
			}
			return &memStream{blocks: []ckexec.ColumnBlock{blk}}, nil
		},
	}

	sqlDB, err := stdsql.OpenDB(mock)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	// 1. Array(T) .In(...) & Date32/Date/Time64/JSON via stdsql.Compile (named AND positional).
	d32, _ := cktype.NewDate32(2026, 3, 15)
	d16, _ := cktype.NewDate(2026, 3, 15)
	t64, _ := cktype.ParseTime64("12:30:45.123", 3)
	jdoc, _ := cktype.ParseJSONDoc([]byte(`{"env":"prod"}`))

	for _, positional := range []bool{false, true} {
		q := query.From(richParamsTbl).
			Select(richParamsTbl.OrderID).
			Where(
				richParamsTbl.OrderID.In("a", "b"),
				richParamsTbl.Day.Eq(d32),
				richParamsTbl.Created.Eq(d16),
				richParamsTbl.Clock.Eq(t64),
				richParamsTbl.Meta.Eq(jdoc),
			)
		plan, err := q.ToSQL(query.WithTarget(stdsql.Target(positional)))
		if err != nil {
			t.Fatalf("ToSQL(pos=%v): %v", positional, err)
		}
		call, err := stdsql.Compile(plan, positional)
		if err != nil {
			t.Fatalf("Compile(pos=%v): %v", positional, err)
		}
		// Ensure driver.Valuer fallback still works for external drivers.
		rawArg := call.Args[0]
		if na, ok := rawArg.(sql.NamedArg); ok {
			rawArg = na.Value
		}
		if dv, ok := rawArg.(driver.Valuer); !ok {
			t.Fatalf("expected driver.Valuer on Array arg, got %T", rawArg)
		} else if fv, err := dv.Value(); err != nil || fv != "['a','b']" {
			t.Fatalf("external fallback Value() = (%v, %v), want ['a','b']", fv, err)
		}

		func() {
			rows, err := sqlDB.QueryContext(t.Context(), call.SQL, call.Args...)
			if err != nil {
				t.Fatalf("QueryContext(pos=%v): %v", positional, err)
			}
			defer func() { _ = rows.Close() }()
		}()
	}

	// Direct typed slice parameters on OpenDB without Compile().
	func() {
		rows, err := sqlDB.QueryContext(t.Context(), "SELECT order_id FROM t WHERE order_id IN ? AND day IN ? AND empty_arr IN ?",
			[]string{"x", "y"},
			[]cktype.Date32{d32},
			[]int32{},
		)
		if err != nil {
			t.Fatalf("direct typed slice QueryContext: %v", err)
		}
		defer func() { _ = rows.Close() }()
	}()

	// 2. WITH TOTALS detection (real clause vs CTE / string / subquery).
	for _, sqlText := range []string{
		"SELECT order_id FROM t GROUP BY order_id WITH TOTALS",
		"WITH totals AS (SELECT 1 AS order_id) SELECT order_id FROM totals WHERE order_id != 'with totals'",
	} {
		func() {
			r, qErr := sqlDB.QueryContext(t.Context(), sqlText)
			if qErr != nil {
				t.Fatalf("QueryContext(%q): %v", sqlText, qErr)
			}
			defer func() { _ = r.Close() }()
		}()
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 5 {
		t.Fatalf("expected 5 captured plans, got %d", len(captured))
	}
	for idx := range 2 {
		p := captured[idx]
		if p.OrderedParams[0].Type.Kind() != chtype.Array || !reflect.DeepEqual(p.OrderedParams[0].Value, []string{"a", "b"}) {
			t.Fatalf("plan[%d] param 0 did not preserve Array(String): %+v", idx, p.OrderedParams[0])
		}
		if p.OrderedParams[1].Type.Kind() != chtype.Date32 || p.OrderedParams[1].Value != d32 {
			t.Fatalf("plan[%d] param 1 did not preserve Date32: %+v", idx, p.OrderedParams[1])
		}
		if p.OrderedParams[2].Type.Kind() != chtype.Date || p.OrderedParams[2].Value != d16 {
			t.Fatalf("plan[%d] param 2 did not preserve Date: %+v", idx, p.OrderedParams[2])
		}
		if p.OrderedParams[3].Type.Kind() != chtype.Time64 || p.OrderedParams[4].Type.Kind() != chtype.JSON {
			t.Fatalf("plan[%d] param 3/4 did not preserve Time64/JSON: %+v %+v", idx, p.OrderedParams[3], p.OrderedParams[4])
		}
	}
	pSlice := captured[2]
	if pSlice.OrderedParams[0].Type.Format() != "Array(String)" ||
		pSlice.OrderedParams[1].Type.Format() != "Array(Date32)" ||
		pSlice.OrderedParams[2].Type.Format() != "Array(Int32)" {
		t.Fatalf("direct slice inference mismatch: %+v", pSlice.OrderedParams)
	}
	if !captured[3].WithTotals || captured[3].RequiredCaps&query.CapTotals == 0 {
		t.Fatalf("raw WITH TOTALS plan missing WithTotals/CapTotals: %+v", captured[3])
	}
	if captured[4].WithTotals {
		t.Fatalf("CTE named totals + string literal falsely triggered WithTotals: %+v", captured[4])
	}

	// 3. driverBatchTx populates InsertColSpec.Type & TypeSQL, infers Nullable on mixed nil,
	//    and coerces stringified UUID/Date32 cleanly!
	batchExec := &customBatchMock{
		mockExec: mock,
		openFn: func(_ context.Context, spec query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
			batchSin = &capturingBatchSink{spec: spec}
			return batchSin, nil
		},
	}
	batchDB, err := stdsql.OpenDB(batchExec)
	if err != nil {
		t.Fatal(err)
	}
	defer batchDB.Close()

	tx, err := batchDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.PrepareContext(t.Context(), "INSERT INTO batch_items (id, opt_day, uid) VALUES (?, ?, ?)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	uid := cktype.MustParseUUID("01020304-0506-0708-090a-0b0c0d0e0f10")
	// Row 0 has nil for opt_day; Row 1 has Date32 (verifies scanning all rows for Nullable inference) + stringified UUID!
	if _, err := stmt.ExecContext(t.Context(), int64(1), nil, uid); err != nil {
		t.Fatalf("batch row 0: %v", err)
	}
	if _, err := stmt.ExecContext(t.Context(), int64(2), d32, uid.String()); err != nil {
		t.Fatalf("batch row 1: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("batch Commit: %v", err)
	}
	if batchSin == nil || len(batchSin.spec.Columns) != 3 ||
		batchSin.spec.Columns[0].TypeSQL != "Int64" ||
		batchSin.spec.Columns[1].TypeSQL != "Nullable(Date32)" ||
		batchSin.spec.Columns[2].TypeSQL != "UUID" {
		t.Fatalf("unexpected batch InsertSpec columns: %+v", batchSin)
	}
	if gotU, ok := batchSin.cols[2][1].(cktype.UUID); !ok || gotU != uid {
		t.Fatalf("expected stringified UUID coerced to cktype.UUID, got %T (%v)", batchSin.cols[2][1], batchSin.cols[2][1])
	}
}

type customBatchMock struct {
	*mockExec
	openFn func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error)
}

func (m *customBatchMock) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return m.openFn(ctx, spec, opts...)
}
