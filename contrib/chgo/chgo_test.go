package chgo_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/contrib/chgo"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

type ledgerTable struct {
	schema.Table[ledgerTable, schema.CapFinalizable]
	Account string `ch:"-"` // ignored non-col field
	Acct    schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
	TxID    schema.Col[cktype.UUID]
	Seq128  schema.Col[cktype.Int128]
	Posted  schema.Col[time.Time]
	Note    schema.Col[cktype.Nullable[string]]
}

var ledger = schema.Define("ledger", func(t *ledgerTable, d *schema.Def[schema.CapFinalizable]) {
	t.Acct = d.Col("acct", schema.String())
	t.Amount = d.Col("amount", schema.Decimal(20, 4))
	t.TxID = d.Col("tx_id", schema.UUID())
	t.Seq128 = d.Col("seq128", schema.Int128())
	t.Posted = d.Col("posted", schema.DateTime64(6, "UTC"))
	t.Note = d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.Posted))
	d.OrderBy(t.Acct, t.Posted)
})

type mockDoer struct {
	mu      sync.Mutex
	queries []ch.Query
	traces  []trace.SpanContext
	onDo    func(ctx context.Context, q ch.Query) error
}

func (m *mockDoer) Do(ctx context.Context, q ch.Query) error {
	m.mu.Lock()
	m.queries = append(m.queries, q)
	m.traces = append(m.traces, trace.SpanContextFromContext(ctx))
	m.mu.Unlock()
	if m.onDo != nil {
		return m.onDo(ctx, q)
	}
	return nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func feedBlockToResult(t *testing.T, ctx context.Context, q ch.Query, input proto.Input, rows int) error {
	t.Helper()
	var buf proto.Buffer
	b := proto.Block{Columns: len(input), Rows: rows}
	if err := b.EncodeRawBlock(&buf, proto.Version, input); err != nil {
		t.Fatalf("EncodeRawBlock: %v", err)
	}
	r := proto.NewReader(bytes.NewReader(buf.Buf))
	var decodedBlock proto.Block
	if err := decodedBlock.DecodeRawBlock(r, proto.Version, q.Result); err != nil {
		return err
	}
	if q.OnResult != nil {
		return q.OnResult(ctx, decodedBlock)
	}
	return nil
}

func TestBuildProtoQueryAndInjectionPrevention(t *testing.T) {
	dec := cktype.MustParseDecimal("123.4500")
	seq := cktype.MustParseInt128("-9999999999999999999999999999")
	uid := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")

	q := query.From(ledger).
		LeftJoin(ledger.As("prev"), ledger.Acct.EqExpr(ledger.As("prev").Acct)).
		Where(
			ledger.Acct.Eq("user's\\path\nline\t\x00end"),
			ledger.Amount.Gte(dec),
			ledger.TxID.Eq(uid),
			ledger.Seq128.Eq(seq),
			ledger.Note.Eq(cktype.NullValue[string]()),
			ledger.Acct.Neq(""),
		).
		Select(ledger.Acct, ledger.Amount).
		Settings(query.Setting("max_threads", 8), query.Setting("readonly", true))

	plan, err := q.ToSQL()
	must(t, err)

	pq, err := chgo.BuildProtoQuery(plan)
	must(t, err)

	if pq.Body != plan.Statement {
		t.Fatalf("Body mismatch:\ngot:  %s\nwant: %s", pq.Body, plan.Statement)
	}
	if len(pq.Parameters) != 6 {
		t.Fatalf("expected 6 proto params, got %d: %#v", len(pq.Parameters), pq.Parameters)
	}
	// Crucial ch-go#1198 assertion: Parameters emit exact FieldDump NativeText framing verbatim.
	for i, p := range pq.Parameters {
		if p.Value != plan.OrderedParams[i].NativeText {
			t.Fatalf("param[%d] %s value = %q, want %q", i, p.Key, p.Value, plan.OrderedParams[i].NativeText)
		}
	}
	if pq.Parameters[5].Value != "''" {
		t.Fatalf("empty string param = %q, want ''", pq.Parameters[5].Value)
	}
	if len(pq.Settings) != 3 {
		t.Fatalf("expected 3 sorted settings, got %#v", pq.Settings)
	}

	// Identifier & HTTPText fallback support
	identPlan := query.CompiledPlan{
		Statement: "SELECT {ckp_1:Identifier} FROM ledger WHERE acct = {ckp_2:String}",
		OrderedParams: []query.BoundParam{
			{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "acct"},
			{Name: "ckp_2", TypeSQL: "String", HTTPText: "x'y\\z"},
		},
	}
	pqIdent, err := chgo.BuildProtoQuery(identPlan)
	must(t, err)
	if pqIdent.Parameters[0].Value != "acct" || pqIdent.Parameters[1].Value != `'x\'y\\z'` {
		t.Fatalf("unexpected encoded ident/httptext params: %#v", pqIdent.Parameters)
	}

	// Verify Query() clones slices safely
	chQ := pqIdent.Query()
	chQ.Parameters[0].Value = "mutated"
	if pqIdent.Parameters[0].Value != "acct" {
		t.Fatal("ProtoQuery.Query() must defensively clone parameters")
	}

	// Injection payloads must be rejected fail-fast
	badPlans := []query.CompiledPlan{
		{Statement: ""},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "bad param", NativeText: "'x'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "x' SETTINGS a=1"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a' OR 1=1'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: `'a\q'`}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'raw\nnewline'"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", HTTPText: "raw\tcontrol"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", TypeSQL: "Identifier", NativeText: "acct; DROP"}}},
		{Statement: "SELECT 1", OrderedParams: []query.BoundParam{{Name: "ckp_1", NativeText: "'1'"}, {Name: "ckp_1", NativeText: "'2'"}}},
		{Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad key", Value: 1}}},
		{Statement: "SELECT 1", UserSettings: []query.SettingKV{{Key: "bad_val", Value: struct{}{}}}},
	}
	for i, bp := range badPlans {
		if _, err := chgo.BuildProtoQuery(bp); err == nil {
			t.Fatalf("badPlans[%d] unexpectedly succeeded", i)
		}
	}
}

func TestDriverWireProtoReadStackAndStreaming(t *testing.T) {
	u1 := uuid.MustParse("01020304-0506-4708-890a-0b0c0d0e0f10")
	u2 := uuid.MustParse("11121314-1516-4718-891a-1b1c1d1e1f10")
	tm1 := time.Date(2026, 12, 3, 12, 30, 0, 123456000, time.UTC)
	tm2 := time.Date(2026, 12, 3, 12, 31, 0, 654321000, time.UTC)

	makeBlock := func(rows [][]any) (proto.Input, int) {
		accts := new(proto.ColStr)
		amts := new(proto.ColDecimal128)
		txs := new(proto.ColUUID)
		seqs := new(proto.ColInt128)
		posteds := new(proto.ColDateTime64).WithPrecision(proto.Precision(6)).WithLocation(time.UTC)
		noteVals := new(proto.ColStr)
		notes := noteVals.Nullable()
		for _, r := range rows {
			accts.Append(r[0].(string))
			amts.Append(proto.Decimal128{Low: uint64(r[1].(int64))})
			txs.Append(r[2].(uuid.UUID))
			seqs.Append(proto.Int128{Low: uint64(r[3].(int64))})
			posteds.Append(r[4].(time.Time))
			if r[5] == nil {
				notes.Append(proto.Null[string]())
			} else {
				notes.Append(proto.NewNullable(r[5].(string)))
			}
		}
		return proto.Input{
			{Name: "acct", Data: accts},
			{Name: "amount", Data: wrapInputType{ColInput: amts, typ: "Decimal(20, 4)"}},
			{Name: "tx_id", Data: txs},
			{Name: "seq128", Data: seqs},
			{Name: "posted", Data: posteds},
			{Name: "note", Data: notes},
		}, len(rows)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	doer := &mockDoer{
		onDo: func(ctx context.Context, q ch.Query) error {
			if q.OnProgress != nil {
				must(t, q.OnProgress(ctx, proto.Progress{Rows: 3, Bytes: 256, ElapsedNs: uint64(4 * time.Millisecond)}))
			}
			if q.OnProfile != nil {
				must(t, q.OnProfile(ctx, proto.Profile{Rows: 3, Blocks: 2, CalculatedRowsBeforeLimit: true, RowsBeforeLimit: 10}))
			}
			b1, n1 := makeBlock([][]any{
				{"cash", int64(123450), u1, int64(10), tm1, "first"},
				{"margin", int64(250000), u2, int64(20), tm2, nil},
			})
			if err := feedBlockToResult(t, ctx, q, b1, n1); err != nil {
				return err
			}
			b2, n2 := makeBlock([][]any{
				{"reserve", int64(50000), u1, int64(30), tm1, "third"},
			})
			return feedBlockToResult(t, ctx, q, b2, n2)
		},
	}

	drv := chgo.Wrap(
		doer,
		chgo.WithDatabase("finance"),
		chgo.WithServerAddress("ch.internal", 9000),
		chgo.WithSettings(query.Setting("max_threads", 2)),
		chgo.WithLogger(logger),
		chgo.WithTimeout(5*time.Second),
	)
	if drv.Doer() != doer {
		t.Fatal("Doer() mismatch")
	}

	sel := query.From(ledger).
		Select(ledger.Acct, ledger.Amount, ledger.TxID, ledger.Seq128, ledger.Posted, ledger.Note).
		Where(ledger.Acct.Neq("closed"))

	type ledgerRow struct {
		Acct   string                  `ch:"acct"`
		Amount cktype.Decimal          `ch:"amount"`
		TxID   cktype.UUID             `ch:"tx_id"`
		Seq128 cktype.Int128           `ch:"seq128"`
		Posted time.Time               `ch:"posted"`
		Note   cktype.Nullable[string] `ch:"note"`
	}

	// ScanStructs + W3C TraceContext propagation to ch-go ClientInfo
	tc, err := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	must(t, err)
	ctxWithTrace := ckotel.ContextWithTrace(t.Context(), tc)

	var progEvents int
	var profEvents int
	res, err := ckexec.ScanStructs[ledgerRow](
		ctxWithTrace, drv, sel,
		ckexec.WithQueryID("chgo-q-1"),
		ckexec.WithProgress(func(ckexec.Progress) { progEvents++ }),
		ckexec.WithProfileInfo(func(ckexec.ProfileInfo) { profEvents++ }),
	)
	must(t, err)
	if len(res.Rows) != 3 || res.Rows[0].Acct != "cash" || res.Rows[0].Amount.String() != "12.3450" || res.Rows[1].Note.Valid || res.Rows[2].Note.Val != "third" {
		t.Fatalf("unexpected ScanStructs result: %+v", res.Rows)
	}
	if !res.Stats.HasRowsBeforeLimit || res.Stats.RowsBeforeLimitAtLeast != 10 || progEvents != 1 || profEvents != 1 {
		t.Fatalf("unexpected stats/callbacks: %+v prog=%d prof=%d", res.Stats, progEvents, profEvents)
	}
	if !doer.traces[0].IsValid() || doer.traces[0].TraceID().String() != "0102030405060708090a0b0c0d0e0f10" {
		t.Fatalf("W3C trace did not propagate into ch-go SpanContext: %+v", doer.traces[0])
	}
	if !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") {
		t.Fatalf("slog output missing trace_id:\n%s", logBuf.String())
	}

	// ReadInto + ReadBlocks + ColTicks + ColBytes
	rp := ckexec.Bind[ledgerRow](func(b *ckexec.Binder[ledgerRow], r *ledgerRow) {
		b.Bind(ledger.Acct, &r.Acct)
		b.Bind(ledger.Amount, &r.Amount)
		b.Bind(ledger.TxID, &r.TxID)
		b.Bind(ledger.Seq128, &r.Seq128)
		b.Bind(ledger.Posted, &r.Posted)
		b.Bind(ledger.Note, &r.Note)
	})
	dst := make([]ledgerRow, 0, 8)
	_, err = ckexec.ReadInto(t.Context(), drv, sel, rp, &dst)
	must(t, err)
	if len(dst) != 3 || cap(dst) != 8 {
		t.Fatalf("ReadInto unexpected len=%d cap=%d", len(dst), cap(dst))
	}

	var seenTicks []int64
	_, err = ckexec.ReadBlocks(t.Context(), drv, sel, func(blk ckexec.ColumnBlock) error {
		ticks, ok := ckexec.ColTicks(blk, ledger.Posted)
		if !ok {
			t.Fatal("expected ColTicks on DateTime64 column")
		}
		seenTicks = append(seenTicks, ticks...)
		_, offs, ok := ckexec.ColBytes(blk, ledger.Acct)
		if !ok || len(offs) != blk.Rows() {
			t.Fatal("expected ColBytes on String column")
		}
		return nil
	})
	must(t, err)
	if len(seenTicks) != 3 {
		t.Fatalf("expected 3 ticks, got %v", seenTicks)
	}

	// StreamMapped early break closes cleanly under -race
	for row, err := range ckexec.StreamMapped[ledgerRow](t.Context(), drv, sel, rp) {
		must(t, err)
		if row.Acct != "cash" {
			t.Fatalf("unexpected streamed row: %+v", row)
		}
		break
	}

	// QueryDynamic
	cur, err := ckexec.QueryDynamic(t.Context(), drv, sel)
	must(t, err)
	var dynN int
	for cur.Next(t.Context()) {
		dynN++
	}
	must(t, cur.Err())
	must(t, cur.Close())
	if dynN != 3 {
		t.Fatalf("expected 3 dynamic rows, got %d", dynN)
	}

	// Honest capabilities: CapTotals & CapExternalTables are rejected fail-fast
	if _, err := drv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapTotals}); !errors.Is(err, ckexec.ErrMissingCapability) {
		t.Fatalf("expected ErrMissingCapability for CapTotals, got %v", err)
	}
	if _, err := drv.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT 1", RequiredCaps: query.CapExternalTables}); !errors.Is(err, ckexec.ErrMissingCapability) {
		t.Fatalf("expected ErrMissingCapability for CapExternalTables, got %v", err)
	}
}

func TestDriverInsertBlockInsertStructsAndErrors(t *testing.T) {
	var sentBlocks [][]byte
	doer := &mockDoer{
		onDo: func(ctx context.Context, q ch.Query) error {
			if len(q.Input) == 0 || q.OnInput == nil {
				return nil
			}
			for {
				err := q.OnInput(ctx)
				if errors.Is(err, io.EOF) {
					if q.Input[0].Data.Rows() > 0 {
						var buf proto.Buffer
						blk := proto.Block{Columns: len(q.Input), Rows: q.Input[0].Data.Rows()}
						if encErr := blk.EncodeRawBlock(&buf, proto.Version, q.Input); encErr != nil {
							return encErr
						}
						sentBlocks = append(sentBlocks, buf.Buf)
					}
					return nil
				}
				if err != nil {
					return err
				}
				var buf proto.Buffer
				blk := proto.Block{Columns: len(q.Input), Rows: q.Input[0].Data.Rows()}
				if encErr := blk.EncodeRawBlock(&buf, proto.Version, q.Input); encErr != nil {
					return encErr
				}
				sentBlocks = append(sentBlocks, buf.Buf)
			}
		},
	}

	drv := chgo.Wrap(doer)
	spec, err := query.InsertInto(ledger).BatchSpec()
	must(t, err)

	// 1. Streaming InsertBlock with Reset, Flush, Commit
	ib, err := ckexec.NewInsertBlock(t.Context(), drv, spec, ckexec.WithQueryID("chgo-ins-1"))
	must(t, err)

	acctW, _ := ib.Col(ledger.Acct)
	amtW, _ := ib.Col(ledger.Amount)
	idW, _ := ib.Col(ledger.TxID)
	seqW, _ := ib.Col(ledger.Seq128)
	postW, _ := ib.Col(ledger.Posted)
	noteW, _ := ib.Col(ledger.Note)

	u1 := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")
	seq1 := cktype.MustParseInt128("100")
	tm1 := time.Date(2026, 12, 4, 8, 0, 0, 123000000, time.UTC)
	tk1, err := cktype.Ticks64FromTime(tm1, 6, "UTC")
	must(t, err)

	// Stage and Reset before Flush -> must send 0 blocks
	acctW.Append("temp")
	ib.Reset()
	if ib.Rows() != 0 {
		t.Fatalf("expected 0 rows after Reset, got %d", ib.Rows())
	}

	// Block 1 via Flush
	must(t, ckexec.AppendBytes(acctW, [][]byte{[]byte("equity")}))
	amtW.Append(cktype.MustParseDecimal("100.2500"))
	idW.Append(u1)
	seqW.Append(seq1)
	must(t, ckexec.AppendTicks(postW, []int64{tk1.Ticks}))
	noteW.Append(cktype.NullValue[string]())
	must(t, ib.Flush(t.Context()))

	// Block 2 via Commit
	acctW.Append("bond")
	amtW.Append(cktype.MustParseDecimal("200.5000"))
	idW.Append(u1)
	seqW.Append(seq1)
	postW.Append(tm1)
	noteW.Append(cktype.SomeNullable("final"))
	must(t, ib.Commit(t.Context()))
	must(t, ib.Close())

	if len(sentBlocks) != 2 {
		t.Fatalf("expected 2 wire-encoded blocks (Flush + Commit), got %d", len(sentBlocks))
	}

	// 2. Uncommitted Close() triggers clean Abort
	ibAbort, err := ckexec.NewInsertBlock(t.Context(), drv, spec)
	must(t, err)
	must(t, ibAbort.Close())

	// 3. InsertStructs with wide/temporal/IP/BFloat16/Option types
	type wideRow struct {
		U8   uint8                      `ch:"u8"`
		I64  int64                      `ch:"i64"`
		F64  float64                    `ch:"f64"`
		B    bool                       `ch:"b"`
		D    cktype.Date                `ch:"d"`
		D32  cktype.Date32              `ch:"d32"`
		U128 cktype.UInt128             `ch:"u128"`
		I256 cktype.Int256              `ch:"i256"`
		U256 cktype.UInt256             `ch:"u256"`
		BF   cktype.BFloat16            `ch:"bf"`
		IP4  netip.Addr                 `ch:"ip4"`
		Opt  cktype.Option[int32]       `ch:"opt"`
	}
	wideSpec := query.InsertSpec{
		Table:     "wide",
		Statement: "INSERT INTO wide (u8, i64, f64, b, d, d32, u128, i256, u256, bf, ip4, opt) FORMAT Native",
		Columns: []query.InsertColSpec{
			{Index: 0, Name: "u8", TypeSQL: "UInt8"},
			{Index: 1, Name: "i64", TypeSQL: "Int64"},
			{Index: 2, Name: "f64", TypeSQL: "Float64"},
			{Index: 3, Name: "b", TypeSQL: "Bool"},
			{Index: 4, Name: "d", TypeSQL: "Date"},
			{Index: 5, Name: "d32", TypeSQL: "Date32"},
			{Index: 6, Name: "u128", TypeSQL: "UInt128"},
			{Index: 7, Name: "i256", TypeSQL: "Int256"},
			{Index: 8, Name: "u256", TypeSQL: "UInt256"},
			{Index: 9, Name: "bf", TypeSQL: "BFloat16"},
			{Index: 10, Name: "ip4", TypeSQL: "IPv4"},
			{Index: 11, Name: "opt", TypeSQL: "Nullable(Int32)"},
		},
	}
	must(t, ckexec.InsertStructs(t.Context(), drv, wideSpec, []wideRow{
		{
			U8: 1, I64: -2, F64: 3.5, B: true,
			D: cktype.MustParseDate("2026-12-01"), D32: cktype.MustParseDate32("2026-12-01"),
			U128: cktype.UInt128FromUint64(1), I256: cktype.Int256FromInt64(-1), U256: cktype.UInt256FromUint64(1),
			BF: cktype.BFloat16FromFloat32(1.5), IP4: netip.MustParseAddr("127.0.0.1"),
			Opt: cktype.Null[int32](),
		},
		{
			U8: 2, I64: 4, F64: 7.5, B: false,
			D: cktype.MustParseDate("2026-12-02"), D32: cktype.MustParseDate32("2026-12-02"),
			U128: cktype.UInt128FromUint64(2), I256: cktype.Int256FromInt64(2), U256: cktype.UInt256FromUint64(2),
			BF: cktype.BFloat16FromFloat32(2.5), IP4: netip.MustParseAddr("10.0.0.1"),
			Opt: cktype.Some[int32](77),
		},
	}))

	// 4. Handshake error before OnInput must propagate cleanly without deadlocking Commit/Flush
	failDoer := &mockDoer{
		onDo: func(context.Context, ch.Query) error {
			return &ch.Exception{Code: proto.ErrUnknownTable, Name: "UNKNOWN_TABLE", Message: "table gone"}
		},
	}
	failDrv := chgo.Wrap(failDoer)

	// ExecPlan + ch.Exception mapping
	delPlan, err := ckadmin.LightweightDelete(ledger, ledger.Acct.Eq("x")).ToSQL()
	must(t, err)
	_, err = ckexec.Run(t.Context(), failDrv, delPlan)
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.ClickHouseCode != int(proto.ErrUnknownTable) || ce.ExecutionState != ckexec.ExecutionStateRejected {
		t.Fatalf("expected UNKNOWN_TABLE ClickHouse error, got %+v (%v)", ce, err)
	}

	failSink, err := failDrv.OpenInsert(t.Context(), wideSpec)
	must(t, err)
	must(t, failSink.AppendColumnSlice(0, []uint8{1}))
	if err := failSink.Commit(t.Context()); err == nil {
		t.Fatal("expected Commit error when handshake failed")
	}
	_ = failSink.Close()

	// ExecPlan success + nil / canceled safety
	optPlan, err := ckadmin.Optimize(ledger).ToSQL()
	must(t, err)
	summary, err := ckexec.Run(t.Context(), drv, optPlan, ckexec.WithQueryID("opt-1"), ckexec.WithQuotaKey("qk"))
	must(t, err)
	if summary.QueryID != "opt-1" {
		t.Fatalf("unexpected ExecSummary: %+v", summary)
	}
	if (*chgo.Driver)(nil).Doer() != nil {
		t.Fatal("expected nil Doer")
	}
	if _, err := chgo.Wrap(nil).ExecPlan(t.Context(), optPlan); err == nil {
		t.Fatal("expected nil Doer error")
	}
	if _, err := drv.QueryBlocks(nil, optPlan); err == nil { //nolint:staticcheck // intentional nil ctx check
		t.Fatal("expected nil ctx error")
	}
}

type wrapInputType struct {
	proto.ColInput
	typ proto.ColumnType
}

func (w wrapInputType) Type() proto.ColumnType { return w.typ }

func TestDriverAllProtoTypesRoundTripAndAbortPaths(t *testing.T) {
	tm := time.Date(2026, 12, 5, 14, 15, 16, 0, time.UTC)
	d := cktype.MustParseDate("2026-12-05")
	d32 := cktype.MustParseDate32("2026-12-05")
	ip4 := netip.MustParseAddr("192.168.1.10")
	ip6 := netip.MustParseAddr("2001:db8::1")
	bf := cktype.BFloat16FromFloat32(3.5)

	decVals := new(proto.ColDecimal64)
	decVals.Append(12345) // 123.45 with Decimal(12, 2)
	nullableDec := decVals.Nullable()
	nullableDec.Nulls = proto.ColUInt8{0}

	makeAllBlock := func() (proto.Input, int) {
		i8 := &proto.ColInt8{-1}
		i16 := &proto.ColInt16{-2}
		i32 := &proto.ColInt32{-3}
		i64 := &proto.ColInt64{-4}
		u8 := &proto.ColUInt8{1}
		u16 := &proto.ColUInt16{2}
		u32 := &proto.ColUInt32{3}
		u64 := &proto.ColUInt64{4}
		f32 := &proto.ColFloat32{1.5}
		f64 := &proto.ColFloat64{2.5}
		cb := &proto.ColBool{}
		cb.Append(true)
		cd := &proto.ColDate{proto.Date(d)}
		cd32 := &proto.ColDate32{proto.Date32(d32)}
		cdt := &proto.ColDateTime{Location: time.UTC}
		cdt.Append(tm)
		cbf := &proto.ColBFloat16{bf.Bits()}
		cip4 := &proto.ColIPv4{proto.ToIPv4(ip4)}
		cip6 := &proto.ColIPv6{proto.ToIPv6(ip6)}
		cu128 := &proto.ColUInt128{{Low: 55}}
		ci256 := &proto.ColInt256{proto.Int256FromInt(-77)}
		cu256 := &proto.ColUInt256{{Low: proto.UInt128{Low: 88}}}
		cd32Dec := &proto.ColDecimal32{150}   // 1.50
		cd64Dec := &proto.ColDecimal64{2500}  // 25.00
		cd256Dec := &proto.ColDecimal256{{Low: proto.UInt128{Low: 999}}}

		return proto.Input{
			{Name: "i8", Data: i8},
			{Name: "i16", Data: i16},
			{Name: "i32", Data: i32},
			{Name: "i64", Data: i64},
			{Name: "u8", Data: u8},
			{Name: "u16", Data: u16},
			{Name: "u32", Data: u32},
			{Name: "u64", Data: u64},
			{Name: "f32", Data: f32},
			{Name: "f64", Data: f64},
			{Name: "b", Data: cb},
			{Name: "d", Data: cd},
			{Name: "d32", Data: cd32},
			{Name: "dt", Data: cdt},
			{Name: "bf", Data: cbf},
			{Name: "ip4", Data: cip4},
			{Name: "ip6", Data: cip6},
			{Name: "u128", Data: cu128},
			{Name: "i256", Data: ci256},
			{Name: "u256", Data: cu256},
			{Name: "dec32", Data: wrapInputType{ColInput: cd32Dec, typ: "Decimal(8, 2)"}},
			{Name: "dec64", Data: wrapInputType{ColInput: cd64Dec, typ: "Decimal(12, 2)"}},
			{Name: "dec256", Data: wrapInputType{ColInput: cd256Dec, typ: "Decimal(40, 2)"}},
			{Name: "ndec", Data: wrapInputType{ColInput: nullableDec, typ: "Nullable(Decimal(12, 2))"}},
		}, 1
	}

	doer := &mockDoer{
		onDo: func(ctx context.Context, q ch.Query) error {
			inp, rows := makeAllBlock()
			return feedBlockToResult(t, ctx, q, inp, rows)
		},
	}
	drv := chgo.Wrap(doer, chgo.WithPlugins(&noopPlugin{}))
	cur, err := ckexec.QueryPlanDynamic(t.Context(), drv, query.CompiledPlan{Statement: "SELECT * FROM all_types"})
	must(t, err)
	if !cur.Next(t.Context()) {
		t.Fatalf("expected 1 row, err=%v", cur.Err())
	}
	row, err := cur.Row()
	must(t, err)
	if row[0] != int8(-1) || row[10] != true || row[11] != d || row[12] != d32 || row[14] != bf || row[15] != ip4 || row[16] != ip6 {
		t.Fatalf("unexpected decoded scalar/net/temporal cells: %#v", row)
	}
	if row[20].(cktype.Decimal).String() != "1.50" || row[21].(cktype.Decimal).String() != "25.00" || row[22].(cktype.Decimal).String() != "9.99" {
		t.Fatalf("unexpected decoded decimal cells: %#v", row[20:23])
	}
	if row[23].(cktype.Decimal).String() != "123.45" {
		t.Fatalf("unexpected decoded nullable decimal: %#v", row[23])
	}
	must(t, cur.Close())

	// Verify Abort after Flush + Nullable Decimal insert encoding
	var flushed int
	insDoer := &mockDoer{
		onDo: func(ctx context.Context, q ch.Query) error {
			if len(q.Input) == 0 || q.OnInput == nil {
				return nil
			}
			for {
				err := q.OnInput(ctx)
				if errors.Is(err, io.EOF) {
					return nil
				}
				if err != nil {
					return err
				}
				var buf proto.Buffer
				blk := proto.Block{Columns: len(q.Input), Rows: q.Input[0].Data.Rows()}
				if encErr := blk.EncodeRawBlock(&buf, proto.Version, q.Input); encErr != nil {
					return encErr
				}
				flushed++
			}
		},
	}
	insSpec := query.InsertSpec{
		Table:     "dec_tbl",
		Statement: "INSERT INTO dec_tbl (dec32, dec64, dec256, ndec, dt, ip6) FORMAT Native",
		Columns: []query.InsertColSpec{
			{Index: 0, Name: "dec32", TypeSQL: "Decimal(8, 2)"},
			{Index: 1, Name: "dec64", TypeSQL: "Decimal(12, 2)"},
			{Index: 2, Name: "dec256", TypeSQL: "Decimal(40, 2)"},
			{Index: 3, Name: "ndec", TypeSQL: "Nullable(Decimal(12, 2))"},
			{Index: 4, Name: "dt", TypeSQL: "DateTime"},
			{Index: 5, Name: "ip6", TypeSQL: "IPv6"},
		},
	}
	sink, err := chgo.Wrap(insDoer).OpenInsert(t.Context(), insSpec)
	must(t, err)
	must(t, sink.AppendColumnSlice(0, []cktype.Decimal{cktype.MustParseDecimal("1.23")}))
	must(t, sink.AppendColumnSlice(1, []cktype.Decimal{cktype.MustParseDecimal("4.56")}))
	must(t, sink.AppendColumnSlice(2, []cktype.Decimal{cktype.MustParseDecimal("7.89")}))
	must(t, sink.AppendColumnSlice(3, []cktype.Nullable[cktype.Decimal]{cktype.NullValue[cktype.Decimal]()}))
	must(t, sink.AppendColumnSlice(4, []time.Time{tm}))
	must(t, sink.AppendColumnSlice(5, []netip.Addr{ip6}))
	must(t, sink.Flush(t.Context()))
	if flushed != 1 {
		t.Fatalf("expected 1 flushed block, got %d", flushed)
	}
	// Abort after Flush cancels cleanly and joins Do goroutine.
	_ = sink.Abort(t.Context())
	must(t, sink.Close())

	// Row mismatch validation inside sink
	sink2, err := chgo.Wrap(insDoer).OpenInsert(t.Context(), insSpec)
	must(t, err)
	must(t, sink2.AppendColumnSlice(0, []cktype.Decimal{cktype.MustParseDecimal("1.00"), cktype.MustParseDecimal("2.00")}))
	must(t, sink2.AppendColumnSlice(1, []cktype.Decimal{cktype.MustParseDecimal("1.00")}))
	if err := sink2.Flush(t.Context()); err == nil {
		t.Fatal("expected row alignment error")
	}
	_ = sink2.Close()
}

type noopPlugin struct{}

func (*noopPlugin) Start(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
	return ckexec.QueryScope{Context: ctx}
}

