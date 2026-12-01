package tcp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
)

func sampleBlock(t *testing.T) *nativeblock.Block {
	t.Helper()
	sample, err := nativeblock.NewBlock(
		nativeblock.NamedColumn{Name: "id", Column: &nativeblock.ColUInt64{}},
		nativeblock.NamedColumn{Name: "text", Column: &nativeblock.ColString{}},
	)
	mustOK(t, err)
	return sample
}

func TestPrepareBatchSQL(t *testing.T) {
	for _, tc := range []struct{ name, sql, want string }{
		{"bare", "INSERT INTO t (id, text)", "INSERT INTO t (id, text) FORMAT Native"},
		{"trailing comment", "INSERT INTO db.t (id, text); -- note", "INSERT INTO db.t (id, text) FORMAT Native -- note"},
		{"explicit Native", " INSERT INTO t (id, text) fOrMaT\tNaTiVe ;  ", "INSERT INTO t (id, text) fOrMaT\tNaTiVe"},
		{"VALUES", "INSERT INTO t VALUES", "INSERT INTO t VALUES"},
		{"inline VALUES", "INSERT INTO t (id, text) values (1, 'FORMAT Native')", "INSERT INTO t (id, text) values (1, 'FORMAT Native')"},
		{"keyword table", "INSERT INTO db.values", "INSERT INTO db.values FORMAT Native"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.hello(t, ClientRevision, "")
				equal(t, p.query(t, ClientRevision).sql, tc.want)
				p.delimiter(t, nil)
				p.sendBlock(t, ServerCodeData, sampleBlock(t), 0)
				p.delimiter(t, nil)
				p.send(t, ServerCodeEndOfStream)
			})
			c := mockClient(t, Config{Addrs: []string{addr}})
			b, err := c.PrepareBatch(t.Context(), QueryRequest{SQL: tc.sql})
			mustOK(t, err)
			mustOK(t, b.Send(t.Context()))
		})
	}
}

func TestBatchFrames(t *testing.T) {
	// A reversible test codec verifies dispatch and wire framing independently
	// of a Zstandard module.
	transform := func(dst, src []byte) ([]byte, error) {
		for _, v := range src {
			dst = append(dst, v^0x5a)
		}
		return dst, nil
	}
	zstd := chframe.WithZSTD(transform, func(dst, src []byte, _ int) ([]byte, error) {
		return transform(dst, src)
	})
	for _, method := range []chframe.Method{chframe.MethodLZ4, chframe.MethodZSTD} {
		t.Run(method.String(), func(t *testing.T) {
			large := strings.Repeat("v0123456789", (2<<20)/11+9)
			addr := mockServer(t, func(raw net.Conn) {
				var captured bytes.Buffer
				fr := chframe.NewFrameReader(io.TeeReader(raw, &captured), zstd)
				p := queryPeer(t, raw, ClientRevision, fr)
				p.w.WriteUVarInt(ServerCodeTableColumns)
				p.w.WriteString("t")
				p.w.WriteString("id UInt64, text String")
				mustOK(t, p.w.Flush())
				p.sendBlock(t, ServerCodeLog, testBlock(t, 1), 0)
				p.sendBlock(t, ServerCodeProfileEvents, testBlock(t, 2), 0)
				p.send(t, ServerCodeProgress, 0, 0, 0, 0, 0, 1)
				p.sendBlock(t, ServerCodeData, sampleBlock(t), method, zstd)
				for i, want := range []string{large, "second", "third"} {
					captured.Reset()
					name, b := p.data(t, fr)
					equal(t, name, "")
					equal(t, b.Rows, 1)
					equal(t, b.Columns[0].Column.RowAny(0), any(uint64(i)))
					equal(t, b.Columns[1].Column.RowAny(0), any(want))
					sizes := frameSizes(t, captured.Bytes(), method)
					if i == 0 {
						equal(t, len(sizes), 3)
						equal(t, sizes[0], chframe.DefaultMaxChunkSize)
						equal(t, sizes[1], chframe.DefaultMaxChunkSize)
					} else {
						equal(t, len(sizes), 1)
					}
				}
				p.delimiter(t, fr)
				p.send(t, ServerCodeProgress, 0, 0, 0, 3, 42, 5)
				p.send(t, ServerCodeEndOfStream)
				p.ping(t)
				p.ping(t)
			})
			client := mockClient(t, Config{Addrs: []string{addr}, Compression: method,
				ReaderOptions: []chframe.ReaderOption{zstd},
				WriterOptions: []chframe.WriterOption{zstd, chframe.WithMaxChunkSize(2 << 20)}})
			ctx := t.Context()
			b, err := client.PrepareBatch(ctx, QueryRequest{SQL: "INSERT INTO t VALUES"})
			mustOK(t, err)
			defer b.Abort()
			cols := b.Columns()
			equal(t, cols[0].Name, "id")
			equal(t, cols[1].Column.Type(), "String")
			cols[0].Name = "mutated"
			equal(t, b.Columns()[0].Name, "id")
			equal(t, b.Column(-1) == nil && b.Column(2) == nil, true)
			mustOK(t, b.Flush(ctx))
			if err := b.AppendRow(uint64(17), false); err == nil {
				t.Fatal("accepted invalid text value")
			}
			equal(t, b.Column(0).Rows(), 0)
			mustOK(t, b.AppendRow(uint64(0), large))
			mustOK(t, b.Flush(ctx))
			equal(t, b.Column(1).Rows(), 0)
			mustOK(t, b.Column(0).AppendAny(uint64(1)))
			if err := b.AppendRow(uint64(2), "bad"); err == nil {
				t.Fatal("accepted uneven column sizes")
			}
			if err := b.Flush(ctx); err == nil {
				t.Fatal("flushed uneven columns")
			}
			mustOK(t, b.Column(1).AppendAny("second"))
			mustOK(t, b.Flush(ctx))
			mustOK(t, b.AppendRow(uint64(2), "third"))
			mustOK(t, b.Send(ctx))
			mustOK(t, b.Abort())
			mustOK(t, b.Send(ctx)) // Terminal calls are idempotent.
			equal(t, errors.Is(b.AppendRow(uint64(0), ""), errBatchDone), true)
			equal(t, errors.Is(b.Flush(ctx), errBatchDone), true)
			mustOK(t, client.Ping(ctx))
		})
	}
}

func frameSizes(t *testing.T, buf []byte, method chframe.Method) []int {
	t.Helper()
	var sizes []int
	for len(buf) != 0 {
		if len(buf) < 25 {
			t.Fatalf("short frame: %d bytes", len(buf))
		}
		equal(t, chframe.Method(buf[16]), method)
		n := 16 + int(binary.LittleEndian.Uint32(buf[17:21]))
		if n < 25 || n > len(buf) {
			t.Fatalf("bad frame size %d in %d bytes", n, len(buf))
		}
		sizes = append(sizes, int(binary.LittleEndian.Uint32(buf[21:25])))
		buf = buf[n:]
	}
	return sizes
}

func TestBatchAbortRetires(t *testing.T) {
	for _, sending := range []bool{false, true} {
		label := "idle"
		if sending {
			label = "waiting for EndOfStream"
		}
		t.Run(label, func(t *testing.T) {
			ready := make(chan struct{})
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				p.sendBlock(t, ServerCodeData, sampleBlock(t), 0)
				if sending {
					p.delimiter(t, nil)
				}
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
			b, err := c.PrepareBatch(t.Context(), QueryRequest{SQL: "INSERT INTO t VALUES"})
			mustOK(t, err)
			errs := make(chan error, 1)
			if sending {
				go func() { errs <- b.Send(t.Context()) }()
			}
			<-ready
			mustOK(t, b.Abort())
			mustOK(t, b.Abort())
			if sending {
				equal(t, errors.Is(<-errs, errAbandoned), true)
			}
			mustOK(t, c.Ping(t.Context()))
		})
	}
}

func TestBatchFailures(t *testing.T) {
	for _, mode := range []string{"no sample", "sample has rows", "exception before sample", "exception after send", "cancelled flush", "invalid value preflight", "invalid buffered rows on send"} {
		t.Run(mode, func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := queryPeer(t, raw, ClientRevision, nil)
				switch mode {
				case "no sample":
					p.send(t, ServerCodeEndOfStream)
				case "sample has rows":
					p.sendBlock(t, ServerCodeData, testBlock(t, 1), 0)
				case "exception before sample":
					p.exception(t, 60)
				case "exception after send":
					p.sendBlock(t, ServerCodeData, sampleBlock(t), 0)
					p.delimiter(t, nil)
					p.exception(t, 53)
				case "cancelled flush", "invalid buffered rows on send":
					p.sendBlock(t, ServerCodeData, sampleBlock(t), 0)
					equal(t, get(t, p.ReadUVarInt), ClientCodeCancel)
				case "invalid value preflight":
					c := &nativeblock.ColFixedString{Size: 2}
					block, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "f", Column: c})
					mustOK(t, err)
					p.sendBlock(t, ServerCodeData, block, 0)
				}
				p.awaitRetire(t)
			})
			client := mockClient(t, Config{Addrs: []string{addr}})
			b, err := client.PrepareBatch(t.Context(), QueryRequest{SQL: "INSERT INTO t VALUES"})
			switch mode {
			case "no sample", "sample has rows":
				if err == nil || !strings.Contains(err.Error(), "expected an empty INSERT sample") {
					t.Fatal(err)
				}
			case "exception before sample", "exception after send":
				if mode == "exception after send" {
					mustOK(t, err)
					err = b.Send(t.Context())
				}
				_, ok := errors.AsType[*Exception](err)
				equal(t, ok, true)
			case "cancelled flush":
				mustOK(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				equal(t, errors.Is(b.Flush(ctx), context.Canceled), true)
			case "invalid value preflight":
				mustOK(t, err)
				c := b.Column(0).(*nativeblock.ColFixedString)
				c.Data = []string{"oversized"}
				if err := b.Flush(t.Context()); err == nil {
					t.Fatal("encoded an invalid FixedString")
				}
			case "invalid buffered rows on send":
				mustOK(t, err)
				mustOK(t, b.Column(0).AppendAny(uint64(1)))
				if err := b.Send(t.Context()); err == nil {
					t.Fatal("sent uneven columns")
				}
			}
		})
	}
}
