package ckexec_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probeTable struct {
	schema.Table[probeTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Signal     schema.Col[cktype.Decimal]
	RecordedAt schema.Col[time.Time]
	Score      schema.Col[int64]
	Note       schema.Col[cktype.Nullable[string]]
}

var probes = schema.Define("probes", func(t *probeTable, d *schema.Def[schema.CapFinalizable]) {
	t.ProbeID, t.Signal = d.Col("probe_id", schema.String()), d.Col("signal", schema.Decimal(20, 5))
	t.RecordedAt, t.Score = d.Col("recorded_at", schema.DateTime64(3, "UTC")), d.Col("score", schema.Int64())
	t.Note = d.Col("note", schema.Nullable(schema.String()))
	d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	d.OrderBy(t.ProbeID, t.RecordedAt)
})

type (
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
)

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
		panic("expected ok")
	}
	return v
}
func errOf(_ any, e error) error { return e }
func mc(n, typ string, s any) *ckexec.MemColumn {
	return &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: n, Type: typ}, Slice: s}
}

type mockStream struct {
	blocks        []ckexec.ColumnBlock
	totals, ext   ckexec.ColumnBlock
	stats         ckexec.QueryStats
	idx, errAt    int
	termErr, cErr error
	onClose       func()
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
func (s *mockStream) Totals() (ckexec.ColumnBlock, bool)   { return s.totals, s.totals != nil }
func (s *mockStream) Extremes() (ckexec.ColumnBlock, bool) { return s.ext, s.ext != nil }
func (s *mockStream) Stats() ckexec.QueryStats             { return s.stats }
func (s *mockStream) CloseWithError(err error) error       { s.cErr = err; return s.Close() }
func (s *mockStream) Close() error {
	if fn := s.onClose; fn != nil {
		s.onClose = nil
		fn()
	}
	return nil
}

type mockDrv struct {
	id                                  string
	caps                                ckexec.DriverCap
	log                                 []string
	errs                                map[string]error
	flushes                             int
	retired, committed, aborted, closed bool
	lastSess                            *mockDrv
	streamFn                            func(context.Context) ckexec.BlockStream
}

func (d *mockDrv) SessionID() string                             { return d.id }
func (d *mockDrv) Capabilities() ckexec.DriverCap                { return d.caps }
func (d *mockDrv) CompileTarget() query.CompileTarget            { return query.DefaultTarget() }
func (d *mockDrv) Retire() error                                 { d.retired = true; return nil }
func (d *mockDrv) AppendColumnSlice(int, any) error              { return nil }
func (d *mockDrv) AppendColumnTicks(int, []int64) error          { return nil }
func (d *mockDrv) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (d *mockDrv) Flush(context.Context) error                   { d.flushes++; return nil }
func (d *mockDrv) Reset()                                        {}
func (d *mockDrv) Commit(context.Context) error                  { d.committed = true; return nil }
func (d *mockDrv) Abort(context.Context) error                   { d.aborted = true; return nil }
func (d *mockDrv) Close() error                                  { d.closed = true; return nil }
func (d *mockDrv) OpenInsert(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	d.flushes, d.committed, d.aborted, d.closed = 0, false, false, false
	return d, nil
}
func (d *mockDrv) OpenSession(_ context.Context, c ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	d.lastSess = &mockDrv{id: c.ID, caps: d.caps, errs: map[string]error{}}
	return d.lastSess, nil
}
func (d *mockDrv) QueryBlocks(ctx context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	return d.streamFn(ctx), nil
}
func (d *mockDrv) ExecPlan(_ context.Context, p query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	d.log = append(d.log, p.Statement)
	return ckexec.ExecSummary{QueryID: "q1", WrittenRows: 1}, d.errs[p.Statement]
}

type fnPlugin func(context.Context, ckexec.QueryStartEvent) ckexec.QueryScope

func (f fnPlugin) Start(ctx context.Context, e ckexec.QueryStartEvent) ckexec.QueryScope {
	return f(ctx, e)
}
func blockDrv(blk ckexec.ColumnBlock) *mockDrv {
	return &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapStreaming, streamFn: func(context.Context) ckexec.BlockStream { return &mockStream{blocks: []ckexec.ColumnBlock{blk}} }}
}
func assertDecodeErr[T any](t *testing.T, name string, slice any) {
	t.Helper()
	_, err := ckexec.ScanPlanStructs[struct {
		V T `ch:"v"`
	}](t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{mc("v", "", slice)}}), query.CompiledPlan{Statement: "SELECT 1"})
	check(t, ckexec.IsDecodeError(err), name)
}

func TestFiveTierReadStack(t *testing.T) {
	d1, d2, dtot := cktype.MustParseDecimal("12.34500"), cktype.MustParseDecimal("67.89000"), cktype.MustParseDecimal("80.23500")
	t1, t2 := time.Date(2026, 12, 1, 10, 0, 0, 123_000_000, time.UTC), time.Date(2026, 12, 1, 11, 0, 0, 456_000_000, time.UTC)
	blk := &ckexec.MemBlock{RowCount: 2, Cols: []*ckexec.MemColumn{
		ckexec.NewStringColumn("probe_id", []string{"p1", "p2"}), mc("signal", "Decimal(20, 5)", []cktype.Decimal{d1, d2}),
		{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{t1, t2}, Ticks: []int64{t1.UnixMilli(), t2.UnixMilli()}},
		mc("score", "Int64", []int64{100, 200}), mc("note", "Nullable(String)", []any{"ok", nil}),
	}}
	totBlk := &ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{
		ckexec.NewStringColumn("probe_id", []string{"ALL"}), mc("signal", "Decimal(20, 5)", []cktype.Decimal{dtot}),
		{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Slice: []time.Time{t1}, Ticks: []int64{t1.UnixMilli()}},
		mc("score", "Int64", []int64{300}), mc("note", "Nullable(String)", []any{nil}),
	}}
	drv := &mockDrv{
		caps: ckexec.CapNativeParams | ckexec.CapTotals | ckexec.CapExtremes | ckexec.CapStreaming,
		streamFn: func(context.Context) ckexec.BlockStream {
			return &mockStream{blocks: []ckexec.ColumnBlock{blk}, totals: totBlk, ext: blk, stats: ckexec.QueryStats{Rows: 2, ReadRows: 2, BlocksRead: 1}}
		},
	}
	q := query.From(probes).Select(probes.ProbeID, probes.Signal, probes.RecordedAt, probes.Score, probes.Note)
	check(t, must(ckexec.Scalar[string](t.Context(), drv, q)) == "p1" && errors.Is(errOf(ckexec.Scalar[int64](t.Context(), blockDrv(&ckexec.MemBlock{}), q)), ckexec.ErrNoRows), "Scalar")
	res := must(ckexec.ScanStructs[probeRow](t.Context(), drv, q))
	oRes := must(ckexec.ScanStructs[struct {
		Note cktype.Optional[string] `db:"note"`
	}](t.Context(), drv, q))
	plan := ckexec.Bind(func(b *ckexec.Binder[probeRow], r *probeRow) {
		b.Bind(probes.ProbeID, &r.ID)
		b.Bind(probes.Signal, &r.Signal)
		b.Bind(probes.RecordedAt, &r.RecordedAt)
		b.Bind(probes.Score, &r.Score)
		b.Bind(probes.Note, &r.Note)
	})
	buf := make([]probeRow, 0, 8)
	m, st, cur := must(ckexec.QueryMapped(t.Context(), drv, q, plan)), must(ckexec.ReadInto(t.Context(), drv, q, plan, &buf)), must(ckexec.QueryDynamic(t.Context(), drv, q))
	check(t, len(res.Rows) == 2 && res.Rows[0].ID == "p1" && res.Rows[0].Score == 100 && res.Rows[0].Note.Valid && !res.Rows[1].Note.Valid &&
		len(res.Totals) == 1 && res.Totals[0].Score == 300 && len(res.Extremes) == 2 && oRes.Rows[0].Note.IsPresent() && oRes.Rows[1].Note.IsNull() &&
		m.Rows[1].Score == 200 && len(buf) == 2 && st.BlocksRead == 1, "Tiers 2-3")
	defer cur.Close()
	dynRows := 0
	for ; cur.Next(t.Context()); dynRows++ {
		check(t, len(must(cur.Row())) == 5 && (dynRows != 0 || okV(cur.Get("probe_id")) == "p1"), "DynamicCursor")
	}
	check(t, dynRows == 2 && cur.Err() == nil && cur.Stats().ReadRows == 2 && okV(cur.Totals())[0] == "ALL", "DynamicCursor")
	closed, canceledOnClose, sCtx := false, false, context.Context(nil)
	drv.streamFn = func(ctx context.Context) ckexec.BlockStream {
		sCtx = ctx
		return &mockStream{blocks: []ckexec.ColumnBlock{blk, blk}, onClose: func() { closed, canceledOnClose = true, ctx.Err() != nil }}
	}
	for row, err := range ckexec.StreamMapped(t.Context(), drv, q, plan) {
		check(t, err == nil && row.ID == "p1", "StreamMapped")
		break
	}
	termErr, seen, gotTerm := errors.New("boom"), 0, error(nil)
	drv.streamFn = func(context.Context) ckexec.BlockStream {
		return &mockStream{blocks: []ckexec.ColumnBlock{blk}, errAt: 1, termErr: termErr}
	}
	for _, sErr := range ckexec.StreamMapped(t.Context(), drv, q, plan) {
		if gotTerm = sErr; sErr != nil {
			break
		}
		seen++
	}
	check(t, closed && !canceledOnClose && sCtx.Err() != nil && seen == 2 && errors.Is(gotTerm, termErr), "StreamMapped")
	totalSig := expr.Sum(probes.Signal).As("total_sig")
	packed, offs := ckexec.PackStrings([]string{"a", "b"})
	check(t, errOf(ckexec.ReadBlocks(t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 2, Cols: []*ckexec.MemColumn{
		ckexec.NewStringColumn("probe_id", []string{"p1", "p2"}), mc("total_sig", "Decimal(38, 5)", []cktype.Decimal{dtot, dtot}),
		{ColInfo: ckexec.ColumnInfo{Name: "recorded_at", Type: "DateTime64(3, 'UTC')"}, Ticks: []int64{1000, 2000}},
		{ColInfo: ckexec.ColumnInfo{Name: "msg", Type: "String"}, Bytes: packed, Offsets: offs}, mc("num", "Int32", []any{int64(7), int64(8)}),
	}}), query.From(probes).Select(probes.ProbeID, totalSig, probes.RecordedAt), func(b ckexec.ColumnBlock) error {
		rb, ro, okB := ckexec.ColBytes(b, probes.ProbeID)
		check(t, okV(ckexec.ColSlice(b, probes.ProbeID))[0] == "p1" && okV(ckexec.ColSlice(b, totalSig))[0].String() == "80.23500" &&
			okV(ckexec.ColTicks(b, probes.RecordedAt))[1] == 2000 && okB && string(rb[:ro[0]]) == "p1" &&
			okV(ckexec.ColSliceAt[time.Time](b, 2))[1].UnixMilli() == 2000 && okV(ckexec.ColSliceAt[cktype.Ticks64](b, 2))[0].Precision == 3 &&
			okV(ckexec.ColSliceAt[string](b, 3))[1] == "b" && okV(ckexec.ColSliceAt[int32](b, 4))[1] == 8, "ReadBlocks")
		return nil
	})) == nil, "ReadBlocks")
}

func TestDecodingWriteSessionsAndObserve(t *testing.T) {
	type (
		namedItem struct {
			TagA  string `ch:"tag_a"`
			Count int64  `ch:"count"`
			Skip  string `ch:"-"`
		}
		myStr   string
		fullRow struct {
			Attrs  map[string]string              `ch:"attrs"`
			Scores map[string]float32             `ch:"scores"`
			Nums   map[int64]string               `ch:"nums"`
			Pairs  []cktype.MapEntry[string, int] `ch:"pairs"`
			Coords [2]float64                     `ch:"coords"`
			Nested []namedItem                    `ch:"nested"`
			JsonT  namedItem                      `ch:"json_t"`
			DynStr cktype.Dynamic                 `ch:"dyn_str"`
			VarNum cktype.Variant                 `ch:"var_num"`
			TS     cktype.Ticks64                 `ch:"ts"`
			Custom myStr                          `ch:"custom"`
			TimeS  time.Time                      `ch:"time_s"`
		}
		customU8 uint8
		idRow    struct {
			ID int64 `ch:"id"`
		}
		onlyORow struct {
			OnlyO string `ch:"only_o"`
		}
		idTbl struct {
			schema.Table[idTbl, schema.CapMergeTree]
			ID schema.Col[int64]
		}
		tmpTbl struct {
			schema.Table[tmpTbl, schema.CapPlain]
			ID schema.Col[int64]
		}
		joinRow struct{ L, R, Cut int64 }
		badPtr  struct {
			*embeddedMeta
			B string
		}
	)
	p := query.CompiledPlan{Statement: "SELECT 1"}
	g := must(ckexec.ScanPlanStructs[fullRow](t.Context(), blockDrv(&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{
		mc("attrs", "", [][]cktype.MapEntry[any, any]{{{Key: "k1", Value: "v1"}}}), mc("scores", "", []jsontext.Value{jsontext.Value(`{"recency":0.9}`)}),
		mc("nums", "", [][]cktype.MapEntry[int64, string]{{{Key: 9007199254740993, Value: "big"}}}), mc("pairs", "", [][]cktype.MapEntry[any, any]{{{Key: "p1", Value: int64(42)}}}),
		mc("coords", "", [][]any{{12.5, -3.25}}), mc("nested", "", [][][]any{{{"alpha", int64(9)}, {"beta", int64(11)}}}),
		mc("json_t", "", []jsontext.Value{jsontext.Value(`{"tag_a":"tagged","count":"9007199254740993"}`)}),
		mc("dyn_str", "", []jsontext.Value{jsontext.Value(`"gateway-timeout"`)}), mc("var_num", "", []jsontext.Value{jsontext.Value(`42`)}),
		mc("ts", "DateTime64(3, 'UTC')", []cktype.DateTime64{must(cktype.DateTime64FromTicks(1_773_577_845_123, 3, cktype.WithWideRange(), cktype.WithLocation(time.UTC)))}),
		mc("custom", "", []string{"hello"}), mc("time_s", "", []any{"2026-05-01 12:34:56.789"}),
	}}), p)).Rows[0]
	check(t, g.Attrs["k1"] == "v1" && g.Scores["recency"] >= 0.89 && g.Nums[9007199254740993] == "big" && g.Pairs[0].Value == 42 &&
		g.Coords == [2]float64{12.5, -3.25} && g.Nested[1].Count == 11 && g.JsonT.Count == 9007199254740993 && g.DynStr.Value() == "gateway-timeout" &&
		g.VarNum.Value() == int64(42) && g.TS.Ticks == 1_773_577_845_123 && g.Custom == "hello" && g.TimeS.Year() == 2026, "fullRow")
	assertDecodeErr[uint8](t, "neg_u8", []int64{-1})
	assertDecodeErr[customU8](t, "ovf_u8", []int64{256})
	assertDecodeErr[int64](t, "frac_i64", []float64{1.5})
	assertDecodeErr[int64](t, "json_frac", []jsontext.Value{jsontext.Value(`1.5`)})
	assertDecodeErr[float32](t, "ovf_f32", []float64{1e40})
	assertDecodeErr[[2]float64](t, "tuple_arity", [][]any{{1.0}})

	mkT := func(nm string) idTbl {
		return schema.Define(nm, func(t *idTbl, d *schema.Def[schema.CapMergeTree]) {
			t.ID = d.Col("id", schema.Int64())
			d.Engine(schema.MergeTree())
			d.OrderBy(t.ID)
		})
	}
	left, right, cteCut := mkT("u"), mkT("o"), query.ScalarCTE("cte_cut", expr.Lit(schema.Int64(), int64(77)))
	joinDrv := blockDrv(&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{mc("u.id", "", []int64{101}), mc("o.id", "", []int64{202}), mc("o.only_o", "", []string{"uniq"}), mc("cte_cut", "", []int64{77})}})
	var ext string
	jr := must(ckexec.QueryPlanMapped(t.Context(), joinDrv, p, ckexec.Bind(func(b *ckexec.Binder[joinRow], r *joinRow) {
		b.Bind(left.ID, &r.L)
		b.Bind(right.ID, &r.R)
		b.Bind(cteCut.Expr, &r.Cut)
	})))
	check(t, jr.Rows[0] == (joinRow{101, 202, 77}) && must(ckexec.ScanPlanStructs[onlyORow](t.Context(), joinDrv, p)).Rows[0].OnlyO == "uniq" &&
		errOf(ckexec.ScanPlanStructs[idRow](t.Context(), joinDrv, p)) != nil &&
		errors.Is(ckexec.Bind(func(b *ckexec.Binder[badPtr], r *badPtr) { b.BindName("b", &r.B) }).Err(), ckexec.ErrEmbeddedPointerField) &&
		errors.Is(errOf(ckexec.ScanPlan[badPtr]()), ckexec.ErrEmbeddedPointerField) && errOf(ckexec.ScanPlan[int64]()) != nil &&
		ckexec.Bind(func(b *ckexec.Binder[onlyORow], _ *onlyORow) { b.BindName("only_o", &ext) }).Err() != nil &&
		ckexec.Bind(func(b *ckexec.Binder[onlyORow], r *onlyORow) { b.BindName("a", &r.OnlyO); b.BindName("b", &r.OnlyO) }).Err() != nil, "JOIN/Bind")
	spec, wDrv := must(query.InsertInto(probes).Columns(probes.ProbeID, probes.RecordedAt, probes.Score).BatchSpec()), &mockDrv{caps: ckexec.CapNativeParams | ckexec.CapColumnarBatch}
	sum := must(ckexec.Run(t.Context(), wDrv, must(ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).ToSQL())))
	ib := must(ckexec.NewInsertBlock(t.Context(), wDrv, spec))
	idW, tsW, scW := must(ib.Col(probes.ProbeID)), must(ib.Col(probes.RecordedAt)), must(ib.Col(probes.Score))
	scW.AppendSlice([]int64{10, 20})
	check(t, strings.Contains(wDrv.log[0], "DELETE FROM `probes`") && sum.QueryID == "q1" &&
		ckexec.AppendBytes(idW, [][]byte{[]byte("a"), []byte("bb")}) == nil && ckexec.AppendTicks(tsW, []int64{1000, 2000}) == nil &&
		ib.Rows() == 2 && ib.Bytes() > 0 && idW.Len() == 2 && ib.Flush(t.Context()) == nil && ib.Rows() == 0 && wDrv.flushes == 1, "Run/Flush")
	scW.Append(30)
	check(t, ckexec.AppendBytes(idW, [][]byte{[]byte("ccc")}) == nil && ckexec.AppendTicks(tsW, []int64{3000}) == nil &&
		ib.Commit(t.Context()) == nil && wDrv.committed && !wDrv.aborted && ib.Close() == nil && !wDrv.aborted, "Commit")
	ib2 := must(ckexec.NewInsertBlock(t.Context(), wDrv, spec))
	must(ib2.Col(probes.Score)).Append(1)
	ib2.Reset()
	check(t, ib2.Rows() == 0 && ib2.Close() == nil && wDrv.aborted && wDrv.closed &&
		ckexec.InsertStructs(t.Context(), wDrv, spec, []probeRow{{embeddedMeta: embeddedMeta{42}, ID: "x", RecordedAt: time.Now().UTC()}}) == nil && wDrv.committed, "Reset/InsertStructs")
	tempStage := schema.DefineTemporary("tmp_stage", func(t *tmpTbl, d *schema.Def[schema.CapPlain]) {
		t.ID = d.Col("id", schema.Int64())
		d.Engine(schema.Memory())
	})
	sDrv := &mockDrv{caps: ckexec.CapSessions | ckexec.CapTransactions | ckexec.CapColumnarBatch | ckexec.CapNativeParams}
	runSess := func(fn func(context.Context, *ckexec.Session) error, opts ...ckexec.SessionOption) error {
		return errOf(ckexec.RunInSession(t.Context(), sDrv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) { return struct{}{}, fn(ctx, s) }, opts...))
	}
	primaryErr, hookErrs := errors.New("primary"), []error(nil)
	err := runSess(func(ctx context.Context, s *ckexec.Session) error {
		check(t, s.CreateTemporaryTable(ctx, tempStage) == nil && s.CreateTemporaryTableRaw(ctx, "tmp_second", "CREATE TEMPORARY TABLE `tmp_second` (`x` Int64) ENGINE = Memory") == nil &&
			errOf(ckexec.RunInSession(ctx, s, func(context.Context, *ckexec.Session) (struct{}, error) { return struct{}{}, nil }, ckexec.WithSessionID(s.ID()))) != nil, "temp/nested")
		sDrv.lastSess.errs["DROP TEMPORARY TABLE IF EXISTS `tmp_second`"] = errors.New("drop failed")
		return primaryErr
	}, ckexec.WithSessionID("sess_parent"), ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { hookErrs = errs }))
	check(t, errors.Is(err, primaryErr) && len(hookErrs) == 1 && strings.HasSuffix(strings.Join(sDrv.lastSess.log, ";"), "DROP TEMPORARY TABLE IF EXISTS `tmp_second`;DROP TEMPORARY TABLE IF EXISTS `tmp_stage`"), "LIFO")
	for _, tc := range []struct {
		stmt, wantLog  string
		stmtErr, cbErr error
		opts           []ckexec.TxOption
		wantRetired    bool
	}{
		{"", "BEGIN TRANSACTION;SET TRANSACTION SNAPSHOT 99;COMMIT", nil, nil, []ckexec.TxOption{ckexec.WithTxSnapshot(99)}, false},
		{"", "BEGIN TRANSACTION;ROLLBACK", nil, errors.New("biz err"), nil, false},
		{"COMMIT", "", errors.New("reset"), nil, nil, true},
		{"BEGIN TRANSACTION", "", &ckexec.Error{Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, ClickHouseCode: 48}, nil, nil, false},
	} {
		e := runSess(func(ctx context.Context, s *ckexec.Session) error {
			sDrv.lastSess.errs[tc.stmt] = tc.stmtErr
			return s.RunInTx(ctx, func(context.Context, *ckexec.Tx) error { return tc.cbErr }, tc.opts...)
		})
		ce, hasCE := ckexec.AsClickHouseError(e)
		check(t, sDrv.lastSess.retired == tc.wantRetired && (tc.wantLog == "" || strings.Join(sDrv.lastSess.log, ";") == tc.wantLog) &&
			(tc.cbErr == nil || errors.Is(e, tc.cbErr)) && (tc.stmt != "COMMIT" || (hasCE && ce.ExecutionState == ckexec.ExecutionStateUnknown)) &&
			(tc.stmt != "BEGIN TRANSACTION" || (hasCE && ce.ClickHouseCode == 48)), "RunInTx")
	}
	func() {
		defer func() { check(t, recover() == "tx-panic", "re-panic") }()
		_ = runSess(func(ctx context.Context, s *ckexec.Session) error {
			return s.RunInTx(ctx, func(context.Context, *ckexec.Tx) error { panic("tx-panic") })
		})
	}()
	var sq ckexec.SessionQueue
	rel1 := must(sq.Acquire(t.Context(), "s1", 1))
	ctx2, cancel2 := context.WithCancel(t.Context())
	err2Ch, done3 := make(chan error, 1), make(chan struct{})
	go func() { err2Ch <- errOf(sq.Acquire(ctx2, "s1", 1)) }()
	time.Sleep(15 * time.Millisecond)
	go func() { must(sq.Acquire(t.Context(), "s1", 1))(); close(done3) }()
	time.Sleep(15 * time.Millisecond)
	cancel2()
	check(t, errors.Is(<-err2Ch, context.Canceled), "SessionQueue")
	rel1()
	<-done3
	built, evs := false, []string(nil)
	ctx0, obs0 := ckexec.Observe(t.Context(), nil, "SELECT 1", func() ckexec.QueryStartEvent { built = true; return ckexec.QueryStartEvent{} })
	obs0.Finish(0, 0, false, ckexec.QueryStats{}, nil)
	mkPlg := func(name string, doPanic bool) ckexec.QueryPlugin {
		return fnPlugin(func(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
			evs = append(evs, "start:"+name)
			if doPanic {
				panic("boom")
			}
			return ckexec.QueryScope{Context: ctx, Finish: func(ckexec.QueryFinishEvent) { evs = append(evs, "finish:"+name) }}
		})
	}
	_, obs := ckexec.Observe(t.Context(), []ckexec.QueryPlugin{mkPlg("A", false), mkPlg("P", true), mkPlg("B", false)}, "SELECT 1", func() ckexec.QueryStartEvent { return ckexec.QueryStartEvent{Operation: "SELECT"} })
	obs.Finish(1, 8, true, ckexec.QueryStats{}, nil)
	obs.Finish(1, 8, true, ckexec.QueryStats{}, nil)
	var logBuf bytes.Buffer
	parentTC, chErr := must(ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-aaaaaaaaaaaaaaaa-01", "vendor=1")), &ckexec.Error{Kind: ckexec.ErrorKindRequestFailed, ExecutionState: ckexec.ExecutionStateRejected, ClickHouseCode: 60, Message: "password=supersecret"}
	_, obs2 := ckexec.Observe(ckexec.ContextWithTrace(t.Context(), parentTC), []ckexec.QueryPlugin{
		ckexec.NewSlogPlugin(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		fnPlugin(func(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
			return ckexec.QueryScope{Context: ckexec.ContextWithTrace(ctx, must(ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1111222233334444-01")))}
		}),
	}, "SELECT * FROM u WHERE password='supersecret'", func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: "SELECT", Transport: "http", QueryID: "qid-42"}
	})
	obs2.Finish(0, 0, true, ckexec.QueryStats{}, chErr)
	red, cls, out, derr := ckexec.RedactDiagnostic("https://alice:mysecret@host:8443/db bearer tok_123 password=pw_456", 120), ckexec.ClassifyError(chErr), logBuf.String(), ckexec.NewDecodeError("attrs", "attrs", "map[string]string", 3, "bad", errors.New("boom"))
	check(t, !built && obs0 == nil && ctx0 != nil && strings.Join(evs, ",") == "start:A,start:P,start:B,finish:B,finish:A" &&
		parentTC.IsSampled() && parentTC.Tracestate() == "vendor=1" && strings.Contains(out, `"span_id":"1111222233334444"`) &&
		strings.Contains(out, `"ch_code":60`) && !strings.Contains(out, "supersecret") && !strings.Contains(red, "mysecret") &&
		!strings.Contains(red, "tok_123") && !strings.Contains(red, "pw_456") && cls.ErrorType == "UNKNOWN_TABLE" && cls.ClickHouseCode == 60 &&
		cls.StatusCode == "60" && strings.Contains(derr.Error(), "decode at attrs (row 3, want map[string]string): boom") && ckexec.IsDecodeError(derr) && ckexec.IsClickHouseError(derr), "observe/slog/redact/classify")
	var lastKind ckexec.ErrorKind
	badDrv := &mockDrv{caps: ckexec.CapNativeParams, streamFn: func(ctx context.Context) ckexec.BlockStream {
		st := &mockStream{blocks: []ckexec.ColumnBlock{&ckexec.MemBlock{RowCount: 1, Cols: []*ckexec.MemColumn{mc("id", "Int64", []string{"bad"})}}}}
		_, o := ckexec.Observe(ctx, []ckexec.QueryPlugin{fnPlugin(func(ctx context.Context, _ ckexec.QueryStartEvent) ckexec.QueryScope {
			return ckexec.QueryScope{Context: ctx, Finish: func(ev ckexec.QueryFinishEvent) { lastKind = ev.ErrorKind }}
		})}, "SELECT id", func() ckexec.QueryStartEvent { return ckexec.QueryStartEvent{Operation: "SELECT"} })
		st.onClose = func() { o.Finish(0, 0, false, ckexec.QueryStats{}, st.cErr) }
		return st
	}}
	rp, dst := must(ckexec.ScanPlan[idRow]()), []idRow(nil)
	chkDec := func(_ any, e error) {
		check(t, e != nil && lastKind == ckexec.ErrorKindDecode, "DecodeError")
		lastKind = ""
	}
	chkDec(ckexec.ScanPlanStructs[idRow](t.Context(), badDrv, p))
	chkDec(ckexec.ScalarPlan[int64](t.Context(), badDrv, p))
	chkDec(ckexec.ReadPlanInto(t.Context(), badDrv, p, rp, &dst))
	for _, e := range ckexec.StreamPlanMapped(t.Context(), badDrv, p, rp) {
		chkDec(nil, e)
		break
	}
}
