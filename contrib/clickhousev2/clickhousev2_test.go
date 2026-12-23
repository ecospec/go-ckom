package clickhousev2_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/big"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/contrib/clickhousev2"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type tradeTable struct {
	schema.Table[tradeTable, schema.CapFinalizable]
	Symbol  schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
	TradeID schema.Col[cktype.UUID]
	BigSeq  schema.Col[cktype.Int128]
	TradeAt schema.Col[time.Time]
	Note    schema.Col[cktype.Nullable[string]]
}

var trades = schema.Define("trades", func(t *tradeTable, d *schema.Def[schema.CapFinalizable]) {
	t.Symbol = d.Col("symbol", schema.String())
	t.Amount = d.Col("amount", schema.Decimal(20, 4))
	t.TradeID = d.Col("trade_id", schema.UUID())
	t.BigSeq = d.Col("big_seq", schema.Int128())
	t.TradeAt = d.Col("trade_at", schema.DateTime64(6, "UTC"))
	t.Note = d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.TradeAt))
	d.OrderBy(t.Symbol, t.TradeAt)
})

type quoteTable struct {
	schema.Table[quoteTable, schema.CapPlain]
	Symbol schema.Col[string]
	Venue  schema.Col[string]
}

var quotes = schema.Define("quotes", func(t *quoteTable, d *schema.Def[schema.CapPlain]) {
	t.Symbol = d.Col("symbol", schema.String())
	t.Venue = d.Col("venue", schema.String())
	d.Engine(schema.Memory())
})

type mockColumnType struct {
	name     string
	dbType   string
	nullable bool
	scanType reflect.Type
}

func (c mockColumnType) Name() string             { return c.name }
func (c mockColumnType) Nullable() bool           { return c.nullable }
func (c mockColumnType) ScanType() reflect.Type   { return c.scanType }
func (c mockColumnType) DatabaseTypeName() string { return c.dbType }

type mockRows struct {
	colTypes  []driver.ColumnType
	rows      [][]any
	totals    []any
	idx       int
	errAfter  error
	closed    bool
	scanCount int
}

func (r *mockRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *mockRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	if len(dest) != len(row) {
		return errors.New("column count mismatch")
	}
	r.scanCount++
	for i := range dest {
		if err := assignMockDest(dest[i], row[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *mockRows) ScanStruct(any) error { return errors.New("unused in block stream") }

func (r *mockRows) ColumnTypes() []driver.ColumnType { return r.colTypes }

func (r *mockRows) Totals(dest ...any) error {
	if r.totals == nil {
		return sql.ErrNoRows
	}
	for i := range dest {
		if err := assignMockDest(dest[i], r.totals[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *mockRows) Columns() []string {
	out := make([]string, len(r.colTypes))
	for i, c := range r.colTypes {
		out[i] = c.Name()
	}
	return out
}

func (r *mockRows) Close() error { r.closed = true; return nil }
func (r *mockRows) Err() error   { return r.errAfter }
func (r *mockRows) HasData() bool {
	return r.idx < len(r.rows)
}

func assignMockDest(dest, val any) error {
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return errors.New("dest must be non-nil pointer")
	}
	elem := rv.Elem()
	if val == nil {
		elem.SetZero()
		return nil
	}
	vv := reflect.ValueOf(val)
	if vv.Type().AssignableTo(elem.Type()) {
		elem.Set(vv)
		return nil
	}
	if elem.Kind() == reflect.Pointer && vv.Type().AssignableTo(elem.Type().Elem()) {
		p := reflect.New(elem.Type().Elem())
		p.Elem().Set(vv)
		elem.Set(p)
		return nil
	}
	return errors.New("incompatible mock scan assignment")
}

type mockBatchCol struct {
	rows []any
}

func (c *mockBatchCol) Append(v any) error {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return errors.New("expected slice")
	}
	for i := range rv.Len() {
		c.rows = append(c.rows, rv.Index(i).Interface())
	}
	return nil
}

func (c *mockBatchCol) AppendRow(v any) error {
	c.rows = append(c.rows, v)
	return nil
}

type mockBatch struct {
	driver.Batch
	cols      []*mockBatchCol
	flushes   int
	sends     int
	aborts    int
	closes    int
	sent      bool
	flushErr  error
	sendErr   error
	abortErr  error
	snapshot  [][]any
}

func newMockBatch(n int) *mockBatch {
	cols := make([]*mockBatchCol, n)
	for i := range cols {
		cols[i] = &mockBatchCol{}
	}
	return &mockBatch{cols: cols}
}

func (b *mockBatch) Column(i int) driver.BatchColumn {
	if i < 0 || i >= len(b.cols) {
		return nil
	}
	return b.cols[i]
}

func (b *mockBatch) Flush() error {
	if b.flushErr != nil {
		return b.flushErr
	}
	b.flushes++
	b.captureSnapshot()
	for _, c := range b.cols {
		c.rows = nil
	}
	return nil
}

func (b *mockBatch) Send() error {
	if b.sendErr != nil {
		return b.sendErr
	}
	b.sent = true
	b.sends++
	b.captureSnapshot()
	return nil
}

func (b *mockBatch) Abort() error {
	if b.abortErr != nil {
		return b.abortErr
	}
	b.aborts++
	b.sent = true
	return nil
}

func (b *mockBatch) Close() error {
	b.closes++
	return nil
}

func (b *mockBatch) IsSent() bool { return b.sent }

func (b *mockBatch) captureSnapshot() {
	if len(b.cols) == 0 || len(b.cols[0].rows) == 0 {
		return
	}
	n := len(b.cols[0].rows)
	for r := range n {
		row := make([]any, len(b.cols))
		for c := range b.cols {
			row[c] = b.cols[c].rows[r]
		}
		b.snapshot = append(b.snapshot, row)
	}
}

type mockConn struct {
	driver.Conn
	queryCalls []connCall
	execCalls  []connCall
	prepCalls  []string
	prepOpts   []driver.PrepareBatchOptions
	onQuery    func(ctx context.Context, query string, args ...any) (driver.Rows, error)
	onExec     func(ctx context.Context, query string, args ...any) error
	onPrepare  func(ctx context.Context, query string, opts ...driver.PrepareBatchOption) (driver.Batch, error)
}

type connCall struct {
	query string
	args  []any
}

func (c *mockConn) Query(ctx context.Context, queryText string, args ...any) (driver.Rows, error) {
	c.queryCalls = append(c.queryCalls, connCall{query: queryText, args: args})
	if c.onQuery != nil {
		return c.onQuery(ctx, queryText, args...)
	}
	return &mockRows{}, nil
}

func (c *mockConn) Exec(ctx context.Context, queryText string, args ...any) error {
	c.execCalls = append(c.execCalls, connCall{query: queryText, args: args})
	if c.onExec != nil {
		return c.onExec(ctx, queryText, args...)
	}
	return nil
}

func (c *mockConn) PrepareBatch(ctx context.Context, queryText string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	c.prepCalls = append(c.prepCalls, queryText)
	var opt driver.PrepareBatchOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&opt)
		}
	}
	c.prepOpts = append(c.prepOpts, opt)
	if c.onPrepare != nil {
		return c.onPrepare(ctx, queryText, opts...)
	}
	return newMockBatch(1), nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestBuildWireCallAndSafety(t *testing.T) {
	dec := cktype.MustParseDecimal("12345.6789")
	bigVal := cktype.MustParseInt128("17014118346046923173168730371588410572")
	u := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")

	q := query.From(trades).
		LeftJoin(quotes, trades.Symbol.EqExpr(quotes.Symbol)).
		Where(
			trades.Symbol.Eq("a'b\nc\\d\t"),
			expr.Lit(schema.Int64(), int64(10)).Gte(0),
			trades.Amount.Gt(dec),
			trades.TradeID.Eq(u),
			trades.BigSeq.Eq(bigVal),
			trades.Note.Eq(cktype.NullValue[string]()),
			trades.Symbol.Neq(""),
		).
		Select(trades.Symbol, trades.Amount).
		Settings(query.Setting("max_execution_time", 30))

	plan, err := q.ToSQL()
	must(t, err)

	wc, err := clickhousev2.BuildWireCall(plan)
	must(t, err)

	if wc.Statement != plan.Statement {
		t.Fatalf("statement mismatch:\ngot:  %s\nwant: %s", wc.Statement, plan.Statement)
	}
	if len(wc.Params) != 7 {
		t.Fatalf("expected 7 wire params, got %d: %#v", len(wc.Params), wc.Params)
	}
	if wc.Params["ckp_1"] != `a'b\nc\\d\t` {
		t.Fatalf("unexpected decoded string param ckp_1: %q", wc.Params["ckp_1"])
	}
	if wc.Params["ckp_2"] != "0" {
		t.Fatalf("unexpected int param ckp_2: %q", wc.Params["ckp_2"])
	}
	if wc.Params["ckp_3"] != "12345.6789" {
		t.Fatalf("unexpected decimal param ckp_3: %q", wc.Params["ckp_3"])
	}
	if wc.Params["ckp_4"] != "01020304-0506-4708-890a-0b0c0d0e0f10" {
		t.Fatalf("unexpected uuid param ckp_4: %q", wc.Params["ckp_4"])
	}
	if wc.Params["ckp_5"] != "17014118346046923173168730371588410572" {
		t.Fatalf("unexpected Int128 param ckp_5: %q", wc.Params["ckp_5"])
	}
	if wc.Params["ckp_6"] != `\N` {
		t.Fatalf("unexpected NULL param ckp_6: %q", wc.Params["ckp_6"])
	}
	if wc.Params["ckp_7"] != "" {
		t.Fatalf("expected empty string param ckp_7 = \"\", got %q", wc.Params["ckp_7"])
	}
	if wc.Settings["join_use_nulls"] != 1 || wc.Settings["max_execution_time"] != 30 {
		t.Fatalf("unexpected settings: %#v", wc.Settings)
	}

	// Verify Context application clones maps cleanly.
	ctx := wc.Context(nil) //nolint:staticcheck // intentionally test nil safety
	if ctx == nil {
		t.Fatal("expected non-nil context")
	}

	// Identifier parameter + HTTPText fallback cases.
	identPlan := query.CompiledPlan{
		Statement: "SELECT {ckp_1:Identifier} FROM trades WHERE note = {ckp_2:String}",
		OrderedParams: []query.BoundParam{
			{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "symbol"},
			{Name: "ckp_2", TypeSQL: "String", HTTPText: "plain"},
		},
	}
	wcIdent, err := clickhousev2.BuildWireCall(identPlan)
	must(t, err)
	if wcIdent.Params["ckp_1"] != "symbol" || wcIdent.Params["ckp_2"] != "plain" {
		t.Fatalf("unexpected ident wire call: %+v", wcIdent.Params)
	}

	// Reject injection / malformed parameter framing.
	badPlans := []query.CompiledPlan{
		{Statement: "   "},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "bad key", NativeText: "'1'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "unquoted"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'a' OR 1=1'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\x'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'line1\nline2'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", HTTPText: "bad\x00byte"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "x; DROP TABLE t"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{
			{Name: "ckp_1", NativeText: "'1'"},
			{Name: "ckp_1", NativeText: "'2'"},
		}},
		{Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad key", Value: 1}}},
	}
	for i, bp := range badPlans {
		if _, err := clickhousev2.BuildWireCall(bp); err == nil {
			t.Fatalf("badPlans[%d] unexpectedly succeeded", i)
		}
	}
}

func TestDriverReadStackTotalsStatsAndPlugins(t *testing.T) {
	u1 := uuid.MustParse("01020304-0506-4708-890a-0b0c0d0e0f10")
	u2 := uuid.MustParse("11121314-1516-4718-891a-1b1c1d1e1f10")
	d1, _ := decimal.NewFromString("10.2500")
	d2, _ := decimal.NewFromString("20.7500")
	dTot, _ := decimal.NewFromString("31.0000")
	b1 := big.NewInt(100)
	b2 := big.NewInt(200)
	bTot := big.NewInt(300)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	t2 := time.Date(2026, 12, 1, 10, 1, 0, 654321000, time.UTC)
	noteVal := "filled"

	colTypes := []driver.ColumnType{
		mockColumnType{name: "symbol", dbType: "String", scanType: reflect.TypeFor[string]()},
		mockColumnType{name: "amount", dbType: "Decimal(20, 4)", scanType: reflect.TypeFor[decimal.Decimal]()},
		mockColumnType{name: "trade_id", dbType: "UUID", scanType: reflect.TypeFor[uuid.UUID]()},
		mockColumnType{name: "big_seq", dbType: "Int128", scanType: reflect.TypeFor[*big.Int]()},
		mockColumnType{name: "trade_at", dbType: "DateTime64(6, 'UTC')", scanType: reflect.TypeFor[time.Time]()},
		mockColumnType{name: "note", dbType: "Nullable(String)", nullable: true, scanType: reflect.TypeFor[*string]()},
	}

	var rowsCloseCount int
	var mu sync.Mutex
	var queryEvents []ckexec.QueryStartEvent
	plugin := &recordingPlugin{onStart: func(ev ckexec.QueryStartEvent) {
		mu.Lock()
		queryEvents = append(queryEvents, ev)
		mu.Unlock()
	}}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	conn := &mockConn{
		onQuery: func(ctx context.Context, _ string, args ...any) (driver.Rows, error) {
			if len(args) != 0 {
				t.Fatalf("expected zero positional args to clickhouse-go/v2, got %d", len(args))
			}
			mr := &mockRows{
				colTypes: colTypes,
				rows: [][]any{
					{"BTC-USD", d1, u1, b1, t1, &noteVal},
					{"ETH-USD", d2, u2, b2, t2, nil},
					{"SOL-USD", d1, u1, b1, t1, &noteVal},
				},
				totals: []any{"TOTAL", dTot, u1, bTot, t2, nil},
			}
			return &trackingRows{mockRows: mr, onClose: func() { rowsCloseCount++ }}, nil
		},
	}

	drv := clickhousev2.Wrap(
		conn,
		clickhousev2.WithDatabase("market"),
		clickhousev2.WithServerAddress("ch.example", 9000),
		clickhousev2.WithSettings(query.Setting("max_threads", 4)),
		clickhousev2.WithBlockSize(2), // forces 2 blocks (2 rows + 1 row)
		clickhousev2.WithPlugins(plugin),
		clickhousev2.WithLogger(logger),
		clickhousev2.WithTimeout(5*time.Second),
	)
	if drv.Conn() != conn {
		t.Fatal("Conn() mismatch")
	}
	if !drv.Capabilities().Has(ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapStreaming | ckexec.CapColumnarBatch) {
		t.Fatalf("missing expected capabilities: %v", drv.Capabilities())
	}

	q := query.From(trades).
		Select(trades.Symbol, trades.Amount, trades.TradeID, trades.BigSeq, trades.TradeAt, trades.Note).
		Where(trades.Symbol.Neq("DOGE"))

	type tradeRow struct {
		Symbol  string                 `ch:"symbol"`
		Amount  cktype.Decimal         `ch:"amount"`
		TradeID cktype.UUID            `ch:"trade_id"`
		BigSeq  cktype.Int128          `ch:"big_seq"`
		TradeAt time.Time              `ch:"trade_at"`
		Note    cktype.Nullable[string] `ch:"note"`
	}

	// Tier 2: ScanStructs + WITH TOTALS + TraceContext propagation
	tc, err := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01", "v=1")
	must(t, err)
	traceCtx := ckotel.ContextWithTrace(t.Context(), tc)

	res, err := ckexec.ScanStructs[tradeRow](traceCtx, drv, q, ckexec.WithQueryID("q-scan-1"), ckexec.WithQuotaKey("qk"))
	must(t, err)
	if len(res.Rows) != 3 || res.Rows[0].Symbol != "BTC-USD" || res.Rows[1].Note.Valid {
		t.Fatalf("unexpected ScanStructs result: %+v", res.Rows)
	}
	if res.Rows[0].Amount.String() != "10.25" || res.Rows[1].Amount.String() != "20.75" {
		t.Fatalf("unexpected decimal values: %+v", res.Rows)
	}
	if len(res.Totals) != 1 || res.Totals[0].Symbol != "TOTAL" || res.Totals[0].Amount.String() != "31" {
		t.Fatalf("unexpected WITH TOTALS: %+v", res.Totals)
	}
	if !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") {
		t.Fatalf("slog plugin missed trace_id correlation:\n%s", logBuf.String())
	}

	// Tier 3b: ReadInto reusing slice capacity
	rp := ckexec.Bind[tradeRow](func(b *ckexec.Binder[tradeRow], r *tradeRow) {
		b.Bind(trades.Symbol, &r.Symbol)
		b.Bind(trades.Amount, &r.Amount)
		b.Bind(trades.TradeID, &r.TradeID)
		b.Bind(trades.BigSeq, &r.BigSeq)
		b.Bind(trades.TradeAt, &r.TradeAt)
		b.Bind(trades.Note, &r.Note)
	})
	dst := make([]tradeRow, 0, 8)
	_, err = ckexec.ReadInto(t.Context(), drv, q, rp, &dst)
	must(t, err)
	if len(dst) != 3 || cap(dst) != 8 {
		t.Fatalf("ReadInto unexpected len=%d cap=%d", len(dst), cap(dst))
	}

	// Tier 4: ReadBlocks verifying block size chunking + ColSlice + ColBytes
	var blockRows []int
	_, err = ckexec.ReadBlocks(t.Context(), drv, q, func(blk ckexec.ColumnBlock) error {
		blockRows = append(blockRows, blk.Rows())
		syms, ok := ckexec.ColSlice(blk, trades.Symbol)
		if !ok || len(syms) != blk.Rows() {
			t.Fatalf("expected typed ColSlice for symbol, got ok=%v len=%d", ok, len(syms))
		}
		_, offs, ok := ckexec.ColBytes(blk, trades.Symbol)
		if !ok || len(offs) != blk.Rows() {
			t.Fatalf("expected packed ColBytes for symbol, got ok=%v len=%d", ok, len(offs))
		}
		return nil
	})
	must(t, err)
	if !reflect.DeepEqual(blockRows, []int{2, 1}) {
		t.Fatalf("expected [2 1] blocks with WithBlockSize(2), got %v", blockRows)
	}

	// Tier 3c: StreamMapped early break closes rows cleanly
	prevClose := rowsCloseCount
	for row, err := range ckexec.StreamMapped[tradeRow](t.Context(), drv, q, rp) {
		must(t, err)
		if row.Symbol != "BTC-USD" {
			t.Fatalf("unexpected first streamed row: %+v", row)
		}
		break
	}
	if rowsCloseCount != prevClose+1 {
		t.Fatalf("expected rows.Close() on StreamMapped early break")
	}

	// Tier 5: QueryDynamic + Totals
	cur, err := ckexec.QueryDynamic(t.Context(), drv, q)
	must(t, err)
	var dynCount int
	for cur.Next(t.Context()) {
		dynCount++
	}
	must(t, cur.Err())
	if dynCount != 3 {
		t.Fatalf("expected 3 dynamic rows, got %d", dynCount)
	}
	if tot, ok := cur.Totals(); !ok || tot[0] != "TOTAL" {
		t.Fatalf("expected dynamic cursor totals, got (%v, %v)", tot, ok)
	}
	must(t, cur.Close())
	if len(queryEvents) < 5 {
		t.Fatalf("expected plugin start events, got %d", len(queryEvents))
	}
}

func TestDriverInsertBlockInsertStructsAndRun(t *testing.T) {
	var batches []*mockBatch
	conn := &mockConn{
		onPrepare: func(_ context.Context, _ string, _ ...driver.PrepareBatchOption) (driver.Batch, error) {
			b := newMockBatch(6)
			batches = append(batches, b)
			return b, nil
		},
	}

	drv := clickhousev2.Wrap(conn, clickhousev2.WithPrepareBatchOptions(driver.WithReleaseConnection()))

	// 1. Streaming InsertBlock with Flush, Reset, Commit, ticks, bytes, Decimal, UUID, Int128, Nullable
	spec, err := query.InsertInto(trades).BatchSpec()
	must(t, err)
	ib, err := ckexec.NewInsertBlock(t.Context(), drv, spec, ckexec.WithQueryID("ins-1"))
	must(t, err)

	symW, err := ib.Col(trades.Symbol)
	must(t, err)
	amtW, err := ib.Col(trades.Amount)
	must(t, err)
	idW, err := ib.Col(trades.TradeID)
	must(t, err)
	seqW, err := ib.Col(trades.BigSeq)
	must(t, err)
	atW, err := ib.Col(trades.TradeAt)
	must(t, err)
	noteW, err := ib.Col(trades.Note)
	must(t, err)

	u1 := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")
	seq1 := cktype.MustParseInt128("42")
	tm1 := time.Date(2026, 12, 2, 1, 2, 3, 456789000, time.UTC)
	tk1, err := cktype.Ticks64FromTime(tm1, 6, "UTC")
	must(t, err)

	// Append staged rows then Reset() — must discard cleanly without touching mockBatch.
	must(t, ckexec.AppendBytes(symW, [][]byte{[]byte("DISCARD")}))
	amtW.Append(cktype.MustParseDecimal("9.99"))
	idW.Append(u1)
	seqW.Append(seq1)
	must(t, ckexec.AppendTicks(atW, []int64{tk1.Ticks}))
	noteW.Append(cktype.SomeNullable("drop"))
	ib.Reset()
	if ib.Rows() != 0 {
		t.Fatalf("expected 0 rows after Reset, got %d", ib.Rows())
	}

	// Block 1 via Flush
	must(t, ckexec.AppendBytes(symW, [][]byte{[]byte("AAPL")}))
	amtW.Append(cktype.MustParseDecimal("199.5000"))
	idW.Append(u1)
	seqW.Append(seq1)
	must(t, ckexec.AppendTicks(atW, []int64{tk1.Ticks}))
	noteW.Append(cktype.NullValue[string]())
	must(t, ib.Flush(t.Context()))

	// Block 2 via Commit
	symW.Append("MSFT")
	amtW.Append(cktype.MustParseDecimal("420.1250"))
	idW.Append(u1)
	seqW.Append(seq1)
	atW.Append(tm1)
	noteW.Append(cktype.SomeNullable("ok"))
	must(t, ib.Commit(t.Context()))
	must(t, ib.Close())

	if len(batches) != 1 || batches[0].flushes != 1 || batches[0].sends != 1 || !conn.prepOpts[0].ReleaseConnection {
		t.Fatalf("unexpected batch lifecycle: batches=%d opts=%+v", len(batches), conn.prepOpts)
	}
	snap := batches[0].snapshot
	if len(snap) != 2 {
		t.Fatalf("expected 2 total committed rows across Flush+Commit, got %d", len(snap))
	}
	if snap[0][0] != "AAPL" || snap[0][1] != "199.5000" || snap[0][5] != nil {
		t.Fatalf("unexpected first flushed row: %#v", snap[0])
	}
	if !snap[0][4].(time.Time).Equal(tm1) {
		t.Fatalf("DateTime64(6) tick mismatch: got %v, want %v", snap[0][4], tm1)
	}
	if snap[1][0] != "MSFT" || snap[1][1] != "420.1250" || snap[1][5] != "ok" {
		t.Fatalf("unexpected second committed row: %#v", snap[1])
	}

	// Uncommitted InsertBlock Close() triggers Abort cleanly.
	ibAbort, err := ckexec.NewInsertBlock(t.Context(), drv, spec)
	must(t, err)
	must(t, ibAbort.Close())
	if batches[1].aborts != 1 {
		t.Fatalf("expected Close() before Commit() to abort batch, aborts=%d", batches[1].aborts)
	}

	// 2. InsertStructs
	type row struct {
		Symbol  string                  `ch:"symbol"`
		Amount  cktype.Decimal          `ch:"amount"`
		TradeID cktype.UUID             `ch:"trade_id"`
		BigSeq  cktype.Int128           `ch:"big_seq"`
		TradeAt time.Time               `ch:"trade_at"`
		Note    cktype.Nullable[string] `ch:"note"`
	}
	must(t, ckexec.InsertStructs(t.Context(), drv, spec, []row{{
		Symbol: "NVDA", Amount: cktype.MustParseDecimal("150.25"), TradeID: u1, BigSeq: seq1, TradeAt: tm1, Note: cktype.SomeNullable("struct"),
	}}))
	if batches[2].sends != 1 || len(batches[2].snapshot) != 1 || batches[2].snapshot[0][0] != "NVDA" {
		t.Fatalf("unexpected InsertStructs result: %+v", batches[2].snapshot)
	}

	// 3. ckexec.Run (ExecPlan)
	delPlan, err := ckadmin.LightweightDelete(trades, trades.Symbol.Eq("OLD")).ToSQL()
	must(t, err)
	summary, err := ckexec.Run(t.Context(), drv, delPlan, ckexec.WithQueryID("del-1"))
	must(t, err)
	if summary.QueryID != "del-1" || len(conn.execCalls) != 1 || len(conn.execCalls[0].args) != 0 {
		t.Fatalf("unexpected ExecPlan call: summary=%+v calls=%+v", summary, conn.execCalls)
	}
}

func TestDriverErrorsCapabilitiesAndSpecialColumnTypes(t *testing.T) {
	conn := &mockConn{
		onExec: func(context.Context, string, ...any) error {
			return &clickhouse.Exception{Code: 60, Name: "UNKNOWN_TABLE", Message: "table missing"}
		},
		onQuery: func(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
			return nil, ctx.Err()
		},
	}
	drv := clickhousev2.Wrap(conn)

	// ClickHouse Exception mapping
	delPlan, err := ckadmin.LightweightDelete(trades, trades.Symbol.Eq("X")).ToSQL()
	must(t, err)
	_, err = ckexec.Run(t.Context(), drv, delPlan)
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.ClickHouseCode != 60 || ce.ExecutionState != ckexec.ExecutionStateRejected {
		t.Fatalf("expected mapped ClickHouse error code 60, got %+v (%v)", ce, err)
	}

	// Canceled ctx mapping
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = drv.QueryBlocks(canceled, query.CompiledPlan{Statement: "SELECT 1"})
	ce, ok = ckexec.AsClickHouseError(err)
	if !ok || ce.Kind != ckexec.ErrorKindAborted || ce.ExecutionState != ckexec.ExecutionStateNotSent {
		t.Fatalf("expected aborted not_sent error, got %+v", ce)
	}

	// Missing capability fail-fast (CapExternalTables not supported by WireCall yet)
	extPlan := query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapExternalTables}
	if _, err := drv.QueryBlocks(t.Context(), extPlan); !errors.Is(err, ckexec.ErrMissingCapability) {
		t.Fatalf("expected ErrMissingCapability, got %v", err)
	}

	// Nil safety
	if (*clickhousev2.Driver)(nil).Conn() != nil {
		t.Fatal("expected nil Conn")
	}
	if _, err := clickhousev2.Wrap(nil).ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"}); err == nil {
		t.Fatal("expected error for nil wrapped conn")
	}
	if _, err := drv.QueryBlocks(nil, query.CompiledPlan{Statement: "SELECT 1"}); err == nil { //nolint:staticcheck // explicit nil ctx validation test
		t.Fatal("expected error for nil context")
	}

	// Extra batch column conversions: Optional[Decimal], Date, Date32, UInt128/Int256/UInt256, BFloat16, netip.Addr
	type extraRow struct {
		OptDec cktype.Optional[cktype.Decimal] `ch:"opt_dec"`
		D      cktype.Date                     `ch:"d"`
		D32    cktype.Date32                   `ch:"d32"`
		U128   cktype.UInt128                  `ch:"u128"`
		I256   cktype.Int256                   `ch:"i256"`
		U256   cktype.UInt256                  `ch:"u256"`
		BF     cktype.BFloat16                 `ch:"bf"`
		IP     netip.Addr                      `ch:"ip"`
	}
	spec := query.InsertSpec{
		Table:     "extra",
		Statement: "INSERT INTO extra (opt_dec, d, d32, u128, i256, u256, bf, ip) FORMAT Native",
		Columns: []query.InsertColSpec{
			{Index: 0, Name: "opt_dec", TypeSQL: "Nullable(Decimal(10, 2))"},
			{Index: 1, Name: "d", TypeSQL: "Date"},
			{Index: 2, Name: "d32", TypeSQL: "Date32"},
			{Index: 3, Name: "u128", TypeSQL: "UInt128"},
			{Index: 4, Name: "i256", TypeSQL: "Int256"},
			{Index: 5, Name: "u256", TypeSQL: "UInt256"},
			{Index: 6, Name: "bf", TypeSQL: "BFloat16"},
			{Index: 7, Name: "ip", TypeSQL: "IPv4"},
		},
	}
	var extraBatch *mockBatch
	connExtra := &mockConn{
		onPrepare: func(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
			extraBatch = newMockBatch(8)
			return extraBatch, nil
		},
	}
	u128, _ := cktype.ParseUInt128("34028236692093846346337460743176821145")
	i256, _ := cktype.ParseInt256("-57896044618658097711785492504343953926")
	u256, _ := cktype.ParseUInt256("57896044618658097711785492504343953926")
	must(t, ckexec.InsertStructs(t.Context(), clickhousev2.Wrap(connExtra), spec, []extraRow{
		{
			OptDec: cktype.Null[cktype.Decimal](),
			D:      cktype.MustParseDate("2026-12-01"),
			D32:    cktype.MustParseDate32("2026-12-01"),
			U128:   u128,
			I256:   i256,
			U256:   u256,
			BF:     cktype.BFloat16FromFloat32(1.5),
			IP:     netip.MustParseAddr("127.0.0.1"),
		},
		{
			OptDec: cktype.Some(cktype.MustParseDecimal("12.34")),
			D:      cktype.MustParseDate("2026-12-02"),
			D32:    cktype.MustParseDate32("2026-12-02"),
			U128:   u128,
			I256:   i256,
			U256:   u256,
			BF:     cktype.BFloat16FromFloat32(2.5),
			IP:     netip.MustParseAddr("10.0.0.1"),
		},
	}))
	if extraBatch.snapshot[0][0] != nil || extraBatch.snapshot[1][0] != "12.34" || extraBatch.snapshot[1][7] != "10.0.0.1" {
		t.Fatalf("unexpected converted extra snapshot: %#v", extraBatch.snapshot)
	}

	// Stream error mid-iteration, empty 0-row result, and sink error paths.
	errConn := &mockConn{
		onQuery: func(context.Context, string, ...any) (driver.Rows, error) {
			return &mockRows{
				colTypes: []driver.ColumnType{mockColumnType{name: "n", dbType: "Int32", scanType: reflect.TypeFor[int32]()}},
				errAfter: errors.New("stream reset"),
			}, nil
		},
		onPrepare: func(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
			return &mockBatch{cols: []*mockBatchCol{{}}, flushErr: errors.New("flush failed"), sendErr: errors.New("send failed"), abortErr: errors.New("abort failed")}, nil
		},
	}
	errDrv := clickhousev2.Wrap(errConn)
	stream, err := errDrv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1"},
		ckexec.WithProgress(func(ckexec.Progress) {}),
		ckexec.WithProfileInfo(func(ckexec.ProfileInfo) {}),
		ckexec.WithSettings(query.Setting("max_threads", 2)),
	)
	must(t, err)
	if _, err := stream.NextBlock(t.Context()); err == nil {
		t.Fatal("expected stream error from rows.Err()")
	}
	_ = stream.Close()

	// Empty 0-row query with WITH TOTALS still yields totals cleanly.
	emptyTotConn := &mockConn{
		onQuery: func(context.Context, string, ...any) (driver.Rows, error) {
			return &mockRows{
				colTypes: []driver.ColumnType{mockColumnType{name: "n", dbType: "Int32", scanType: reflect.TypeFor[int32]()}},
				totals:   []any{int32(99)},
			}, nil
		},
	}
	type nRow struct {
		N int32 `ch:"n"`
	}
	totRes, err := ckexec.ScanPlanStructs[nRow](t.Context(), clickhousev2.Wrap(emptyTotConn), query.CompiledPlan{Statement: "SELECT 1", WithTotals: true})
	must(t, err)
	if len(totRes.Rows) != 0 || len(totRes.Totals) != 1 || totRes.Totals[0].N != 99 {
		t.Fatalf("unexpected empty+totals result: %+v", totRes)
	}

	// Sink Flush/Abort error paths & validation bounds.
	badSpec := query.InsertSpec{
		Table:     "t",
		Statement: "INSERT INTO t (n) FORMAT Native",
		Columns:   []query.InsertColSpec{{Index: 0, Name: "n", TypeSQL: "Int32"}},
	}
	sink, err := errDrv.OpenInsert(t.Context(), badSpec)
	must(t, err)
	if err := sink.AppendColumnSlice(9, []int32{1}); err == nil {
		t.Fatal("expected col index range error")
	}
	if err := sink.AppendColumnSlice(0, nil); err == nil {
		t.Fatal("expected nil slice error")
	}
	must(t, sink.AppendColumnSlice(0, []int32{1}))
	if err := sink.Flush(t.Context()); err == nil {
		t.Fatal("expected flush error")
	}
	_ = sink.Close()
}

type trackingRows struct {
	*mockRows
	onClose func()
}

func (r *trackingRows) Close() error {
	r.onClose()
	return r.mockRows.Close()
}

type recordingPlugin struct {
	onStart func(ckexec.QueryStartEvent)
}

func (p *recordingPlugin) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	if p.onStart != nil {
		p.onStart(ev)
	}
	return ckexec.QueryScope{Context: ctx}
}
