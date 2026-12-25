package clickhousev2_test

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/cktype"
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

type (
	mockCol struct {
		driver.ColumnType
		name, dbType string
		scanType     reflect.Type
	}
	mockRows struct {
		driver.Rows
		colTypes []driver.ColumnType
		rows     [][]any
		totals   []any
		idx      int
	}
	batchCol  []any
	mockBatch struct {
		driver.Batch
		cols []batchCol
		sent bool
	}
	mockConn struct {
		driver.Conn
		closeCount atomic.Int32
		execErr    error
		rows       mockRows
	}
)

func (c mockCol) Name() string                       { return c.name }
func (c mockCol) ScanType() reflect.Type             { return c.scanType }
func (c mockCol) DatabaseTypeName() string           { return c.dbType }
func (r *mockRows) ColumnTypes() []driver.ColumnType { return r.colTypes }
func (r *mockRows) Columns() []string                { return nil }
func (r *mockRows) Err() error                       { return nil }
func (r *mockRows) Next() bool                       { r.idx++; return r.idx <= len(r.rows) }
func (r *mockRows) Scan(dest ...any) error           { return assignRow(dest, r.rows[r.idx-1]) }
func (r *mockRows) Close() error                     { return nil }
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
	if _, isAny := v.([]any); isAny {
		return errors.New("[]any unsupported in batch Append")
	}
	for i, rv := 0, reflect.ValueOf(v); i < rv.Len(); i++ {
		*c = append(*c, rv.Index(i).Interface())
	}
	return nil
}
func (b *mockBatch) IsSent() bool                              { return b.sent }
func (b *mockBatch) Close() error                              { return nil }
func (b *mockBatch) Flush() error                              { return nil }
func (b *mockBatch) Send() error                               { b.sent = true; return nil }
func (b *mockBatch) Abort() error                              { b.sent = true; return nil }
func (b *mockBatch) Column(i int) driver.BatchColumn           { return &b.cols[i] }
func (c *mockConn) Ping(ctx context.Context) error             { return ctx.Err() }
func (c *mockConn) Close() error                               { c.closeCount.Add(1); return nil }
func (c *mockConn) Exec(context.Context, string, ...any) error { return c.execErr }
func (c *mockConn) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}
func (c *mockConn) Query(context.Context, string, ...any) (driver.Rows, error) {
	r := c.rows
	return &r, nil
}
func (c *mockConn) PrepareBatch(context.Context, string, ...driver.PrepareBatchOption) (driver.Batch, error) {
	return &mockBatch{cols: make([]batchCol, 9)}, nil
}
func errOf[T any](_ T, err error) error { return err }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWireCallReadInsertAndErrors(t *testing.T) {
	sd, dec, t1, note := decimal.RequireFromString, cktype.MustParseDecimal, time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC), "filled"
	plan, err := query.From(trades).LeftJoin(trades.As("prev"), trades.Symbol.EqExpr(trades.As("prev").Symbol)).Where(
		trades.Symbol.Eq("a'b\nc\\d\t"), expr.Lit(schema.Int64(), int64(10)).Gte(0), trades.Amount.Gt(dec("12345.6789")),
		trades.Note.Eq(cktype.Null[string]()), trades.Symbol.Neq(""),
	).Select(trades.Symbol, trades.Amount).Settings(query.Setting("max_execution_time", 30)).ToSQL()
	wc, err1 := clickhousev2.BuildWireCall(plan)
	wcID, err2 := clickhousev2.BuildWireCall(query.CompiledPlan{Statement: "SELECT {ckp_1:Identifier} FROM trades WHERE note = {ckp_2:String}", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "'symbol'"}, {Name: "ckp_2", TypeSQL: "String", HTTPText: "plain"}}})
	nativeDrv, errN := clickhousev2.OpenDSN("clickhouse://127.0.0.1:9000/analytics")
	httpDrv, errH := clickhousev2.OpenDSN("http://127.0.0.1:8123/analytics")
	must(t, cmp.Or(err, err1, err2, errN, errH))
	defer func() { _ = cmp.Or(nativeDrv.Close(), httpDrv.Close()) }()
	if wc.Params["ckp_1"] != `a'b\nc\\d\t` || wc.Params["ckp_4"] != `\N` || wc.Settings["join_use_nulls"] != 1 || wcID.Params["ckp_1"] != "symbol" ||
		!nativeDrv.Capabilities().Has(ckexec.CapNativeParams|ckexec.CapTotals|ckexec.CapSessions) || httpDrv.Capabilities().Has(ckexec.CapTotals) ||
		errOf(clickhousev2.BuildWireCall(query.CompiledPlan{Statement: " "})) == nil ||
		errOf(clickhousev2.BuildWireCall(query.CompiledPlan{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'a' OR 1=1'"}}})) == nil {
		t.Fatalf("wire/DSN mismatch: %+v %+v", wc, wcID)
	}

	var logBuf bytes.Buffer
	conn := &mockConn{rows: mockRows{
		colTypes: []driver.ColumnType{
			mockCol{name: "symbol", dbType: "String", scanType: reflect.TypeFor[string]()},
			mockCol{name: "amount", dbType: "Decimal(20, 4)", scanType: reflect.TypeFor[decimal.Decimal]()},
			mockCol{name: "trade_at", dbType: "DateTime64(6, 'UTC')", scanType: reflect.TypeFor[time.Time]()},
			mockCol{name: "note", dbType: "Nullable(String)", scanType: reflect.TypeFor[*string]()},
		},
		rows:   [][]any{{"BTC-USD", sd("10.2500"), t1, &note}, {"ETH-USD", sd("20.7500"), t1.Add(time.Minute), nil}, {"SOL-USD", sd("10.2500"), t1, &note}},
		totals: []any{"TOTAL", sd("31.0000"), t1.Add(time.Minute), nil},
	}}
	drv := clickhousev2.Wrap(conn, clickhousev2.WithDatabase("market"), clickhousev2.WithBlockSize(2), clickhousev2.WithCloseConn(true),
		clickhousev2.WithPlugins(conn), clickhousev2.WithLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		clickhousev2.WithTimeout(5*time.Second), clickhousev2.WithPrepareBatchOptions(driver.WithReleaseConnection()))
	q := query.From(trades).Select(trades.Symbol, trades.Amount, trades.TradeAt, trades.Note).Where(trades.Symbol.Neq("DOGE"))
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01", "v=1")
	res, err := ckexec.ScanStructs[tradeRow](ckexec.ContextWithTrace(t.Context(), tc), drv, q, ckexec.WithQueryID("q-1"))
	var tsLen int
	_, errB := ckexec.ReadBlocks(t.Context(), drv, q, func(blk ckexec.ColumnBlock) error {
		ts, okT := ckexec.ColSlice(blk, trades.TradeAt)
		if !okT || len(ts) != blk.Rows() {
			t.Fatal("missing DateTime64 slice")
		}
		tsLen += len(ts)
		return nil
	})
	must(t, cmp.Or(err, errB, drv.Ping(t.Context())))
	if len(res.Rows) != 3 || res.Rows[1].Note.Valid || len(res.Totals) != 1 || tsLen != 3 || !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") {
		t.Fatalf("read mismatch: %+v", res)
	}

	spec, _ := query.InsertInto(trades).BatchSpec()
	ib, errI := ckexec.NewInsertBlock(t.Context(), drv, spec)
	must(t, errI)
	symW, _ := ib.Col(trades.Symbol)
	amtW, _ := ib.Col(trades.Amount)
	atW, _ := ib.Col(trades.TradeAt)
	noteW, _ := ib.Col(trades.Note)
	symW.Append("AAPL")
	amtW.Append(dec("199.5000"))
	atW.Append(t1)
	noteW.Append(cktype.Null[string]())
	doc, _ := cktype.ParseJSONDoc([]byte(`{"k":1}`))
	qb, _ := cktype.NewQBit([]cktype.BFloat16{cktype.BFloat16FromFloat32(1.0), cktype.BFloat16FromFloat32(2.5)})
	sink, errS := drv.OpenInsert(t.Context(), query.InsertSpec{Table: "extra", Statement: "INSERT INTO extra VALUES", Columns: []query.InsertColSpec{
		{Index: 0, Name: "s", TypeSQL: "String"}, {Index: 1, Name: "doc", TypeSQL: "JSON"}, {Index: 2, Name: "vec", TypeSQL: "QBit(BFloat16, 2)"}, {Index: 3, Name: "ip", TypeSQL: "IPv4"},
	}})
	must(t, cmp.Or(ib.Flush(t.Context()), ib.Commit(t.Context()), ib.Close(),
		ckexec.InsertStructs(t.Context(), drv, spec, []tradeRow{{"NVDA", dec("1.0000"), t1, cktype.Some("ok")}}),
		errS, sink.AppendColumnSlice(0, []any{"a", "b"}), sink.AppendColumnSlice(1, []cktype.JSONDoc{doc, doc}), sink.AppendColumnSlice(2, []cktype.QBit[cktype.BFloat16]{qb, qb}), sink.AppendColumnSlice(3, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("10.0.0.1")}), sink.Commit(t.Context()), sink.Close()))

	secretSQL := "Unknown table 'secret_tbl' SELECT 'top_secret'"
	delPlan, _ := ckadmin.LightweightDelete(trades, trades.Symbol.Eq("OLD")).ToSQL()
	ce, ok := ckexec.AsClickHouseError(errOf(ckexec.Run(t.Context(), clickhousev2.Wrap(&mockConn{execErr: &clickhouse.Exception{Code: 60, Name: "UNKNOWN_TABLE", Message: secretSQL}}), delPlan)))
	ce159, ok159 := ckexec.AsClickHouseError(errOf(clickhousev2.Wrap(&mockConn{execErr: &clickhouse.Exception{Code: 159, Message: "timeout"}}).ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})))
	badS, _ := clickhousev2.Wrap(&mockConn{rows: mockRows{colTypes: []driver.ColumnType{mockCol{name: "d", dbType: "Decimal(38, 4)", scanType: reflect.TypeFor[decimal.Decimal]()}}, rows: [][]any{{decimal.New(1, math.MinInt32)}}}}).QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT d"})
	_, bErr := badS.NextBlock(t.Context())
	_ = badS.Close()
	if !ok || strings.Contains(ce.Error(), "top_secret") || ce.Exception.Message != secretSQL || !ok159 || ce159.Kind != ckexec.ErrorKindTimeout || !errors.Is(bErr, cktype.ErrDecimalBudget) ||
		errOf(drv.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1; DROP TABLE x"})) == nil || errOf(drv.OpenSession(t.Context(), ckexec.SessionConfig{ID: "s"})) == nil {
		t.Fatalf("error checks failed: %+v %+v %v", ce, ce159, bErr)
	}
	_, extErr := drv.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapExternalTables, ExternalTables: []query.ExternalTableSpec{
		query.NewExternalTable("ext_tsv", "TSV", []byte("42\t\\N\t12.3400\n"), query.ExternalCol("id", schema.Int64()), query.ExternalCol("opt", schema.Nullable(schema.String())), query.ExternalTableColumn{Name: "d64", TypeSQL: "Decimal64(4)"}),
	}})
	must(t, cmp.Or(extErr, drv.Close(), drv.Close()))
	if conn.closeCount.Load() != 1 {
		t.Fatalf("closeCount = %d", conn.closeCount.Load())
	}

	u1, h32, d18 := uuid.MustParse("01020304-0506-4708-890a-0b0c0d0e0f10"), int32(60), sd("12.345678901234567890")
	fastDrv := clickhousev2.Wrap(&mockConn{rows: mockRows{
		colTypes: []driver.ColumnType{
			mockCol{name: "st", dbType: "Int16", scanType: reflect.TypeFor[int16]()},
			mockCol{name: "hold", dbType: "Nullable(Int32)", scanType: reflect.TypeFor[*int32]()},
			mockCol{name: "uid", dbType: "Nullable(UUID)", scanType: reflect.TypeFor[*uuid.UUID]()},
			mockCol{name: "amt", dbType: "Nullable(Decimal(38, 18))", scanType: reflect.TypeFor[*decimal.Decimal]()},
			mockCol{name: "regs", dbType: "Array(String)", scanType: reflect.TypeFor[[]string]()},
		},
		rows: [][]any{{int16(2), &h32, &u1, &d18, []string{"AU", "UK"}}, {int16(3), nil, nil, nil, []string{}}},
	}})
	type fastRow struct {
		St   int16                           `ch:"st"`
		Hold cktype.Nullable[int32]          `ch:"hold"`
		UID  cktype.Nullable[cktype.UUID]    `ch:"uid"`
		Amt  cktype.Nullable[cktype.Decimal] `ch:"amt"`
		Regs []string                        `ch:"regs"`
	}
	_, fErr := ckexec.ReadBlocks(t.Context(), fastDrv, query.CompiledPlan{Statement: "SELECT 1"}, func(blk ckexec.ColumnBlock) error {
		c0, _ := blk.Column(0)
		c1, _ := blk.Column(1)
		c2, _ := blk.Column(2)
		c3, _ := blk.Column(3)
		c4, _ := blk.Column(4)
		_, ok0 := c0.RawSlice().([]int16)
		_, ok1 := c1.RawSlice().([]cktype.Nullable[int32])
		_, ok2 := c2.RawSlice().([]cktype.Nullable[cktype.UUID])
		_, ok3 := c3.RawSlice().([]cktype.Nullable[cktype.Decimal])
		_, ok4 := c4.RawSlice().([][]string)
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 {
			t.Fatalf("expected typed fast-path slices, got %T %T %T %T %T", c0.RawSlice(), c1.RawSlice(), c2.RawSlice(), c3.RawSlice(), c4.RawSlice())
		}
		return nil
	})
	fRes, fResErr := ckexec.ScanStructs[fastRow](t.Context(), fastDrv, query.CompiledPlan{Statement: "SELECT 1"})
	must(t, cmp.Or(fErr, fResErr))
	if len(fRes.Rows) != 2 || fRes.Rows[0].St != 2 || fRes.Rows[0].Hold.Val != 60 || fRes.Rows[0].UID.Val != cktype.UUID(u1) ||
		fRes.Rows[0].Amt.Val.String() != "12.345678901234567890" || len(fRes.Rows[0].Regs) != 2 || fRes.Rows[1].UID.Valid || fRes.Rows[1].Amt.Valid {
		t.Fatalf("fastRow mismatch: %+v", fRes.Rows)
	}

	chJ := clickhouse.NewJSON()
	chJ.SetValueAtPath("a.b", int64(7))
	chV := clickhouse.NewVariantWithType(int64(42), "Int64")
	chD := clickhouse.NewDynamicWithType("hello", "String")
	semiDrv := clickhousev2.Wrap(&mockConn{rows: mockRows{
		colTypes: []driver.ColumnType{
			mockCol{name: "doc", dbType: "JSON", scanType: reflect.TypeFor[*clickhouse.JSON]()},
			mockCol{name: "v", dbType: "Variant(Int64, String)", scanType: reflect.TypeFor[clickhouse.Variant]()},
			mockCol{name: "d", dbType: "Dynamic", scanType: reflect.TypeFor[clickhouse.Dynamic]()},
		},
		rows: [][]any{{chJ, chV, chD}},
	}})
	type semiRow struct {
		Doc cktype.JSONDoc `ch:"doc"`
		V   cktype.Variant `ch:"v"`
		D   cktype.Dynamic `ch:"d"`
	}
	sRes, sErr := ckexec.ScanStructs[semiRow](t.Context(), semiDrv, query.CompiledPlan{Statement: "SELECT doc, v, d"})
	if sErr != nil || len(sRes.Rows) != 1 || sRes.Rows[0].Doc.String() != `{"a":{"b":7}}` || sRes.Rows[0].V.Type() != "Int64" || sRes.Rows[0].D.Type() != "String" {
		t.Fatalf("semiRow mismatch: rows=%+v err=%v", sRes.Rows, sErr)
	}
	ckV, _ := cktype.NewVariant("Int64", int64(42))
	ckD, _ := cktype.NewDynamic("String", "hello")
	semiSink, errSS := drv.OpenInsert(t.Context(), query.InsertSpec{Table: "semi", Statement: "INSERT INTO semi VALUES", Columns: []query.InsertColSpec{
		{Index: 0, Name: "v", TypeSQL: "Variant(Int64, String)"}, {Index: 1, Name: "d", TypeSQL: "Dynamic"},
	}})
	must(t, cmp.Or(errSS, semiSink.AppendColumnSlice(0, []cktype.Variant{ckV}), semiSink.AppendColumnSlice(1, []cktype.Dynamic{ckD}), semiSink.Commit(t.Context()), semiSink.Close()))

	_, urlAddrErr := clickhousev2.Open(&clickhouse.Options{Addr: []string{"http://ck-server:8123"}})
	if ce, ok := ckexec.AsClickHouseError(urlAddrErr); !ok || ce.Kind != ckexec.ErrorKindClientValidation || !strings.Contains(ce.Message, "URL scheme") {
		t.Fatalf("expected ErrorKindClientValidation for URL scheme in Options.Addr, got %v", urlAddrErr)
	}
}

func BenchmarkScan(b *testing.B) {
	const numRows = 1000
	note := "filled"
	rows := make([][]any, numRows)
	t0, d0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), decimal.New(123456, -4)
	for i := range numRows {
		var n any
		if i%2 == 0 {
			n = &note
		}
		rows[i] = []any{"BTC-USD", int64(i), float64(i) * 1.5, d0, t0, n}
	}
	colTypes := []driver.ColumnType{
		mockCol{name: "sym", dbType: "String", scanType: reflect.TypeFor[string]()},
		mockCol{name: "id", dbType: "Int64", scanType: reflect.TypeFor[int64]()},
		mockCol{name: "px", dbType: "Float64", scanType: reflect.TypeFor[float64]()},
		mockCol{name: "amt", dbType: "Decimal(18, 4)", scanType: reflect.TypeFor[decimal.Decimal]()},
		mockCol{name: "ts", dbType: "DateTime64(6, 'UTC')", scanType: reflect.TypeFor[time.Time]()},
		mockCol{name: "note", dbType: "Nullable(String)", scanType: reflect.TypeFor[*string]()},
	}
	drv := clickhousev2.Wrap(&mockConn{rows: mockRows{colTypes: colTypes, rows: rows}})
	plan := query.CompiledPlan{Statement: "SELECT sym, id, px, amt, ts, note FROM trades"}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		stream, err := drv.QueryBlocks(ctx, plan)
		if err != nil {
			b.Fatal(err)
		}
		for _, err := stream.NextBlock(ctx); err == nil; _, err = stream.NextBlock(ctx) {
		}
		_ = stream.Close()
	}
}
