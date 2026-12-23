package native_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/tcp"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type nc = nativeblock.NamedColumn
type pluginFn func(context.Context, ckexec.QueryStartEvent) ckexec.QueryScope

func (f pluginFn) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	return f(ctx, ev)
}

type wirePeer struct {
	r *wire.Reader
	w *wire.Writer
}

func assert(t *testing.T, cond bool, format string, args ...any) {
	if !cond {
		t.Helper()
		t.Fatalf(format, args...)
	}
}
func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { assert(t, err == nil, "%v", err); return v }
}
func mkBlk(cols ...nc) *nativeblock.Block { b, _ := nativeblock.NewBlock(cols...); return b }
func (p wirePeer) skip(spec string) {
	fns := map[rune]func(){'b': func() { _, _ = p.r.ReadByte() }, 's': func() { _, _ = p.r.ReadString() }, 'u': func() { _, _ = p.r.ReadUVarInt() }, 'i': func() { _, _ = p.r.ReadInt64() }}
	for _, c := range spec {
		fns[c]()
	}
}
func (p wirePeer) put(vals ...any) {
	for _, v := range vals {
		switch x := v.(type) {
		case int:
			p.w.WriteUVarInt(uint64(x))
		case int32:
			p.w.WriteInt32(x)
		case string:
			p.w.WriteString(x)
		case bool:
			p.w.WriteBool(x)
		}
	}
	_ = p.w.Flush()
}
func startMock(t *testing.T, handlers ...func(wirePeer)) string {
	ln := must(net.Listen("tcp", "127.0.0.1:0"))(t)
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, fn := range handlers {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
			fn(wirePeer{wire.NewReader(conn), wire.NewWriter(conn)})
			_ = conn.Close()
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return ln.Addr().String()
}
func openMock(t *testing.T, cfg native.Config, handlers ...func(wirePeer)) *native.Client {
	cfg.Addrs = append(cfg.Addrs, startMock(t, handlers...))
	c := must(native.Open(t.Context(), cfg))(t)
	t.Cleanup(func() { _ = c.Close() })
	return c
}
func (p wirePeer) handshake(t *testing.T, want ...string) {
	code, err := p.r.ReadUVarInt()
	p.skip("suuu")
	db, _ := p.r.ReadString()
	user, _ := p.r.ReadString()
	pass, _ := p.r.ReadString()
	assert(t, err == nil && code == tcp.ClientCodeHello && (len(want) == 0 || db == want[0] && user == want[1] && pass == want[2]), "hello=(%d,%v) auth=(%q,%q,%q)", code, err, db, user, pass)
	p.put(int(tcp.ServerCodeHello), "MockCH", 26, 3, int(tcp.ClientRevision), "UTC", "mock", 1)
	p.skip("s")
}
func (p wirePeer) readKV() map[string]string {
	out := map[string]string{}
	for n, _ := p.r.ReadString(); n != ""; n, _ = p.r.ReadString() {
		p.skip("u")
		out[n], _ = p.r.ReadString()
	}
	return out
}
func (p wirePeer) readQuery(t *testing.T) (qid, sql, traceHex string, params map[string]string) {
	code, err := p.r.ReadUVarInt()
	for err == nil && code == tcp.ClientCodePing {
		p.put(int(tcp.ServerCodePong))
		code, err = p.r.ReadUVarInt()
	}
	assert(t, err == nil && code == tcp.ClientCodeQuery, "query=(%d,%v)", code, err)
	qid, _ = p.r.ReadString()
	p.skip("bsssibsssuuusuu")
	if hasTrace, _ := p.r.ReadBool(); hasTrace {
		raw, _ := p.r.ReadRaw(24)
		traceHex = hex.EncodeToString(raw)
		p.skip("sb")
	}
	p.skip("uuu")
	p.readKV()
	p.skip("suu")
	sql, _ = p.r.ReadString()
	return qid, sql, traceHex, p.readKV()
}
func (p wirePeer) readBlock(t *testing.T, fr *chframe.FrameReader) (string, *nativeblock.Block) {
	code, err := p.r.ReadUVarInt()
	assert(t, err == nil && code == tcp.ClientCodeData, "data=(%d,%v)", code, err)
	name, _ := p.r.ReadString()
	r := p.r
	if fr != nil {
		r = wire.NewReader(fr)
	}
	var blk nativeblock.Block
	assert(t, blk.Decode(r, nativeblock.RevisionTCP) == nil, "decode block")
	return name, &blk
}
func (p wirePeer) sendBlock(t *testing.T, code uint64, blk *nativeblock.Block, method chframe.Method) {
	p.put(int(code), "")
	if method == chframe.MethodNone {
		assert(t, blk.Encode(p.w, nativeblock.RevisionTCP) == nil, "encode")
	} else {
		fw := chframe.NewFrameWriter(method, chframe.WithWriter(p.w))
		assert(t, blk.EncodeTo(fw, nativeblock.RevisionTCP) == nil && fw.Close() == nil, "encode compressed")
	}
	_ = p.w.Flush()
}

type itemsTable struct {
	schema.Table[itemsTable, schema.CapMergeTree]
	ID   schema.Col[int64]
	Name schema.Col[string]
}

var items = schema.Define("items", func(t *itemsTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID, t.Name = d.Col("id", schema.Int64()), d.Col("name", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func TestNativeDSNQueryStreamTotalsTraceLZ4AndInserts(t *testing.T) {
	traceHex, params := "", map[string]string(nil)
	addr := startMock(t, func(p wirePeer) {
		p.handshake(t, "analytics", "alice", "pw")
		_, _, traceHex, params = p.readQuery(t)
		p.readBlock(t, chframe.NewFrameReader(p.r))
		p.put(int(tcp.ServerCodeProgress), 2, 64, 2, 0, 0, 5000, int(tcp.ServerCodeProfileInfo), 2, 1, 64, 0, 2, 1)
		p.sendBlock(t, tcp.ServerCodeData, mkBlk(nc{Name: "id", Column: &nativeblock.ColInt64{Data: []int64{1, 2}}}, nc{Name: "name", Column: &nativeblock.ColString{Data: []string{"alpha", "beta"}}}), chframe.MethodLZ4)
		p.sendBlock(t, tcp.ServerCodeTotals, mkBlk(nc{Name: "id", Column: &nativeblock.ColInt64{Data: []int64{3}}}, nc{Name: "name", Column: &nativeblock.ColString{Data: []string{"TOTAL"}}}), chframe.MethodLZ4)
		p.put(int(tcp.ServerCodeEndOfStream))
	})
	c := must(native.OpenDSN(t.Context(), "clickhouse://alice:pw@"+addr+"/analytics", native.WithCompression(native.CompressionLZ4), native.WithPoolLimits(1, 1)))(t)
	defer c.Close()
	assert(t, c.Ping(t.Context()) == nil, "ping")
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01", "a=b")
	gotProg, gotProf := ckexec.Progress{}, ckexec.ProfileInfo{}
	type row struct {
		ID   int64  `ch:"id"`
		Name string `ch:"name"`
	}
	res := must(ckexec.ScanStructs[row](ckexec.ContextWithTrace(t.Context(), tc), c, query.From(items).Select(items.ID, items.Name).Where(items.ID.Gte(int64(1))),
		ckexec.WithProgress(func(p ckexec.Progress) { gotProg = p }), ckexec.WithProfileInfo(func(pi ckexec.ProfileInfo) { gotProf = pi })))(t)
	assert(t, len(res.Rows) == 2 && res.Rows[0].Name == "alpha" && len(res.Totals) == 1 && res.Totals[0].ID == 3 &&
		gotProg.Rows == 2 && gotProf.RowsBeforeLimit == 2 && gotProf.CalculatedRowsBeforeLimit &&
		traceHex == "0807060504030201100f0e0d0c0b0a091817161514131211" && params["ckp_1"] == "'1'", "query/trace: %+v %q %v", res, traceHex, params)

	var mu sync.Mutex
	blocks, sqls, qids, startQID, endKind := []*nativeblock.Block(nil), []string(nil), []string(nil), "", ckexec.ErrorKind("")
	lock := func(fn func()) { mu.Lock(); fn(); mu.Unlock() }
	serveIns := func(cols []nc, abortOnly bool) func(wirePeer) {
		return func(p wirePeer) {
			p.handshake(t)
			qid, sql, _, _ := p.readQuery(t)
			lock(func() { sqls, qids = append(sqls, sql), append(qids, qid) })
			p.readBlock(t, nil)
			p.sendBlock(t, tcp.ServerCodeData, mkBlk(cols...), chframe.MethodNone)
			if abortOnly {
				p.skip("u")
				return
			}
			for _, blk := p.readBlock(t, nil); blk.Rows > 0 || len(blk.Columns) > 0; _, blk = p.readBlock(t, nil) {
				lock(func() { blocks = append(blocks, blk) })
			}
			p.put(int(tcp.ServerCodeEndOfStream))
		}
	}
	itemCols := []nc{{Name: "id", Column: &nativeblock.ColInt64{}}, {Name: "name", Column: &nativeblock.ColString{}}}
	dCol, _ := nativeblock.InferColumn("Decimal(18, 4)")
	richCols := []nc{{Name: "u", Column: &nativeblock.ColUInt64{}}, {Name: "d", Column: dCol}, {Name: "note", Column: &nativeblock.ColString{}}}
	rec := pluginFn(func(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
		lock(func() { startQID = ev.QueryID })
		return ckexec.QueryScope{Context: ctx, Finish: func(fe ckexec.QueryFinishEvent) { lock(func() { endKind = fe.ErrorKind }) }}
	})
	ci := openMock(t, native.Config{MaxOpenConns: 1, MaxIdleConns: 0, Plugins: []ckexec.QueryPlugin{rec}},
		serveIns(itemCols, false), serveIns(itemCols, false), serveIns(richCols, false), serveIns(richCols[:2], true), serveIns(itemCols[:1], false), serveIns(itemCols, false))
	spec, _ := query.InsertInto(items).Columns(items.ID, items.Name).BatchSpec()

	ib := must(ckexec.NewInsertBlock(t.Context(), ci, spec))(t)
	idW, nmW := must(ib.Col(items.ID))(t), must(ib.Col(items.Name))(t)
	idW.AppendSlice([]int64{1, 2})
	nmW.AppendSlice([]string{"a", "b"})
	assert(t, ib.Flush(t.Context()) == nil, "flush")
	idW.Append(3)
	nmW.Append("c")
	assert(t, ib.Commit(t.Context()) == nil && ib.Close() == nil && len(blocks) == 2 && blocks[0].Rows == 2 && blocks[1].Rows == 1, "InsertBlock=%d", len(blocks))

	blocks = nil
	assert(t, ci.InsertJSONEachRowStream(t.Context(), spec, bytes.NewBufferString("{\"id\":10,\"name\":\"x\"}\n{\"id\":11,\"name\":\"y\"}\n{\"id\":12,\"name\":\"z\"}\n"), 2) == nil && len(blocks) == 2 && blocks[0].Rows == 2 && blocks[1].Rows == 1, "chunked=%d", len(blocks))
	blocks = nil
	assert(t, ci.InsertJSONEachRowStream(t.Context(), query.InsertSpec{Table: "rich_t", Statement: "INSERT INTO rich_t (u, d, note) FORMAT Native"}, strings.NewReader("{\"u\":\"18446744073709551615\",\"d\":\"12.3400\"}\n"), 10) == nil, "rich")
	assert(t, startQID != "" && startQID == qids[len(qids)-1] && blocks[0].Columns[0].Column.RowAny(0) == ^uint64(0) && blocks[0].Columns[1].Column.RowAny(0).(cktype.Decimal).String() == "12.3400" && blocks[0].Columns[2].Column.RowAny(0) == "", "rich NDJSON")
	err := ci.InsertJSONEachRowStream(t.Context(), query.InsertSpec{Statement: "INSERT INTO t (u, d) FORMAT Native"}, strings.NewReader("not-json\n"), 10)
	assert(t, ckexec.IsDecodeError(err) && endKind == ckexec.ErrorKindDecode, "DecodeError: %v (%q)", err, endKind)
	sqls, blocks = nil, nil
	assert(t, ci.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader("{\"id\":1}\n{\"id\":2,\"name\":\"custom\"}\n"), 10) == nil &&
		len(sqls) == 2 && sqls[0] == "INSERT INTO `items` (`id`) FORMAT Native" && sqls[1] == "INSERT INTO `items` (`id`, `name`) FORMAT Native" && blocks[1].Columns[1].Column.RowAny(0) == "custom", "subset: %v", sqls)
}

func TestNativeErrorsSessionFailoverAndExtTables(t *testing.T) {
	errCases := []struct {
		code  int32
		msg   string
		kind  ckexec.ErrorKind
		state ckexec.ExecutionState
	}{{0, "", ckexec.ErrorKindTimeout, ckexec.ExecutionStateUnknown}, {60, "missing", ckexec.ErrorKindRequestFailed, ckexec.ExecutionStateRejected}, {159, "Timeout exceeded (TIMEOUT_EXCEEDED)", ckexec.ErrorKindTimeout, ckexec.ExecutionStateUnknown}}
	handlers := make([]func(wirePeer), len(errCases))
	for i, tc := range errCases {
		handlers[i] = func(p wirePeer) {
			p.handshake(t)
			p.readQuery(t)
			p.readBlock(t, nil)
			if tc.code == 0 {
				p.skip("u")
			} else {
				p.put(int(tcp.ServerCodeException), tc.code, "DB::Exception", tc.msg, "stack", false)
			}
		}
	}
	cErr := openMock(t, native.Config{MaxOpenConns: 1, MaxIdleConns: 0}, handlers...)
	for i, tc := range errCases {
		ctx, cancel := t.Context(), context.CancelFunc(func() {})
		if i == 0 {
			ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
		}
		_, err := cErr.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"})
		cancel()
		ce, matched := ckexec.AsClickHouseError(err)
		assert(t, matched && ce.Kind == tc.kind && ce.ExecutionState == tc.state && ce.ClickHouseCode == int(tc.code), "case %d: (%+v, %v)", i, ce, err)
	}

	var stmts []string
	var dials atomic.Int32
	cSess := openMock(t, native.Config{}, func(p wirePeer) {
		dials.Add(1)
		p.handshake(t)
		for range 3 {
			_, sql, _, _ := p.readQuery(t)
			stmts = append(stmts, sql)
			p.readBlock(t, nil)
			p.put(int(tcp.ServerCodeEndOfStream))
		}
	})
	_, err := ckexec.RunInSession(t.Context(), cSess, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		assert(t, s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, e := ckexec.Run(ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
			return e
		}) == nil, "tx")
		_, e := ckexec.Run(ctx, s, query.CompiledPlan{Statement: "SELECT 2"})
		return struct{}{}, e
	})
	ce, matched := ckexec.AsClickHouseError(err)
	assert(t, matched && ce.Kind == ckexec.ErrorKindSession && dials.Load() == 1 && strings.Join(stmts, ";") == "BEGIN TRANSACTION;SELECT 1;COMMIT", "session: %v %d %v", err, dials.Load(), stmts)

	deadLn := must(net.Listen("tcp", "127.0.0.1:0"))(t)
	_ = deadLn.Close()
	var sawExt atomic.Bool
	cFail := openMock(t, native.Config{Addrs: []string{deadLn.Addr().String()}, Failover: native.FailoverInOrder, MaxIdleConns: 1, DialTimeout: 500 * time.Millisecond}, func(p wirePeer) {
		p.handshake(t)
		p.readQuery(t)
		name, _ := p.readBlock(t, nil)
		sawExt.Store(name == "ext_ids")
		p.readBlock(t, nil)
		p.sendBlock(t, tcp.ServerCodeLog, mkBlk(nc{Name: "text", Column: &nativeblock.ColString{Data: []string{"hi"}}}), chframe.MethodNone)
		p.sendBlock(t, tcp.ServerCodeProfileEvents, mkBlk(nc{Name: "name", Column: &nativeblock.ColString{Data: []string{"Query"}}}, nc{Name: "value", Column: &nativeblock.ColUInt64{Data: []uint64{1}}}), chframe.MethodNone)
		p.sendBlock(t, tcp.ServerCodeData, mkBlk(nc{Name: "id", Column: &nativeblock.ColInt64{Data: []int64{99}}}), chframe.MethodNone)
		p.put(int(tcp.ServerCodeEndOfStream))
	})
	assert(t, cFail.Ping(t.Context()) == nil, "failover ping")
	gotLogs, gotPE := false, false
	got := must(ckexec.ScalarPlan[int64](t.Context(), cFail, query.CompiledPlan{
		Statement:      "SELECT id FROM ext_ids",
		ExternalTables: []query.ExternalTableSpec{{Name: "ext_ids", Format: "TabSeparated", Columns: []query.ExternalTableColumn{{Name: "id", TypeSQL: "Int64"}}, Data: []byte("99\n")}},
	}, ckexec.WithLogs(func(b ckexec.ColumnBlock) { gotLogs = b.Rows() == 1 }), ckexec.WithProfileEvents(func(b ckexec.ColumnBlock) { gotPE = b.Rows() == 1 })))(t)
	_, dsnErr := native.OpenDSN(t.Context(), "http://localhost:8123/default")
	assert(t, got == 99 && sawExt.Load() && gotLogs && gotPE && dsnErr != nil, "failover/ext: %d dsn=%v", got, dsnErr)
}
