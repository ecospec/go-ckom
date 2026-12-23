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
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/contrib/chgo"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	"go.opentelemetry.io/otel/trace"
)

type ledgerTable struct {
	schema.Table[ledgerTable, schema.CapFinalizable]
	Acct   schema.Col[string]
	Amount schema.Col[cktype.Decimal]
	Posted schema.Col[time.Time]
	Note   schema.Col[cktype.Nullable[string]]
}
type ledgerRow struct {
	Acct   string                  `ch:"acct"`
	Amount cktype.Decimal          `ch:"amount"`
	Posted time.Time               `ch:"posted"`
	Note   cktype.Nullable[string] `ch:"note"`
}

var ledger = schema.Define("ledger", func(t *ledgerTable, d *schema.Def[schema.CapFinalizable]) {
	t.Acct, t.Amount, t.Posted, t.Note = d.Col("acct", schema.String()), d.Col("amount", schema.Decimal(20, 4)), d.Col("posted", schema.DateTime64(6, "UTC")), d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.Posted))
	d.OrderBy(t.Acct, t.Posted)
})

type mockDoer struct {
	trace trace.SpanContext
	onDo  func(context.Context, ch.Query) error
}
type wrapType struct {
	proto.ColInput
	typ proto.ColumnType
}

func (w wrapType) Type() proto.ColumnType { return w.typ }
func (*mockDoer) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}
func (m *mockDoer) Do(ctx context.Context, q ch.Query) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		m.trace = sc
	}
	return m.onDo(ctx, q)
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

func TestBuildProtoQuery(t *testing.T) {
	plan, err := query.From(ledger).LeftJoin(ledger.As("prev"), ledger.Acct.EqExpr(ledger.As("prev").Acct)).Where(
		ledger.Acct.Eq("user's\\path\nline\t\x00end"), ledger.Amount.Gte(cktype.MustParseDecimal("123.4500")),
		ledger.Note.Eq(cktype.NullValue[string]()), ledger.Acct.Neq(""),
	).Select(ledger.Acct, ledger.Amount).Settings(query.Setting("max_threads", 8), query.Setting("readonly", true)).ToSQL()
	pq, err1 := chgo.BuildProtoQuery(plan)
	pqID, err2 := chgo.BuildProtoQuery(query.CompiledPlan{Statement: "SELECT {ckp_1:Identifier} FROM ledger WHERE acct = {ckp_2:String}", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "acct"}, {Name: "ckp_2", TypeSQL: "String", HTTPText: "x'y\\z"}}})
	must(t, cmp.Or(err, err1, err2))
	pqID.Query().Parameters[0].Value = "mutated"
	if pq.Body != plan.Statement || len(pq.Parameters) != 4 || pq.Parameters[3].Value != "''" || len(pq.Settings) != 3 || pqID.Parameters[0].Value != "acct" || pqID.Parameters[1].Value != `'x\'y\\z'` {
		t.Fatalf("unexpected ProtoQuery: %+v %+v", pq, pqID)
	}
	for i, p := range pq.Parameters {
		if p.Value != plan.OrderedParams[i].NativeText {
			t.Fatalf("param[%d]=%q want %q", i, p.Value, plan.OrderedParams[i].NativeText)
		}
	}
	for i, bp := range []query.CompiledPlan{
		{}, {Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad key", Value: 1}}}, {Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad_val", Value: struct{}{}}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'1'"}, {Name: "ckp_1", NativeText: "'2'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "bad param", NativeText: "'x'"}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "x' SETTINGS a=1"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a' OR 1=1'`}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\q'`}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'raw\nnewline'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", HTTPText: "raw\tcontrol"}}}, {Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "acct; DROP"}}},
	} {
		if _, err := chgo.BuildProtoQuery(bp); err == nil {
			t.Fatalf("bad[%d] unexpectedly succeeded", i)
		}
	}
}

func TestWrapQueryInsertExecAndErrors(t *testing.T) {
	dec, tm1 := cktype.MustParseDecimal, time.Date(2026, 12, 3, 12, 30, 0, 123456000, time.UTC)
	var logBuf bytes.Buffer
	var sent [][]byte
	doer := &mockDoer{onDo: func(ctx context.Context, q ch.Query) error {
		for q.OnInput != nil {
			err := q.OnInput(ctx)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			if q.Input[0].Data.Rows() > 0 {
				sent = append(sent, encodeRaw(t, q.Input))
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
		}
		if q.OnResult == nil {
			return nil
		}
		if q.Body == "SELECT * FROM wide" {
			return feedRaw(ctx, q, sent[len(sent)-1])
		}
		must(t, cmp.Or(q.OnProgress(ctx, proto.Progress{Rows: 3, Bytes: 256, ElapsedNs: 4e6}), q.OnProfile(ctx, proto.Profile{Rows: 3, Blocks: 2, CalculatedRowsBeforeLimit: true, RowsBeforeLimit: 10})))
		for _, accts := range [][]string{{"cash", "margin"}, {"reserve"}} {
			a, am, po, nt := proto.ColStr{}, proto.ColDecimal128{}, new(proto.ColDateTime64).WithPrecision(6).WithLocation(time.UTC), new(proto.ColStr).Nullable()
			for i, name := range accts {
				a.Append(name)
				am.Append(proto.Decimal128{Low: uint64((i + 1) * 10000)})
				po.Append(tm1.Add(time.Duration(i) * time.Minute))
				nt.Append(proto.Nullable[string]{Set: i == 0, Value: name})
			}
			if err := feedRaw(ctx, q, encodeRaw(t, proto.Input{{Name: "acct", Data: &a}, {Name: "amount", Data: wrapType{&am, "Decimal(20, 4)"}}, {Name: "posted", Data: po}, {Name: "note", Data: nt}})); err != nil {
				return err
			}
		}
		return nil
	}}
	drv := chgo.Wrap(doer, chgo.WithDatabase("finance"), chgo.WithServerAddress("ch.internal", 9000), chgo.WithSettings(query.Setting("max_threads", 2)),
		chgo.WithLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))), chgo.WithPlugins(doer), chgo.WithTimeout(5*time.Second))
	sel := query.From(ledger).Select(ledger.Acct, ledger.Amount, ledger.Posted, ledger.Note).Where(ledger.Acct.Neq("closed"))
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	progN, profN, ticksN, dynN, streamFirst, badBlk := 0, 0, 0, 0, "", false
	res, err := ckexec.ScanStructs[ledgerRow](ckexec.ContextWithTrace(t.Context(), tc), drv, sel, ckexec.WithQueryID("q-1"), ckexec.WithProgress(func(ckexec.Progress) { progN++ }), ckexec.WithProfileInfo(func(ckexec.ProfileInfo) { profN++ }))
	rp := ckexec.Bind[ledgerRow](func(b *ckexec.Binder[ledgerRow], r *ledgerRow) {
		b.Bind(ledger.Acct, &r.Acct)
		b.Bind(ledger.Amount, &r.Amount)
		b.Bind(ledger.Posted, &r.Posted)
		b.Bind(ledger.Note, &r.Note)
	})
	dst := make([]ledgerRow, 0, 8)
	err1 := cmp.Or(errOf(ckexec.ReadInto(t.Context(), drv, sel, rp, &dst)), errOf(ckexec.ReadBlocks(t.Context(), drv, sel, func(blk ckexec.ColumnBlock) error {
		tks, okT := ckexec.ColTicks(blk, ledger.Posted)
		_, offs, okB := ckexec.ColBytes(blk, ledger.Acct)
		badBlk, ticksN = badBlk || !okT || !okB || len(offs) != blk.Rows(), ticksN+len(tks)
		return nil
	})))
	for row, e := range ckexec.StreamMapped[ledgerRow](t.Context(), drv, sel, rp) {
		streamFirst, err1 = row.Acct, cmp.Or(err1, e)
		break
	}
	cur, err3 := ckexec.QueryDynamic(t.Context(), drv, sel)
	must(t, cmp.Or(err, err1, err3))
	for cur.Next(t.Context()) {
		dynN++
	}
	spec, _ := query.InsertInto(ledger).BatchSpec()
	ib, errI := ckexec.NewInsertBlock(t.Context(), drv, spec, ckexec.WithQueryID("ins-1"))
	ibA, errA := ckexec.NewInsertBlock(t.Context(), drv, spec)
	must(t, cmp.Or(cur.Err(), cur.Close(), errI, errA))
	acctW, _ := ib.Col(ledger.Acct)
	amtW, _ := ib.Col(ledger.Amount)
	postW, _ := ib.Col(ledger.Posted)
	noteW, _ := ib.Col(ledger.Note)
	tk1, _ := cktype.Ticks64FromTime(tm1, 6, "UTC")
	acctW.Append("drop")
	ib.Reset()
	amtW.Append(dec("100.2500"))
	noteW.Append(cktype.NullValue[string]())
	u, d, d32, ip4, ip6, bf := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10"), cktype.MustParseDate("2026-12-01"), cktype.MustParseDate32("2026-12-01"), netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("2001:db8::1"), cktype.BFloat16FromFloat32(1.5)
	wide := [][2]any{
		{"Int8", []int8{-1, 2}}, {"UInt64", []uint64{1, 2}}, {"Float64", []float64{2.5, 3.5}}, {"Bool", []bool{true, false}}, {"Date", []cktype.Date{d, d}}, {"Date32", []cktype.Date32{d32, d32}},
		{"DateTime", []time.Time{tm1, tm1}}, {"UUID", []cktype.UUID{u, u}}, {"Int128", []cktype.Int128{cktype.MustParseInt128("-1"), cktype.MustParseInt128("2")}}, {"UInt128", []cktype.UInt128{cktype.UInt128FromUint64(1), cktype.UInt128FromUint64(2)}},
		{"Int256", []cktype.Int256{cktype.Int256FromInt64(-1), cktype.Int256FromInt64(2)}}, {"UInt256", []cktype.UInt256{cktype.UInt256FromUint64(1), cktype.UInt256FromUint64(2)}}, {"BFloat16", []cktype.BFloat16{bf, bf}},
		{"IPv4", []netip.Addr{ip4, ip4}}, {"IPv6", []netip.Addr{ip6, ip6}}, {"Decimal(8, 2)", []cktype.Decimal{dec("1.23"), dec("2.34")}}, {"Decimal(12, 2)", []cktype.Decimal{dec("4.56"), dec("5.67")}}, {"Decimal(40, 2)", []cktype.Decimal{dec("7.89"), dec("8.90")}},
		{"Nullable(Decimal(12, 2))", []cktype.Nullable[cktype.Decimal]{cktype.NullValue[cktype.Decimal](), cktype.SomeNullable(dec("12.34"))}}, {"Nullable(Int32)", []cktype.Option[int32]{cktype.Null[int32](), cktype.Some[int32](77)}},
	}
	wCols := make([]query.InsertColSpec, len(wide))
	for i, c := range wide {
		wCols[i] = query.InsertColSpec{Index: i, Name: c[0].(string), TypeSQL: c[0].(string)}
	}
	ws, errW := drv.OpenInsert(t.Context(), query.InsertSpec{Table: "wide", Statement: "INSERT INTO wide FORMAT Native", Columns: wCols})
	must(t, cmp.Or(ckexec.AppendBytes(acctW, [][]byte{[]byte("equity")}), ckexec.AppendTicks(postW, []int64{tk1.Ticks}), ib.Flush(t.Context()), ib.Commit(t.Context()), ib.Close(), ibA.Close(),
		ckexec.InsertStructs(t.Context(), drv, spec, []ledgerRow{{"fx", dec("1.0000"), tm1, cktype.NullValue[string]()}, {"bond", dec("2.0000"), tm1, cktype.SomeNullable("final")}}), errW))
	for i, c := range wide {
		must(t, ws.AppendColumnSlice(i, c[1]))
	}
	must(t, cmp.Or(ws.Commit(t.Context()), ws.Close()))
	wCur, errQ := ckexec.QueryPlanDynamic(t.Context(), drv, query.CompiledPlan{Statement: "SELECT * FROM wide"})
	must(t, errQ)
	wCur.Next(t.Context())
	r0, err0 := wCur.Row()
	wCur.Next(t.Context())
	r1, err1 := wCur.Row()
	optPlan, _ := ckadmin.Optimize(ledger).ToSQL()
	delPlan, _ := ckadmin.LightweightDelete(ledger, ledger.Acct.Eq("x")).ToSQL()
	sum, errRun := ckexec.Run(t.Context(), drv, optPlan, ckexec.WithQueryID("opt-1"), ckexec.WithQuotaKey("qk"))
	failDrv := chgo.Wrap(&mockDoer{onDo: func(context.Context, ch.Query) error {
		return &ch.Exception{Code: proto.ErrUnknownTable, Name: "UNKNOWN_TABLE", Message: "table gone"}
	}})
	ce, okEx := ckexec.AsClickHouseError(errOf(ckexec.Run(t.Context(), failDrv, delPlan)))
	sFail, errF := failDrv.OpenInsert(t.Context(), spec)
	sMis, errM := drv.OpenInsert(t.Context(), spec)
	must(t, cmp.Or(err0, err1, wCur.Close(), errRun, errF, errM, sMis.AppendColumnSlice(0, []string{"a", "b"}), sMis.AppendColumnSlice(1, []cktype.Decimal{dec("1.0000")})))
	if drv.Doer() != doer || drv.CompileTarget() != query.DefaultTarget() || len(res.Rows) != 3 || res.Rows[0].Amount.String() != "1.0000" || res.Rows[1].Note.Valid || res.Rows[2].Note.Val != "reserve" ||
		!res.Stats.HasRowsBeforeLimit || res.Stats.RowsBeforeLimitAtLeast != 10 || progN != 1 || profN != 1 || len(dst) != 3 || cap(dst) != 8 || ticksN != 3 || badBlk || dynN != 3 || streamFirst != "cash" ||
		doer.trace.TraceID().String() != "0102030405060708090a0b0c0d0e0f10" || !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") ||
		len(sent) != 3 || r0[0] != int8(-1) || r0[3] != true || r0[4] != d || r0[7] != u || r0[12] != bf || r0[13] != ip4 || r0[14] != ip6 ||
		r0[15].(cktype.Decimal).String() != "1.23" || r0[16].(cktype.Decimal).String() != "4.56" || r0[17].(cktype.Decimal).String() != "7.89" || r0[18] != nil || r1[18].(cktype.Decimal).String() != "12.34" || r1[19] != int32(77) ||
		sum.QueryID != "opt-1" || (*chgo.Driver)(nil).Doer() != nil || !okEx || ce.ClickHouseCode != int(proto.ErrUnknownTable) || ce.ExecutionState != ckexec.ExecutionStateRejected ||
		!errors.Is(errOf(drv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapTotals})), ckexec.ErrMissingCapability) ||
		!errors.Is(errOf(drv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapExternalTables})), ckexec.ErrMissingCapability) ||
		sFail.Commit(t.Context()) == nil || sMis.Flush(t.Context()) == nil || errOf(chgo.Wrap(nil).ExecPlan(t.Context(), optPlan)) == nil || errOf(drv.QueryBlocks(nil, optPlan)) == nil { //nolint:staticcheck // intentional nil ctx check
		t.Fatalf("mismatch: rows=%+v sent=%d r0=%#v r1=%#v", res.Rows, len(sent), r0, r1)
	}
	_ = cmp.Or(sFail.Close(), sMis.Close())
}
