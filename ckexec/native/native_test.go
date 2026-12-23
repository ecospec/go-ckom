package native_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/tcp"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type wirePeer struct {
	r *wire.Reader
	w *wire.Writer
}

func newWirePeer(conn net.Conn) wirePeer {
	return wirePeer{r: wire.NewReader(conn), w: wire.NewWriter(conn)}
}

func startMockNative(t *testing.T, handlers ...func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, fn := range handlers {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
				fn(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

func (p wirePeer) handshake(t *testing.T, wantDB, wantUser, wantPass string) {
	t.Helper()
	code, err := p.r.ReadUVarInt()
	if err != nil || code != tcp.ClientCodeHello {
		t.Fatalf("readHello code=(%d, %v)", code, err)
	}
	_, _ = p.r.ReadString() // client name
	_, _ = p.r.ReadUVarInt()
	_, _ = p.r.ReadUVarInt()
	_, _ = p.r.ReadUVarInt() // rev
	db, _ := p.r.ReadString()
	user, _ := p.r.ReadString()
	pass, _ := p.r.ReadString()
	if wantDB != "" && db != wantDB {
		t.Errorf("db got %q want %q", db, wantDB)
	}
	if wantUser != "" && user != wantUser {
		t.Errorf("user got %q want %q", user, wantUser)
	}
	if wantPass != "" && pass != wantPass {
		t.Errorf("pass got %q want %q", pass, wantPass)
	}

	p.w.WriteUVarInt(tcp.ServerCodeHello)
	p.w.WriteString("MockClickHouse")
	p.w.WriteUVarInt(26)
	p.w.WriteUVarInt(3)
	p.w.WriteUVarInt(tcp.ClientRevision)
	p.w.WriteString("UTC")
	p.w.WriteString("mock")
	p.w.WriteUVarInt(1)
	if err := p.w.Flush(); err != nil {
		t.Fatalf("flush hello: %v", err)
	}
	_, _ = p.r.ReadString() // quota key addendum
}

type readQueryInfo struct {
	queryID    string
	sql        string
	traceRaw   []byte
	traceState string
	traceFlags byte
	params     map[string]string
}

func (p wirePeer) readQuery(t *testing.T) readQueryInfo {
	t.Helper()
	code, err := p.r.ReadUVarInt()
	if err != nil || code != tcp.ClientCodeQuery {
		t.Fatalf("expected ClientCodeQuery, got (%d, %v)", code, err)
	}
	qid, _ := p.r.ReadString()
	_, _ = p.r.ReadByte()    // initial query
	_, _ = p.r.ReadString()  // initial user
	_, _ = p.r.ReadString()  // initial qid
	_, _ = p.r.ReadString()  // initial addr
	_, _ = p.r.ReadInt64()   // initial time
	_, _ = p.r.ReadByte()    // tcp interface
	_, _ = p.r.ReadString()  // os user
	_, _ = p.r.ReadString()  // host
	_, _ = p.r.ReadString()  // client name
	_, _ = p.r.ReadUVarInt() // major
	_, _ = p.r.ReadUVarInt() // minor
	_, _ = p.r.ReadUVarInt() // rev
	_, _ = p.r.ReadString()  // quota
	_, _ = p.r.ReadUVarInt() // dist depth
	_, _ = p.r.ReadUVarInt() // patch

	var info readQueryInfo
	info.queryID = qid
	hasTrace, _ := p.r.ReadBool()
	if hasTrace {
		raw, _ := p.r.ReadRaw(24)
		info.traceRaw = append([]byte(nil), raw...)
		info.traceState, _ = p.r.ReadString()
		info.traceFlags, _ = p.r.ReadByte()
	}
	for range 3 {
		_, _ = p.r.ReadUVarInt()
	}
	for {
		name, _ := p.r.ReadString()
		if name == "" {
			break
		}
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadString()
	}
	_, _ = p.r.ReadString()  // secret
	_, _ = p.r.ReadUVarInt() // stage
	_, _ = p.r.ReadUVarInt() // compression
	info.sql, _ = p.r.ReadString()
	info.params = make(map[string]string)
	for {
		name, _ := p.r.ReadString()
		if name == "" {
			break
		}
		_, _ = p.r.ReadUVarInt()
		val, _ := p.r.ReadString()
		info.params[name] = val
	}
	return info
}

func (p wirePeer) readDataBlock(t *testing.T, fr *chframe.FrameReader) *nativeblock.Block {
	t.Helper()
	code, err := p.r.ReadUVarInt()
	if err != nil || code != tcp.ClientCodeData {
		t.Fatalf("expected ClientCodeData, got (%d, %v)", code, err)
	}
	_, _ = p.r.ReadString()
	var blk nativeblock.Block
	if fr != nil {
		if err := blk.DecodeFramed(fr, nativeblock.RevisionTCP); err != nil {
			t.Fatalf("decode framed block: %v", err)
		}
	} else {
		if err := blk.Decode(p.r, nativeblock.RevisionTCP); err != nil {
			t.Fatalf("decode block: %v", err)
		}
	}
	return &blk
}

func (p wirePeer) sendBlock(t *testing.T, code uint64, blk *nativeblock.Block, method chframe.Method) {
	t.Helper()
	p.w.WriteUVarInt(code)
	p.w.WriteString("")
	if method == chframe.MethodNone {
		if err := blk.Encode(p.w, nativeblock.RevisionTCP); err != nil {
			t.Fatalf("encode block: %v", err)
		}
		_ = p.w.Flush()
		return
	}
	_ = p.w.Flush()
	fw := chframe.NewFrameWriter(method, chframe.WithWriter(p.w))
	if err := blk.EncodeFramed(fw, nativeblock.RevisionTCP); err != nil {
		t.Fatalf("encode framed block: %v", err)
	}
	_ = p.w.Flush()
}

func (p wirePeer) sendEnd(t *testing.T) {
	t.Helper()
	p.w.WriteUVarInt(tcp.ServerCodeEndOfStream)
	_ = p.w.Flush()
}

func (p wirePeer) sendException(t *testing.T, code int32, msg string) {
	t.Helper()
	p.w.WriteUVarInt(tcp.ServerCodeException)
	p.w.WriteInt32(code)
	p.w.WriteString("DB::Exception")
	p.w.WriteString(msg)
	p.w.WriteString("stack")
	p.w.WriteBool(false)
	_ = p.w.Flush()
}

type itemsTable struct {
	schema.Table[itemsTable, schema.CapMergeTree]
	ID   schema.Col[int64]
	Name schema.Col[string]
}

var items = schema.Define("items", func(t *itemsTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID = d.Col("id", schema.Int64())
	t.Name = d.Col("name", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func TestNativeDSNQueryStreamTotalsProgressTraceAndLZ4(t *testing.T) {
	var gotTraceHex string
	var gotParam string

	addr := startMockNative(t, func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "analytics", "alice", "pw")

		// 1. Ping
		code, _ := p.r.ReadUVarInt()
		if code != tcp.ClientCodePing {
			t.Errorf("expected ping, got %d", code)
			return
		}
		p.w.WriteUVarInt(tcp.ServerCodePong)
		_ = p.w.Flush()

		// 2. Idle validation ping + Query with LZ4 + Progress + ProfileInfo + Data + Totals + Extremes
		// Pool reuses idle conn immediately with Ping when idle > 0? Handle either Ping or Query:
		b, _ := p.r.ReadUVarInt()
		if b == tcp.ClientCodePing {
			p.w.WriteUVarInt(tcp.ServerCodePong)
			_ = p.w.Flush()
			b, _ = p.r.ReadUVarInt()
		}
		if b != tcp.ClientCodeQuery {
			t.Errorf("expected query packet, got %d", b)
			return
		}
		// Read remainder of query packet via helper by re-implementing from qid:
		qid, _ := p.r.ReadString()
		_ = qid
		_, _ = p.r.ReadByte()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadInt64()
		_, _ = p.r.ReadByte()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadUVarInt()
		if hasTrace, _ := p.r.ReadBool(); hasTrace {
			raw, _ := p.r.ReadRaw(24)
			gotTraceHex = hex.EncodeToString(raw)
			_, _ = p.r.ReadString()
			_, _ = p.r.ReadByte()
		}
		for range 3 {
			_, _ = p.r.ReadUVarInt()
		}
		for {
			name, _ := p.r.ReadString()
			if name == "" {
				break
			}
			_, _ = p.r.ReadUVarInt()
			_, _ = p.r.ReadString()
		}
		_, _ = p.r.ReadString()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadUVarInt()
		_, _ = p.r.ReadString() // sql
		for {
			name, _ := p.r.ReadString()
			if name == "" {
				break
			}
			_, _ = p.r.ReadUVarInt()
			val, _ := p.r.ReadString()
			gotParam = name + "=" + val
		}
		fr := chframe.NewFrameReader(p.r)
		p.readDataBlock(t, fr) // empty delimiter block

		// Send Progress
		p.w.WriteUVarInt(tcp.ServerCodeProgress)
		p.w.WriteUVarInt(2) // rows
		p.w.WriteUVarInt(64)
		p.w.WriteUVarInt(2)
		p.w.WriteUVarInt(0)
		p.w.WriteUVarInt(0)
		p.w.WriteUVarInt(5000)
		_ = p.w.Flush()

		// Send ProfileInfo
		p.w.WriteUVarInt(tcp.ServerCodeProfileInfo)
		p.w.WriteUVarInt(2)
		p.w.WriteUVarInt(1)
		p.w.WriteUVarInt(64)
		p.w.WriteBool(false)
		p.w.WriteUVarInt(2)
		p.w.WriteBool(true)
		_ = p.w.Flush()

		// Send Data block compressed with LZ4
		idCol := &nativeblock.ColInt64{}
		idCol.Data = []int64{1, 2}
		nmCol := &nativeblock.ColString{}
		nmCol.Data = []string{"alpha", "beta"}
		dataBlk, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "id", Column: idCol},
			nativeblock.NamedColumn{Name: "name", Column: nmCol},
		)
		p.sendBlock(t, tcp.ServerCodeData, dataBlk, chframe.MethodLZ4)

		// Send Totals block compressed with LZ4
		tidCol := &nativeblock.ColInt64{}
		tidCol.Data = []int64{3}
		tnmCol := &nativeblock.ColString{}
		tnmCol.Data = []string{"TOTAL"}
		totBlk, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "id", Column: tidCol},
			nativeblock.NamedColumn{Name: "name", Column: tnmCol},
		)
		p.sendBlock(t, tcp.ServerCodeTotals, totBlk, chframe.MethodLZ4)

		p.sendEnd(t)
	})

	client, err := native.OpenDSN(t.Context(), "clickhouse://alice:pw@"+addr+"/analytics",
		native.WithCompression(native.CompressionLZ4),
		native.WithPoolLimits(1, 1),
	)
	if err != nil {
		t.Fatalf("OpenDSN: %v", err)
	}
	defer client.Close()

	if err := client.Ping(t.Context()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	tc, _ := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01", "a=b")
	ctx := ckotel.ContextWithTrace(t.Context(), tc)

	var gotProg ckexec.Progress
	var gotProf ckexec.ProfileInfo
	type ItemRow struct {
		ID   int64  `ch:"id"`
		Name string `ch:"name"`
	}
	q := query.From(items).Select(items.ID, items.Name).Where(items.ID.Gte(int64(1)))
	res, err := ckexec.ScanStructs[ItemRow](ctx, client, q,
		ckexec.WithProgress(func(p ckexec.Progress) { gotProg = p }),
		ckexec.WithProfileInfo(func(pi ckexec.ProfileInfo) { gotProf = pi }),
	)
	if err != nil {
		t.Fatalf("ScanStructs: %v", err)
	}
	if len(res.Rows) != 2 || res.Rows[0].Name != "alpha" || res.Rows[1].ID != 2 {
		t.Fatalf("unexpected rows: %+v", res.Rows)
	}
	if len(res.Totals) != 1 || res.Totals[0].Name != "TOTAL" || res.Totals[0].ID != 3 {
		t.Fatalf("unexpected totals: %+v", res.Totals)
	}
	if gotProg.Rows != 2 || gotProf.RowsBeforeLimit != 2 || !gotProf.CalculatedRowsBeforeLimit {
		t.Fatalf("unexpected progress/profile: prog=%+v prof=%+v", gotProg, gotProf)
	}
	// ClickHouse Native TCP byte-swaps each 64-bit word of TraceID and SpanID:
	wantSwapped := "0807060504030201100f0e0d0c0b0a091817161514131211"
	if gotTraceHex != wantSwapped {
		t.Fatalf("W3C trace byte-swap mismatch: got %q want %q", gotTraceHex, wantSwapped)
	}
	if gotParam != "ckp_1='1'" {
		t.Fatalf("expected ckp_1='1' native FieldDump param, got %q", gotParam)
	}
}

func TestNativeStreamingInsertBlockAndJSONEachRow(t *testing.T) {
	var receivedBlocks []*nativeblock.Block
	var mu sync.Mutex

	serveBatch := func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		p.readQuery(t)
		p.readDataBlock(t, nil) // empty delimiter

		// Send empty sample schema block back to client
		sample, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "id", Column: &nativeblock.ColInt64{}},
			nativeblock.NamedColumn{Name: "name", Column: &nativeblock.ColString{}},
		)
		p.sendBlock(t, tcp.ServerCodeData, sample, chframe.MethodNone)

		// Read flushed blocks until empty terminating block
		for {
			blk := p.readDataBlock(t, nil)
			if blk.Rows == 0 && len(blk.Columns) == 0 {
				break
			}
			mu.Lock()
			receivedBlocks = append(receivedBlocks, blk)
			mu.Unlock()
		}
		p.sendEnd(t)
	}

	addr := startMockNative(t, serveBatch, serveBatch)
	client, err := native.Open(t.Context(), native.Config{Addrs: []string{addr}, MaxOpenConns: 1, MaxIdleConns: 0})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer client.Close()

	spec, err := query.InsertInto(items).Columns(items.ID, items.Name).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}

	// 1. Multi-chunk InsertBlock Flush + Commit
	ib, err := ckexec.NewInsertBlock(t.Context(), client, spec)
	if err != nil {
		t.Fatalf("NewInsertBlock: %v", err)
	}
	idW, _ := ib.Col(items.ID)
	nmW, _ := ib.Col(items.Name)

	idW.AppendSlice([]int64{1, 2})
	nmW.AppendSlice([]string{"a", "b"})
	if err := ib.Flush(t.Context()); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}
	idW.Append(3)
	nmW.Append("c")
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	_ = ib.Close()

	mu.Lock()
	if len(receivedBlocks) != 2 || receivedBlocks[0].Rows != 2 || receivedBlocks[1].Rows != 1 {
		t.Fatalf("expected 2 streamed blocks (2 rows + 1 row), got %d blocks", len(receivedBlocks))
	}
	receivedBlocks = nil
	mu.Unlock()

	// 2. Bounded chunked InsertJSONEachRowStream (chunkRows=2 over 3 NDJSON lines -> 2 blocks)
	ndjson := "{\"id\":10,\"name\":\"x\"}\n{\"id\":11,\"name\":\"y\"}\n{\"id\":12,\"name\":\"z\"}\n"
	if err := client.InsertJSONEachRowStream(t.Context(), spec, bytes.NewBufferString(ndjson), 2); err != nil {
		t.Fatalf("InsertJSONEachRowStream: %v", err)
	}
	mu.Lock()
	if len(receivedBlocks) != 2 || receivedBlocks[0].Rows != 2 || receivedBlocks[1].Rows != 1 {
		t.Fatalf("expected 2 chunked NDJSON blocks (2 + 1 rows), got %d", len(receivedBlocks))
	}
	mu.Unlock()
}

func TestNativeCancelAndServerExceptionAndPinnedSession(t *testing.T) {
	var cancelSawPacket atomic.Bool
	addrCancel := startMockNative(t, func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		p.readQuery(t)
		p.readDataBlock(t, nil)
		// Block waiting for client to cancel -> expect ClientCodeCancel (3) or socket EOF!
		code, err := p.r.ReadUVarInt()
		if err == nil && code == tcp.ClientCodeCancel {
			cancelSawPacket.Store(true)
		}
	})

	c1, err := native.Open(t.Context(), native.Config{Addrs: []string{addrCancel}})
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = c1.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT sleep(3)"})
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.Kind != ckexec.ErrorKindTimeout || ce.ExecutionState != ckexec.ExecutionStateUnknown {
		t.Fatalf("expected timeout+unknown on cancel, got %v", err)
	}
	if !cancelSawPacket.Load() {
		t.Log("note: socket retired via deadline before/with cancel packet")
	}

	// Server Exception mapping
	addrExc := startMockNative(t, func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		p.readQuery(t)
		p.readDataBlock(t, nil)
		p.sendException(t, 60, "Table default.missing does not exist")
	})
	c2, err := native.Open(t.Context(), native.Config{Addrs: []string{addrExc}})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	_, err = c2.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})
	ce, ok = ckexec.AsClickHouseError(err)
	if !ok || ce.ClickHouseCode != 60 || ce.ClickHouseName != "UNKNOWN_TABLE" || ce.ExecutionState != ckexec.ExecutionStateRejected {
		t.Fatalf("expected UNKNOWN_TABLE rejected error, got %+v (%v)", ce, err)
	}

	// Pinned Session: executes BEGIN, SELECT, COMMIT on single physical socket; drop fails without silent reconnect
	var stmts []string
	var dialCount atomic.Int32
	addrSess := startMockNative(t, func(conn net.Conn) {
		dialCount.Add(1)
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		for i := range 3 {
			if i > 0 {
				// Pooled connection validates idle socket with Ping
				code, err := p.r.ReadUVarInt()
				if err != nil {
					return
				}
				if code == tcp.ClientCodePing {
					p.w.WriteUVarInt(tcp.ServerCodePong)
					_ = p.w.Flush()
				}
			}
			q := p.readQuery(t)
			stmts = append(stmts, q.sql)
			p.readDataBlock(t, nil)
			p.sendEnd(t)
		}
		// Abruptly close socket to simulate mid-session drop
		_ = conn.Close()
	})
	c3, err := native.Open(t.Context(), native.Config{Addrs: []string{addrSess}})
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()

	_, err = ckexec.RunInSession(t.Context(), c3, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		if err := s.RunInTx(ctx, func(ctx context.Context, tx *ckexec.Tx) error {
			_, err := ckexec.Run(ctx, tx, query.CompiledPlan{Statement: "SELECT 1"})
			return err
		}); err != nil {
			return struct{}{}, err
		}
		// Now server closed the socket; next call MUST fail with ErrorKindSession (no silent reconnect!)
		_, dropErr := ckexec.Run(ctx, s, query.CompiledPlan{Statement: "SELECT 2"})
		if ce, ok := ckexec.AsClickHouseError(dropErr); !ok || ce.Kind != ckexec.ErrorKindSession {
			return struct{}{}, fmt.Errorf("expected ErrorKindSession on dropped pinned socket, got %v", dropErr)
		}
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatalf("RunInSession failed: %v", err)
	}
	if dialCount.Load() != 1 || strings.Join(stmts, ";") != "BEGIN TRANSACTION;SELECT 1;COMMIT" {
		t.Fatalf("pinned session dials=%d stmts=%v", dialCount.Load(), stmts)
	}
}

func TestNativeFailoverExternalTablesCallbacksAndDSNValidation(t *testing.T) {
	// Create a closed port to force failover to the live mock server.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	var sawExtTable atomic.Bool
	liveAddr := startMockNative(t, func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")

		// Explicit Ping + idle health-check Ping before pooled reuse.
		for range 2 {
			code, err := p.r.ReadUVarInt()
			if err != nil {
				return
			}
			if code == tcp.ClientCodePing {
				p.w.WriteUVarInt(tcp.ServerCodePong)
				_ = p.w.Flush()
			}
		}

		// Query with external table block + server Log + ProfileEvents + Data + EndOfStream
		p.readQuery(t)
		// Read external table block (non-empty name)
		extCode, err := p.r.ReadUVarInt()
		if err != nil || extCode != tcp.ClientCodeData {
			return
		}
		extName, err := p.r.ReadString()
		if err != nil {
			return
		}
		if extName == "ext_ids" {
			sawExtTable.Store(true)
		}
		var extBlk nativeblock.Block
		_ = extBlk.Decode(p.r, nativeblock.RevisionTCP)
		// Read terminating empty data block
		p.readDataBlock(t, nil)

		// Send ServerCodeLog block
		cText := &nativeblock.ColString{}
		_ = cText.AppendStrings([]string{"hello-log"})
		logBlk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "text", Column: cText})
		p.sendBlock(t, tcp.ServerCodeLog, logBlk, chframe.MethodNone)

		// Send ServerCodeProfileEvents block
		cName := &nativeblock.ColString{}
		_ = cName.AppendStrings([]string{"Query"})
		cVal := &nativeblock.ColUInt64{}
		cVal.AppendSlice([]uint64{1})
		peBlk, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "name", Column: cName},
			nativeblock.NamedColumn{Name: "value", Column: cVal},
		)
		p.sendBlock(t, tcp.ServerCodeProfileEvents, peBlk, chframe.MethodNone)

		// Send result data block
		cOut := &nativeblock.ColInt64{}
		cOut.AppendSlice([]int64{99})
		outBlk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "id", Column: cOut})
		p.sendBlock(t, tcp.ServerCodeData, outBlk, chframe.MethodNone)
		p.sendEnd(t)
	})

	client, err := native.Open(t.Context(), native.Config{
		Addrs:        []string{deadAddr, liveAddr},
		Failover:     native.FailoverInOrder,
		MaxIdleConns: 1,
		DialTimeout:  500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("native.Open failover: %v", err)
	}
	defer client.Close()

	if err := client.Ping(t.Context()); err != nil {
		t.Fatalf("Ping after failover: %v", err)
	}

	var gotLogs, gotPE bool
	plan := query.CompiledPlan{
		Statement: "SELECT id FROM ext_ids",
		ExternalTables: []query.ExternalTableSpec{
			{
				Name:    "ext_ids",
				Format:  "TabSeparated",
				Columns: []query.ExternalTableColumn{{Name: "id", TypeSQL: "Int64"}},
				Data:    []byte("99\n"),
			},
		},
	}
	type row struct {
		ID int64 `ch:"id"`
	}
	res, err := ckexec.ScanPlanStructs[row](
		t.Context(), client, plan,
		ckexec.WithLogs(func(blk ckexec.ColumnBlock) {
			if blk.Rows() == 1 {
				gotLogs = true
			}
		}),
		ckexec.WithProfileEvents(func(blk ckexec.ColumnBlock) {
			if blk.Rows() == 1 {
				gotPE = true
			}
		}),
	)
	if err != nil || len(res.Rows) != 1 || res.Rows[0].ID != 99 {
		t.Fatalf("failover+ext query failed: res=%+v err=%v", res, err)
	}
	if !sawExtTable.Load() || !gotLogs || !gotPE {
		t.Fatalf("missing callbacks/ext: ext=%v logs=%v pe=%v", sawExtTable.Load(), gotLogs, gotPE)
	}

	// DSN validation rejects non-clickhouse schemes.
	if _, err := native.OpenDSN(t.Context(), "http://localhost:8123/default"); err == nil {
		t.Fatal("expected error for non-clickhouse DSN scheme")
	}
}

type nativeFinishRecorder struct {
	mu    sync.Mutex
	start ckexec.QueryStartEvent
	end   ckexec.QueryFinishEvent
}

func (r *nativeFinishRecorder) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	r.mu.Lock()
	r.start = ev
	r.mu.Unlock()
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(fe ckexec.QueryFinishEvent) {
			r.mu.Lock()
			r.end = fe
			r.mu.Unlock()
		},
	}
}

func TestWave2BNativeJSONEachRowPrecisionOmittedKeysTimeoutAndQueryID(t *testing.T) {
	// 1. InsertJSONEachRowStream preserves >2^53 UInt64, handles omitted keys (AppendZero / NULL),
	//    reports non-empty QueryID on openInsertOn, and emits ErrorKindDecode on invalid JSON!
	var gotBlocks []*nativeblock.Block
	var wireQID string
	var mu sync.Mutex

	serveRichInsert := func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		qi := p.readQuery(t)
		mu.Lock()
		wireQID = qi.queryID
		mu.Unlock()
		p.readDataBlock(t, nil)

		dCol, _ := nativeblock.InferColumn("Decimal(18, 4)")
		sample, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "u", Column: &nativeblock.ColUInt64{}},
			nativeblock.NamedColumn{Name: "d", Column: dCol},
			nativeblock.NamedColumn{Name: "note", Column: &nativeblock.ColString{}},
		)
		p.sendBlock(t, tcp.ServerCodeData, sample, chframe.MethodNone)
		for {
			blk := p.readDataBlock(t, nil)
			if blk.Rows == 0 && len(blk.Columns) == 0 {
				break
			}
			mu.Lock()
			gotBlocks = append(gotBlocks, blk)
			mu.Unlock()
		}
		p.sendEnd(t)
	}
	serveAbortedInsert := func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		p.readQuery(t)
		p.readDataBlock(t, nil)
		sample, _ := nativeblock.NewBlock(
			nativeblock.NamedColumn{Name: "u", Column: &nativeblock.ColUInt64{}},
			nativeblock.NamedColumn{Name: "note", Column: &nativeblock.ColString{}},
		)
		p.sendBlock(t, tcp.ServerCodeData, sample, chframe.MethodNone)
		// Client aborts on decode error; wait for socket close or empty block.
		_, _ = p.r.ReadUVarInt()
	}
	serveTimeout159 := func(conn net.Conn) {
		p := newWirePeer(conn)
		p.handshake(t, "default", "", "")
		p.readQuery(t)
		p.readDataBlock(t, nil)
		p.sendException(t, 159, "Timeout exceeded (TIMEOUT_EXCEEDED)")
	}

	addr := startMockNative(t, serveRichInsert, serveAbortedInsert, serveTimeout159)
	rec := &nativeFinishRecorder{}
	client, err := native.Open(t.Context(), native.Config{
		Addrs:        []string{addr},
		MaxOpenConns: 1,
		MaxIdleConns: 0,
		Plugins:      []ckexec.QueryPlugin{rec},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	spec := query.InsertSpec{
		Table:     "rich_t",
		Statement: "INSERT INTO rich_t (u, d, note) FORMAT Native",
	}
	ndjson := "{\"u\":\"18446744073709551615\",\"d\":\"12.3400\"}\n"
	if err := client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader(ndjson), 10); err != nil {
		t.Fatalf("InsertJSONEachRowStream rich failed: %v", err)
	}
	mu.Lock()
	if rec.start.QueryID == "" || rec.start.QueryID != wireQID {
		mu.Unlock()
		t.Fatalf("expected non-empty matching QueryStartEvent.QueryID (%q == %q)", rec.start.QueryID, wireQID)
	}
	if len(gotBlocks) != 1 || gotBlocks[0].Rows != 1 ||
		gotBlocks[0].Columns[0].Column.RowAny(0) != ^uint64(0) ||
		gotBlocks[0].Columns[1].Column.RowAny(0).(cktype.Decimal).String() != "12.3400" ||
		gotBlocks[0].Columns[2].Column.RowAny(0) != "" {
		mu.Unlock()
		t.Fatalf("unexpected decoded rich NDJSON block: %+v", gotBlocks)
	}
	mu.Unlock()

	// Invalid NDJSON must emit ErrorKindDecode cleanly.
	err = client.InsertJSONEachRowStream(t.Context(), query.InsertSpec{Statement: "INSERT INTO t (u, note) FORMAT Native"}, strings.NewReader("not-json\n"), 10)
	if !ckexec.IsDecodeError(err) || rec.end.ErrorKind != ckexec.ErrorKindDecode {
		t.Fatalf("expected ErrorKindDecode on invalid JSON, got err=%v kind=%q", err, rec.end.ErrorKind)
	}

	// Code 159 TIMEOUT_EXCEEDED -> ErrorKindTimeout + ExecutionStateUnknown.
	_, err = client.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"})
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.Kind != ckexec.ErrorKindTimeout || ce.ExecutionState != ckexec.ExecutionStateUnknown || ce.ClickHouseCode != 159 {
		t.Fatalf("expected TIMEOUT_EXCEEDED (159) ErrorKindTimeout+Unknown, got %+v (%v)", ce, err)
	}

	// Compile-time check for JSONStreamExecutor on *native.Client.
	var _ ckexec.JSONStreamExecutor = client
}

func TestNativeInsertJSONEachRowStreamColumnSubsetDefault(t *testing.T) {
	var sqls []string
	var blocks []*nativeblock.Block
	var mu sync.Mutex

	serveSubset := func(wantCols []nativeblock.NamedColumn) func(net.Conn) {
		return func(conn net.Conn) {
			p := newWirePeer(conn)
			p.handshake(t, "default", "", "")
			qi := p.readQuery(t)
			mu.Lock()
			sqls = append(sqls, qi.sql)
			mu.Unlock()
			p.readDataBlock(t, nil)
			sample, _ := nativeblock.NewBlock(wantCols...)
			p.sendBlock(t, tcp.ServerCodeData, sample, chframe.MethodNone)
			for {
				blk := p.readDataBlock(t, nil)
				if blk.Rows == 0 && len(blk.Columns) == 0 {
					break
				}
				mu.Lock()
				blocks = append(blocks, blk)
				mu.Unlock()
			}
			p.sendEnd(t)
		}
	}

	addr := startMockNative(t,
		serveSubset([]nativeblock.NamedColumn{{Name: "id", Column: &nativeblock.ColInt64{}}}),
		serveSubset([]nativeblock.NamedColumn{{Name: "id", Column: &nativeblock.ColInt64{}}, {Name: "name", Column: &nativeblock.ColString{}}}),
	)
	client, err := native.Open(t.Context(), native.Config{Addrs: []string{addr}, MaxOpenConns: 1, MaxIdleConns: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	spec, err := query.InsertInto(items).Columns(items.ID, items.Name).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}
	ndjson := "{\"id\":1}\n{\"id\":2,\"name\":\"custom\"}\n"
	if err := client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader(ndjson), 10); err != nil {
		t.Fatalf("InsertJSONEachRowStream subset failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sqls) != 2 {
		t.Fatalf("expected 2 subset INSERT statements, got %d: %v", len(sqls), sqls)
	}
	if sqls[0] != "INSERT INTO `items` (`id`) FORMAT Native" {
		t.Fatalf("sqls[0] = %q, want subset without `name`", sqls[0])
	}
	if sqls[1] != "INSERT INTO `items` (`id`, `name`) FORMAT Native" {
		t.Fatalf("sqls[1] = %q, want full column list", sqls[1])
	}
	if len(blocks) != 2 || blocks[0].Rows != 1 || blocks[1].Rows != 1 || blocks[1].Columns[1].Column.RowAny(0) != "custom" {
		t.Fatalf("unexpected subset blocks: %+v", blocks)
	}
}
