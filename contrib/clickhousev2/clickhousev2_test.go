package clickhousev2_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/big"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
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
	TradeAt schema.Col[time.Time]
	Note    schema.Col[cktype.Nullable[string]]
}
type tradeRow struct {
	Symbol  string                  `ch:"symbol"`
	Amount  cktype.Decimal          `ch:"amount"`
	TradeAt time.Time               `ch:"trade_at"`
	Note    cktype.Nullable[string] `ch:"note"`
}

var trades = schema.Define("trades", func(t *tradeTable, d *schema.Def[schema.CapFinalizable]) {
	t.Symbol, t.Amount, t.TradeAt, t.Note = d.Col("symbol", schema.String()), d.Col("amount", schema.Decimal(20, 4)), d.Col("trade_at", schema.DateTime64(6, "UTC")), d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.TradeAt))
	d.OrderBy(t.Symbol, t.TradeAt)
})

type mockCol struct {
	driver.ColumnType
	name, dbType string
	scanType     reflect.Type
}
type mockRows struct {
	driver.Rows
	colTypes []driver.ColumnType
	rows     [][]any
	totals   []any
	idx      int
	errAfter error
	conn     *mockConn
}
type batchCol []any
type mockBatch struct {
	driver.Batch
	cols                   []batchCol
	flushes, sends, aborts int
	sent                   bool
	flushErr               error
}
type mockConn struct {
	driver.Conn
	execCalls, events, closes, queryArgs int
	execErr, flushErr                    error
	prepOpt                              driver.PrepareBatchOptions
	batches                              []*mockBatch
	rows                                 mockRows
}

func (c mockCol) Name() string                       { return c.name }
func (c mockCol) ScanType() reflect.Type             { return c.scanType }
func (c mockCol) DatabaseTypeName() string           { return c.dbType }
func (r *mockRows) ColumnTypes() []driver.ColumnType { return r.colTypes }
func (r *mockRows) Columns() []string                { return nil }
func (r *mockRows) Err() error                       { return r.errAfter }
func (r *mockRows) Next() bool                       { r.idx++; return r.idx <= len(r.rows) }
func (r *mockRows) Scan(dest ...any) error           { return assignRow(dest, r.rows[r.idx-1]) }
func (r *mockRows) Close() error                     { r.conn.closes++; return nil }
func (r *mockRows) Totals(dest ...any) error         { return assignRow(dest, r.totals) }
func assignRow(dest, src []any) error {
	if src == nil {
		return sql.ErrNoRows
	}
	for i, d := range dest {
		if src[i] != nil {
			reflect.ValueOf(d).Elem().Set(reflect.ValueOf(src[i]))
		}
	}
	return nil
}
func (c *batchCol) AppendRow(v any) error { *c = append(*c, v); return nil }
func (c *batchCol) Append(v any) error {
	for i, rv := 0, reflect.ValueOf(v); i < rv.Len(); i++ {
		*c = append(*c, rv.Index(i).Interface())
	}
	return nil
}
func (b *mockBatch) IsSent() bool                    { return b.sent }
func (b *mockBatch) Close() error                    { return nil }
func (b *mockBatch) Flush() error                    { b.flushes++; return b.flushErr }
func (b *mockBatch) Send() error                     { b.sent, b.sends = true, b.sends+1; return nil }
func (b *mockBatch) Abort() error                    { b.sent, b.aborts = true, b.aborts+1; return nil }
func (b *mockBatch) Column(i int) driver.BatchColumn { return &b.cols[i] }
func (c *mockConn) Exec(context.Context, string, ...any) error {
	c.execCalls++
	return c.execErr
}
func (c *mockConn) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	c.events++
	return ckexec.QueryScope{Context: ctx}
}
func (c *mockConn) Query(_ context.Context, _ string, args ...any) (driver.Rows, error) {
	c.queryArgs += len(args)
	r := c.rows
	r.conn = c
	return &r, nil
}
func (c *mockConn) PrepareBatch(_ context.Context, _ string, opts ...driver.PrepareBatchOption) (driver.Batch, error) {
	for _, fn := range opts {
		fn(&c.prepOpt)
	}
	b := &mockBatch{cols: make([]batchCol, 9), flushErr: c.flushErr}
	c.batches = append(c.batches, b)
	return b, nil
}
func errOf[T any](_ T, err error) error { return err }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestBuildWireCall(t *testing.T) {
	plan, err := query.From(trades).LeftJoin(trades.As("prev"), trades.Symbol.EqExpr(trades.As("prev").Symbol)).Where(
		trades.Symbol.Eq("a'b\nc\\d\t"), expr.Lit(schema.Int64(), int64(10)).Gte(0), trades.Amount.Gt(cktype.MustParseDecimal("12345.6789")),
		expr.Lit(schema.UUID(), cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")).Eq(cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")),
		expr.Lit(schema.Int128(), cktype.MustParseInt128("17014118346046923173168730371588410572")).Eq(cktype.MustParseInt128("17014118346046923173168730371588410572")),
		trades.Note.Eq(cktype.NullValue[string]()), trades.Symbol.Neq(""),
	).Select(trades.Symbol, trades.Amount).Settings(query.Setting("max_execution_time", 30)).ToSQL()
	wc, err1 := clickhousev2.BuildWireCall(plan)
	wcID, err2 := clickhousev2.BuildWireCall(query.CompiledPlan{Statement: "SELECT {ckp_1:Identifier} FROM trades WHERE note = {ckp_2:String}", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "symbol"}, {Name: "ckp_2", TypeSQL: "String", HTTPText: "plain"}}})
	must(t, cmp.Or(err, err1, err2))
	want := clickhouse.Parameters{"ckp_1": `a'b\nc\\d\t`, "ckp_2": "0", "ckp_3": "12345.6789", "ckp_4": "01020304-0506-4708-890a-0b0c0d0e0f10", "ckp_5": "17014118346046923173168730371588410572", "ckp_6": `\N`, "ckp_7": ""}
	if wc.Statement != plan.Statement || !reflect.DeepEqual(wc.Params, want) || wc.Settings["join_use_nulls"] != 1 || wc.Settings["max_execution_time"] != 30 || wc.Context(nil) == nil || wcID.Params["ckp_1"] != "symbol" || wcID.Params["ckp_2"] != "plain" { //nolint:staticcheck // intentional nil ctx check
		t.Fatalf("unexpected WireCall: %+v %+v", wc, wcID)
	}
	for i, bp := range []query.CompiledPlan{
		{Statement: "   "}, {Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad key", Value: 1}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'1'"}, {Name: "ckp_1", NativeText: "'2'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "bad key", NativeText: "'1'"}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "unquoted"}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'a' OR 1=1'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\'`}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\x'`}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'line1\nline2'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", HTTPText: "bad\x00byte"}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "x; DROP TABLE t"}}},
	} {
		if _, err := clickhousev2.BuildWireCall(bp); err == nil {
			t.Fatalf("bad[%d] unexpectedly succeeded", i)
		}
	}
}

func TestWrapReadInsertExecAndErrors(t *testing.T) {
	sd, dec, t1, note := decimal.RequireFromString, cktype.MustParseDecimal, time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC), "filled"
	var logBuf bytes.Buffer
	conn := &mockConn{rows: mockRows{
		colTypes: []driver.ColumnType{mockCol{name: "symbol", dbType: "String", scanType: reflect.TypeFor[string]()}, mockCol{name: "amount", dbType: "Decimal(20, 4)", scanType: reflect.TypeFor[decimal.Decimal]()}, mockCol{name: "trade_at", dbType: "DateTime64(6, 'UTC')", scanType: reflect.TypeFor[time.Time]()}, mockCol{name: "note", dbType: "Nullable(String)", scanType: reflect.TypeFor[*string]()}},
		rows:     [][]any{{"BTC-USD", sd("10.2500"), t1, &note}, {"ETH-USD", sd("20.7500"), t1.Add(time.Minute), nil}, {"SOL-USD", sd("10.2500"), t1, &note}}, totals: []any{"TOTAL", sd("31.0000"), t1.Add(time.Minute), nil},
	}}
	drv := clickhousev2.Wrap(conn, clickhousev2.WithDatabase("market"), clickhousev2.WithServerAddress("ch.example", 9000), clickhousev2.WithSettings(query.Setting("max_threads", 4)),
		clickhousev2.WithBlockSize(2), clickhousev2.WithPlugins(conn), clickhousev2.WithLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		clickhousev2.WithTimeout(5*time.Second), clickhousev2.WithPrepareBatchOptions(driver.WithReleaseConnection()))
	q := query.From(trades).Select(trades.Symbol, trades.Amount, trades.TradeAt, trades.Note).Where(trades.Symbol.Neq("DOGE"))
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01", "v=1")
	res, err := ckexec.ScanStructs[tradeRow](ckexec.ContextWithTrace(t.Context(), tc), drv, q, ckexec.WithQueryID("q-1"), ckexec.WithQuotaKey("qk"))
	rp := ckexec.Bind[tradeRow](func(b *ckexec.Binder[tradeRow], r *tradeRow) {
		b.Bind(trades.Symbol, &r.Symbol)
		b.Bind(trades.Amount, &r.Amount)
		b.Bind(trades.TradeAt, &r.TradeAt)
		b.Bind(trades.Note, &r.Note)
	})
	dst, blockRows, badBlk := make([]tradeRow, 0, 8), []int(nil), false
	err1 := cmp.Or(errOf(ckexec.ReadInto(t.Context(), drv, q, rp, &dst)), errOf(ckexec.ReadBlocks(t.Context(), drv, q, func(blk ckexec.ColumnBlock) error {
		blockRows = append(blockRows, blk.Rows())
		syms, okS := ckexec.ColSlice(blk, trades.Symbol)
		_, offs, okB := ckexec.ColBytes(blk, trades.Symbol)
		badBlk = badBlk || !okS || !okB || len(syms) != blk.Rows() || len(offs) != blk.Rows()
		return nil
	})))
	prevCloses, streamFirst, dynN := conn.closes, "", 0
	for row, e := range ckexec.StreamMapped[tradeRow](t.Context(), drv, q, rp) {
		streamFirst, err1 = row.Symbol, cmp.Or(err1, e)
		break
	}
	cur, err3 := ckexec.QueryDynamic(t.Context(), drv, q)
	u1 := uuid.MustParse("01020304-0506-4708-890a-0b0c0d0e0f10")
	totCur, err4 := ckexec.QueryPlanDynamic(t.Context(), clickhousev2.Wrap(&mockConn{rows: mockRows{colTypes: []driver.ColumnType{mockCol{name: "u", dbType: "UUID", scanType: reflect.TypeFor[uuid.UUID]()}, mockCol{name: "b", dbType: "Int128", scanType: reflect.TypeFor[*big.Int]()}, mockCol{name: "n", dbType: "Int32", scanType: reflect.TypeFor[int32]()}}, totals: []any{u1, big.NewInt(7), int32(99)}}}), query.CompiledPlan{Statement: "SELECT 1", WithTotals: true})
	must(t, cmp.Or(err, err1, err3, err4))
	for cur.Next(t.Context()) {
		dynN++
	}
	tot, ok := cur.Totals()
	hasEmptyRow := totCur.Next(t.Context())
	emptyTot, okET := totCur.Totals()
	spec, _ := query.InsertInto(trades).BatchSpec()
	ib, errI := ckexec.NewInsertBlock(t.Context(), drv, spec, ckexec.WithQueryID("ins-1"))
	ibA, errA := ckexec.NewInsertBlock(t.Context(), drv, spec)
	must(t, cmp.Or(cur.Err(), cur.Close(), totCur.Err(), totCur.Close(), errI, errA))
	symW, _ := ib.Col(trades.Symbol)
	amtW, _ := ib.Col(trades.Amount)
	atW, _ := ib.Col(trades.TradeAt)
	noteW, _ := ib.Col(trades.Note)
	tk1, _ := cktype.Ticks64FromTime(t1, 6, "UTC")
	must(t, ckexec.AppendBytes(symW, [][]byte{[]byte("DROP")}))
	ib.Reset()
	amtW.Append(dec("199.5000"))
	noteW.Append(cktype.NullValue[string]())
	u, d, d32 := cktype.UUID(u1), cktype.MustParseDate("2026-12-01"), cktype.MustParseDate32("2026-12-01")
	extra := [][2]any{
		{"Nullable(Decimal(10, 2))", []cktype.Optional[cktype.Decimal]{cktype.Null[cktype.Decimal](), cktype.Some(dec("12.34"))}}, {"Date", []cktype.Date{d, d}}, {"Date32", []cktype.Date32{d32, d32}},
		{"UUID", []cktype.UUID{u, u}}, {"UInt128", []cktype.UInt128{cktype.UInt128FromUint64(1), cktype.UInt128FromUint64(2)}}, {"Int256", []cktype.Int256{cktype.Int256FromInt64(-1), cktype.Int256FromInt64(2)}},
		{"UInt256", []cktype.UInt256{cktype.UInt256FromUint64(1), cktype.UInt256FromUint64(2)}}, {"BFloat16", []cktype.BFloat16{cktype.BFloat16FromFloat32(1.5), cktype.BFloat16FromFloat32(2.5)}}, {"IPv4", []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.1")}},
	}
	eCols := make([]query.InsertColSpec, len(extra))
	for i, c := range extra {
		eCols[i] = query.InsertColSpec{Index: i, Name: "c", TypeSQL: c[0].(string)}
	}
	must(t, cmp.Or(ckexec.AppendBytes(symW, [][]byte{[]byte("AAPL")}), ckexec.AppendTicks(atW, []int64{tk1.Ticks}), ib.Flush(t.Context()), ib.Commit(t.Context()), ib.Close(), ibA.Close(),
		ckexec.InsertStructs(t.Context(), drv, spec, []tradeRow{{"NVDA", dec("1.0000"), t1, cktype.NullValue[string]()}, {"MSFT", dec("2.0000"), t1, cktype.SomeNullable("ok")}})))
	es, errE := drv.OpenInsert(t.Context(), query.InsertSpec{Table: "extra", Statement: "INSERT INTO extra FORMAT Native", Columns: eCols})
	must(t, errE)
	for i, c := range extra {
		must(t, es.AppendColumnSlice(i, c[1]))
	}
	delPlan, _ := ckadmin.LightweightDelete(trades, trades.Symbol.Eq("OLD")).ToSQL()
	sum, errR := ckexec.Run(t.Context(), drv, delPlan, ckexec.WithQueryID("del-1"))
	errDrv := clickhousev2.Wrap(&mockConn{execErr: &clickhouse.Exception{Code: 60, Name: "UNKNOWN_TABLE", Message: "missing"}, flushErr: errors.New("flush"), rows: mockRows{colTypes: []driver.ColumnType{mockCol{name: "n", dbType: "Int32", scanType: reflect.TypeFor[int32]()}}, errAfter: errors.New("stream reset")}})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	ceEx, okEx := ckexec.AsClickHouseError(errOf(ckexec.Run(t.Context(), errDrv, delPlan)))
	ceCan, okCan := ckexec.AsClickHouseError(errOf(errDrv.QueryBlocks(canceled, query.CompiledPlan{Statement: "SELECT 1"})))
	s, errS := errDrv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1"}, ckexec.WithProgress(func(ckexec.Progress) {}), ckexec.WithProfileInfo(func(ckexec.ProfileInfo) {}), ckexec.WithSettings(query.Setting("max_threads", 2)))
	bs, errB := errDrv.OpenInsert(t.Context(), spec)
	must(t, cmp.Or(es.Commit(t.Context()), es.Close(), errR, errS, errB))
	if eb := conn.batches[3]; drv.Conn() != conn || conn.queryArgs != 0 || drv.CompileTarget() != query.DefaultTarget() || !drv.Capabilities().Has(ckexec.CapNativeParams|ckexec.CapTotals|ckexec.CapStreaming|ckexec.CapColumnarBatch) ||
		len(res.Rows) != 3 || res.Rows[0].Amount.String() != "10.25" || res.Rows[1].Note.Valid || len(res.Totals) != 1 || res.Totals[0].Amount.String() != "31" ||
		len(dst) != 3 || cap(dst) != 8 || !reflect.DeepEqual(blockRows, []int{2, 1}) || badBlk || conn.closes != prevCloses+2 || streamFirst != "BTC-USD" || dynN != 3 || !ok || tot[0] != "TOTAL" ||
		conn.events < 5 || !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") || hasEmptyRow || !okET || emptyTot[0] != u || emptyTot[1] != cktype.Int128FromInt64(7) || emptyTot[2] != int32(99) ||
		len(conn.batches) != 4 || conn.batches[0].flushes != 1 || conn.batches[0].sends != 1 || conn.batches[1].aborts != 1 || !conn.prepOpt.ReleaseConnection ||
		!reflect.DeepEqual([]any(conn.batches[0].cols[0]), []any{"AAPL"}) || !conn.batches[0].cols[2][0].(time.Time).Equal(t1) || !reflect.DeepEqual([]any(conn.batches[2].cols[3]), []any{nil, "ok"}) ||
		!reflect.DeepEqual([]any(eb.cols[0]), []any{nil, "12.34"}) || !reflect.DeepEqual([]any(eb.cols[8]), []any{"127.0.0.1", "10.0.0.1"}) || sum.QueryID != "del-1" || conn.execCalls != 1 || (*clickhousev2.Driver)(nil).Conn() != nil ||
		!okEx || ceEx.ClickHouseCode != 60 || ceEx.ExecutionState != ckexec.ExecutionStateRejected || !okCan || ceCan.Kind != ckexec.ErrorKindAborted || ceCan.ExecutionState != ckexec.ExecutionStateNotSent ||
		!errors.Is(errOf(errDrv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapExternalTables})), ckexec.ErrMissingCapability) ||
		errOf(s.NextBlock(t.Context())) == nil || errOf(clickhousev2.Wrap(nil).ExecPlan(t.Context(), delPlan)) == nil || errOf(errDrv.QueryBlocks(nil, delPlan)) == nil || //nolint:staticcheck // intentional nil ctx check
		bs.AppendColumnSlice(9, []int32{1}) == nil || bs.AppendColumnSlice(0, nil) == nil || bs.AppendColumnSlice(0, []string{"x"}) != nil || bs.Flush(t.Context()) == nil {
		t.Fatalf("mismatch: rows=%+v batches=%d", res.Rows, len(conn.batches))
	}
	_ = cmp.Or(s.Close(), bs.Close())
}
