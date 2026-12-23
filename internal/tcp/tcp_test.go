package tcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

func ok(t *testing.T, err error) {
	if err != nil {
		t.Helper()
		t.Fatal(err)
	}
}
func eq[T comparable](t *testing.T, got, want T) {
	if got != want {
		t.Helper()
		t.Fatalf("got %v, want %v", got, want)
	}
}
func get[T any](t *testing.T, fn func() (T, error)) T {
	t.Helper()
	v, err := fn()
	ok(t, err)
	return v
}
func mockClient(t *testing.T, cfg Config) *Client {
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	c := get(t, func() (*Client, error) { return New(cfg) })
	t.Cleanup(func() { ok(t, c.Close()) })
	return c
}
func testBlock(t *testing.T, v ...uint64) *nativeblock.Block {
	return get(t, func() (*nativeblock.Block, error) {
		return nativeblock.NewBlock(nativeblock.NamedColumn{Name: "v", Column: &nativeblock.ColUInt64{Data: v}})
	})
}

type peer struct {
	*wire.Reader
	w *wire.Writer
}

func newPeer(c net.Conn) peer { return peer{wire.NewReader(c), wire.NewWriter(c)} }
func (p peer) skip(spec string) {
	for _, c := range spec {
		switch c {
		case 'b':
			_, _ = p.ReadByte()
		case 's':
			_, _ = p.ReadString()
		case 'u':
			_, _ = p.ReadUVarInt()
		case 'i':
			_, _ = p.ReadInt64()
		}
	}
}
func mockServer(t *testing.T, scripts ...func(net.Conn)) string {
	l := get(t, func() (net.Listener, error) { return net.Listen("tcp", "127.0.0.1:0") })
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, serve := range scripts {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			func() { defer raw.Close(); _ = raw.SetDeadline(time.Now().Add(8 * time.Second)); serve(raw) }()
		}
	})
	t.Cleanup(func() { l.Close(); wg.Wait() })
	return l.Addr().String()
}
func (p peer) readHello(t *testing.T) (string, string, string, string) {
	eq(t, get(t, p.ReadUVarInt), ClientCodeHello)
	name := get(t, p.ReadString)
	p.skip("uu")
	eq(t, get(t, p.ReadUVarInt), ClientRevision)
	return name, get(t, p.ReadString), get(t, p.ReadString), get(t, p.ReadString)
}
func (p peer) hello(t *testing.T, minor, rev uint64, quota string) {
	p.w.WriteUVarInt(ServerCodeHello)
	p.w.WriteString("TestHouse")
	for _, v := range []uint64{26, minor, rev} {
		p.w.WriteUVarInt(v)
	}
	if rev >= MinRevision {
		p.w.WriteString("UTC")
		p.w.WriteString("mock")
		p.w.WriteUVarInt(1)
	}
	ok(t, p.w.Flush())
	if rev >= MinRevision {
		eq(t, get(t, p.ReadString), quota)
	}
}
func (p peer) ping(t *testing.T) {
	eq(t, get(t, p.ReadUVarInt), ClientCodePing)
	p.send(t, ServerCodePong)
}
func (p peer) send(t *testing.T, vals ...uint64) {
	for _, v := range vals {
		p.w.WriteUVarInt(v)
	}
	ok(t, p.w.Flush())
}
func (p peer) awaitRetire(t *testing.T) {
	if b, err := p.ReadByte(); err == nil {
		t.Fatalf("unexpected byte %#x", b)
	} else if e, matched := errors.AsType[net.Error](err); matched && e.Timeout() {
		t.Fatalf("socket did not retire: %v", err)
	}
}
func (p peer) exception(t *testing.T, codes ...int32) {
	p.w.WriteUVarInt(ServerCodeException)
	for i, code := range codes {
		p.w.WriteInt32(code)
		p.w.WriteString("DB::Exception")
		p.w.WriteString(fmt.Sprintf("problem %d", code))
		p.w.WriteString("stack")
		p.w.WriteBool(i+1 < len(codes))
	}
	ok(t, p.w.Flush())
}

type queryPacket struct {
	id, sql          string
	settings, params []Setting
}

func (p peer) readSettings(t *testing.T) (out []Setting) {
	for name := get(t, p.ReadString); name != ""; name = get(t, p.ReadString) {
		out = append(out, Setting{Name: name, Flags: get(t, p.ReadUVarInt), Value: get(t, p.ReadString)})
	}
	return out
}
func (p peer) query(t *testing.T, rev uint64) queryPacket {
	eq(t, get(t, p.ReadUVarInt), ClientCodeQuery)
	q := queryPacket{id: get(t, p.ReadString)}
	ok(t, sqllex.ValidateQueryID(q.id))
	eq(t, get(t, p.ReadByte), 1)
	p.skip("s")
	eq(t, get(t, p.ReadString), q.id)
	p.skip("si")
	eq(t, get(t, p.ReadByte), 1)
	p.skip("sssuu")
	eq(t, get(t, p.ReadUVarInt), rev)
	p.skip("suu")
	if get(t, p.ReadBool) {
		_, _ = p.ReadRaw(24)
		p.skip("sb")
	}
	p.skip("uuu")
	q.settings = p.readSettings(t)
	p.skip("s")
	eq(t, get(t, p.ReadUVarInt), StageComplete)
	p.skip("u")
	q.sql, q.params = get(t, p.ReadString), p.readSettings(t)
	return q
}
func (p peer) data(t *testing.T, fr *chframe.FrameReader) (string, *nativeblock.Block) {
	eq(t, get(t, p.ReadUVarInt), ClientCodeData)
	name := get(t, p.ReadString)
	var b nativeblock.Block
	if fr == nil {
		ok(t, b.Decode(p.Reader, nativeblock.RevisionTCP))
	} else {
		ok(t, b.Decode(wire.NewReader(fr), nativeblock.RevisionTCP))
		eq(t, fr.Buffered(), 0)
	}
	return name, &b
}
func (p peer) sendBlock(t *testing.T, code uint64, b *nativeblock.Block, method chframe.Method, opts ...chframe.WriterOption) {
	p.w.WriteUVarInt(code)
	p.w.WriteString("")
	if method == 0 {
		ok(t, b.Encode(p.w, nativeblock.RevisionTCP))
	} else {
		ok(t, p.w.Flush())
		w := chframe.NewFrameWriter(method, append(opts, chframe.WithWriter(p.w))...)
		ok(t, b.EncodeTo(w, nativeblock.RevisionTCP))
		ok(t, w.Close())
	}
	ok(t, p.w.Flush())
}
func queryPeer(t *testing.T, raw net.Conn, fr *chframe.FrameReader) peer {
	p := newPeer(raw)
	p.readHello(t)
	p.hello(t, 3, ClientRevision, "")
	p.query(t, ClientRevision)
	name, b := p.data(t, fr)
	eq(t, name == "" && b.Rows == 0 && len(b.Columns) == 0, true)
	return p
}

func TestHandshakeJWTAndExceptions(t *testing.T) {
	for _, rev := range []uint64{MinRevision - 1, MinRevision, ClientRevision, 54583} {
		addr := mockServer(t, func(raw net.Conn) {
			p := newPeer(raw)
			n, db, u, pw := p.readHello(t)
			eq(t, n+"/"+db+"/"+u+"/"+pw, "u-test/local/alice/secret")
			p.hello(t, 3, rev, "qk")
			if rev >= MinRevision {
				p.ping(t)
			} else {
				p.awaitRetire(t)
			}
		})
		err := mockClient(t, Config{Addrs: []string{addr}, ClientName: "u-test", Database: "local", Username: "alice", Password: "secret", QuotaKey: "qk"}).Ping(t.Context())
		eq(t, rev < MinRevision && err != nil && strings.Contains(err.Error(), "unsupported server revision") || rev >= MinRevision && err == nil, true)
	}

	calls := 0
	serveJWT := func(want string) func(net.Conn) {
		return func(raw net.Conn) {
			p := newPeer(raw)
			_, _, u, pass := p.readHello(t)
			eq(t, u+"/"+pass, jwtAuthMarker+"/"+want)
			p.hello(t, 3, ClientRevision, "")
			p.ping(t)
		}
	}
	cJWT := get(t, func() (*Client, error) {
		return New(Config{Addrs: []string{mockServer(t, serveJWT("jwt-1"), serveJWT("jwt-2"))}, GetJWT: func(context.Context) (string, error) { calls++; return fmt.Sprintf("jwt-%d", calls), nil }})
	})
	defer cJWT.Close()
	ok(t, cJWT.Ping(t.Context()))
	ok(t, cJWT.Ping(t.Context()))
	eq(t, calls, 2)

	err := mockClient(t, Config{Addrs: []string{mockServer(t, func(raw net.Conn) { p := newPeer(raw); p.readHello(t); p.exception(t, 516, 60) })}}).Ping(t.Context())
	if ex, matched := errors.AsType[*Exception](err); !matched || ex.Code != 516 || len(ex.Nested) != 1 || ex.Nested[0].Code != 60 {
		t.Fatalf("nested exception = %v", err)
	}
	w := wire.NewWriter(nil)
	for range 64 {
		w.WriteInt32(60)
		w.WriteString("")
		w.WriteString("")
		w.WriteString("")
		w.WriteBool(true)
	}
	if err := readException(wire.NewReader(bytes.NewReader(w.Bytes()))); err == nil || !strings.Contains(err.Error(), "nesting") || !strings.Contains((&Exception{Code: 60}).Error(), "UNKNOWN_TABLE") {
		t.Fatalf("exception checks failed: %v", err)
	}
}

func TestQueryEncodingTraceValidationAndRoles(t *testing.T) {
	var trace TraceContext
	_, _ = hex.Decode(trace.TraceID[:], []byte("0102030405060708090a0b0c0d0e0f10"))
	_, _ = hex.Decode(trace.SpanID[:], []byte("1112131415161718"))
	trace.TraceState, trace.TraceFlags = "a=b", 3
	w := wire.NewWriter(nil)
	ClientInfo{InitialQueryID: "q", InitialAddress: "a", InitialTime: 1, ClientHostname: "h", ClientName: "n", QuotaKey: "k", Trace: trace}.encode(w, MinRevision)
	eq(t, strings.Contains(hex.EncodeToString(w.Bytes()), "0807060504030201100f0e0d0c0b0a091817161514131211"), true)
	for _, bad := range []string{"bad", "x=", "x=a=b", "UPPER=1", "x=y,x=z", "x=a\nb", strings.Repeat(",", 33)} {
		eq(t, validateTraceState(bad) != nil, true)
	}

	extBlk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "v", Column: &nativeblock.ColUInt8{Data: []uint8{17}}})
	addr := mockServer(t, func(raw net.Conn) {
		p, fr := newPeer(raw), chframe.NewFrameReader(raw)
		p.readHello(t)
		p.hello(t, 8, ClientRevision, "")
		expectCmd := func(s string) {
			eq(t, p.query(t, ClientRevision).sql, s)
			p.data(t, fr)
			p.send(t, ServerCodeEndOfStream)
		}
		expectCmd("SET ROLE `reader`")
		q := p.query(t, ClientRevision)
		eq(t, q.id == "id_42" && q.params[0] == (Setting{"n", `'\\N'`, SettingCustom}) && q.params[1] == (Setting{"s", `'quote \'\\n\\\\N'`, SettingCustom}), true)
		name, b := p.data(t, fr)
		eq(t, name == "ext" && b.Columns[0].Column.RowAny(0) == any(uint8(17)), true)
		p.data(t, fr)
		p.send(t, ServerCodeEndOfStream)
		p.ping(t)
		expectCmd("SET ROLE NONE")
		q2 := p.query(t, ClientRevision)
		eq(t, len(q2.settings) == 1 && q2.settings[0].Name == "input_format_read_datetime_number_as_raw_value", true)
		p.data(t, fr)
		p.send(t, ServerCodeEndOfStream)
		p.ping(t)
		expectCmd("SET ROLE DEFAULT")
		expectCmd("SET ROLE auditor")
		p.awaitRetire(t)
	})
	c := mockClient(t, Config{Addrs: []string{addr}, Compression: chframe.MethodLZ4})
	ok(t, c.Exec(t.Context(), QueryRequest{
		SQL: "SELECT {s:String}, {n:Nullable(String)}", QueryID: "id_42", Roles: []string{"reader"},
		Settings:       []Setting{{"important", "15", SettingImportant}},
		Params:         map[string]Param{"s": {chtype.MustParse("String"), "quote '\n\\N"}, "n": {chtype.MustParse("Nullable(String)"), nil}},
		ExternalTables: []ExternalTable{{Name: "ext", Block: extBlk}},
	}))
	ok(t, c.Exec(t.Context(), QueryRequest{SQL: "INSERT INTO t VALUES (1)", HasRoles: true}))
	ok(t, c.Exec(t.Context(), QueryRequest{SQL: "SET ROLE auditor"}))

	dummy := &Conn{server: ServerHello{EffectiveRevision: ClientRevision}}
	for _, req := range []QueryRequest{
		{}, {SQL: "SELECT 1; SELECT 2"}, {SQL: "SELECT 1", QueryID: "bad\nid"},
		{SQL: "SELECT 1", Settings: []Setting{{Name: "", Value: "x"}}}, {SQL: "SELECT 1", Settings: []Setting{{Name: "x", Flags: 8}}},
		{SQL: "SELECT 1", Params: map[string]Param{"?": {}}}, {SQL: "SELECT 1", ExternalTables: []ExternalTable{{Name: "x", Block: &nativeblock.Block{}}}},
		{SQL: "SELECT 1", Roles: []string{"bad role"}}, {SQL: "SELECT 1", Info: ClientInfo{QuotaKey: "bad\nkey"}},
	} {
		eq(t, c.writeQuery(wire.NewWriter(nil), dummy, req) != nil, true)
	}
}

func TestPacketsCompressionBatchCancelAndTLS(t *testing.T) {
	xor := func(dst, src []byte) ([]byte, error) {
		for _, v := range src {
			dst = append(dst, v^0x5a)
		}
		return dst, nil
	}
	zstd := chframe.WithZSTD(xor, func(dst, src []byte, _ int) ([]byte, error) { return xor(dst, src) })
	sampleBlk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "id", Column: &nativeblock.ColUInt64{}}, nativeblock.NamedColumn{Name: "text", Column: &nativeblock.ColString{}})

	for _, method := range []chframe.Method{chframe.MethodLZ4, chframe.MethodZSTD} {
		large := strings.Repeat("v0123456789", (2<<20)/11+9)
		addr := mockServer(t, func(raw net.Conn) {
			var capBuf bytes.Buffer
			fr := chframe.NewFrameReader(io.TeeReader(raw, &capBuf), zstd)
			p := queryPeer(t, raw, fr)
			p.send(t, ServerCodeProgress, 9, 8, 7, 6, 5, 1234, ServerCodeProfileInfo, 3, 4, 5, 1, 6, 0, ServerCodeTableColumns)
			p.w.WriteString("t")
			p.w.WriteString("v UInt64")
			ok(t, p.w.Flush())
			p.sendBlock(t, ServerCodeLog, testBlock(t, 121), 0)
			p.sendBlock(t, ServerCodeProfileEvents, testBlock(t, 122), 0)
			p.sendBlock(t, ServerCodeTotals, testBlock(t, 131), method, zstd)
			p.sendBlock(t, ServerCodeExtremes, testBlock(t, 111, 112), method, zstd)
			p.sendBlock(t, ServerCodeData, testBlock(t, 111), method, zstd)
			p.send(t, ServerCodeEndOfStream)
			p.ping(t)
			eq(t, p.query(t, ClientRevision).sql, "INSERT INTO t FORMAT Native")
			p.data(t, fr)
			p.sendBlock(t, ServerCodeData, sampleBlk, method, zstd)
			capBuf.Reset()
			_, b := p.data(t, fr)
			eq(t, b.Rows == 1 && b.Columns[1].Column.RowAny(0) == any(large), true)
			buf, frames := capBuf.Bytes(), 0
			for len(buf) > 0 {
				eq(t, chframe.Method(buf[16]), method)
				buf, frames = buf[16+int(binary.LittleEndian.Uint32(buf[17:21])):], frames+1
			}
			eq(t, frames >= 3, true)
			p.data(t, fr)
			p.send(t, ServerCodeEndOfStream)
		})
		c := mockClient(t, Config{Addrs: []string{addr}, Compression: method, ReaderOptions: []chframe.ReaderOption{zstd}, WriterOptions: []chframe.WriterOption{zstd}})
		seen := 0
		inc := func(*nativeblock.Block) { seen++ }
		rows := get(t, func() (*Rows, error) {
			return c.QueryRows(t.Context(), QueryRequest{
				SQL:      "SELECT v",
				Handlers: Handlers{OnProgress: func(p Progress) { eq(t, p.ElapsedNs, 1234); seen++ }, OnProfileInfo: func(p ProfileInfo) { eq(t, p.RowsBeforeLimit, 6); seen++ }, OnLogs: inc, OnProfileEvents: inc, OnTotals: inc, OnExtremes: inc},
			})
		})
		eq(t, rows.Next(t.Context()) && rows.Block().Columns[0].Column.RowAny(0) == any(uint64(111)) && !rows.Next(t.Context()), true)
		ok(t, rows.Err())
		eq(t, rows.Totals().Rows == 1 && rows.Extremes().Rows == 2 && seen == 6, true)

		b := get(t, func() (*Batch, error) { return c.PrepareBatch(t.Context(), QueryRequest{SQL: "INSERT INTO t"}) })
		ok(t, b.Column(0).AppendAny(uint64(0)))
		ok(t, b.Column(1).AppendAny(large))
		ok(t, b.Flush(t.Context()))
		ok(t, b.Send(t.Context()))
		ok(t, b.Abort())
	}

	for _, tc := range []struct{ pinned, exc bool }{{true, false}, {true, true}, {false, false}, {false, true}} {
		ready := make(chan struct{})
		addr := mockServer(t, func(raw net.Conn) {
			p := queryPeer(t, raw, nil)
			p.sendBlock(t, ServerCodeData, testBlock(t, 1), 0)
			close(ready)
			eq(t, get(t, p.ReadUVarInt), ClientCodeCancel)
			p.sendBlock(t, ServerCodeData, testBlock(t, 2), 0)
			if tc.exc {
				p.exception(t, 394)
			} else {
				p.send(t, ServerCodeEndOfStream)
			}
			p.ping(t)
			eq(t, p.query(t, ClientRevision).sql, "SELECT 2")
			p.data(t, nil)
			p.send(t, ServerCodeEndOfStream)
		})
		c := mockClient(t, Config{Addrs: []string{addr}, Pinned: tc.pinned})
		rows := get(t, func() (*Rows, error) { return c.QueryRows(t.Context(), QueryRequest{SQL: "SELECT 1"}) })
		eq(t, rows.Next(t.Context()), true)
		<-ready
		ok(t, rows.Close())
		ok(t, c.Exec(t.Context(), QueryRequest{SQL: "SELECT 2"}))
	}

	addrFail := mockServer(t, func(raw net.Conn) {
		p := queryPeer(t, raw, nil)
		p.sendBlock(t, ServerCodeData, sampleBlk, 0)
		eq(t, get(t, p.ReadUVarInt), ClientCodeCancel)
		p.awaitRetire(t)
	},
		func(raw net.Conn) { p := newPeer(raw); p.readHello(t); p.hello(t, 3, ClientRevision, ""); p.ping(t) })
	cFail := mockClient(t, Config{Addrs: []string{addrFail}})
	b := get(t, func() (*Batch, error) {
		return cFail.PrepareBatch(t.Context(), QueryRequest{SQL: "INSERT INTO t VALUES"})
	})
	ok(t, b.Abort())
	ok(t, cFail.Ping(t.Context()))

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ckom.test"}, DNSNames: []string{"ckom.test", "localhost"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	leaf, _ := x509.ParseCertificate(der)
	cert, roots := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, x509.NewCertPool()
	roots.AddCert(leaf)
	addrTLS := mockServer(t, func(raw net.Conn) {
		s := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert})
		ok(t, s.HandshakeContext(t.Context()))
		eq(t, s.ConnectionState().ServerName == "ckom.test" && len(s.ConnectionState().VerifiedChains) == 1, true)
		p := newPeer(s)
		p.readHello(t)
		p.hello(t, 3, ClientRevision, "")
		p.ping(t)
	})
	_, port, _ := net.SplitHostPort(addrTLS)
	ok(t, mockClient(t, Config{Addrs: []string{net.JoinHostPort("localhost", port)}, TLSConfig: &tls.Config{RootCAs: roots, ServerName: "ckom.test", Certificates: []tls.Certificate{cert}}}).Ping(t.Context()))
}
