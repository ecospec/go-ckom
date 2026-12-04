package ckom_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/cityhash"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

func round2Await[T any](t *testing.T, ch <-chan T, event string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", event)
		var zero T
		return zero
	}
}

func round2NotSent(t *testing.T, err error) {
	t.Helper()
	if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
		t.Errorf("want client validation before sending, got %v", err)
	}
}

func TestRedTeamRound2InsertValidation(t *testing.T) {
	record := ckom.NewRecordingTransport(nil)
	client := redOpen(t, ckom.Config{Transport: record, Protocol: ckom.ProtocolNative})
	builder := ckom.NewTableBuilder("round2_insert", ckom.Memory{})
	value := ckom.AddColumn(builder, ckom.Column("value", ckom.String()))
	table := builder.Build()
	ctx := t.Context()
	const marker = "{\x00orm_param1:Int32}"
	for _, tc := range []struct {
		name, sql string
	}{
		{"invalid UTF-8", "SELECT '\xff'"},
		{"multiple statements", "SELECT 1; SELECT 2"},
		{"authored marker", "SELECT " + marker},
		{"marker in literal", "SELECT '" + marker + "'"},
		{"marker in comment", "SELECT 1 /* " + marker + " */"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.ExecRaw(ctx, tc.sql)
			round2NotSent(t, err)
			round2NotSent(t, client.ExecFragment(ctx, cksql.Raw(tc.sql)))
		})
	}
	for _, tc := range []struct{ name, before, after string }{
		{"quoted parameter", "'", "'"},
		{"commented parameter", "/* ", " */ 'value'"},
		{"invalid UTF-8", "'\xff' /* ", " */"},
		{"second statement", "", "; SELECT 'extra'"},
	} {
		t.Run("insert select "+tc.name, func(t *testing.T) {
			expr := ckom.RawExpr(cksql.Build(tc.before, ckom.Param(ckom.String(), "value"), tc.after), ckom.String())
			round2NotSent(t, ckom.InsertFromSelect(table, ckom.Select(expr), value).Exec(ctx, client))
		})
	}
	t.Run("JSON invalid UTF-8", func(t *testing.T) {
		round2NotSent(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{{"value": "\xff"}}))
	})
	t.Run("JSON stream invalid UTF-8", func(t *testing.T) {
		stream := func(yield func(map[string]any, error) bool) {
			yield(map[string]any{"value": "\xff"}, nil)
		}
		round2NotSent(t, ckom.InsertJSONEachRowStream(ctx, client, table, stream))
	})
	t.Run("Select builder marker", func(t *testing.T) {
		_, err := ckom.Select(ckom.RawExpr(cksql.Raw("'"+marker+"'"), ckom.String())).ToSQL()
		round2NotSent(t, err)
	})
	if n := len(record.Requests()); n != 0 {
		t.Fatalf("%d invalid requests reached transport", n)
	}

	t.Run("Values data and settings", func(t *testing.T) {
		const setting = "input_format_values_interpret_expressions"
		const deduce = "input_format_values_deduce_templates_of_expressions"
		const data = "one'); SELECT 'two\xff"
		b := ckom.Insert(table).Values(ckom.Value(value, data)).Settings(ckom.SettingKV(setting, 1), ckom.SettingKV(deduce, 1))
		redOK(t, b.Exec(ctx, client.WithSettings(ckom.Settings{setting: 1, deduce: 1}), ckom.WithExecSettings(ckom.Settings{setting: 1, deduce: 1})))
		req := record.Requests()[0]
		if req.SQL != "INSERT INTO `round2_insert` (`value`) FORMAT Values" ||
			req.Body != "('one\\'); SELECT \\'two\xff')" || req.Settings[setting] != "0" || req.Settings[deduce] != "0" {
			t.Errorf("Values SQL = %q, body = %q, %s = %v, %s = %v", req.SQL, req.Body, setting, req.Settings[setting], deduce, req.Settings[deduce])
		}
	})
	t.Run("insert select genuine parameter", func(t *testing.T) {
		redOK(t, ckom.InsertFromSelect(table, ckom.Select(ckom.Param(ckom.String(), "value")), value).Exec(ctx, client))
		req := record.Requests()[1]
		if req.Body != "" || strings.ContainsRune(req.SQL, 0) || !strings.Contains(req.SQL, "{orm_param1:String}") || req.Params["orm_param1"] != "value" {
			t.Errorf("insert select SQL = %q, body = %q, params = %#v", req.SQL, req.Body, req.Params)
		}
	})
	t.Run("JSON source data", func(t *testing.T) {
		redOK(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{{"value": "line\n; SELECT 2"}}))
		req := record.Requests()[2]
		if req.SQL != "INSERT INTO `round2_insert` FORMAT JSONEachRow" || req.Body != "{\"value\":\"line\\n; SELECT 2\"}\n" {
			t.Errorf("JSON SQL = %q, body = %q", req.SQL, req.Body)
		}
	})
}

func TestRedTeamRound2NativeBodyBoundary(t *testing.T) {
	listener := redTCPListener(t, "127.0.0.1:0")
	seen := make(chan string, 8)
	redServeTCP(t, listener, func(conn *net.TCPConn, r *bufio.Reader) {
		redServeNative(conn, r, func(sql string) bool {
			seen <- sql
			_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
			return err == nil
		}, func() bool { return true })
	})
	c, err := tcp.New(tcp.Config{Addrs: []string{listener.Addr().String()}, MaxOpenConns: 1, MaxIdleConns: 1})
	redOK(t, err)
	t.Cleanup(func() { redOK(t, c.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	binaryValues := tcp.QueryRequest{SQL: "INSERT INTO fixture FORMAT Values", Body: "('a; b\xff')"}
	redOK(t, c.Exec(ctx, binaryValues))
	if got := round2Await(t, seen, "Values packet"); got != binaryValues.SQL+"\n"+binaryValues.Body {
		t.Errorf("wire SQL = %q, want binary Values data", got)
	}
	for _, tc := range []struct{ name, sql, body string }{
		{"invalid UTF-8 header", "INSERT INTO fixt\xffure FORMAT Values", "(1)"},
		{"NUL in body", "INSERT INTO fixture FORMAT Values", "('\x00')"},
		{"multiple statements in header", "SELECT 1; SELECT 2", "(1)"},
		{"statement in non-data body", "SELECT 1;", "SELECT 2"},
		{"invalid UTF-8 in non-data body", "SELECT", "'\xff'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Exec(ctx, tcp.QueryRequest{SQL: tc.sql, Body: tc.body})
			if err == nil {
				t.Error("accepted invalid SQL with a body")
			}
			select {
			case got := <-seen:
				t.Errorf("invalid query reached the wire: %q", got)
			default:
			}
		})
	}
	redOK(t, c.Exec(ctx, tcp.QueryRequest{SQL: "SELECT 1"}))
	if got := round2Await(t, seen, "following query"); got != "SELECT 1" {
		t.Errorf("following query = %q", got)
	}
}

func TestRedTeamRound2EnumEscapes(t *testing.T) {
	for _, kind := range []string{"Enum8", "Enum16"} {
		t.Run(kind, func(t *testing.T) {
			want := []chtype.EnumMember{{Name: "a'b", Value: 1}, {Name: `\N`, Value: 2}, {Name: `\`, Value: 3}, {Name: "N", Value: 4}}
			for _, spelling := range []string{`('a\'b'=1, '\\N'=2, '\\'=3, 'N'=4)`, `('a''b'=1, '\N'=2, '\\'=3, 'N'=4)`} {
				typ, err := chtype.Parse(kind + spelling)
				redOK(t, err)
				if got := typ.EnumMembers(); !slices.Equal(got, want) {
					t.Errorf("labels = %#v, want %#v", got, want)
				}
				reparsed, err := chtype.Parse(typ.String())
				redOK(t, err)
				if !reparsed.Equal(typ) {
					t.Errorf("canonical type did not round-trip: %s", typ)
				}
			}
			for _, invalid := range []string{`('tail\'=1)`, `('\N'=1, '\\N'=2)`, "('\xff'=1)"} {
				if _, err := chtype.Parse(kind + invalid); err == nil {
					t.Errorf("accepted invalid enum %q", kind+invalid)
				}
			}
		})
	}
}

func TestRedTeamRound2LZ4FrameExpansion(t *testing.T) {
	const chunk = 1 << 18
	data := bytes.Repeat([]byte("a"), 2*chunk)
	data = append(data, bytes.Repeat([]byte("b"), chunk)...)
	encoded, err := chframe.NewFrameWriter(chframe.MethodLZ4, chframe.WithMaxChunkSize(chunk)).Compress(data)
	redOK(t, err)
	size := int(binary.LittleEndian.Uint32(encoded[17:21])) - chframe.SubHeaderSize
	bound := 255*size + 256
	if encoded[16] != byte(chframe.MethodLZ4) || bound < chunk || bound > 2*chunk {
		t.Fatalf("fixture did not approach the LZ4 expansion bound: payload=%d, bound=%d", size, bound)
	}
	got, err := io.ReadAll(chframe.NewFrameReader(bytes.NewReader(encoded)))
	redOK(t, err)
	if !bytes.Equal(got, data) {
		t.Fatalf("multi-chunk round trip returned %d incorrect bytes", len(got))
	}

	for _, delta := range []int{0, 1} {
		t.Run(fmt.Sprintf("bound+%d", delta), func(t *testing.T) {
			mutated := bytes.Clone(encoded)
			second := mutated[chframe.HeaderSize+size:]
			secondSize := int(binary.LittleEndian.Uint32(second[17:21])) + chframe.ChecksumSize
			binary.LittleEndian.PutUint32(second[21:25], uint32(bound+delta))
			hash := cityhash.CH128(second[chframe.ChecksumSize:secondSize])
			binary.LittleEndian.PutUint64(second[:8], hash.Low)
			binary.LittleEndian.PutUint64(second[8:16], hash.High)
			r := chframe.NewFrameReader(bytes.NewReader(mutated))
			frame, err := r.ReadFrame()
			redOK(t, err)
			if !bytes.Equal(frame, data[:chunk]) {
				t.Fatal("first frame changed")
			}
			frame, err = r.ReadFrame()
			if len(frame) != 0 || !errors.Is(err, chframe.ErrInvalidFrameHeader) || errors.Is(err, chframe.ErrSizeLimitExceeded) != (delta == 1) {
				t.Errorf("second frame = %d bytes, %v, expected invalid header at bound+%d", len(frame), err, delta)
			}
		})
	}
}

type round2HTTP func(*http.Request) (*http.Response, error)

func (rt round2HTTP) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

type round2Body struct {
	io.Reader
	closed bool
}

func (b *round2Body) Close() error { b.closed = true; return nil }

func TestRedTeamRound2HTTPResponseCaps(t *testing.T) {
	const commandLimit, lineLimit = 16 << 20, 64 << 20
	for _, kind := range []string{"command", "endpoint", "JSONEachRow"} {
		for _, delta := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/limit+%d", kind, delta), func(t *testing.T) {
				size := commandLimit + delta
				var content io.Reader
				if kind == "command" || kind == "endpoint" {
					content = strings.NewReader(strings.Repeat("x", size))
				} else {
					size = lineLimit + delta
					const prefix, suffix = `{"value":"`, "\"}\n"
					content = io.MultiReader(strings.NewReader("{\"first\":1}\n"+prefix),
						strings.NewReader(strings.Repeat("x", size-len(prefix)-len(suffix)+1)), strings.NewReader(suffix))
				}
				body := &round2Body{Reader: content}
				tr, err := httpch.New(httpch.Config{Host: "http://fixture", RoundTripper: round2HTTP(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
				})})
				redOK(t, err)
				t.Cleanup(func() { redOK(t, tr.Close()) })
				req := httpch.QueryRequest{SQL: "SELECT 1"}
				switch kind {
				case "command":
					res, err := tr.Command(t.Context(), httpch.CommandRequest{QueryRequest: req})
					if delta == 0 {
						redOK(t, err)
						if len(res.Body) != size {
							t.Errorf("command returned %d bytes, want %d", len(res.Body), size)
						}
					} else {
						round2HTTPLimit(t, err, commandLimit)
						if res != nil {
							t.Error("oversized command returned a partial result")
						}
					}
				case "endpoint":
					res, err := tr.Endpoint(t.Context(), httpch.EndpointRequest{Path: "/ping"})
					if delta == 0 {
						redOK(t, err)
						if len(res.Body) != size {
							t.Errorf("endpoint returned %d bytes, want %d", len(res.Body), size)
						}
					} else {
						round2HTTPLimit(t, err, commandLimit)
						if res != nil {
							t.Error("oversized endpoint returned a partial result")
						}
					}
				default:
					rows, err := tr.QueryJSONEachRow(t.Context(), req)
					redOK(t, err)
					t.Cleanup(func() { redOK(t, rows.Close()) })
					if !rows.Next() || string(rows.Row()) != `{"first":1}` {
						t.Fatalf("small first row was lost: %v", rows.Err())
					}
					if delta == 0 {
						if !rows.Next() || len(rows.Row()) != size || rows.Next() || rows.Err() != nil || rows.DeliveredRows() != 2 {
							t.Errorf("exact-limit JSON row failed: delivered=%d, err=%v", rows.DeliveredRows(), rows.Err())
						}
					} else {
						if rows.Next() || rows.DeliveredRows() != 1 {
							t.Error("oversized JSON row was delivered")
						}
						round2HTTPLimit(t, rows.Err(), lineLimit)
					}
				}
				if !body.closed {
					t.Error("response body was left open")
				}
			})
		}
	}
}

func round2HTTPLimit(t *testing.T, err error, cap int) {
	t.Helper()
	if e, ok := errors.AsType[*httpch.Error](err); !ok || e.Kind != httpch.KindDecode ||
		e.ExecutionState != httpch.StateRejected || !strings.Contains(e.Message, fmt.Sprint(cap)) {
		t.Errorf("want rejected decode error for %d-byte cap, got %v", cap, err)
	}
}

type round2ReadConn struct {
	net.Conn
	armed *atomic.Bool
	read  chan struct{}
}

func (c round2ReadConn) Read(p []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		close(c.read)
	}
	return c.Conn.Read(p)
}

func TestRedTeamRound2NativeRowsCloseInterruptsNext(t *testing.T) {
	listener := redTCPListener(t, "127.0.0.1:0")
	cancelPacket, release := make(chan byte, 1), make(chan struct{})
	defer close(release)
	redServeTCP(t, listener, func(conn *net.TCPConn, r *bufio.Reader) {
		redServeNative(conn, r, func(sql string) bool {
			if sql != "SELECT 1 AS stalled" {
				return redNativeData(conn) == nil
			}
			if _, err := conn.Write(append([]byte{tcp.ServerCodeData, 0}, redNativeBlock(1, []byte{1}, "UInt8")...)); err != nil {
				return false
			}
			if code, err := r.ReadByte(); err == nil {
				cancelPacket <- code
			}
			<-release
			return false
		}, func() bool { return true })
	})
	var armed atomic.Bool
	read := make(chan struct{})
	c := redOpen(t, ckom.Config{
		Addrs: []string{listener.Addr().String()}, Pool: ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
		RequestTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return round2ReadConn{conn, &armed, read}, nil
		},
	})
	rows, err := c.QueryRaw(t.Context(), "SELECT 1 AS stalled")
	redOK(t, err)
	if !rows.Next() {
		t.Fatalf("first row missing: %v", rows.Err())
	}
	var first uint8
	redOK(t, rows.ScanRow(&first))
	if first != 1 {
		t.Fatalf("first row = %d", first)
	}
	if cols := rows.Columns(); len(cols) != 1 {
		t.Fatalf("expected 1 column, got %d", len(cols))
	}
	armed.Store(true)
	next := make(chan bool, 1)
	go func() { next <- rows.Next() }()
	round2Await(t, read, "second Native socket read")
	var inspectWG sync.WaitGroup
	inspectWG.Go(func() {
		for range 32 {
			_ = rows.Statistics()
			_ = rows.Err()
		}
	})
	closed := make(chan error, 1)
	go func() { closed <- rows.Close() }()
	redOK(t, round2Await(t, closed, "RawRows.Close"))
	inspectWG.Wait()
	if round2Await(t, next, "interrupted Next") {
		t.Error("Next reported a row after Close")
	}
	if got := round2Await(t, cancelPacket, "Native Cancel"); got != tcp.ClientCodeCancel {
		t.Errorf("Native packet = %d, want Cancel", got)
	}
	redOK(t, rows.Close())
	redOK(t, redReadOne(t.Context(), c))
}

func TestRedTeamRound2BatchPluginReentrancy(t *testing.T) {
	for _, op := range []string{"Flush", "Send"} {
		for _, phase := range []string{"Start", "Finish"} {
			for _, action := range []string{"Rows", "Abort", "Ping"} {
				t.Run(op+"/"+phase+"/"+action, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
					defer cancel()
					var b *ckom.BatchWriter
					var c *ckom.Client
					var calls int
					var sentRows uint64
					reenter := func() {
						calls++
						switch action {
						case "Rows":
							want := 0
							if phase == "Start" {
								want = 1
							}
							if got := b.Rows(); got != want {
								t.Errorf("Rows during %s = %d, want %d", phase, got, want)
							}
						case "Abort":
							if err := b.Abort(ctx); err != nil {
								t.Errorf("Abort during %s: %v", phase, err)
							}
						case "Ping":
							if err := c.Ping(ctx); err != nil {
								t.Errorf("Ping during %s: %v", phase, err)
							}
						}
					}
					record := ckom.NewRecordingTransport(nil)
					c = redOpen(t, ckom.Config{Transport: record, Plugins: []ckom.QueryPlugin{
						redPlugin(func(_ context.Context, start ckom.QueryStart) ckom.QueryScope {
							if start.Operation != "INSERT" {
								return ckom.QueryScope{}
							}
							if phase == "Start" {
								reenter()
							}
							return ckom.QueryScope{Finish: func(end ckom.QueryEnd) {
								sentRows = end.Rows
								if phase == "Finish" {
									reenter()
								}
							}}
						}),
					}})
					table, id, _ := redTable()
					batch, err := ckom.Batch(ctx, c, table, id)
					redOK(t, err)
					b = batch
					redOK(t, b.AppendRow(uint64(1)))
					done := make(chan error, 1)
					go func() {
						if op == "Flush" {
							if err := b.Flush(ctx); err != nil {
								done <- err
								return
							}
						}
						done <- b.Send(ctx)
					}()
					err = round2Await(t, done, "batch and plugin callback")
					wantRows := uint64(1)
					if phase == "Start" && action == "Abort" {
						wantRows = 0
						if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindAborted {
							t.Errorf("batch error = %v, want aborted", err)
						}
					} else {
						redOK(t, err)
					}
					if calls != 1 || sentRows != wantRows {
						t.Errorf("callback calls=%d, rows=%d, want 1 and %d", calls, sentRows, wantRows)
					}
					var inserts, pings int
					for _, req := range record.Requests() {
						switch req.Operation {
						case "INSERT":
							inserts++
						case "PING":
							pings++
						}
					}
					if inserts != int(wantRows) || (pings == 1) != (action == "Ping") || pings > 1 {
						t.Errorf("transport got %d inserts and %d pings", inserts, pings)
					}
				})
			}
		}
	}
}

type round2RecoveryTransport struct {
	kill, canceled, closing, release chan struct{}
	kills, streams                   atomic.Int32
}

type round2RecoveryStream struct {
	ckom.TransportStream
	closed *atomic.Int32
}

func (s round2RecoveryStream) Close() error { s.closed.Add(1); return nil }

func (tr *round2RecoveryTransport) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	switch {
	case req.Mode == "query":
		return ckom.TransportResponse{Stream: round2RecoveryStream{closed: &tr.streams}}, nil
	case strings.HasPrefix(req.SQL, "KILL QUERY"):
		if tr.kills.Add(1) == 1 {
			close(tr.kill)
			<-ctx.Done()
			close(tr.canceled)
		}
		return ckom.TransportResponse{}, ctx.Err()
	default:
		return ckom.TransportResponse{}, fmt.Errorf("unexpected recovery request %q", req.SQL)
	}
}

func (tr *round2RecoveryTransport) Close() error {
	close(tr.closing)
	<-tr.release
	return nil
}

func TestRedTeamRound2SessionRecoveryRacesClientClose(t *testing.T) {
	tr := &round2RecoveryTransport{
		kill: make(chan struct{}), canceled: make(chan struct{}),
		closing: make(chan struct{}), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(tr.release) })
	defer release()
	c := redOpen(t, ckom.Config{Transport: tr, RequestTimeout: 5 * time.Second})
	first, err := c.QueryRaw(t.Context(), "SELECT 1", ckom.WithExecSessionID("round2_first"))
	redOK(t, err)
	second, err := c.QueryRaw(t.Context(), "SELECT 2", ckom.WithExecSessionID("round2_second"))
	redOK(t, err)
	redOK(t, first.Close())
	round2Await(t, tr.kill, "background session KILL")
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	round2Await(t, tr.closing, "transport shutdown")
	round2Await(t, tr.canceled, "background KILL cancellation")
	late := make(chan error, 1)
	releaseRace := make(chan struct{})
	go func() {
		<-releaseRace
		late <- second.Close()
	}()
	close(releaseRace)
	release()
	redOK(t, round2Await(t, late, "late rows cleanup"))
	redOK(t, round2Await(t, closed, "client shutdown"))
	if kills, streams := tr.kills.Load(), tr.streams.Load(); kills != 1 || streams != 2 {
		t.Errorf("recovery KILLs=%d, stream closes=%d, want 1 and 2", kills, streams)
	}
	if err := c.Ping(t.Context()); err == nil {
		t.Error("closed client accepted a new request")
	}
}

func round2NativeException(code uint32, name, message string) []byte {
	var pkt []byte
	pkt = append(pkt, tcp.ServerCodeException)
	pkt = binary.LittleEndian.AppendUint32(pkt, code)
	pkt = redWireString(pkt, name)
	pkt = redWireString(pkt, message)
	pkt = redWireString(pkt, "")
	return append(pkt, 0)
}

func round2NativeBlockString(row string) []byte {
	out := redWireString([]byte{0, 1, 1}, "role")
	out = append(redWireString(out, "String"), 0)
	return redWireString(out, row)
}

func round2ServeRoleNative(t *testing.T, listener *net.TCPListener, failRole string, logRoles func(connID int, sql, role string)) {
	t.Helper()
	var nextConn atomic.Int64
	redServeTCP(t, listener, func(conn *net.TCPConn, r *bufio.Reader) {
		connID := int(nextConn.Add(1))
		role := "default"
		redServeNative(conn, r, func(sql string) bool {
			switch {
			case sql == "SET ROLE NONE":
				role = "none"
				_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
				return err == nil
			case sql == "SET ROLE DEFAULT":
				role = "default"
				_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
				return err == nil
			case strings.HasPrefix(sql, "SET ROLE "):
				target := strings.TrimPrefix(sql, "SET ROLE ")
				target = strings.Trim(target, "`")
				if target == failRole {
					_, _ = conn.Write(round2NativeException(511, "ROLE_NOT_FOUND", "There is no role `"+target+"`"))
					return false
				}
				role = target
				_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
				return err == nil
			case strings.HasPrefix(sql, "INSERT "):
				if err := redNativeInsert(conn, r, true); err != nil {
					t.Error(err)
					return false
				}
				if logRoles != nil {
					logRoles(connID, sql, role)
				}
				_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
				return err == nil
			default:
				if logRoles != nil {
					logRoles(connID, sql, role)
				}
				resp := append([]byte{tcp.ServerCodeData, 0}, round2NativeBlockString(role)...)
				_, err := conn.Write(append(resp, tcp.ServerCodeEndOfStream))
				return err == nil
			}
		}, func() bool { return true })
	})
}

func round2QueryRole(ctx context.Context, r ckom.Runner, opts ...ckom.ExecOption) (string, error) {
	rows, err := r.QueryRaw(ctx, "SELECT currentRoles()", opts...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", err
		}
		return "", ckom.ErrNoRows
	}
	var role string
	if err := rows.ScanRow(&role); err != nil {
		return "", err
	}
	for rows.Next() {
	}
	return role, rows.Err()
}

func TestRedTeamRound2NativeRolePoolIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()

	t.Run("pool_transitions_and_failed_set_role", func(t *testing.T) {
		listener := redTCPListener(t, "127.0.0.1:0")
		type obs struct {
			conn int
			role string
		}
		var mu sync.Mutex
		var seen []obs
		round2ServeRoleNative(t, listener, "nonexistent", func(connID int, _ string, role string) {
			mu.Lock()
			seen = append(seen, obs{conn: connID, role: role})
			mu.Unlock()
		})
		c := redOpen(t, ckom.Config{
			Addrs: []string{listener.Addr().String()},
			Pool:  ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
		})
		steps := []struct {
			name     string
			opts     []ckom.ExecOption
			wantRole string
			wantErr  bool
		}{
			{"with_analyst", []ckom.ExecOption{ckom.WithExecRoles("analyst")}, "analyst", false},
			{"default_resets", nil, "default", false},
			{"empty_sets_none", []ckom.ExecOption{ckom.WithExecRoles()}, "none", false},
			{"with_auditor", []ckom.ExecOption{ckom.WithExecRoles("auditor")}, "auditor", false},
			{"failed_role_retires", []ckom.ExecOption{ckom.WithExecRoles("nonexistent")}, "", true},
			{"post_failure_clean_default", nil, "default", false},
		}
		for _, step := range steps {
			got, err := round2QueryRole(ctx, c, step.opts...)
			if step.wantErr {
				if err == nil {
					t.Fatalf("%s: expected error, got role %q", step.name, got)
				}
				continue
			}
			redOK(t, err)
			if got != step.wantRole {
				t.Fatalf("%s: got role %q, want %q", step.name, got, step.wantRole)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 5 || seen[0].conn != 1 || seen[3].conn != 1 || seen[4].conn != 2 || seen[4].role != "default" {
			t.Errorf("unexpected connection/role history: %+v", seen)
		}
	})

	t.Run("batch_with_roles_and_failure", func(t *testing.T) {
		listener := redTCPListener(t, "127.0.0.1:0")
		var mu sync.Mutex
		var batchRoles []string
		round2ServeRoleNative(t, listener, "nonexistent", func(_ int, sql, role string) {
			if strings.HasPrefix(sql, "INSERT ") {
				mu.Lock()
				batchRoles = append(batchRoles, role)
				mu.Unlock()
			}
		})
		table := ckom.NewTable("round2_role_batch", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})

		runBatch := func(cfg ckom.Config) error {
			c := redOpen(t, cfg)
			b, err := ckom.Batch(ctx, c, table)
			if err != nil {
				return err
			}
			if err := b.AppendRow(uint64(1)); err != nil {
				return err
			}
			return b.Send(ctx)
		}
		base := ckom.Config{
			Addrs: []string{listener.Addr().String()},
			Pool:  ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
		}
		cAnalyst := base
		cAnalyst.Roles = []string{"analyst"}
		redOK(t, runBatch(cAnalyst))

		cNone := base
		cNone.Roles = []string{}
		redOK(t, runBatch(cNone))

		cBad := base
		cBad.Roles = []string{"nonexistent"}
		redReject(t, runBatch(cBad))

		// Verify pooled client alternates roles cleanly around Batch + Exec.
		cPool := redOpen(t, cAnalyst)
		b, err := ckom.Batch(ctx, cPool, table)
		redOK(t, err)
		redOK(t, b.AppendRow(uint64(1)))
		redOK(t, b.Send(ctx))
		got, err := round2QueryRole(ctx, cPool, ckom.WithExecRoles("auditor"))
		redOK(t, err)
		if got != "auditor" {
			t.Errorf("pooled query after Batch got role %q, want auditor", got)
		}
		b2, err := ckom.Batch(ctx, cPool, table)
		redOK(t, err)
		redOK(t, b2.AppendRow(uint64(1)))
		redOK(t, b2.Send(ctx))

		mu.Lock()
		defer mu.Unlock()
		want := []string{"analyst", "none", "analyst", "analyst"}
		if !slices.Equal(batchRoles, want) {
			t.Errorf("batch roles = %v, want %v", batchRoles, want)
		}
	})

	t.Run("with_roles_empty_option_selects_none", func(t *testing.T) {
		listener := redTCPListener(t, "127.0.0.1:0")
		round2ServeRoleNative(t, listener, "nonexistent", nil)
		cfg := ckom.Config{
			Addrs: []string{listener.Addr().String()},
			Pool:  ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
		}
		ckom.WithRoles()(&cfg)
		c := redOpen(t, cfg)
		got, err := round2QueryRole(ctx, c)
		redOK(t, err)
		if got != "none" {
			t.Errorf("WithRoles() zero-arg got role %q, want %q (SET ROLE NONE)", got, "none")
		}
	})

	t.Run("run_in_session_manual_set_role_cannot_bypass_client_with_roles", func(t *testing.T) {
		listener := redTCPListener(t, "127.0.0.1:0")
		round2ServeRoleNative(t, listener, "nonexistent", nil)
		c := redOpen(t, ckom.Config{
			Addrs: []string{listener.Addr().String()},
			Pool:  ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
			Roles: []string{"analyst"},
		})
		_, err := ckom.RunInSession(ctx, c, func(ctx context.Context, s *ckom.Session) (struct{}, error) {
			if err := s.Exec(ctx, "SET ROLE `auditor`"); err != nil {
				return struct{}{}, err
			}
			got, err := round2QueryRole(ctx, s)
			if err != nil {
				return struct{}{}, err
			}
			if got != "analyst" {
				t.Errorf("RunInSession WithRoles(analyst) query executed under %q after manual SET ROLE auditor, want analyst", got)
			}
			return struct{}{}, nil
		})
		redOK(t, err)
	})

	t.Run("concurrent_pool_roles_race", func(t *testing.T) {
		listener := redTCPListener(t, "127.0.0.1:0")
		round2ServeRoleNative(t, listener, "nonexistent", nil)
		c := redOpen(t, ckom.Config{
			Addrs: []string{listener.Addr().String()},
			Pool:  ckom.PoolConfig{MaxOpenConns: 2, MaxIdleConns: 2},
		})
		var wg sync.WaitGroup
		for g := range 16 {
			wg.Go(func() {
				for iter := range 6 {
					switch (g + iter) % 5 {
					case 0:
						got, err := round2QueryRole(ctx, c, ckom.WithExecRoles("analyst"))
						if err != nil || got != "analyst" {
							t.Errorf("analyst query got (%q, %v)", got, err)
						}
					case 1:
						got, err := round2QueryRole(ctx, c, ckom.WithExecRoles("auditor"))
						if err != nil || got != "auditor" {
							t.Errorf("auditor query got (%q, %v)", got, err)
						}
					case 2:
						got, err := round2QueryRole(ctx, c, ckom.WithExecRoles())
						if err != nil || got != "none" {
							t.Errorf("empty role query got (%q, %v)", got, err)
						}
					case 3:
						got, err := round2QueryRole(ctx, c)
						if err != nil || got != "default" {
							t.Errorf("default role query got (%q, %v)", got, err)
						}
					case 4:
						if got, err := round2QueryRole(ctx, c, ckom.WithExecRoles("nonexistent")); err == nil {
							t.Errorf("nonexistent role succeeded with %q", got)
						}
					}
				}
			})
		}
		wg.Wait()
	})
}

func TestRedTeamRound2NativeBatchPluginReentrancy(t *testing.T) {
	for _, op := range []string{"Flush", "Send"} {
		for _, phase := range []string{"Start", "Finish"} {
			for _, action := range []string{"Rows", "Abort", "Ping"} {
				t.Run(op+"/"+phase+"/"+action, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					listener := redTCPListener(t, "127.0.0.1:0")
					var inserts, pings atomic.Int32
					redServeTCP(t, listener, func(conn *net.TCPConn, r *bufio.Reader) {
						redServeNative(conn, r, func(sql string) bool {
							if strings.HasPrefix(sql, "INSERT ") {
								if err := redNativeInsert(conn, r, true); err != nil {
									return false
								}
								inserts.Add(1)
								_, err := conn.Write([]byte{tcp.ServerCodeEndOfStream})
								return err == nil
							}
							return redNativeData(conn) == nil
						}, func() bool {
							pings.Add(1)
							return true
						})
					})

					var b *ckom.BatchWriter
					var c *ckom.Client
					var calls atomic.Int32
					var sentRows atomic.Uint64
					reenter := func() {
						calls.Add(1)
						switch action {
						case "Rows":
							want := 0
							if phase == "Start" {
								want = 1
							}
							if got := b.Rows(); got != want {
								t.Errorf("Rows during %s = %d, want %d", phase, got, want)
							}
						case "Abort":
							if err := b.Abort(ctx); err != nil {
								t.Errorf("Abort during %s: %v", phase, err)
							}
						case "Ping":
							if err := c.Ping(ctx); err != nil {
								t.Errorf("Ping during %s: %v", phase, err)
							}
						}
					}
					c = redOpen(t, ckom.Config{
						Addrs: []string{listener.Addr().String()},
						Pool:  ckom.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 4},
						Plugins: []ckom.QueryPlugin{
							redPlugin(func(_ context.Context, start ckom.QueryStart) ckom.QueryScope {
								if start.Operation != "INSERT" {
									return ckom.QueryScope{}
								}
								if phase == "Start" {
									reenter()
								}
								return ckom.QueryScope{Finish: func(end ckom.QueryEnd) {
									sentRows.Store(end.Rows)
									if phase == "Finish" {
										reenter()
									}
								}}
							}),
						},
					})
					table := ckom.NewTable("round2_native_batch", ckom.Memory{}, ckom.TableOptions{Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())}})
					batch, err := ckom.Batch(ctx, c, table)
					redOK(t, err)
					b = batch
					redOK(t, b.AppendRow(uint64(1)))
					done := make(chan error, 1)
					go func() {
						if op == "Flush" {
							if err := b.Flush(ctx); err != nil {
								done <- err
								return
							}
						}
						done <- b.Send(ctx)
					}()
					err = round2Await(t, done, "native batch and plugin callback")
					wantRows := uint64(1)
					if phase == "Start" && action == "Abort" {
						wantRows = 0
						if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindAborted {
							t.Errorf("native batch error = %v, want aborted", err)
						}
					} else {
						redOK(t, err)
					}
					if calls.Load() != 1 || sentRows.Load() != wantRows {
						t.Errorf("callback calls=%d, rows=%d, want 1 and %d", calls.Load(), sentRows.Load(), wantRows)
					}
					if inserts.Load() != int32(wantRows) || (pings.Load() >= 1) != (action == "Ping") {
						t.Errorf("native server got %d inserts and %d pings", inserts.Load(), pings.Load())
					}
				})
			}
		}
	}
}
