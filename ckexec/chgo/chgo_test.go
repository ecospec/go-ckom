package chgo_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/chgo"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	"go.opentelemetry.io/otel/trace"
)

type (
	ledgerTable struct {
		schema.Table[ledgerTable, schema.CapFinalizable]
		Acct   schema.Col[string]
		Amount schema.Col[cktype.Decimal]
		Posted schema.Col[time.Time]
		Note   schema.Col[cktype.Nullable[string]]
	}
	ledgerRow struct {
		Acct   string                  `ch:"acct"`
		Amount cktype.Decimal          `ch:"amount"`
		Posted time.Time               `ch:"posted"`
		Note   cktype.Nullable[string] `ch:"note"`
	}
	mockDoer struct {
		trace      trace.SpanContext
		closeCount atomic.Int32
		onDo       func(context.Context, ch.Query) error
	}
	wrapType struct {
		proto.ColInput
		typ proto.ColumnType
	}
)

var ledger = schema.Define("ledger", func(t *ledgerTable, d *schema.Def[schema.CapFinalizable]) {
	t.Acct, t.Amount, t.Posted, t.Note = d.Col("acct", schema.String()), d.Col("amount", schema.Decimal(20, 4)), d.Col("posted", schema.DateTime64(6, "UTC")), d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.Posted))
	d.OrderBy(t.Acct, t.Posted)
})

func (w wrapType) Type() proto.ColumnType { return w.typ }
func (*mockDoer) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}
func (m *mockDoer) Ping(ctx context.Context) error { return ctx.Err() }
func (m *mockDoer) Close() error                   { m.closeCount.Add(1); return nil }
func (m *mockDoer) Do(ctx context.Context, q ch.Query) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		m.trace = sc
	}
	if m.onDo != nil {
		return m.onDo(ctx, q)
	}
	return nil
}
func errOf[T any](_ T, err error) error { return err }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func encodeRaw(t *testing.T, in proto.Input) []byte {
	t.Helper()
	for i, c := range in {
		if strings.Contains(c.Name, "Decimal") {
			in[i].Data = wrapType{c.Data, proto.ColumnType(c.Name)}
		}
	}
	var buf proto.Buffer
	must(t, (proto.Block{Columns: len(in), Rows: in[0].Data.Rows()}).EncodeRawBlock(&buf, proto.Version, in))
	return buf.Buf
}
func feedRaw(ctx context.Context, q ch.Query, raw []byte) error {
	var blk proto.Block
	if err := blk.DecodeRawBlock(proto.NewReader(bytes.NewReader(raw)), proto.Version, q.Result); err != nil {
		return err
	}
	return q.OnResult(ctx, blk)
}

func TestProtoQueryReadInsertExtAndSecurity(t *testing.T) {
	dec, tm1 := cktype.MustParseDecimal, time.Date(2026, 12, 3, 12, 30, 0, 123456000, time.UTC)
	plan, err := query.From(ledger).LeftJoin(ledger.As("prev"), ledger.Acct.EqExpr(ledger.As("prev").Acct)).Where(
		ledger.Acct.Eq("user's\\path\nline\t\x00end"), ledger.Amount.Gte(dec("123.4500")),
		ledger.Note.Eq(cktype.Null[string]()), ledger.Acct.Neq(""),
	).Select(ledger.Acct, ledger.Amount).Settings(query.Setting("max_threads", 8), query.Setting("readonly", true)).ToSQL()
	pq, err1 := chgo.BuildProtoQuery(plan)
	pqID, err2 := chgo.BuildProtoQuery(query.CompiledPlan{Statement: "SELECT {ckp_1:Identifier} FROM ledger WHERE acct = {ckp_2:String}", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "'acct'"}, {Name: "ckp_2", TypeSQL: "String", HTTPText: "x'y\\z"}}})
	must(t, cmp.Or(err, err1, err2))
	if pq.Body != plan.Statement || len(pq.Parameters) != 4 || pq.Parameters[3].Value != "''" || len(pq.Settings) != 3 || pqID.Parameters[0].Value != "'acct'" || pqID.Parameters[1].Value != `'x\'y\\z'` ||
		errOf(chgo.BuildProtoQuery(query.CompiledPlan{})) == nil || errOf(chgo.BuildProtoQuery(query.CompiledPlan{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a' OR 1=1'`}}})) == nil {
		t.Fatalf("ProtoQuery mismatch: %+v %+v", pq, pqID)
	}

	var logBuf bytes.Buffer
	var sent [][]byte
	var gotTypes []proto.ColumnType
	doer := &mockDoer{onDo: func(ctx context.Context, q ch.Query) error {
		if q.OnInput != nil {
			for _, c := range q.Input {
				gotTypes = append(gotTypes, c.Data.Type())
			}
			for {
				if q.Input[0].Data.Rows() > 0 {
					sent = append(sent, encodeRaw(t, q.Input))
				}
				if err := q.OnInput(ctx); err != nil {
					if errors.Is(err, io.EOF) {
						return nil
					}
					return err
				}
			}
		}
		if q.OnResult == nil {
			return nil
		}
		if q.Body == "SELECT * FROM wide" {
			return feedRaw(ctx, q, sent[len(sent)-1])
		}
		must(t, cmp.Or(q.OnProgress(ctx, proto.Progress{Rows: 3, Bytes: 256, ElapsedNs: 4e6}), q.OnProfile(ctx, proto.Profile{Rows: 3, Blocks: 2, CalculatedRowsBeforeLimit: true, RowsBeforeLimit: 10})))
		a, am, po, nt := proto.ColStr{}, proto.ColDecimal128{}, new(proto.ColDateTime64).WithPrecision(6).WithLocation(time.UTC), new(proto.ColStr).Nullable()
		for i, name := range []string{"cash", "margin", "reserve"} {
			a.Append(name)
			am.Append(proto.Decimal128{Low: uint64((i + 1) * 10000)})
			po.Append(tm1.Add(time.Duration(i) * time.Minute))
			nt.Append(proto.Nullable[string]{Set: i != 1, Value: name})
		}
		return feedRaw(ctx, q, encodeRaw(t, proto.Input{{Name: "acct", Data: &a}, {Name: "amount", Data: wrapType{&am, "Decimal(20, 4)"}}, {Name: "posted", Data: po}, {Name: "note", Data: nt}}))
	}}
	drv := chgo.Wrap(doer, chgo.WithDatabase("finance"), chgo.WithCloseDoer(true), chgo.WithLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))), chgo.WithPlugins(doer), chgo.WithTimeout(5*time.Second))
	sel := query.From(ledger).Select(ledger.Acct, ledger.Amount, ledger.Posted, ledger.Note)
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	res, err := ckexec.ScanStructs[ledgerRow](ckexec.ContextWithTrace(t.Context(), tc), drv, sel, ckexec.WithQueryID("q-1"))
	must(t, cmp.Or(err, drv.Ping(t.Context())))
	if len(res.Rows) != 3 || res.Rows[0].Amount.String() != "1.0000" || res.Rows[1].Note.Valid || !res.Stats.HasRowsBeforeLimit || doer.trace.TraceID().String() != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("read mismatch: %+v", res)
	}

	u, d, d32, ip4, ip6, bf := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10"), cktype.MustParseDate("2026-12-01"), cktype.MustParseDate32("2026-12-01"), netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("2001:db8::1"), cktype.BFloat16FromFloat32(1.5)
	jdoc, _ := cktype.ParseJSONDoc([]byte(`{"ok":true}`))
	wide := [][2]any{
		{"Int8", []int8{-1, 2}}, {"Bool", []bool{true, false}}, {"Date", []cktype.Date{d, d}}, {"Date32", []cktype.Date32{d32, d32}},
		{"DateTime", []time.Time{tm1, tm1}}, {"UUID", []cktype.UUID{u, u}}, {"BFloat16", []cktype.BFloat16{bf, bf}},
		{"IPv4", []netip.Addr{ip4, ip4}}, {"IPv6", []netip.Addr{ip6, ip6}}, {"Array(UInt8)", [][]uint8{{1, 2}, {3}}},
		{"Decimal(8, 2)", []cktype.Decimal{dec("1.23"), dec("2.34")}}, {"Decimal(12, 2)", []cktype.Decimal{dec("4.56"), dec("5.67")}},
		{"Decimal(40, 2)", []cktype.Decimal{dec("7.89"), dec("8.90")}}, {"Nullable(Decimal(12, 2))", []cktype.Nullable[cktype.Decimal]{cktype.Null[cktype.Decimal](), cktype.Some(dec("12.34"))}},
		{"JSON", []cktype.JSONDoc{jdoc, jdoc}},
	}
	wCols := make([]query.InsertColSpec, len(wide))
	for i, c := range wide {
		wCols[i] = query.InsertColSpec{Index: i, Name: c[0].(string), TypeSQL: c[0].(string)}
	}
	ws, errW := drv.OpenInsert(t.Context(), query.InsertSpec{Table: "wide", Statement: "INSERT INTO wide FORMAT Native", Columns: wCols})
	must(t, errW)
	for i, c := range wide {
		must(t, ws.AppendColumnSlice(i, c[1]))
	}
	must(t, cmp.Or(ws.Commit(t.Context()), ws.Close()))
	wCur, errQ := ckexec.QueryDynamic(t.Context(), drv, query.CompiledPlan{Statement: "SELECT * FROM wide"})
	must(t, errQ)
	wCur.Next(t.Context())
	r0, _ := wCur.Row()
	wCur.Next(t.Context())
	r1, _ := wCur.Row()
	_ = wCur.Close()
	if r0[0] != int8(-1) || r0[5] != u || r0[6] != bf || r0[7] != ip4 || r0[8] != ip6 || r0[10].(cktype.Decimal).String() != "1.23" || r0[13] != nil || r1[13].(cktype.Decimal).String() != "12.34" || gotTypes[10] != "Decimal(8, 2)" {
		t.Fatalf("wide roundtrip mismatch: %v %v", r0, r1)
	}

	var wireBuf []byte
	extDrv := chgo.Wrap(&mockDoer{onDo: func(ctx context.Context, q ch.Query) error {
		if len(q.ExternalTables) > 0 {
			wireBuf = encodeRaw(t, q.ExternalTables[0].Data)
		}
		if q.OnResult != nil && len(wireBuf) > 0 {
			return feedRaw(ctx, q, wireBuf)
		}
		return nil
	}})
	var gotLC []any
	_, errExt := ckexec.ReadBlocks(t.Context(), extDrv, query.CompiledPlan{
		Statement: "SELECT s FROM ext_lcn", RequiredCaps: query.CapExternalTables,
		ExternalTables: []query.ExternalTableSpec{{
			Name: "ext_lcn", Format: "TabSeparated",
			Columns: []query.ExternalTableColumn{{Name: "s", TypeSQL: "LowCardinality(Nullable(String))"}, {Name: "amt", TypeSQL: "Decimal(18, 4)"}},
			Data:    []byte("\\N\t1.2500\n\\\\N\t2.5000\nalpha\t3.0000\n"),
		}},
	}, func(blk ckexec.ColumnBlock) error {
		col, _ := blk.Column(0)
		for i := range blk.Rows() {
			v, _ := col.Cell(i)
			gotLC = append(gotLC, v)
		}
		return nil
	})
	must(t, errExt)
	if len(gotLC) != 3 || gotLC[0] != nil || gotLC[1] != `\N` || gotLC[2] != "alpha" {
		t.Fatalf("LC(Nullable) = %#v", gotLC)
	}

	secretSQL := "Unknown table 'secret_tbl' SELECT 'top_secret'"
	delPlan, _ := ckadmin.LightweightDelete(ledger, ledger.Acct.Eq("x")).ToSQL()
	ce, ok := ckexec.AsClickHouseError(errOf(ckexec.Run(t.Context(), chgo.Wrap(&mockDoer{onDo: func(context.Context, ch.Query) error {
		return &ch.Exception{Code: proto.ErrUnknownTable, Name: "UNKNOWN_TABLE", Message: secretSQL}
	}}), delPlan)))
	ce159, ok159 := ckexec.AsClickHouseError(errOf(chgo.Wrap(&mockDoer{onDo: func(context.Context, ch.Query) error {
		return &ch.Exception{Code: proto.ErrTimeoutExceeded, Name: "TIMEOUT_EXCEEDED", Message: "timeout"}
	}}).ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})))
	if !ok || strings.Contains(ce.Error(), "top_secret") || ce.Exception.Message != secretSQL || !ok159 || ce159.Kind != ckexec.ErrorKindTimeout ||
		errOf(chgo.Open(nil, chpool.Options{})) == nil || errOf(drv.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1; SELECT 2"})) == nil ||
		errOf(drv.OpenSession(t.Context(), ckexec.SessionConfig{ID: "s"})) == nil { //nolint:staticcheck // nil ctx check
		t.Fatalf("error checks failed: %+v %+v", ce, ce159)
	}
	must(t, cmp.Or(drv.Close(), drv.Close()))
	if doer.closeCount.Load() != 1 {
		t.Fatalf("closeCount = %d", doer.closeCount.Load())
	}

	// ExecPlan must drain status/result blocks returned by admin commands such as KILL QUERY SYNC.
	killDrv := chgo.Wrap(&mockDoer{onDo: func(ctx context.Context, q ch.Query) error {
		st, qid := proto.ColStr{}, proto.ColStr{}
		st.Append("waiting")
		qid.Append("victim_1")
		return feedRaw(ctx, q, encodeRaw(t, proto.Input{{Name: "kill_status", Data: &st}, {Name: "query_id", Data: &qid}}))
	}})
	if _, err := ckexec.Run(t.Context(), killDrv, ckadmin.KillQuery("victim_1").Sync()); err != nil {
		t.Fatalf("ExecPlan failed to drain KILL QUERY status block: %v", err)
	}
}
