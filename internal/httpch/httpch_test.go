package httpch

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/wire"
)

const traceExample = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func assert(t *testing.T, cond bool, format string, args ...any) {
	if !cond {
		t.Helper()
		t.Fatalf(format, args...)
	}
}
func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); assert(t, err == nil, "%v", err); return v }
}
func testTransport(t *testing.T, cfg Config) *Transport {
	tr := must(New(cfg))(t)
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}
func mustError(t *testing.T, err error, kind Kind, state ExecutionState) *Error {
	t.Helper()
	e, matched := errors.AsType[*Error](err)
	assert(t, matched && e.Kind == kind && e.ExecutionState == state, "want %s/%s, got %#v (%v)", kind, state, err, err)
	return e
}
func decodeTestBody(t *testing.T, r io.Reader, mode Compression) []byte {
	src, err := r, error(nil)
	switch mode {
	case CompressionGzip:
		src, err = gzip.NewReader(r)
	case CompressionDeflate:
		src, err = zlib.NewReader(r)
	case CompressionLZ4:
		src = chframe.NewFrameReader(r)
	}
	if err != nil {
		t.Error(err)
		return nil
	}
	if c, ok := src.(io.Closer); ok && src != r {
		defer c.Close()
	}
	b, _ := io.ReadAll(src)
	return b
}
func compressBytes(t *testing.T, mode Compression, data []byte) []byte {
	var buf bytes.Buffer
	w := compressionWriter(&buf, mode)
	_, err := w.Write(data)
	assert(t, err == nil && w.Close() == nil, "compress: %v", err)
	return buf.Bytes()
}
func nativeBlock(t *testing.T, vals ...string) *nativeblock.Block {
	blk := must(nativeblock.NewBlock(nativeblock.NamedColumn{Name: "s", Column: &nativeblock.ColString{Data: vals}}))(t)
	blk.Info = nativeblock.BlockInfo{Overflows: true, BucketNum: 7}
	return blk
}
func nativeWire(t *testing.T, rev int, blocks ...*nativeblock.Block) []byte {
	var buf bytes.Buffer
	for _, b := range blocks {
		assert(t, b.EncodeTo(&buf, rev) == nil, "encode")
	}
	return buf.Bytes()
}
func decodeTestJSONExc(r io.Reader) (jsontext.Value, error) {
	var doc struct {
		Exception jsontext.Value `json:"exception"`
	}
	return doc.Exception, json.UnmarshalRead(r, &doc)
}

func TestStatementWireParamsExternalTablesAndAuth(t *testing.T) {
	var jwtCalls atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.Header.Get("X-Case") {
		case "multipart":
			_ = r.ParseMultipartForm(1 << 20)
			f, _, err := r.FormFile("ext_ids")
			var body []byte
			if err == nil {
				body, _ = io.ReadAll(f)
				_ = f.Close()
			}
			if err != nil || r.Header.Get("Content-Encoding") != "" || q.Has("decompress") || r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("café:密码")) ||
				r.Header.Get("Traceparent") != traceExample || r.Header.Get("Tracestate") != "acme=1" || r.Header.Get(tagHeader) != "rep-1" ||
				q.Get("query_id") != "q1" || q.Get("session_id") != "s1" || q.Get("session_check") != "1" || q.Get("session_timeout") != "17" || q.Get("database") != "default" ||
				!slices.Equal(q["role"], []string{"reader", "analyst"}) || q.Get("quota_key") != "team/a" || q.Get("setting") != "4" || q.Get("wait_for_async_insert") != "1" ||
				q.Get("ext_ids_structure") != "id UInt64" || q.Get("ext_ids_format") != "TabSeparated" ||
				r.FormValue("query") != "SELECT {arg:String} FROM ext_ids\nFORMAT JSON" || r.FormValue("param_arg") != "a\\tb\\n" || r.FormValue("param_raw") != "x&y=+" || string(body) != "11\n" {
				t.Errorf("multipart mismatch: hdr=%v q=%v err=%v", r.Header, q, err)
			}
			w.Header().Set("X-ClickHouse-Query-Id", "actual_1")
			w.Header().Set("X-ClickHouse-Format", "JSON")
			fmt.Fprint(w, `{"rows":1}`)
		case "headers":
			if r.Header.Get("Authorization") != "" || r.Header.Get(userHeader) != "u1" || !slices.Equal(r.Header.Values(keyHeader), []string{""}) {
				t.Error("header auth mismatch")
			}
		case "jwt":
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer t%d", jwtCalls.Load()) {
				t.Errorf("jwt auth = %q", r.Header.Get("Authorization"))
			}
		}
	}))
	defer s.Close()

	tr := testTransport(t, Config{Endpoints: []string{s.URL}, Database: "analytics", Username: "café", Password: "密码", Application: "app", Roles: []string{"unused"}, QuotaKey: "team/a", RequestCompression: CompressionLZ4, Settings: Settings{"setting": 1, "async_insert": false}, Headers: http.Header{"x-layer": {"client"}}})
	meta := must(tr.QueryJSONDecode(t.Context(), QueryRequest{
		SQL:            "SELECT {arg:String} FROM ext_ids;",
		RequestOptions: RequestOptions{QueryID: "q1", SessionID: "s1", SessionCheck: true, SessionTimeout: 17, ReplicaTag: "rep-1", Database: "default", Roles: []string{"reader", "analyst"}, Settings: Settings{"setting": "req", "async_insert": float64(1)}, ForcedSettings: Settings{"setting": uint32(4)}, Headers: http.Header{"X-Case": {"multipart"}, "aUtHoRiZaTiOn": {"Bearer bypass"}}, TraceContext: TraceContext{TraceParent: traceExample, TraceState: "acme=1"}},
		Params:         map[string]Param{"arg": {Type: chtype.MustParse("String"), Value: "a\tb\n"}},
		RawParams:      map[string]string{"arg": "loses", "raw": "x&y=+"},
		ExternalTables: []ExternalTable{{Name: "ext_ids", Structure: "id UInt64", Format: "TabSeparated", Data: []byte("11\n")}},
	}, decodeTestJSONExc))(t)
	assert(t, meta.QueryID == "actual_1" && meta.Format == "JSON" && meta.SessionID == "s1", "meta = %+v", meta)
	must(testTransport(t, Config{Endpoints: []string{s.URL}, AuthMode: AuthHeaders, Username: "u1"}).Exec(t.Context(), CommandRequest{QueryRequest: QueryRequest{SQL: "SELECT 1", RequestOptions: RequestOptions{Headers: http.Header{"X-Case": {"headers"}}}}}))(t)
	trJWT := testTransport(t, Config{Endpoints: []string{s.URL}, AuthMode: AuthBearer, JWTProvider: func(context.Context) (string, error) { return fmt.Sprintf("t%d", jwtCalls.Add(1)), nil }})
	for range 2 {
		must(trJWT.Exec(t.Context(), CommandRequest{QueryRequest: QueryRequest{SQL: "SELECT 1", RequestOptions: RequestOptions{Headers: http.Header{"X-Case": {"jwt"}}}}}))(t)
	}
	assert(t, jwtCalls.Load() == 2, "jwtCalls = %d", jwtCalls.Load())
}

func TestValidationAndSecurityPreflight(t *testing.T) {
	const secret = "CRED_SECRET_MARKER"
	var calls atomic.Int64
	tr := testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) { calls.Add(1); return nil, errors.New("unexpected") })})
	prod := func(context.Context, func([]byte) error) error { calls.Add(1); return nil }
	for _, cfg := range []Config{
		{Endpoints: []string{"http://u:" + secret + "@localhost"}}, {Endpoints: []string{"ftp://localhost"}},
		{Endpoints: []string{"http://localhost:99999"}}, {Password: "\n" + secret}, {BearerToken: "a " + secret},
		{AuthMode: AuthMTLS}, {AuthMode: AuthMode(99)}, {Failover: Failover(99)}, {Compression: Compression(99)},
		{RequestTimeout: -1}, {ProxyURL: &url.URL{Scheme: "ftp", User: url.UserPassword("u", secret)}},
		{Application: "a\nb"}, {QuotaKey: "a\x00b"}, {Roles: []string{"bad-role"}},
		{TransportFunc: func(*http.Transport) http.RoundTripper { return nil }},
		{RoundTripper: http.DefaultTransport, TransportFunc: func(rt *http.Transport) http.RoundTripper { return rt }},
	} {
		_, err := New(cfg)
		e := mustError(t, err, KindClientValidation, StateNotSent)
		assert(t, e.Unwrap() == nil && !strings.Contains(fmt.Sprintf("%v %#v", e, e), secret), "unsafe cfg err: %#v", e)
	}
	_, hdrErr := MergeRequestHeaders(http.Header{"x-a": {"1"}, "X-A": {"2"}})
	assert(t, hdrErr != nil, "accepted ambiguous header casing")
	for _, o := range []RequestOptions{
		{QueryID: "bad id"}, {SessionID: "bad id"}, {SessionTimeout: -1}, {SessionCheck: true}, {Roles: []string{}},
		{Headers: http.Header{"x-bad\n": {"ok"}}}, {TraceContext: TraceContext{TraceParent: "bad"}},
		{TraceContext: TraceContext{TraceParent: "00-00000000000000000000000000000000-00f067aa0ba902b7-01"}},
		{TraceContext: TraceContext{TraceState: "bad\n"}}, {ReplicaTag: "bad\n"}, {RequestTimeout: -time.Second},
		{Settings: Settings{"query": "x"}}, {Settings: Settings{"async_insert": true, "wait_for_async_insert": false}},
		{Settings: Settings{"enable_http_compression": "true"}},
	} {
		mustError(t, tr.InsertJSONEachRowStream(t.Context(), InsertRequest{QueryRequest: QueryRequest{SQL: "INSERT INTO t", RequestOptions: o}}, prod), KindClientValidation, StateNotSent)
	}
	for _, q := range []QueryRequest{
		{SQL: "SELECT 1"}, {SQL: "INSERT INTO t; SELECT 1"}, {SQL: "INSERT INTO t FORMAT CSV"},
		{SQL: "INSERT INTO t", RawParams: map[string]string{"ORM_param1": "x"}},
		{SQL: "INSERT INTO t", Params: map[string]Param{"n": {Type: chtype.MustParse("UInt8"), Value: "NaN"}}},
		{SQL: "INSERT INTO t", ExternalTables: []ExternalTable{{Name: "ext", Structure: "id UInt64"}}},
	} {
		mustError(t, tr.InsertJSONEachRowStream(t.Context(), InsertRequest{QueryRequest: q}, prod), KindClientValidation, StateNotSent)
	}
	for _, ep := range []EndpointRequest{{Method: "DELETE"}, {Path: "http://evil/x"}, {Path: "//evil/x"}, {Path: "../x"}, {Path: "%2E%2E/x"}, {Path: "/x?a=1"}} {
		_, err := tr.Endpoint(t.Context(), ep)
		mustError(t, err, KindClientValidation, StateNotSent)
	}
	assert(t, calls.Load() == 0, "preflight touched network %d times", calls.Load())
}

func TestFormatsCompressionAndNativeWire(t *testing.T) {
	schema := []chtype.ColumnSchema{{Name: "id", Type: chtype.MustParse("UInt16")}, {Name: "s", Type: chtype.MustParse("Nullable(String)")}}
	rbBuf := wire.NewWriter(nil)
	_ = chtype.WriteRowBinaryHeader(rbBuf, schema)
	_ = chtype.WriteRowBinaryValue(rbBuf, schema[0].Type, uint16(23))
	_ = chtype.WriteRowBinaryValue(rbBuf, schema[1].Type, "hi")
	blocks := []*nativeblock.Block{nativeBlock(t, "a"), nativeBlock(t), nativeBlock(t, "__exception__", "z")}
	wantUp, wantDown := nativeWire(t, nativeblock.RevisionHTTP, blocks...), nativeWire(t, nativeblock.RevisionTCP, blocks...)

	for i, mode := range []Compression{CompressionNone, CompressionGzip, CompressionDeflate, CompressionLZ4} {
		enc := []string{"", "gzip", "deflate", ""}[i]
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q, in := r.URL.Query(), decodeTestBody(t, r.Body, mode)
			if sql := q.Get("query"); sql != "" {
				if strings.HasSuffix(sql, "Native") && !bytes.Equal(in, wantUp) || strings.HasSuffix(sql, "JSONEachRow") && string(in) != "{\"i\":1}\n" {
					t.Errorf("upload mismatch %s", sql)
				}
				return
			}
			if enc != "" {
				w.Header().Set("Content-Encoding", enc)
			}
			flds := strings.Fields(string(in))
			last := flds[len(flds)-1]
			if last == "Native" && q.Get("client_protocol_version") != "54460" {
				t.Errorf("cpv = %v", q["client_protocol_version"])
			}
			out := map[string][]byte{"Native": wantDown, rowBinaryWithNamesAndTypes: rbBuf.Bytes(), "JSONEachRow": []byte("{\"i\":1}\n{\"i\":2}\n")}[last]
			if out == nil {
				out = []byte(`{"rows":1}`)
			}
			_, _ = w.Write(compressBytes(t, mode, out))
		}))
		defer s.Close()
		tr := testTransport(t, Config{Endpoints: []string{s.URL}, Compression: mode, RequestCompression: mode})
		must(tr.QueryJSONDecode(t.Context(), QueryRequest{SQL: "SELECT 1"}, decodeTestJSONExc))(t)
		ns := must(tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT s"}))(t)
		for j, want := range blocks {
			assert(t, ns.Next() && ns.Block().Rows == want.Rows, "block %d: %v", j, ns.Err())
		}
		assert(t, !ns.Next() && ns.Err() == nil && ns.DeliveredBlocks() == 3 && ns.DeliveredRows() == 3, "native: %v", ns.Err())
		_ = ns.Close()
		rbs := must(tr.QueryRowBinaryWithNamesAndTypes(t.Context(), QueryRequest{SQL: "SELECT 1"}))(t)
		assert(t, rbs.Next() && reflect.DeepEqual(rbs.Row(), []any{uint16(23), "hi"}) && !rbs.Next() && rbs.Err() == nil, "rb: %v", rbs.Err())
		jer := must(tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"}))(t)
		assert(t, jer.Next() && jer.Next() && !jer.Next() && jer.Err() == nil, "jer: %v", jer.Err())
		insReq := InsertRequest{QueryRequest: QueryRequest{SQL: "INSERT INTO events"}}
		must(tr.InsertNativeBytes(t.Context(), insReq, wantUp))(t)
		assert(t, tr.InsertNativeStream(t.Context(), insReq, func(_ context.Context, emit func(*nativeblock.Block) error) error {
			for _, b := range blocks {
				if err := emit(b); err != nil {
					return err
				}
			}
			return nil
		}) == nil && tr.InsertJSONEachRowStream(t.Context(), insReq, func(_ context.Context, emit func([]byte) error) error { return emit([]byte(`{"i":1}`)) }) == nil, "stream insert")
	}
	got, err := readLine(bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", 33)+"\n"), 16), nil, 32)
	assert(t, got == nil && errors.Is(err, errJSONEachRowLimit), "readLine = %q, %v", got, err)
}

func TestPoolFailoverTLSNoReplayAndAbortedUpload(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "c"}, DNSNames: []string{"example.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	tcCert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 || r.Header.Get(certHeader) != "on" || r.ProtoMajor != 2 {
			t.Error("mTLS/H2 mismatch")
		}
		fmt.Fprint(w, "ok")
	}))
	tlsSrv.EnableHTTP2, tlsSrv.TLS = true, &tls.Config{Certificates: []tls.Certificate{tcCert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	must(testTransport(t, Config{
		Endpoints: []string{strings.Replace(tlsSrv.URL, "https:", "http:", 1)}, AuthMode: AuthMTLS, Username: "cert-user",
		TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com", Certificates: []tls.Certificate{tcCert}},
	}).Endpoint(t.Context(), EndpointRequest{Path: "ping"}))(t)

	var hits []string
	mkSrv := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/redirect":
				http.Redirect(w, r, "http://127.0.0.1:1/", 307)
			case "/blocked":
				<-r.Context().Done()
			default:
				hits = append(hits, name)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	sa, sb := mkSrv("a"), mkSrv("b")
	trFail := testTransport(t, Config{
		Endpoints: []string{"http://127.0.0.1:1", sa.URL, sb.URL}, DisableProxy: true, Failover: FailoverRoundRobin,
		DialContext: func(ctx context.Context, netw, addr string) (net.Conn, error) {
			if addr == "127.0.0.1:1" {
				return nil, &net.OpError{Op: "dial", Net: netw, Err: errors.New("refused")}
			}
			return new(net.Dialer).DialContext(ctx, netw, addr)
		},
	})
	for range 4 {
		must(trFail.Endpoint(t.Context(), EndpointRequest{Path: "ping"}))(t)
	}
	assert(t, slices.Equal(hits, []string{"a", "a", "b", "a"}), "failover hits = %v", hits)
	trA := testTransport(t, Config{Endpoints: []string{sa.URL}})
	_, err := trA.Endpoint(t.Context(), EndpointRequest{Path: "redirect"})
	assert(t, mustError(t, err, KindRequestFailed, StateRejected).HTTPStatus == 307, "followed redirect")
	_, err = trA.Endpoint(t.Context(), EndpointRequest{Path: "blocked", RequestOptions: RequestOptions{RequestTimeout: 60 * time.Millisecond}})
	mustError(t, err, KindTimeout, StateUnknown)
	for i, hook := range []func(*http.Request) error{
		func(r *http.Request) error { httptrace.ContextClientTrace(r.Context()).WroteHeaders(); return nil },
		func(r *http.Request) error { _, _ = io.ReadFull(r.Body, make([]byte, 1)); return nil },
		func(*http.Request) error { return errors.New("opaque") },
	} {
		calls := 0
		trNR := testTransport(t, Config{Endpoints: []string{"http://one", "http://two"}, RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if err := hook(r); err != nil {
				return nil, err
			}
			_ = r.Body.Close()
			return nil, &net.OpError{Op: "connect", Err: io.ErrUnexpectedEOF}
		})})
		mustError(t, trNR.InsertJSONEachRowStream(t.Context(), InsertRequest{QueryRequest: QueryRequest{SQL: "INSERT INTO t"}}, func(_ context.Context, emit func([]byte) error) error { return emit([]byte(`{"i":1}`)) }), KindRequestFailed, StateUnknown)
		assert(t, calls == 1, "no-replay %d called %d times", i, calls)
	}
	_, err = testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: "https://u:SECRET@localhost", Err: io.ErrUnexpectedEOF}
	})}).Endpoint(t.Context(), EndpointRequest{Path: "/ping"})
	e := mustError(t, err, KindRequestFailed, StateUnknown)
	assert(t, e.Unwrap() == nil && !strings.Contains(fmt.Sprintf("%#v", e), "SECRET"), "url.Error leaked: %#v", e)
	for i, abort := range []func(context.Context, context.CancelFunc) error{
		func(ctx context.Context, cancel context.CancelFunc) error { cancel(); <-ctx.Done(); return ctx.Err() },
		func(context.Context, context.CancelFunc) error { return errors.New("boom") },
		func(context.Context, context.CancelFunc) error { return io.EOF },
	} {
		ln := must(net.Listen("tcp", "127.0.0.1:0"))(t)
		gotChunk, rawCh := make(chan struct{}), make(chan []byte, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				rawCh <- nil
				return
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			var raw bytes.Buffer
			buf, sig := make([]byte, 4096), false
			for {
				n, rerr := conn.Read(buf)
				raw.Write(buf[:n])
				if !sig && bytes.Contains(raw.Bytes(), []byte(`{"id":1}`)) {
					sig = true
					close(gotChunk)
				}
				if rerr != nil {
					rawCh <- raw.Bytes()
					return
				}
			}
		}()
		ctx, cancel := context.WithCancel(t.Context())
		err := testTransport(t, Config{Endpoints: []string{"http://" + ln.Addr().String()}, DisableProxy: true}).InsertJSONEachRowStream(ctx, InsertRequest{QueryRequest: QueryRequest{SQL: "INSERT INTO events"}}, func(ctx context.Context, emit func([]byte) error) error {
			if err := emit([]byte(`{"id":1}`)); err != nil {
				return err
			}
			<-gotChunk
			return abort(ctx, cancel)
		})
		cancel()
		_ = ln.Close()
		raw := <-rawCh
		assert(t, err != nil && !bytes.Contains(raw, []byte("\r\n0\r\n\r\n")) && !bytes.HasSuffix(raw, []byte("0\r\n\r\n")), "case %d err=%v raw=%q", i, err, raw)
	}
}
