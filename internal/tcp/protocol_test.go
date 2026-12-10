package tcp

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type peer struct {
	*wire.Reader
	w *wire.Writer
}

func newPeer(conn net.Conn) peer { return peer{wire.NewReader(conn), wire.NewWriter(conn)} }

func mockServer(t *testing.T, scripts ...func(net.Conn)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	mustOK(t, err)
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, serve := range scripts {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			func() {
				defer raw.Close()
				mustOK(t, raw.SetDeadline(time.Now().Add(8*time.Second)))
				serve(raw)
			}()
		}
	})
	t.Cleanup(func() { l.Close(); wg.Wait() })
	return l.Addr().String()
}

func mockClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	c, err := New(cfg)
	mustOK(t, err)
	t.Cleanup(func() { mustOK(t, c.Close()) })
	return c
}

func get[T any](t *testing.T, read func() (T, error)) T {
	t.Helper()
	v, err := read()
	mustOK(t, err)
	return v
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func (p peer) readHello(t *testing.T) (name, db, user, password string, major, minor uint64) {
	t.Helper()
	equal(t, get(t, p.ReadUVarInt), ClientCodeHello)
	name = get(t, p.ReadString)
	major, minor = get(t, p.ReadUVarInt), get(t, p.ReadUVarInt)
	equal(t, get(t, p.ReadUVarInt), ClientRevision)
	return name, get(t, p.ReadString), get(t, p.ReadString), get(t, p.ReadString), major, minor
}

func (p peer) hello(t *testing.T, revision uint64, quota string) {
	t.Helper()
	p.w.WriteUVarInt(ServerCodeHello)
	p.w.WriteString("TestHouse")
	p.w.WriteUVarInt(26)
	p.w.WriteUVarInt(3)
	p.w.WriteUVarInt(revision)
	if revision >= MinRevision {
		p.w.WriteString("UTC")
		p.w.WriteString("mock server")
		p.w.WriteUVarInt(76)
	}
	mustOK(t, p.w.Flush())
	if revision >= MinRevision {
		equal(t, get(t, p.ReadString), quota)
	}
}

func (p peer) ping(t *testing.T) {
	t.Helper()
	equal(t, get(t, p.ReadUVarInt), ClientCodePing)
	p.send(t, ServerCodePong)
}

func (p peer) send(t *testing.T, values ...uint64) {
	t.Helper()
	for _, v := range values {
		p.w.WriteUVarInt(v)
	}
	mustOK(t, p.w.Flush())
}

func (p peer) awaitRetire(t *testing.T) {
	t.Helper()
	if b, err := p.ReadByte(); err == nil {
		t.Fatalf("socket reused or sent an unexpected byte %#x", b)
	} else if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		t.Fatalf("connection did not retire: %v", err)
	}
}

func (p peer) exception(t *testing.T, codes ...int32) {
	t.Helper()
	p.w.WriteUVarInt(ServerCodeException)
	for i, code := range codes {
		p.w.WriteInt32(code)
		p.w.WriteString("DB::Exception")
		p.w.WriteString(fmt.Sprintf("problem %d", code))
		p.w.WriteString(fmt.Sprintf("stack %d", code))
		p.w.WriteBool(i+1 < len(codes))
	}
	mustOK(t, p.w.Flush())
}

func TestHandshake(t *testing.T) {
	for _, rev := range []uint64{MinRevision - 1, MinRevision, ClientRevision, 54583} {
		t.Run(fmt.Sprint(rev), func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				name, db, user, pass, major, minor := p.readHello(t)
				equal(t, name, "unit-test")
				equal(t, db, "local")
				equal(t, user, "alice")
				equal(t, pass, "secret")
				equal(t, major, 1)
				equal(t, minor, 2)
				p.hello(t, rev, "hello-quota")
				if rev >= MinRevision {
					p.ping(t)
				} else {
					p.awaitRetire(t)
				}
			})
			client := mockClient(t, Config{Addrs: []string{addr}, ClientName: "unit-test", Database: "local", Username: "alice",
				Password: "secret", Major: 1, Minor: 2, QuotaKey: "hello-quota"})
			lease, err := client.pool.Acquire(t.Context())
			if rev < MinRevision {
				if err == nil || !strings.Contains(err.Error(), "unsupported server revision 54458") {
					t.Fatalf("old revision: %v", err)
				}
				return
			}
			mustOK(t, err)
			defer lease.Release()
			conn := lease.Conn().(*Conn)
			equal(t, conn.ServerInfo(), ServerHello{
				Name: "TestHouse", Timezone: "UTC", DisplayName: "mock server", Major: 26, Minor: 3, Patch: 76,
				Revision: rev, EffectiveRevision: min(ClientRevision, rev),
			})
			mustOK(t, conn.Ping(t.Context()))
		})
	}
}

func TestHandshakeFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(*testing.T, peer)
		want string
	}{
		{"exception", func(t *testing.T, p peer) { p.exception(t, 516, 60, 62) }, "516"},
		{"unexpected", func(t *testing.T, p peer) { p.send(t, 300) }, "unexpected server packet 300"},
		{"truncated", func(t *testing.T, p peer) { p.send(t, ServerCodeHello, 5) }, "EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				tc.send(t, p)
			})
			c := mockClient(t, Config{Addrs: []string{addr}})
			err := c.Ping(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("handshake error = %v, want %q", err, tc.want)
			}
			if tc.name == "exception" {
				ex, ok := errors.AsType[*Exception](err)
				equal(t, ok, true)
				equal(t, ex.Code, 516)
				equal(t, ex.Stack, "stack 516")
				equal(t, ex.Nested[0].Code, 60)
				equal(t, ex.Nested[0].Nested[0].Message, "problem 62")
			}
		})
	}
}

func TestJWT(t *testing.T) {
	for _, dynamic := range []bool{false, true} {
		t.Run(fmt.Sprint(dynamic), func(t *testing.T) {
			script := func(token string) func(net.Conn) {
				return func(raw net.Conn) {
					p := newPeer(raw)
					_, _, user, pass, _, _ := p.readHello(t)
					equal(t, user, " JWT AUTHENTICATION ")
					equal(t, pass, token)
					p.hello(t, ClientRevision, "")
					p.ping(t)
				}
			}
			var calls int
			scripts := []func(net.Conn){script("jwt-1"), script("jwt-1")}
			cfg := Config{JWT: "jwt-1"}
			if dynamic {
				scripts[1] = script("jwt-2")
				cfg.GetJWT = func(ctx context.Context) (string, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Error("JWT provider lacks a handshake deadline")
					}
					calls++
					return fmt.Sprintf("jwt-%d", calls), ctx.Err()
				}
			}
			cfg.Addrs = []string{mockServer(t, scripts...)}
			c, err := New(cfg) // No idle pool: each Ping handshakes.
			mustOK(t, err)
			defer c.Close()
			mustOK(t, c.Ping(t.Context()))
			mustOK(t, c.Ping(t.Context()))
			equal(t, calls == 2, dynamic)
		})
	}
}

func TestClientInfoBytes(t *testing.T) {
	trace, err := ParseTraceContext("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-03", "a=b")
	mustOK(t, err)
	info := ClientInfo{
		InitialUser: "u", InitialQueryID: "q", InitialAddress: "a", InitialTime: 0x0102030405060708,
		OSUser: "o", ClientHostname: "h", ClientName: "n", Major: 130, Minor: 3, Patch: 7, QuotaKey: "k",
		DistributedDepth: 2, Trace: trace, CollaborateWithInitiator: true,
		CountParticipatingReplicas: 129, NumberOfCurrentReplica: 4,
	}
	w := wire.NewWriter(nil)
	info.encode(w, MinRevision)
	got := hex.EncodeToString(w.Bytes())
	equal(t, got, "01017501710161080706050403020101016f0168016e820103bba903016b0207010807060504030201100f0e0d0c0b0a09181716151413121103613d620301810104")
}

func TestTraceContext(t *testing.T) {
	good := "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-03"
	for _, pair := range [][2]string{
		{"", ""}, {good, "tenant@sys=value, other=x y"}, {"01" + good[2:] + "-extension", ""},
	} {
		_, err := ParseTraceContext(pair[0], pair[1])
		mustOK(t, err)
	}
	for _, pair := range [][2]string{
		{"", "x=y"}, {"ff" + good[2:], ""}, {good + "-ext", ""}, {"01" + good[2:] + "bad", ""},
		{strings.ToUpper(good), ""}, {"00-" + strings.Repeat("0", 32) + good[35:], ""},
		{good[:36] + strings.Repeat("0", 16) + good[52:], ""},
		{good, "x=y,x=z"}, {good, "bad"}, {good, "x="}, {good, "x=a=b"}, {good, "UPPER=y"},
		{good, "x=bad\n"}, {good, "x=" + strings.Repeat("a", 512)}, {good, strings.Repeat(",", 33)},
	} {
		if _, err := ParseTraceContext(pair[0], pair[1]); err == nil {
			t.Errorf("accepted (%q, %q)", pair[0], pair[1])
		}
	}
}

type queryPacket struct {
	id, sql, secret string
	flags           uint64
	settings        []Setting
	params          []Setting
}

func (p peer) query(t *testing.T, rev uint64) queryPacket {
	t.Helper()
	equal(t, get(t, p.ReadUVarInt), ClientCodeQuery)
	q := queryPacket{id: get(t, p.ReadString)}
	mustOK(t, sqllex.ValidateQueryID(q.id))
	equal(t, get(t, p.ReadByte), 1)
	get(t, p.ReadString)
	equal(t, get(t, p.ReadString), q.id)
	get(t, p.ReadString)
	get(t, p.ReadInt64)
	equal(t, get(t, p.ReadByte), 1)
	for range 3 {
		get(t, p.ReadString)
	}
	get(t, p.ReadUVarInt)
	get(t, p.ReadUVarInt)
	equal(t, get(t, p.ReadUVarInt), rev)
	get(t, p.ReadString)
	get(t, p.ReadUVarInt)
	get(t, p.ReadUVarInt)
	if get(t, p.ReadBool) {
		get(t, func() ([]byte, error) { return p.ReadRaw(24) })
		get(t, p.ReadString)
		get(t, p.ReadByte)
	}
	for range 3 {
		get(t, p.ReadUVarInt)
	}
	q.settings = p.settings(t)
	q.secret = get(t, p.ReadString)
	equal(t, get(t, p.ReadUVarInt), StageComplete)
	q.flags = get(t, p.ReadUVarInt)
	q.sql = get(t, p.ReadString)
	q.params = p.settings(t)
	return q
}

func (p peer) settings(t *testing.T) []Setting {
	t.Helper()
	var out []Setting
	for {
		name := get(t, p.ReadString)
		if name == "" {
			return out
		}
		flags := get(t, p.ReadUVarInt)
		out = append(out, Setting{Name: name, Flags: flags, Value: get(t, p.ReadString)})
	}
}

func (p peer) data(t *testing.T, decoder *chframe.FrameReader) (string, *nativeblock.Block) {
	t.Helper()
	equal(t, get(t, p.ReadUVarInt), ClientCodeData)
	name := get(t, p.ReadString)
	var block nativeblock.Block
	if decoder == nil {
		mustOK(t, block.Decode(p.Reader, nativeblock.RevisionTCP))
	} else {
		mustOK(t, block.DecodeFramed(decoder, nativeblock.RevisionTCP))
		equal(t, decoder.Buffered(), 0)
	}
	return name, &block
}

func (p peer) delimiter(t *testing.T, decoder *chframe.FrameReader) {
	t.Helper()
	name, block := p.data(t, decoder)
	equal(t, name, "")
	equal(t, block.Rows, 0)
	equal(t, len(block.Columns), 0)
}

func TestQueryEncoding(t *testing.T) {
	req := QueryRequest{
		SQL: "SELECT {s:String}, {n:Nullable(String)}", QueryID: "id_42", InterserverSecret: "interserver",
		Settings: []Setting{{"important", "15", SettingImportant}, {"custom", "'`hi`'", SettingCustom}, {"obsolete", "0", SettingObsolete}},
		Params: map[string]Param{
			"s": {chtype.MustParse("String"), "quote '\n\\N"},
			"n": {chtype.MustParse("Nullable(String)"), nil},
		},
	}
	col := &nativeblock.ColUInt8{}
	mustOK(t, col.AppendAny(uint8(17)))
	block, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "v", Column: col})
	mustOK(t, err)
	req.ExternalTables = []ExternalTable{{Name: "external", Block: block}}
	addr := mockServer(t, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, MinRevision, "")
		packet := p.query(t, MinRevision)
		equal(t, packet.id, req.QueryID)
		equal(t, packet.sql, req.SQL)
		equal(t, packet.secret, req.InterserverSecret)
		equal(t, packet.flags, 1)
		for i, s := range req.Settings {
			equal(t, packet.settings[i], s)
		}
		equal(t, len(packet.params), 2)
		equal(t, packet.params[0], Setting{"n", `'\\N'`, 2})
		equal(t, packet.params[1], Setting{"s", `'quote \'\\n\\\\N'`, 2})
		fr := chframe.NewFrameReader(raw)
		name, block := p.data(t, fr)
		equal(t, name, "external")
		equal(t, block.Columns[0].Column.RowAny(0), any(uint8(17)))
		p.delimiter(t, fr)
		p.send(t, ServerCodeEndOfStream)
		p.ping(t) // Idle health check.
		p.ping(t) // Explicit Ping.
	})
	c := mockClient(t, Config{Addrs: []string{addr}, Compression: chframe.MethodLZ4})
	mustOK(t, c.Exec(t.Context(), req))
	mustOK(t, c.Ping(t.Context()))
}

func TestQueryEncodingBinaryBody(t *testing.T) {
	const sql = "/* payload */ insert INTO t FORMAT Values"
	req := QueryRequest{SQL: "  " + sql + ";  ", Body: "(1,'\xff\xfe\x80')"}
	addr := mockServer(t, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, MinRevision, "")
		equal(t, p.query(t, MinRevision).sql, sql+"\n"+req.Body)
		p.delimiter(t, nil)
		p.send(t, ServerCodeEndOfStream)
	})
	c := mockClient(t, Config{Addrs: []string{addr}})
	mustOK(t, c.Exec(t.Context(), req))
}

func TestEncodeQueryBoundaries(t *testing.T) {
	c := &Client{}
	conn := &Conn{server: ServerHello{EffectiveRevision: ClientRevision}}
	for _, test := range []struct{ name, sql, body, want string }{
		{"comment only", "-- no statement", "", "SQL statement is empty"},
		{"multiple statements", "SELECT 1; SELECT 2", "", "multiple statements"},
		{"multiple insert headers", "INSERT INTO t FORMAT Values; SELECT 1", "(1)", "multiple statements"},
		{"non-insert", "SELECT 1", "2", "requires an INSERT"},
		{"non-insert binary", "SELECT 1", "\xff", "requires an INSERT"},
		{"partial keyword", "/* leading */ INSERT_EXTRA INTO t", "(1)", "requires an INSERT"},
		{"quoted keyword", "`INSERT` INTO t", "(1)", "requires an INSERT"},
		{"NUL in body", "INSERT INTO t FORMAT Values", "(1, '\x00')", "contains a NUL byte"},
	} {
		t.Run(test.name, func(t *testing.T) {
			packet, err := encodeQuery(c, conn, QueryRequest{SQL: test.sql, Body: test.body, Info: ClientInfo{InitialAddress: "test"}})
			if len(packet) != 0 || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %d encoded bytes, error %v, want error containing %q", len(packet), err, test.want)
			}
		})
	}
}

func TestEncodeValidation(t *testing.T) {
	c := &Client{cfg: Config{}}
	conn := &Conn{server: ServerHello{EffectiveRevision: ClientRevision}}
	for _, req := range []QueryRequest{
		{}, {SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, QueryID: "bad\nid"}, {SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test", Trace: TraceContext{TraceFlags: 1}}},
		{SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, Settings: []Setting{{Name: "", Value: "x"}}},
		{SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, Settings: []Setting{{Name: "x", Flags: 8}}},
		{SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, Params: map[string]Param{"?": {}}},
		{SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, Params: map[string]Param{"x": {chtype.MustParse("Int64"), nil}}},
		{SQL: "SELECT 1", Info: ClientInfo{InitialAddress: "test"}, ExternalTables: []ExternalTable{{Name: "x", Block: &nativeblock.Block{}}}},
		{SQL: "SELECT '\x00'"},
		{SQL: "SELECT '\xff'"},
		{SQL: "SELECT 1", Info: ClientInfo{QuotaKey: "bad\nkey"}},
		{SQL: "SELECT 1", Info: ClientInfo{ClientName: "bad\xffname"}},
		{SQL: "SELECT 1", Roles: []string{"bad role"}},
		{SQL: "SELECT 1", Roles: []string{"bad\nrole"}},
		{SQL: "SELECT 1", Roles: []string{"bad\xffrole"}},
	} {
		if _, err := encodeQuery(c, conn, req); err == nil {
			t.Errorf("accepted invalid request %#v", req)
		}
	}
	if _, err := New(Config{Compression: 0x42}); err == nil {
		t.Fatal("accepted unsupported compression")
	}
	if _, err := New(Config{}); err == nil {
		t.Fatal("accepted empty endpoint list")
	}
	for _, cfg := range []Config{
		{Addrs: []string{"db:9000"}, ClientName: "bad\rname"},
		{Addrs: []string{"db:9000"}, QuotaKey: "bad\xffkey"},
	} {
		if _, err := New(cfg); err == nil {
			t.Fatalf("accepted invalid client metadata: %#v", cfg)
		}
	}
}

func TestMalformedException(t *testing.T) {
	w := wire.NewWriter(nil)
	for range 64 {
		w.WriteInt32(60)
		w.WriteString("")
		w.WriteString("")
		w.WriteString("")
		w.WriteBool(true)
	}
	if err := readException(wire.NewReader(bytes.NewReader(w.Bytes()))); !strings.Contains(err.Error(), "nesting") {
		t.Fatal(err)
	}
	if err := readException(wire.NewReader(bytes.NewReader([]byte{60}))); !strings.Contains(err.Error(), "malformed") {
		t.Fatal(err)
	}
	if got := (&Exception{Code: 60}).Error(); !strings.Contains(got, "UNKNOWN_TABLE") {
		t.Fatal(got)
	}
}

func TestJWTProviderFailure(t *testing.T) {
	tokenErr := errors.New("token unavailable")
	for _, want := range []error{nil, tokenErr} {
		addr := mockServer(t, func(raw net.Conn) {
			newPeer(raw).awaitRetire(t)
		})
		c := mockClient(t, Config{
			Addrs:  []string{addr},
			GetJWT: func(context.Context) (string, error) { return "", want },
		})
		err := c.Ping(t.Context())
		if want == nil {
			if err == nil || !strings.Contains(err.Error(), "empty JWT") {
				t.Fatalf("empty JWT error: %v", err)
			}
		} else if !errors.Is(err, want) {
			t.Fatalf("provider error: %v", err)
		}
	}
}

func TestLocalValidationKeepsSocket(t *testing.T) {
	addr := mockServer(t, func(raw net.Conn) {
		p := newPeer(raw)
		p.readHello(t)
		p.hello(t, ClientRevision, "")
		p.ping(t)
		p.ping(t)
		p.ping(t)
	})
	c := mockClient(t, Config{Addrs: []string{addr}})
	if err := c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1", QueryID: "bad/ID"}); err == nil {
		t.Fatal("invalid query ID accepted")
	}
	if err := c.Exec(t.Context(), QueryRequest{SQL: "SELECT 1", Roles: []string{"invalid role"}}); err == nil {
		t.Fatal("invalid role accepted")
	}
	mustOK(t, c.Ping(t.Context()))
}

func encodeQuery(c *Client, conn *Conn, req QueryRequest) ([]byte, error) {
	w := wire.NewWriter(nil)
	if err := c.writeQuery(w, conn, req); err != nil {
		return nil, err
	}
	return w.Bytes(), nil
}

func (p peer) helloVersion(t *testing.T, major, minor, revision uint64) {
	t.Helper()
	p.w.WriteUVarInt(ServerCodeHello)
	p.w.WriteString("TestHouse")
	p.w.WriteUVarInt(major)
	p.w.WriteUVarInt(minor)
	p.w.WriteUVarInt(revision)
	if revision >= MinRevision {
		p.w.WriteString("UTC")
		p.w.WriteString("mock server")
		p.w.WriteUVarInt(1)
	}
	mustOK(t, p.w.Flush())
	if revision >= MinRevision {
		get(t, p.ReadString)
	}
}

func TestInsertRawDateTimeTicksCompatibility(t *testing.T) {
	const rawSetting = "input_format_read_datetime_number_as_raw_value"
	cases := []struct {
		name     string
		major    uint64
		minor    uint64
		req      QueryRequest
		wantName bool
		wantVal  string
	}{
		{
			name:     "below_26_8_insert",
			major:    26,
			minor:    3,
			req:      QueryRequest{SQL: "INSERT INTO t VALUES", Body: "(1)"},
			wantName: false,
		},
		{
			name:     "26_8_insert_injects",
			major:    26,
			minor:    8,
			req:      QueryRequest{SQL: "INSERT INTO t VALUES", Body: "(1)"},
			wantName: true,
			wantVal:  "1",
		},
		{
			name:     "26_11_insert_injects",
			major:    26,
			minor:    11,
			req:      QueryRequest{SQL: "/* note */ INSERT INTO t FORMAT Values", Body: "(1)"},
			wantName: true,
			wantVal:  "1",
		},
		{
			name:     "27_0_insert_injects",
			major:    27,
			minor:    0,
			req:      QueryRequest{SQL: "INSERT INTO t FORMAT Native"},
			wantName: true,
			wantVal:  "1",
		},
		{
			name:  "26_11_insert_respects_caller_override",
			major: 26,
			minor: 11,
			req: QueryRequest{
				SQL:      "INSERT INTO t VALUES",
				Body:     "(1)",
				Settings: []Setting{{Name: rawSetting, Value: "0"}},
			},
			wantName: true,
			wantVal:  "0",
		},
		{
			name:     "26_11_select_untouched",
			major:    26,
			minor:    11,
			req:      QueryRequest{SQL: "SELECT 1"},
			wantName: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSettings []Setting
			addr := mockServer(t, func(raw net.Conn) {
				p := newPeer(raw)
				p.readHello(t)
				p.helloVersion(t, tc.major, tc.minor, ClientRevision)
				packet := p.query(t, ClientRevision)
				gotSettings = packet.settings
				p.delimiter(t, nil)
				p.send(t, ServerCodeEndOfStream)
			})
			c := mockClient(t, Config{Addrs: []string{addr}})
			mustOK(t, c.Exec(t.Context(), tc.req))

			var matches []Setting
			for _, s := range gotSettings {
				if s.Name == rawSetting {
					matches = append(matches, s)
				}
			}
			if tc.wantName {
				if len(matches) != 1 || matches[0].Value != tc.wantVal {
					t.Fatalf("settings[%q] = %+v, want single value %q (all=%+v)", rawSetting, matches, tc.wantVal, gotSettings)
				}
			} else if len(matches) != 0 {
				t.Fatalf("unexpected setting %+v in %+v", matches, gotSettings)
			}
		})
	}
}
