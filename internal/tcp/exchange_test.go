package tcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/nativeblock"
)

func queryPeer(t *testing.T, raw net.Conn, rev uint64, frames *chframe.FrameReader) peer {
	t.Helper()
	p := newPeer(raw)
	p.readHello(t)
	p.hello(t, rev, "")
	p.query(t, rev)
	p.delimiter(t, frames)
	return p
}

func (p peer) sendBlock(t *testing.T, code uint64, b *nativeblock.Block, method chframe.Method, opts ...chframe.WriterOption) {
	t.Helper()
	p.w.WriteUVarInt(code)
	p.w.WriteString("")
	if method == 0 {
		mustOK(t, b.Encode(p.w, nativeblock.RevisionTCP))
		mustOK(t, p.w.Flush())
	} else {
		mustOK(t, p.w.Flush())
		w := chframe.NewFrameWriter(method, append(opts, chframe.WithWriter(p.w))...)
		mustOK(t, b.EncodeFramed(w, nativeblock.RevisionTCP))
		mustOK(t, p.w.Flush())
	}
}

func testBlock(t *testing.T, v ...uint64) *nativeblock.Block {
	t.Helper()
	c := &nativeblock.ColUInt64{}
	c.Data = v
	b, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "v", Column: c})
	mustOK(t, err)
	return b
}

func TestQueryRoleSynchronization(t *testing.T) {
	steps := []struct {
		req QueryRequest
		set string
	}{
		{QueryRequest{Roles: []string{"reader", "audit"}}, "SET ROLE `reader`, `audit`"},
		{QueryRequest{Roles: []string{"reader", "audit"}, HasRoles: true}, ""},
		{QueryRequest{Roles: []string{}}, "SET ROLE NONE"},
		{QueryRequest{HasRoles: true}, ""},
		{QueryRequest{}, "SET ROLE DEFAULT"},
		{QueryRequest{}, ""},
		{QueryRequest{HasRoles: true}, "SET ROLE NONE"},
	}
	addr := mockServer(t, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, ClientRevision, "")
		ids := make(map[string]bool)
		for i, step := range steps {
			if i > 0 {
				p.ping(t)
			}
			if step.set != "" {
				packet := p.query(t, ClientRevision)
				equal(t, packet.sql, step.set)
				equal(t, ids[packet.id], false)
				ids[packet.id] = true
				p.delimiter(t, nil)
				p.send(t, ServerCodeEndOfStream)
			}
			packet := p.query(t, ClientRevision)
			equal(t, packet.sql, "SELECT 1")
			equal(t, packet.id, fmt.Sprintf("user_%d", i))
			equal(t, ids[packet.id], false)
			ids[packet.id] = true
			p.delimiter(t, nil)
			p.send(t, ServerCodeEndOfStream)
		}
	})
	c := mockClient(t, Config{Addrs: []string{addr}})
	for i, step := range steps {
		step.req.SQL = "SELECT 1"
		step.req.QueryID = fmt.Sprintf("user_%d", i)
		mustOK(t, c.Exec(t.Context(), step.req))
	}
}

func TestManualRoleChangeInvalidatesPinnedCacheAndRetiresPooledSocket(t *testing.T) {
	for _, manual := range []string{
		"-- leading\n# comment\n/* block */ sEt /* gap */ rOlE auditor",
		"SET DEFAULT /* gap */ ROLE auditor TO observer",
	} {
		for _, pinned := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/pinned=%t", manual, pinned), func(t *testing.T) {
				readStatement := func(p peer, want string) {
					t.Helper()
					equal(t, p.query(t, ClientRevision).sql, want)
					p.delimiter(t, nil)
					p.send(t, ServerCodeEndOfStream)
				}
				serveManual := func(raw net.Conn) {
					p := newPeer(raw)
					p.readHello(t)
					p.hello(t, ClientRevision, "")
					readStatement(p, "SET ROLE `reader`")
					readStatement(p, manual)
					if !pinned {
						p.awaitRetire(t)
						return
					}
					p.ping(t)
					readStatement(p, "SET ROLE `reader`")
					readStatement(p, "SELECT 'SET ROLE auditor'")
					p.ping(t)
					readStatement(p, "SELECT 1")
				}
				serveFresh := func(raw net.Conn) {
					p := newPeer(raw)
					p.readHello(t)
					p.hello(t, ClientRevision, "")
					readStatement(p, "SELECT 1")
				}
				addr := mockServer(t, serveManual, serveFresh)
				c := mockClient(t, Config{Addrs: []string{addr}, Pinned: pinned})
				roles := []string{"reader"}
				mustOK(t, c.Exec(t.Context(), QueryRequest{SQL: manual, Roles: roles}))
				if pinned {
					mustOK(t, c.Exec(t.Context(), QueryRequest{SQL: "SELECT 'SET ROLE auditor'", Roles: roles}))
					mustOK(t, c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1", Roles: roles}))
				} else {
					mustOK(t, c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1"}))
				}
			})
		}
	}
}

func TestFailedRoleChangeStopsTheUserQuery(t *testing.T) {
	for _, mode := range []string{"exception", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				equal(t, p.query(t, ClientRevision).sql, "SET ROLE `reader`")
				p.delimiter(t, nil)
				if mode == "cancel" {
					cancel()
					equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
				} else {
					p.exception(t, 497)
				}
				p.awaitRetire(t)
			}, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				p.send(t, ServerCodeEndOfStream)
			})
			c := mockClient(t, Config{Addrs: []string{addr}})
			err := c.Exec(ctx, QueryRequest{SQL: "SELECT 1", Roles: []string{"reader"}})
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			} else if exception, ok := errors.AsType[*Exception](err); !ok || exception.Code != 497 {
				t.Fatalf("expected exception 497, got %v", err)
			}
			mustOK(t, c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1"}))
		})
	}
}

type deadlineOnlyContext struct {
	context.Context
	at time.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) { return c.at, true }

func TestNativeDeadlineBeforeContextTimer(t *testing.T) {
	t.Run("ping", func(t *testing.T) {
		raw, peer := net.Pipe()
		defer raw.Close()
		defer peer.Close()
		ctx := deadlineOnlyContext{t.Context(), time.Now().Add(25 * time.Millisecond)}
		mustOK(t, raw.SetWriteDeadline(ctx.at))
		err := (&Conn{raw: raw}).Ping(ctx)
		mustOK(t, ctx.Err())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected deadline, got %v", err)
		}
	})
	t.Run("next", func(t *testing.T) {
		addr := mockServer(t, func(raw net.Conn) {
			p := queryPeer(t, raw, ClientRevision, nil)
			equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
			p.awaitRetire(t)
		})
		c := mockClient(t, Config{Addrs: []string{addr}})
		rows, err := c.QueryRows(t.Context(), QueryRequest{SQL: "SELECT 1"})
		mustOK(t, err)
		defer rows.Close()
		ctx := deadlineOnlyContext{t.Context(), time.Now().Add(25 * time.Millisecond)}
		mustOK(t, rows.x.conn.raw.SetReadDeadline(ctx.at))
		equal(t, rows.Next(ctx), false)
		mustOK(t, ctx.Err())
		if !errors.Is(rows.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected deadline, got %v", rows.Err())
		}
	})
}

func TestQueryPackets(t *testing.T) {
	for _, rev := range []uint64{MinRevision, ClientRevision} {
		t.Run(fmt.Sprint(rev), func(t *testing.T) {
			method := chframe.MethodLZ4
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, rev, chframe.NewFrameReader(raw))
				p.sendBlock(t, ServerCodeData, testBlock(t), method)
				progress := []uint64{ServerCodeProgress, 9, 8, 7, 6, 5}
				if rev >= ClientRevision {
					progress = append(progress, 1234)
				}
				p.send(t, progress...)
				p.send(t, ServerCodeProfileInfo, 3, 4, 5, 1, 6, 0)
				p.w.WriteUVarInt(ServerCodeTableColumns)
				p.w.WriteString("t")
				p.w.WriteString("v UInt64")
				mustOK(t, p.w.Flush())
				p.sendBlock(t, ServerCodeData, testBlock(t, 111), method)
				p.sendBlock(t, ServerCodeLog, testBlock(t, 121), 0)
				p.sendBlock(t, ServerCodeProfileEvents, testBlock(t, 122), 0)
				p.sendBlock(t, ServerCodeTotals, testBlock(t, 131), method)
				p.sendBlock(t, ServerCodeExtremes, testBlock(t, 111, 112), method)
				p.sendBlock(t, ServerCodeData, testBlock(t, 112), method)
				p.sendBlock(t, ServerCodeData, &nativeblock.Block{}, method)
				p.send(t, ServerCodeEndOfStream)
				p.ping(t)
				p.ping(t)
			})
			c := mockClient(t, Config{Addrs: []string{addr}, Compression: method, ReadTimeout: time.Second})
			received := map[string]int{}
			marker := func(key string, want any) func(*nativeblock.Block) {
				return func(b *nativeblock.Block) {
					equal(t, b.Columns[0].Column.RowAny(0), want)
					received[key]++
				}
			}
			rows, err := c.QueryRows(t.Context(), QueryRequest{
				SQL: "SELECT v",
				Handlers: Handlers{
					OnProgress: func(p Progress) {
						want := Progress{Rows: 9, Bytes: 8, TotalRows: 7, WroteRows: 6, WroteBytes: 5}
						if rev >= ClientRevision {
							want.ElapsedNs = 1234
						}
						equal(t, p, want)
						received["progress"]++
					},
					OnProfileInfo: func(p ProfileInfo) {
						equal(t, p, ProfileInfo{Rows: 3, Blocks: 4, Bytes: 5, AppliedLimit: true, RowsBeforeLimit: 6})
						received["profile"]++
					},
					OnTableColumns: func(p TableColumns) {
						equal(t, p, TableColumns{"t", "v UInt64"})
						received["columns"]++
					},
					OnLogs:          marker("logs", uint64(121)),
					OnProfileEvents: marker("events", uint64(122)),
					OnTotals:        marker("totals", uint64(131)),
					OnExtremes:      marker("extremes", uint64(111)),
				},
			})
			mustOK(t, err)
			defer rows.Close()
			equal(t, rows.Next(t.Context()), true)
			equal(t, rows.Block().Rows, 0)
			equal(t, rows.Block().Columns[0].Name, "v")
			for _, n := range []uint64{111, 112} {
				equal(t, rows.Next(t.Context()), true)
				equal(t, rows.Block().Columns[0].Column.RowAny(0), any(n))
			}
			equal(t, rows.Next(t.Context()), false)
			mustOK(t, rows.Err())
			equal(t, rows.Totals().Rows, 1)
			equal(t, rows.Extremes().Rows, 2)
			equal(t, len(received), 7)
			for _, n := range received {
				equal(t, n, 1)
			}
			mustOK(t, c.Ping(t.Context()))
		})
	}
}

func TestQueryPacketFailuresRetire(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		send       func(peer)
	}{
		{"unknown", "unexpected server packet 300", func(p peer) { p.send(t, 300) }},
		{"exception", "exception 60", func(p peer) { p.exception(t, 60, 62) }},
		{"malformed profile flag", "decode server packet 6", func(p peer) { p.send(t, ServerCodeProfileInfo, 1, 2, 3, 4) }},
		{"corrupt block", "decode server block (packet 1)", func(p peer) { p.w.WriteUVarInt(ServerCodeData); p.w.WriteRaw(make([]byte, 26)); mustOK(t, p.w.Flush()) }},
		{"trailing frame bytes", "decompressed bytes remain", func(p peer) {
			p.w.WriteUVarInt(ServerCodeData)
			p.w.WriteString("")
			var data bytes.Buffer
			mustOK(t, testBlock(t, 1).EncodeTo(&data, nativeblock.RevisionTCP))
			data.WriteByte(0)
			fw := chframe.NewFrameWriter(chframe.MethodLZ4)
			p.w.WriteRaw(get(t, func() ([]byte, error) { return fw.Compress(data.Bytes()) }))
			p.w.WriteUVarInt(ServerCodeEndOfStream)
			mustOK(t, p.w.Flush())
		}},
		{"premature EOF", "read query packet: EOF", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, chframe.NewFrameReader(raw))
				if tc.send != nil {
					tc.send(p)
					p.awaitRetire(t)
				}
			}, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				p.ping(t)
			})
			c := mockClient(t, Config{Addrs: []string{addr}, Compression: chframe.MethodLZ4})
			err := c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			mustOK(t, c.Ping(t.Context()))
		})
	}
}

func TestRowsStopRetires(t *testing.T) {
	consumerErr := errors.New("consumer stopped")
	for _, mode := range []string{"early close", "callback", "read cancellation", "idle cancellation"} {
		t.Run(mode, func(t *testing.T) {
			ready := make(chan struct{})
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				p.sendBlock(t, ServerCodeData, testBlock(t, 1), 0)
				close(ready)
				equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
				p.awaitRetire(t)
			}, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				p.ping(t)
			})
			c := mockClient(t, Config{Addrs: []string{addr}})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := QueryRequest{SQL: "SELECT 1"}
			if mode == "callback" {
				err := c.Query(ctx, req, func(*nativeblock.Block) error { return consumerErr })
				equal(t, errors.Is(err, consumerErr), true)
			} else {
				rows, err := c.QueryRows(ctx, req)
				mustOK(t, err)
				equal(t, rows.Next(ctx), true)
				<-ready
				switch mode {
				case "early close":
					mustOK(t, rows.Close())
					mustOK(t, rows.Close())
				case "read cancellation":
					readCtx, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
					defer stop()
					equal(t, rows.Next(readCtx), false)
					equal(t, errors.Is(rows.Err(), context.DeadlineExceeded), true)
				case "idle cancellation":
					cancel()
				}
				mustOK(t, c.Ping(t.Context()))
				return
			}
			mustOK(t, c.Ping(t.Context()))
		})
	}
}

func TestCancelBlockedWrite(t *testing.T) {
	const querySize = 16 << 20
	read := make(chan struct{})
	done := make(chan struct{})
	addr := mockServer(t, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, ClientRevision, "")
		equal(t, get(t, p.ReadUVarInt), ClientCodeQuery)
		close(read)
		<-done
		// The query header was interrupted inside a String. A Cancel byte
		// would be indistinguishable from input unless we check its contents.
		tail, err := io.ReadAll(raw)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			e, ok := errors.AsType[net.Error](err)
			if ok && e.Timeout() {
				t.Fatalf("blocked writer's socket stayed open: %v", err)
			}
		}
		// ClientInfo can contain arbitrary bytes. Limit inspection to the
		// repeated SQL byte region following its short prefix.
		start := bytes.Index(tail, bytes.Repeat([]byte{'x'}, 100))
		if start < 0 || len(tail)-start >= querySize || bytes.Contains(tail[start:], []byte{ClientCodeCancel}) {
			t.Fatalf("expected a partial SQL string and no Cancel, received %d bytes", len(tail))
		}
	}, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, ClientRevision, "")
		p.ping(t)
	})
	defer close(done)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := mockClient(t, Config{Addrs: []string{addr}, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			mustOK(t, raw.(*net.TCPConn).SetWriteBuffer(4096))
		}
		return raw, err
	}})
	errs := make(chan error, 1)
	go func() { errs <- c.Exec(ctx, QueryRequest{SQL: strings.Repeat("x", querySize)}) }()
	select {
	case <-read:
	case err := <-errs:
		t.Fatalf("write unexpectedly finished: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not start")
	}
	cancel()
	select {
	case err := <-errs:
		equal(t, errors.Is(err, context.Canceled), true)
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt blocked Write")
	}
	// Allow the server to drain the partial write and accept a new connection.
	done <- struct{}{}
	mustOK(t, c.Ping(t.Context()))
}

func TestPingFailures(t *testing.T) {
	for _, mode := range []string{"cancel", "exception", "unexpected"} {
		t.Run(mode, func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				equal(t, get(t, p.ReadUVarInt), ClientCodePing)
				switch mode {
				case "exception":
					p.exception(t, 60)
				case "unexpected":
					p.send(t, 127)
				}
				p.awaitRetire(t)
			})
			c := mockClient(t, Config{Addrs: []string{addr}, ReadTimeout: 100 * time.Millisecond})
			err := c.Ping(t.Context())
			switch mode {
			case "cancel":
				equal(t, errors.Is(err, context.DeadlineExceeded), true)
			case "exception":
				_, ok := errors.AsType[*Exception](err)
				equal(t, ok, true)
			case "unexpected":
				if err == nil || !strings.Contains(err.Error(), "awaiting Pong") {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPinnedEarlyRowsClosePreservesSocket(t *testing.T) {
	for _, reply := range []string{"eos", "cancelled_exception"} {
		t.Run(reply, func(t *testing.T) {
			ready := make(chan struct{})
			// Single connection handler: if the client retired and dialed a second
			// connection, mockServer would fail the test!
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				p.sendBlock(t, ServerCodeData, testBlock(t, 1), 0)
				close(ready)
				equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
				// Simulate an in-flight block arriving before the server finishes cancel.
				p.sendBlock(t, ServerCodeData, testBlock(t, 2), 0)
				if reply == "eos" {
					p.send(t, ServerCodeEndOfStream)
				} else {
					p.exception(t, 394)
				}
				// Next query MUST reuse the exact same pinned connection!
				p.ping(t)
				equal(t, p.query(t, ClientRevision).sql, "SELECT 2")
				p.delimiter(t, nil)
				p.sendBlock(t, ServerCodeData, testBlock(t, 42), 0)
				p.send(t, ServerCodeEndOfStream)
			})
			c := mockClient(t, Config{Addrs: []string{addr}, Pinned: true})
			rows, err := c.QueryRows(t.Context(), QueryRequest{SQL: "SELECT 1"})
			mustOK(t, err)
			equal(t, rows.Next(t.Context()), true)
			<-ready
			mustOK(t, rows.Close())
			// Second Close is a no-op.
			mustOK(t, rows.Close())
			var got uint64
			mustOK(t, c.Query(t.Context(), QueryRequest{SQL: "SELECT 2"}, func(b *nativeblock.Block) error {
				got = b.Columns[0].Column.RowAny(0).(uint64)
				return nil
			}))
			equal(t, got, uint64(42))
		})
	}
}

func TestPooledEarlyRowsCloseReusesSocket(t *testing.T) {
	for _, reply := range []string{"eos", "cancelled_exception"} {
		t.Run(reply, func(t *testing.T) {
			ready := make(chan struct{})
			// Single mockServer handler verifies the pooled client reuses the same TCP socket.
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				p.sendBlock(t, ServerCodeData, testBlock(t, 1), 0)
				close(ready)
				equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
				p.sendBlock(t, ServerCodeData, testBlock(t, 2), 0)
				if reply == "eos" {
					p.send(t, ServerCodeEndOfStream)
				} else {
					p.exception(t, 394)
				}
				p.ping(t)
				equal(t, p.query(t, ClientRevision).sql, "SELECT 2")
				p.delimiter(t, nil)
				p.sendBlock(t, ServerCodeData, testBlock(t, 99), 0)
				p.send(t, ServerCodeEndOfStream)
			})
			c := mockClient(t, Config{Addrs: []string{addr}, Pinned: false})
			rows, err := c.QueryRows(t.Context(), QueryRequest{SQL: "SELECT 1"})
			mustOK(t, err)
			equal(t, rows.Next(t.Context()), true)
			<-ready
			mustOK(t, rows.Close())
			var got uint64
			mustOK(t, c.Query(t.Context(), QueryRequest{SQL: "SELECT 2"}, func(b *nativeblock.Block) error {
				got = b.Columns[0].Column.RowAny(0).(uint64)
				return nil
			}))
			equal(t, got, uint64(99))
		})
	}
}
