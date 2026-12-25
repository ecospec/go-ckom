package ckexec_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type (
	probeTable struct {
		schema.Table[probeTable, schema.CapFinalizable]
		ProbeID    schema.Col[string]
		Signal     schema.Col[cktype.Decimal]
		RecordedAt schema.Col[time.Time]
		Score      schema.Col[int64]
		Note       schema.Col[cktype.Nullable[string]]
	}
	embeddedMeta struct {
		Score int64 `db:"score"`
	}
	probeRow struct {
		embeddedMeta
		ID         string         `ch:"probe_id"`
		Signal     cktype.Decimal `ch:"signal"`
		RecordedAt time.Time
		Note       cktype.Nullable[string] `ch:"note"`
		Ignored    string                  `ch:"-"`
	}
	mockStream struct {
		blocks, totals []ckexec.ColumnBlock
		stats          ckexec.QueryStats
		idx, errAt     int
		termErr        error
		closeErr       error
		onClose        func()
	}
	mockDrv struct {
		id                         string
		caps                       ckexec.DriverCap
		log                        []string
		lastSettings               map[string]any
		errs                       map[string]error
		flushes                    int
		retired, committed, closed bool
		lastSess                   *mockDrv
		streamFn                   func(context.Context) ckexec.BlockStream
	}
)

var probes = schema.Define("probes", func(t *probeTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID, t.Signal = d.Col("probe_id", schema.String()), d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt, t.Score = d.Col("recorded_at", schema.DateTime64(3, "UTC")), d.Col("score", schema.Int64())
	t.Note = d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	d.OrderBy(t.ProbeID, t.RecordedAt)
})

func check(t *testing.T, cond bool, msg string) {
	t.Helper()
	if !cond {
		t.Fatal(msg)
	}
}
func must[T any](v T, e error) T {
	if e != nil {
		panic(e)
	}
	return v
}
func okV[T any](v T, ok bool) T {
	if !ok {
		panic("not ok")
	}
	return v
}
func errOf(_ any, e error) error { return e }
func mc(n, typ string, s any) *ckexec.MemColumn {
	return &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: n, Type: typ}, Slice: s}
}
func (s *mockStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.termErr != nil && s.idx == s.errAt {
		return nil, s.termErr
	}
	if s.idx >= len(s.blocks) {
		return nil, io.EOF
	}
	s.idx++
	return s.blocks[s.idx-1], nil
}
func (s *mockStream) Totals() (ckexec.ColumnBlock, bool) {
	if len(s.totals) > 0 {
		return s.totals[0], true
	}
	return nil, false
}
func (s *mockStream) Stats() ckexec.QueryStats { return s.stats }
func (s *mockStream) Close() error {
	if s.onClose != nil {
		fn := s.onClose
		s.onClose = nil
		fn()
	}
	return s.closeErr
}
func (d *mockDrv) SessionID() string                  { return d.id }
func (d *mockDrv) Capabilities() ckexec.DriverCap     { return d.caps }
func (d *mockDrv) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *mockDrv) Retire() error                      { d.retired = true; return nil }
func (d *mockDrv) AppendColumnSlice(int, any) error   { return nil }
func (d *mockDrv) Flush(context.Context) error        { d.flushes++; return nil }
func (d *mockDrv) Reset()                             {}
func (d *mockDrv) Commit(context.Context) error       { d.committed = true; return nil }
func (d *mockDrv) Abort(context.Context) error        { return nil }
func (d *mockDrv) Close() error                       { d.closed = true; return nil }
func (d *mockDrv) OpenInsert(_ context.Context, _ query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	d.flushes, d.committed, d.closed = 0, false, false
	d.lastSettings = ckexec.ResolveExecOptions(opts...).Settings
	return d, nil
}
func (d *mockDrv) OpenSession(_ context.Context, c ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	d.lastSess = &mockDrv{id: c.ID, caps: d.caps, errs: map[string]error{}}
	return d.lastSess, nil
}
func (d *mockDrv) QueryBlocks(ctx context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return d.streamFn(ctx), nil
}
func (d *mockDrv) ExecPlan(_ context.Context, p query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	d.log = append(d.log, p.Statement)
	d.lastSettings = ckexec.ResolveExecOptions(opts...).Settings
	return ckexec.ExecSummary{QueryID: "q1", WrittenRows: 1}, d.errs[p.Statement]
}
func blockDrv(blk ckexec.ColumnBlock) *mockDrv {
	return &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapStreaming, streamFn: func(context.Context) ckexec.BlockStream { return &mockStream{blocks: []ckexec.ColumnBlock{blk}} }}
}
func assertDecodeErr[T any](t *testing.T, name string, slice any) {
	t.Helper()
	_, err := ckexec.ScanStructs[struct {
		V T `ch:"v"`
	}](t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{mc("v", "", slice)}}), query.CompiledPlan{Statement: "SELECT 1"})
	check(t, ckexec.IsDecodeError(err), name)
}

func TestReadWriteSessionObserveAndDecode(t *testing.T) {
	d1, d2, dtot := cktype.MustParseDecimal("12.34500"), cktype.MustParseDecimal("67.89000"), cktype.MustParseDecimal("80.23500")
	t1, t2 := time.Date(2026, 12, 1, 10, 0, 0, 123_000_000, time.UTC), time.Date(2026, 12, 1, 11, 0, 0, 456_000_000, time.UTC)
	blk := &ckexec.MemBlock{RowCount: 2, Cols: []*ckexec.MemColumn{
		mc("probe_id", "String", []string{"p1", "p2"}), mc("signal", "Decimal(20, 5)", []cktype.Decimal{d1, d2}),
		mc("recorded_at", "DateTime64(3, 'UTC')", []time.Time{t1, t2}), mc("score", "Int64", []int64{100, 200}), mc("note", "Nullable(String)", []any{"ok", nil}),
	}}
	totBlk := &ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{
		mc("probe_id", "String", []string{"ALL"}), mc("signal", "Decimal(20, 5)", []cktype.Decimal{dtot}),
		mc("recorded_at", "DateTime64(3, 'UTC')", []time.Time{t1}), mc("score", "Int64", []int64{300}), mc("note", "Nullable(String)", []any{nil}),
	}}
	drv := &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapStreaming, streamFn: func(context.Context) ckexec.BlockStream {
		return &mockStream{blocks: []ckexec.ColumnBlock{blk}, totals: []ckexec.ColumnBlock{totBlk}, stats: ckexec.QueryStats{Rows: 2, BlocksRead: 1}}
	}}
	q := query.From(probes).Select(probes.ProbeID, probes.Signal, probes.RecordedAt, probes.Score, probes.Note)
	plan := ckexec.Bind(func(b *ckexec.Binder[probeRow], r *probeRow) {
		b.Bind(probes.ProbeID, &r.ID)
		b.Bind(probes.Signal, &r.Signal)
		b.Bind(probes.RecordedAt, &r.RecordedAt)
		b.Bind(probes.Score, &r.Score)
		b.Bind(probes.Note, &r.Note)
	})
	var buf []probeRow
	res, m, st, cur := must(ckexec.ScanStructs[probeRow](t.Context(), drv, q)), must(ckexec.QueryMapped(t.Context(), drv, q, plan)), must(ckexec.ReadInto(t.Context(), drv, q, plan, &buf)), must(ckexec.QueryDynamic(t.Context(), drv, q))
	defer cur.Close()
	dynRows := 0
	for ; cur.Next(t.Context()); dynRows++ {
		check(t, len(must(cur.Row())) == 5 && (dynRows != 0 || okV(cur.Get("probe_id")) == "p1"), "DynamicCursor")
	}
	check(t, must(ckexec.Scalar[string](t.Context(), drv, q)) == "p1" && errors.Is(errOf(ckexec.Scalar[int64](t.Context(), blockDrv(&ckexec.MemBlock{}), q)), ckexec.ErrNoRows) &&
		len(res.Rows) == 2 && res.Rows[0].Score == 100 && !res.Rows[1].Note.Valid && len(res.Totals) == 1 && m.Rows[1].Score == 200 && len(buf) == 2 && st.BlocksRead == 1 && dynRows == 2 && okV(cur.Totals())[0] == "ALL", "5-tier reads")

	closed, sCtx, termErr, seen, gotTerm := false, context.Context(nil), errors.New("boom"), 0, error(nil)
	drv.streamFn = func(ctx context.Context) ckexec.BlockStream {
		sCtx = ctx
		return &mockStream{blocks: []ckexec.ColumnBlock{blk, blk}, onClose: func() { closed = true }}
	}
	for row, err := range ckexec.StreamMapped(t.Context(), drv, q, plan) {
		check(t, err == nil && row.ID == "p1", "StreamMapped")
		break
	}
	drv.streamFn = func(context.Context) ckexec.BlockStream {
		return &mockStream{blocks: []ckexec.ColumnBlock{blk}, errAt: 1, termErr: termErr}
	}
	for _, sErr := range ckexec.StreamMapped(t.Context(), drv, q, plan) {
		if gotTerm = sErr; sErr != nil {
			break
		}
		seen++
	}
	check(t, closed && sCtx.Err() != nil && seen == 2 && errors.Is(gotTerm, termErr), "StreamMapped lifecycle")

	check(t, errOf(ckexec.ReadBlocks(t.Context(), blockDrv(blk), q, func(b ckexec.ColumnBlock) error {
		check(t, okV(ckexec.ColSlice(b, probes.ProbeID))[0] == "p1" && okV(ckexec.ColSlice(b, probes.RecordedAt))[1].Equal(t2), "ReadBlocks")
		return nil
	})) == nil, "ReadBlocks")

	closeBoom := errors.New("stream truncated on close")
	drv.streamFn = func(context.Context) ckexec.BlockStream {
		return &mockStream{blocks: []ckexec.ColumnBlock{blk}, closeErr: closeBoom}
	}
	var streamCloseErr error
	for _, sErr := range ckexec.StreamMapped(t.Context(), drv, q, plan) {
		if sErr != nil {
			streamCloseErr = sErr
		}
	}
	var intoBuf []probeRow
	check(t, errors.Is(errOf(ckexec.Scalar[string](t.Context(), drv, q)), closeBoom) &&
		errors.Is(errOf(ckexec.QueryMapped(t.Context(), drv, q, plan)), closeBoom) &&
		errors.Is(errOf(ckexec.ReadInto(t.Context(), drv, q, plan, &intoBuf)), closeBoom) &&
		errors.Is(errOf(ckexec.ReadBlocks(t.Context(), drv, q, func(ckexec.ColumnBlock) error { return nil })), closeBoom) &&
		errors.Is(streamCloseErr, closeBoom), "close error propagation across all 5 read paths")

	type (
		fullRow struct {
			Attrs  map[string]string `ch:"attrs"`
			Coords [2]float64        `ch:"coords"`
			TS     cktype.Ticks64    `ch:"ts"`
			TimeS  time.Time         `ch:"time_s"`
		}
		badPtr struct {
			*embeddedMeta
			B string
		}
		tmpTbl struct {
			schema.Table[tmpTbl, schema.CapPlain]
			ID schema.Col[int64]
		}
	)
	g := must(ckexec.ScanStructs[fullRow](t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{
		mc("attrs", "", []map[string]string{{"k1": "v1"}}), mc("coords", "", [][]any{{12.5, -3.25}}),
		mc("ts", "DateTime64(3, 'UTC')", []cktype.DateTime64{must(cktype.DateTime64FromTicks(1_773_577_845_123, 3, cktype.WithWideRange(), cktype.WithLocation(time.UTC)))}),
		mc("time_s", "", []any{"2026-05-01 12:34:56.789"}),
	}}), query.CompiledPlan{Statement: "SELECT 1"})).Rows[0]
	check(t, g.Attrs["k1"] == "v1" && g.Coords == [2]float64{12.5, -3.25} && g.TS.Ticks == 1_773_577_845_123 && g.TimeS.Year() == 2026, "fullRow")
	assertDecodeErr[uint8](t, "neg_u8", []int64{-1})
	assertDecodeErr[int64](t, "frac_i64", []float64{1.5})
	assertDecodeErr[[2]float64](t, "tuple_arity", [][]any{{1.0}})
	assertDecodeErr[string](t, "null_into_string", []any{nil})
	assertDecodeErr[uint32](t, "null_into_uint32", []cktype.Nullable[uint32]{{Valid: false}})
	ptrRows := must(ckexec.ScanStructs[struct {
		S *string `ch:"v"`
	}](t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 2, Cols: []*ckexec.MemColumn{mc("v", "Nullable(String)", []cktype.Nullable[string]{cktype.Some("ok"), cktype.Null[string]()})}}), query.CompiledPlan{Statement: "SELECT 1"})).Rows
	check(t, len(ptrRows) == 2 && ptrRows[0].S != nil && *ptrRows[0].S == "ok" && ptrRows[1].S == nil, "pointer NULL scan")
	check(t, errors.Is(errOf(ckexec.ScanPlan[badPtr]()), ckexec.ErrEmbeddedPointerField) && errOf(ckexec.ScanPlan[int64]()) != nil, "ScanPlan guards")

	spec, wDrv := must(query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt, probes.Score).BatchSpec()), &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch}
	sum := must(ckexec.Run(t.Context(), wDrv, must(ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).ToSQL())))
	ib := must(ckexec.NewInsertBlock(t.Context(), wDrv, spec))
	idW, tsW, scW := must(ib.Col(probes.ProbeID)), must(ib.Col(probes.RecordedAt)), must(ib.Col(probes.Score))
	idW.AppendSlice([]string{"a", "bb"})
	tsW.AppendSlice([]time.Time{t1, t2})
	scW.AppendSlice([]int64{10, 20})
	check(t, sum.QueryID == "q1" && ib.Flush(t.Context()) == nil && ib.Commit(t.Context()) == nil && ib.Close() == nil && wDrv.flushes == 1 && wDrv.committed &&
		ckexec.InsertStructs(t.Context(), wDrv, spec, []probeRow{{embeddedMeta: embeddedMeta{42}, ID: "x", RecordedAt: t1}}) == nil, "write path")

	// Multi-batch Commit -> Reset -> AppendSlice -> Commit reuse + unbound column client validation
	reuseDrv := &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch}
	ibReuse := must(ckexec.NewInsertBlock(t.Context(), reuseDrv, spec))
	rID, rTS, rSC := must(ibReuse.Col(probes.ProbeID)), must(ibReuse.Col(probes.RecordedAt)), must(ibReuse.Col(probes.Score))
	rID.AppendSlice([]string{"b1"})
	rTS.AppendSlice([]time.Time{t1})
	rSC.AppendSlice([]int64{1})
	check(t, ibReuse.Commit(t.Context()) == nil && reuseDrv.committed, "first batch commit")
	reuseDrv.committed = false
	ibReuse.Reset()
	rID.AppendSlice([]string{"b2"})
	rTS.AppendSlice([]time.Time{t2})
	rSC.AppendSlice([]int64{2})
	check(t, ibReuse.Commit(t.Context()) == nil && reuseDrv.committed && ibReuse.Close() == nil, "second batch commit after Reset")

	partialDrv := &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch}
	ibPartial := must(ckexec.NewInsertBlock(t.Context(), partialDrv, spec))
	pID := must(ibPartial.Col(probes.ProbeID))
	pID.AppendSlice([]string{"only_one_col"})
	pErr := ibPartial.Commit(t.Context())
	pCE, pOK := ckexec.AsClickHouseError(pErr)
	check(t, pOK && pCE.Kind == ckexec.ErrorKindClientValidation && pCE.ExecutionState == ckexec.ExecutionStateNotSent && !partialDrv.committed, "unbound column must fail client validation before network")
	_ = ibPartial.Close()

	mkTmp := func(name string) tmpTbl {
		return schema.DefineTemporary(name, func(t *tmpTbl, d *schema.Def[schema.CapPlain]) {
			t.ID = d.Col("id", schema.Int64())
			d.Engine(schema.Memory())
		})
	}
	sDrv, primaryErr := &mockDrv{caps: ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapNativeParams}, errors.New("primary")
	runSess := func(fn func(context.Context, *ckexec.Session) error, opts ...ckexec.SessionOption) error {
		return errOf(ckexec.RunInSession(t.Context(), sDrv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) { return struct{}{}, fn(ctx, s) }, opts...))
	}
	err := runSess(func(ctx context.Context, s *ckexec.Session) error {
		check(t, s.CreateTemporaryTable(ctx, mkTmp("tmp_stage")) == nil && s.CreateTemporaryTable(ctx, mkTmp("tmp_second")) == nil, "temp")
		sDrv.lastSess.errs["DROP TEMPORARY TABLE IF EXISTS `tmp_second`"] = errors.New("drop failed")
		return primaryErr
	}, ckexec.WithSessionID("sess_parent"))
	check(t, errors.Is(err, primaryErr) && strings.HasSuffix(strings.Join(sDrv.lastSess.log, ";"), "DROP TEMPORARY TABLE IF EXISTS `tmp_second`;DROP TEMPORARY TABLE IF EXISTS `tmp_stage`"), "LIFO cleanup")
	check(t, runSess(func(ctx context.Context, s *ckexec.Session) error {
		return s.RunInTx(ctx, func(txCtx context.Context, tx *ckexec.Tx) error {
			_, e1 := tx.ExecPlan(txCtx, query.CompiledPlan{Statement: "INSERT INTO t VALUES (1)"})
			check(t, e1 == nil && sDrv.lastSess.lastSettings["async_insert"] == 0, "tx ExecPlan disables async_insert")
			_, e2 := tx.OpenInsert(txCtx, query.InsertSpec{Table: "t", Statement: "INSERT INTO t FORMAT Native"})
			check(t, e2 == nil && sDrv.lastSess.lastSettings["async_insert"] == 0, "tx OpenInsert disables async_insert")
			return nil
		})
	}) == nil && strings.Join(sDrv.lastSess.log, ";") == "BEGIN TRANSACTION;INSERT INTO t VALUES (1);COMMIT", "RunInTx")

	var logBuf bytes.Buffer
	parentTC := must(ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-aaaaaaaaaaaaaaaa-01", "vendor=1"))
	chErr := &ckexec.Error{Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, ClickHouseCode: 60, Message: "password=supersecret"}
	_, obs := ckexec.Observe(ckexec.ContextWithTrace(t.Context(), parentTC), []ckexec.QueryPlugin{
		ckexec.NewSlogPlugin(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
	}, "SELECT * FROM u WHERE password='supersecret'", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "chgo", QueryID: "qid-42"}
	})
	obs.Finish(0, 0, true, ckexec.QueryStats{}, chErr)
	check(t, parentTC.IsSampled() && !strings.Contains(logBuf.String(), "supersecret") && !strings.Contains(ckexec.RedactDiagnostic("https://alice:mysecret@host/ password=pw", 120), "mysecret") && ckexec.ClassifyError(chErr).ErrorType == "UNKNOWN_TABLE", "observe/redact")

	capErr := ckexec.CheckCapabilities(query.CapTotals, ckexec.CapHTTPParams)
	capCE, capOK := ckexec.AsClickHouseError(capErr)
	check(t, errors.Is(capErr, ckexec.ErrMissingCapability) && capOK && strings.Contains(capCE.Error(), "CapTotals"), "symbolic capability error")
	decErr := ckexec.NewDecodeError("", "col_x", "uint32", 0, nil, errors.New("bad"))
	decCE, decOK := ckexec.AsClickHouseError(decErr)
	check(t, decOK && decCE.Message != "", "DecodeError AsClickHouseError non-empty Message")

	type ticksTable struct {
		schema.Table[ticksTable, schema.CapPlain]
		TS schema.Col[cktype.Ticks64]
	}
	tTbl := schema.Define("t_ticks", func(t *ticksTable, d *schema.Def[schema.CapPlain]) {
		t.TS = d.Col("ts_ns", schema.Ticks64(9, "UTC"))
	})
	exactSec := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ticksBlk := &ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{mc("ts_ns", "DateTime64(9, 'UTC')", []time.Time{exactSec})}}
	ticksSlice := okV(ckexec.ColSlice[cktype.Ticks64](ticksBlk, tTbl.TS))
	check(t, len(ticksSlice) == 1 && ticksSlice[0].Precision == 9 && ticksSlice[0].TZ == "UTC", "ColSlice Ticks64 preserves Precision=9 and TZ=UTC")
	type ticksRow struct {
		TS cktype.Ticks64 `ch:"ts_ns"`
	}
	ticksRes := must(ckexec.ScanStructs[ticksRow](t.Context(), blockDrv(ticksBlk), query.From(tTbl).Select(tTbl.TS)))
	check(t, len(ticksRes.Rows) == 1 && ticksRes.Rows[0].TS.Precision == 9 && ticksRes.Rows[0].TS.TZ == "UTC", "ScanStructs Ticks64 preserves Precision=9 and TZ=UTC")
}
