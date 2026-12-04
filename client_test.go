package ckom

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type runtimeTransportFunc func(context.Context, TransportRequest) (TransportResponse, error)

func (f runtimeTransportFunc) Execute(ctx context.Context, req TransportRequest) (TransportResponse, error) {
	return f(ctx, req)
}

type runtimeRoundTrip func(*http.Request) (*http.Response, error)

func (f runtimeRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func runtimeClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := Open(cfg)
	runtimeMust(t, err)
	t.Cleanup(func() { runtimeMust(t, c.Close()) })
	return c
}

func TestRuntimeClientBridges(t *testing.T) {
	tr := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: tr, Settings: Settings{"max_threads": 1}, SessionID: "base", Headers: http.Header{"X-Custom": {"root"}}, Roles: []string{"role1"}})
	opts := []ExecOption{WithQueryID("my_query"), WithExecSessionID("override"), WithExecSessionCheck(true), WithExecSessionTimeout(5), WithExecHeaders(http.Header{"x-custom": {"request"}}),
		WithExecSettings(Settings{"max_threads": 3}), WithExecParams(map[string]any{"x": uint64(10)}), WithTypedExecParam("y", String().TypeInfo(), "a'"),
		WithExecRoles("role2"), WithExecAuth(Auth{Username: "u", Password: "p"}), WithExecTimeout(time.Second), WithExecCompression(CompressionGzip),
		WithExecRequestCompression(CompressionDeflate), WithExecReplicaTag("replica"), WithExecFormat("CSV"), WithIgnoreErrorResponse()}
	result, err := c.WithSettings(Settings{"max_threads": 2}).ExecRaw(t.Context(), " SELECT {x:UInt64}, {y:String}; ", opts...)
	runtimeMust(t, err)
	runtimeWant(t, result.QueryID, "my_query")
	trace, err := ParseTraceContext(runtimeTraceparent, "")
	runtimeMust(t, err)
	runtimeMust(t, c.Command(t.Context(), "SELECT 1", WithExecDisableSession(), WithExecTrace(trace)))
	fr := JoinFragments("", RawFragment("SELECT "), ParamFragment(int32(7)))
	runtimeMust(t, c.ExecFragment(t.Context(), fr))
	runtimeMust(t, c.CommandFragment(t.Context(), fr, WithExecSessionID("")))
	rr, err := c.RawQueryFragment(t.Context(), fr)
	runtimeMust(t, err)
	runtimeWant(t, rr.Next(), false)
	runtimeMust(t, rr.Err())
	runtimeMust(t, rr.Close())
	rows, err := c.RawQuery(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	runtimeMust(t, rows.Close())
	cols, err := c.QueryColumnMetadata(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	runtimeWant(t, len(cols), 0)
	runtimeMust(t, c.Ping(t.Context()))
	runtimeMust(t, c.HealthCheck(t.Context()))

	reqs := tr.Requests()
	runtimeWant(t, len(reqs), 9)
	first := reqs[0]
	runtimeWant(t, first.SQL, "SELECT {x:UInt64}, {y:String}")
	runtimeWant[any](t, first.Settings["max_threads"], "3")
	runtimeWant(t, first.Headers.Get("x-custom"), "request")
	runtimeWant(t, first.Headers.Get("X-ClickHouse-Replica-Tag"), "replica")
	runtimeWant(t, first.SessionID, "override")
	runtimeWant(t, first.SessionCheck, true)
	runtimeWant(t, first.SessionTimeout, 5)
	runtimeWant(t, first.Format, "CSV")
	runtimeWant(t, first.HTTPParams["x"], "10")
	runtimeWant(t, first.ParamTypes["y"].String(), "String")
	runtimeWant(t, first.Roles[0], "role2")
	runtimeWant(t, first.Auth.Username, "u")
	runtimeWant(t, *first.Compression, CompressionGzip)
	runtimeWant(t, *first.RequestCompression, CompressionDeflate)
	runtimeWant(t, first.IgnoreErrorResponse, true)
	runtimeWant(t, reqs[1].SessionID, "")
	runtimeWant(t, reqs[1].DisableSession, true)
	runtimeWant(t, reqs[1].Trace, trace)
	runtimeWant(t, reqs[2].SessionID, "base")
	runtimeWant(t, reqs[3].SessionID, "")
	runtimeWant(t, reqs[8].Operation, "PING")
	first.Headers.Set("X-Custom", "changed")
	first.Settings["max_threads"] = false
	first.Params["x"] = nil
	runtimeWant(t, tr.Requests()[0].Headers.Get("X-Custom"), "request")
	runtimeWant[any](t, tr.Requests()[0].Settings["max_threads"], "3")
	runtimeWant[any](t, tr.Requests()[0].Params["x"], uint64(10))
}

func TestRuntimeOpenOptions(t *testing.T) {
	transport := NewRecordingTransport(nil)
	var unusedDial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unused") }
	c, err := OpenDSN("https://ch/db?max_threads=2", nil, WithTransport(transport), WithRoundTripper(http.DefaultTransport),
		WithPlugins(), WithLogger(nil), WithLogLevel(slog.LevelWarn), WithSettings(Settings{"max_threads": 3}),
		WithTLS(TLSConfig{Enabled: true}), WithRequestTimeout(time.Second), WithProtocol(ProtocolHTTP), WithCompression(CompressionGzip),
		WithRequestCompression(CompressionLZ4), WithFailover(FailoverRoundRobin), WithAuth(Auth{Mode: AuthBearer, BearerToken: "token"}),
		WithPool(PoolConfig{MaxIdleConns: 1}), WithHeaders(http.Header{"X-Foo": {"bar"}}), WithApplication("test"),
		WithRoles("one", "two"), WithQuotaKey("quota"), WithSessionID("session"), WithSessionMaxConcurrentRequests(2),
		WithDialContext(unusedDial), WithDefaultHTTPFormat("JSONEachRow"))
	runtimeMust(t, err)
	defer c.Close()
	rows, err := c.QueryRaw(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	rows.Next()
	runtimeMust(t, rows.Close())
	r := transport.Requests()[0]
	runtimeWant(t, r.Format, "JSONEachRow")
	runtimeWant(t, r.Database, "db")
	runtimeWant(t, r.QuotaKey, "quota")
	runtimeWant(t, r.ServerPort, 443)
	runtimeWant(t, r.Headers.Get("X-Foo"), "bar")
	runtimeWant(t, r.Auth.BearerToken, "token")
	runtimeWant(t, r.Roles[1], "two")
	runtimeWant[any](t, r.Settings["max_threads"], "3")
	runtimeMust(t, c.Close())
	runtimeMust(t, c.Close())
	requireKind(t, c.Exec(t.Context(), "SELECT 1"), ErrorKindClientValidation)
	_, err = OpenDSN("bad")
	requireKind(t, err, ErrorKindClientValidation)

	secured := runtimeClient(t, Config{DatabaseURL: "http://test:secret@host/db?max_threads=3", Settings: Settings{"max_threads": 4}, Transport: transport})
	requireKind(t, secured.Exec(t.Context(), "SELECT 1", WithExecAuth(Auth{Username: "other"})), ErrorKindClientValidation)
	runtimeMust(t, secured.Exec(t.Context(), "SELECT 1"))
	runtimeWant[any](t, transport.Requests()[1].Settings["max_threads"], "4")
}

func TestRuntimeClientValidationAndDDL(t *testing.T) {
	tr := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: tr})
	ctx := t.Context()
	for _, opts := range [][]ExecOption{
		{WithQueryID("bad id")}, {WithExecSessionID("bad id")}, {WithExecSessionTimeout(-1)},
		{WithExecSessionCheck(true)}, {WithExecTimeout(-time.Second)}, {WithExecCompression(99)},
		{WithExecTrace(TraceContext{Flags: 1})}, {WithExecHeaders(http.Header{"fake header": {"x"}})},
		{WithExecFormat("bad format")}, {WithExecAuth(Auth{Mode: AuthMode(42)})},
		{WithTypedExecParam("bad", TypeInfo{}, "x")}, {WithExecParams(map[string]any{"orm_param9": 1})},
	} {
		requireKind(t, c.Exec(ctx, "SELECT 1", opts...), ErrorKindClientValidation)
	}
	_, err := c.QueryRaw(ctx, "SELECT 1", WithExecFormat("CSV"))
	requireKind(t, err, ErrorKindClientValidation)
	_, err = c.QueryRaw(ctx, "SELECT 1; DROP TABLE t")
	requireKind(t, err, ErrorKindClientValidation)
	requireKind(t, c.ExecFragment(ctx, IdentifierFragment("a b")), ErrorKindClientValidation)
	requireKind(t, c.WithSettings(Settings{"query": 1}).WithSettings(nil).Exec(ctx, "SELECT 1"), ErrorKindClientValidation)
	cancelled, cancel := context.WithCancelCause(ctx)
	cause := errors.New("caller canceled")
	cancel(cause)
	e := requireKind(t, c.Exec(cancelled, "SELECT 1"), ErrorKindAborted)
	runtimeWant(t, e.ExecutionState, ExecutionStateNotSent)
	runtimeWant(t, errors.Is(e, cause), true)
	runtimeWant(t, len(tr.Requests()), 0)

	table := NewTable("runtime_ddl", Memory{}, TableOptions{Columns: []AnyColumn{Column("i", UInt8())}})
	runtimeMust(t, c.CreateTable(ctx, table, ExportOptions{IfNotExists: true}))
	mv := NewMaterializedView("runtime_mv", MaterializedViewOptions{To: table, Select: Select(As(Literal(UInt8(), 1), "i"))})
	runtimeMust(t, c.CreateMaterializedView(ctx, mv))
	runtimeMust(t, c.DropTable(ctx, table))
	temporary := NewTable("runtime_temp", Memory{}, TableOptions{Temporary: true, Columns: []AnyColumn{Column("i", UInt8())}})
	runtimeMust(t, c.DropTable(ctx, temporary))
	runtimeMust(t, c.DropTableRef(ctx, TableRef{"db", "runtime_ddl"}, DropOptions{IfExists: true}))
	requireKind(t, c.CreateTable(ctx, nil), ErrorKindClientValidation)
	requireKind(t, c.CreateTable(ctx, NewTable("invalid", Memory{})), ErrorKindClientValidation)
	requireKind(t, c.DropTable(ctx, Table[Memory]{}), ErrorKindClientValidation)
	requireKind(t, c.DropTableRef(ctx, TableRef{}), ErrorKindClientValidation)
	requireKind(t, c.CreateMaterializedView(ctx, MaterializedView{}), ErrorKindClientValidation)
	reqs := tr.Requests()
	runtimeWant(t, reqs[0].Table, "runtime_ddl")
	runtimeWant(t, strings.HasPrefix(reqs[0].SQL, "CREATE TABLE IF NOT EXISTS"), true)
	runtimeWant(t, strings.HasPrefix(reqs[1].SQL, "CREATE MATERIALIZED VIEW"), true)
	runtimeWant(t, strings.HasPrefix(reqs[3].SQL, "DROP TEMPORARY TABLE"), true)
}

func TestRuntimeHTTPWire(t *testing.T) {
	type input struct {
		query                                  url.Values
		sql, user, password, trace, path, body string
	}
	got := make(chan input, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reader io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				http.Error(w, "", 500)
				return
			}
			defer z.Close()
			reader = z
		}
		b, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
		}
		q := r.URL.Query()
		sql := string(b)
		if kind, options, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "multipart/form-data" {
			parts := multipart.NewReader(bytes.NewReader(b), options["boundary"])
			for {
				part, err := parts.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Error(err)
					break
				}
				value := readRuntimeBody(t, part)
				if key := part.FormName(); key == "query" {
					sql = value
				} else {
					q.Set(key, value)
				}
			}
		}
		user, password, _ := r.BasicAuth()
		got <- input{q, sql, user, password, r.Header.Get("Traceparent"), r.URL.Path, string(b)}
		if strings.Contains(sql, "error_marker") {
			w.Header().Set("X-ClickHouse-Exception-Code", "60")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "Code: 60. DB::Exception: detail (UNKNOWN_TABLE)")
			return
		}
		w.Header().Set("X-Test", "answer")
		if strings.HasSuffix(sql, "FORMAT JSON") {
			io.WriteString(w, `{"meta":[{"name":"v","type":"UInt64"}],"data":[{"v":"18446744073709551615"}],"rows":1}`)
		} else {
			io.WriteString(w, "Ok.")
		}
	}))
	defer server.Close()
	httpTr, err := NewHTTPTransport(Config{Host: server.URL, Pathname: "/proxy"})
	runtimeMust(t, err)
	record := NewRecordingTransport(httpTr)
	c := runtimeClient(t, Config{Transport: record, Protocol: ProtocolHTTP, Settings: Settings{"max_threads": 2}})
	trace, _ := ParseTraceContext(runtimeTraceparent, "a=b")
	q := Select().Select1(As(Param(UInt64(), uint64(1)), "v"))
	v, err := q.One(t.Context(), c, WithQueryID("wire"), WithExecAuth(Auth{Username: "u", Password: "p"}),
		WithExecSessionID("s"), WithExecSettings(Settings{"async_insert": true}), WithExecRoles("a", "b"),
		WithExecTrace(trace), WithExecRequestCompression(CompressionGzip))
	runtimeMust(t, err)
	runtimeWant(t, v, ^uint64(0))
	r := <-got
	runtimeWant(t, r.path, "/proxy")
	runtimeWant(t, r.user, "u")
	runtimeWant(t, r.password, "p")
	runtimeWant(t, r.trace, runtimeTraceparent)
	runtimeWant(t, r.query.Get("session_id"), "s")
	runtimeWant(t, r.query.Get("query_id"), "wire")
	runtimeWant(t, r.query.Get("param_orm_param1"), "1")
	runtimeWant(t, r.query.Get("wait_for_async_insert"), "1")
	runtimeWant(t, reflect.DeepEqual(r.query["role"], []string{"a", "b"}), true)
	runtimeMust(t, c.Ping(t.Context()))
	runtimeWant(t, (<-got).path, "/proxy/ping")
	res, err := c.ExecRaw(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	runtimeWant(t, string(res.Body), "Ok.")
	runtimeWant(t, res.HTTPStatus, 200)
	runtimeWant(t, res.Headers.Get("X-Test"), "answer")
	<-got
	err = c.Exec(t.Context(), "SELECT error_marker")
	e := requireKind(t, err, ErrorKindRequestFailed)
	runtimeWant(t, e.ClickHouseName, "UNKNOWN_TABLE")
	runtimeWant(t, e.HTTPStatus, http.StatusNotFound)
	<-got
	res, err = c.ExecRaw(t.Context(), "SELECT error_marker", WithIgnoreErrorResponse(true))
	runtimeMust(t, err)
	runtimeWant(t, res.HTTPStatus, http.StatusNotFound)
	<-got
	runtimeWant(t, len(record.Requests()), 5)
}

func TestRuntimeValidatesRequestMetadataAndRawSQL(t *testing.T) {
	for _, protocol := range []Protocol{ProtocolHTTP, ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			rec := NewRecordingTransport(nil)
			c := runtimeClient(t, Config{Protocol: protocol, Transport: rec})
			for _, opt := range []ExecOption{
				WithExecRoles("bad role"),
				WithExecRoles("bad\xffrole"),
				WithExecReplicaTag("bad\ttag"),
				WithExecReplicaTag("bad\xfftag"),
				WithExecHeaders(http.Header{"X-Bad\xff": {"valid"}}),
				WithExecHeaders(http.Header{"X-Value": {"bad\xffvalue"}}),
				WithExecHeaders(http.Header{"X-Value": {"bad\r\nvalue"}}),
			} {
				requireKind(t, c.Exec(t.Context(), "SELECT 1", opt), ErrorKindClientValidation)
			}
			for _, sql := range []string{"SELECT '\xff'", "SELECT '\x00'"} {
				requireKind(t, c.Exec(t.Context(), sql), ErrorKindClientValidation)
				requireKind(t, c.ExecFragment(t.Context(), RawFragment(sql)), ErrorKindClientValidation)
				_, err := c.QueryRaw(t.Context(), sql)
				requireKind(t, err, ErrorKindClientValidation)
			}
			runtimeWant(t, len(rec.Requests()), 0)
			runtimeMust(t, c.Exec(t.Context(), "SELECT 'é'\n", WithExecReplicaTag("replica"), WithExecHeaders(http.Header{"X-Value": {"valid\tvalue"}})))
			runtimeWant(t, rec.Requests()[0].Headers.Get("X-Value"), "valid\tvalue")
		})
	}
}

func TestRuntimeHTTPEmptyRoles(t *testing.T) {
	var requests []string
	rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.Path+":"+r.URL.Query().Get("role"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	c := runtimeClient(t, Config{Roles: []string{}, RoundTripper: rt})
	ctx := t.Context()
	requireNotSent := func(err error) {
		t.Helper()
		e := requireKind(t, err, ErrorKindClientValidation)
		runtimeWant(t, e.ExecutionState, ExecutionStateNotSent)
		if !strings.Contains(e.Error(), "SET ROLE NONE") {
			t.Fatalf("unexpected validation error: %v", e)
		}
	}
	requireNotSent(c.Exec(ctx, "SELECT 1"))
	_, err := c.QueryRaw(ctx, "SELECT 1")
	requireNotSent(err)
	requireNotSent(InsertJSONEachRow(ctx, c, TableRef{Name: "events"}, []map[string]any{{"id": 1}}))
	table := NewTable("events", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
	_, err = Batch(ctx, c, table)
	requireNotSent(err)
	withDefault := runtimeClient(t, Config{Roles: []string{"reader"}, RoundTripper: rt})
	requireNotSent(withDefault.Exec(ctx, "SELECT 1", WithExecRoles()))
	runtimeWant(t, len(requests), 0)

	runtimeMust(t, c.Ping(ctx))
	runtimeMust(t, c.Exec(ctx, "SELECT 1", WithExecRoles("analyst")))
	runtimeMust(t, withDefault.Exec(ctx, "SELECT 1"))
	if want := []string{"/ping:", "/:analyst", "/:reader"}; !reflect.DeepEqual(requests, want) {
		t.Fatalf("requests = %v, want %v", requests, want)
	}
}

type runtimeDeadlineOnlyContext struct {
	context.Context
	at time.Time
}

func (c runtimeDeadlineOnlyContext) Deadline() (time.Time, bool) { return c.at, true }

func TestRuntimeSocketDeadlineClassification(t *testing.T) {
	ctx := runtimeDeadlineOnlyContext{t.Context(), time.Now().Add(-time.Second)}
	err := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	out := requireKind(t, runtimeError(ctx, TransportRequest{}, err, ExecutionStateUnknown), ErrorKindTimeout)
	runtimeWant(t, out.ExecutionState, ExecutionStateUnknown)
	runtimeWant(t, errors.Is(out, context.DeadlineExceeded), true)
	runtimeMust(t, ctx.Err())
	out = requireKind(t, runtimeError(nil, TransportRequest{}, err, ExecutionStateUnknown), ErrorKindRequestFailed)
	runtimeWant(t, errors.Is(out, os.ErrDeadlineExceeded), true)
	ctx.at = time.Now().Add(time.Minute)
	requireKind(t, runtimeError(ctx, TransportRequest{}, err, ExecutionStateUnknown), ErrorKindRequestFailed)
}

func TestNativeRequestRolePresence(t *testing.T) {
	var cfg Config
	req := nativeRequest(TransportRequest{Roles: cfg.Roles})
	runtimeWant(t, req.HasRoles, false)
	runtimeWant(t, req.Roles == nil, true)
	WithRoles()(&cfg)
	req = nativeRequest(TransportRequest{Roles: cfg.Roles})
	runtimeWant(t, req.HasRoles, true)
	runtimeWant(t, req.Roles == nil, false)
	roles := []string{"reader"}
	req = nativeRequest(TransportRequest{Roles: roles})
	roles[0] = "different"
	runtimeWant(t, req.Roles[0], "reader")
}

func TestRuntimeErrorNormalization(t *testing.T) {
	contextErr := func(ctx context.Context, _ TransportRequest) (TransportResponse, error) {
		<-ctx.Done()
		return TransportResponse{}, ctx.Err()
	}
	c := runtimeClient(t, Config{Transport: runtimeTransportFunc(contextErr), RequestTimeout: 5 * time.Millisecond})
	err := c.Exec(t.Context(), "SELECT 1")
	runtimeWant(t, requireKind(t, err, ErrorKindTimeout).ExecutionState, ExecutionStateUnknown)
	req := TransportRequest{QueryID: "q", SessionID: "s", Operation: "SELECT", Timeout: time.Second}
	unsafe := &url.Error{URL: "http://user:secret@host", Err: errors.New("cannot connect")}
	err = runtimeError(t.Context(), req, unsafe, ExecutionStateUnknown)
	runtimeWant(t, errors.Unwrap(err), nil)
	ex := &tcp.Exception{Code: 60, Name: "UNKNOWN_TABLE", Nested: []*tcp.Exception{nil, {Code: 62, Name: "SYNTAX_ERROR"}}}
	err = runtimeError(t.Context(), req, ex, ExecutionStateUnknown)
	e := requireKind(t, err, ErrorKindRequestFailed)
	runtimeWant(t, e.QueryID, "q")
	runtimeWant(t, e.SessionID, "s")
	runtimeWant(t, e.RequestTimeout, time.Second)
	runtimeWant(t, e.Exception.Nested[1].Code, 62)
	runtimeWant(t, errors.Is(err, ex), true)
}

func TestRuntimeNativeExceptionNames(t *testing.T) {
	for _, tc := range []struct {
		test, name, message, want string
		code                      int32
	}{
		{"canonical", "DB::Exception", "missing (OTHER_NAME)", "UNKNOWN_TABLE", 60},
		{"message fallback", "DB::Exception", "failed (EARLIER) (CUSTOM_ERR_NAME).\n", "CUSTOM_ERR_NAME", 123456},
		{"empty wire name", "", "invalid query", "SYNTAX_ERROR", 62},
		{"symbolic wire name", "EXPLICIT_NAME", "missing (OTHER_NAME)", "EXPLICIT_NAME", 60},
		{"no trailing name", "DB::Exception", "failed (EARLIER) while executing", "DB::Exception", 123456},
	} {
		t.Run(tc.test, func(t *testing.T) {
			ex := &tcp.Exception{Code: tc.code, Name: tc.name, Message: tc.message, Stack: "server stack",
				Nested: []*tcp.Exception{{Code: 62, Name: "DB::Exception", Nested: []*tcp.Exception{
					{Code: 123456, Message: "nested failure (CUSTOM_NESTED)"},
				}}}}
			err := runtimeError(t.Context(), TransportRequest{}, ex, ExecutionStateUnknown)
			e := requireKind(t, err, ErrorKindRequestFailed)
			runtimeWant(t, e.ExecutionState, ExecutionStateRejected)
			runtimeWant(t, e.ClickHouseCode, int(tc.code))
			runtimeWant(t, e.ClickHouseName, tc.want)
			runtimeWant(t, e.Exception.Name, tc.want)
			runtimeWant(t, e.Exception.Message, tc.message)
			runtimeWant(t, e.Exception.Stack, "server stack")
			runtimeWant(t, e.Exception.Nested[0].Name, "SYNTAX_ERROR")
			runtimeWant(t, e.Exception.Nested[0].Nested[0].Name, "CUSTOM_NESTED")
			runtimeWant(t, errors.Unwrap(err), error(ex))
			runtimeWant(t, ex.Name, tc.name)
		})
	}
}

func TestRuntimeHTTPFormats(t *testing.T) {
	for _, format := range []string{"Native", "JSONEachRow"} {
		t.Run(format, func(t *testing.T) {
			rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
				if !strings.Contains(readRuntimeBody(t, r.Body), "FORMAT "+format) {
					t.Error("missing format")
				}
				var b bytes.Buffer
				switch format {
				case "Native":
					c := &nativeblock.ColUInt64{}
					c.Data = []uint64{7, 8}
					block, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "v", Column: c})
					runtimeMust(t, err)
					runtimeMust(t, block.EncodeTo(&b, nativeblock.RevisionTCP))
				case "JSONEachRow":
					b.WriteString("{\"v\":\"7\"}\n{\"v\":8}")
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(&b)}, nil
			})
			c := runtimeClient(t, Config{RoundTripper: rt, DefaultHTTPFormat: format})
			v, err := Select().Select1(As(Literal(UInt64(), uint64(1)), "v")).All(t.Context(), c)
			runtimeMust(t, err)
			runtimeWant(t, reflect.DeepEqual(v, []uint64{7, 8}), true)
		})
	}
	c, err := NewHTTPTransport(Config{Host: "bad"})
	runtimeWant(t, c, nil)
	requireKind(t, err, ErrorKindClientValidation)
	c, err = NewNativeTransport(Config{Addrs: []string{"bad"}})
	runtimeWant(t, c, nil)
	requireKind(t, err, ErrorKindClientValidation)
	for _, v := range []Compression{CompressionNone, CompressionGzip, CompressionDeflate, CompressionLZ4, CompressionZSTD} {
		if (v != CompressionNone) != (httpCompression(v) != httpch.CompressionNone) {
			t.Fatal(v)
		}
	}
}

func readRuntimeBody(t *testing.T, reader io.ReadCloser) string {
	t.Helper()
	defer reader.Close()
	data, err := io.ReadAll(reader)
	runtimeMust(t, err)
	return string(data)
}

func runtimeRead[T any](t *testing.T, f func() (T, error)) T {
	t.Helper()
	v, err := f()
	runtimeMust(t, err)
	return v
}

// A peer at the minimum supported revision exercises root Native adaptation.
type runtimeTCPPeer struct {
	r *wire.Reader
	w *wire.Writer
}

func (p runtimeTCPPeer) handshake(t *testing.T) {
	runtimeWant(t, runtimeRead(t, p.r.ReadUVarInt), uint64(tcp.ClientCodeHello))
	runtimeRead(t, p.r.ReadString)
	for range 3 {
		runtimeRead(t, p.r.ReadUVarInt)
	}
	for range 3 {
		runtimeRead(t, p.r.ReadString)
	}
	p.w.WriteUVarInt(tcp.ServerCodeHello)
	p.w.WriteString("ClickHouse")
	p.w.WriteUVarInt(26)
	p.w.WriteUVarInt(3)
	p.w.WriteUVarInt(tcp.MinRevision)
	p.w.WriteString("UTC")
	p.w.WriteString("test")
	p.w.WriteUVarInt(0)
	runtimeMust(t, p.w.Flush())
	runtimeRead(t, p.r.ReadString)
}

func (p runtimeTCPPeer) query(t *testing.T) (string, string, map[string]string) {
	runtimeWant(t, runtimeRead(t, p.r.ReadUVarInt), uint64(tcp.ClientCodeQuery))
	id := runtimeRead(t, p.r.ReadString)
	runtimeRead(t, p.r.ReadByte)
	for range 3 {
		runtimeRead(t, p.r.ReadString)
	}
	runtimeRead(t, p.r.ReadInt64)
	runtimeRead(t, p.r.ReadByte)
	for range 3 {
		runtimeRead(t, p.r.ReadString)
	}
	for range 3 {
		runtimeRead(t, p.r.ReadUVarInt)
	}
	runtimeRead(t, p.r.ReadString)
	for range 2 {
		runtimeRead(t, p.r.ReadUVarInt)
	}
	if runtimeRead(t, p.r.ReadBool) {
		runtimeRead(t, func() ([]byte, error) { return p.r.ReadRaw(24) })
		runtimeRead(t, p.r.ReadString)
		runtimeRead(t, p.r.ReadByte)
	}
	for range 3 {
		runtimeRead(t, p.r.ReadUVarInt)
	}
	readSettings := func() map[string]string {
		out := make(map[string]string)
		for {
			key := runtimeRead(t, p.r.ReadString)
			if key == "" {
				return out
			}
			runtimeRead(t, p.r.ReadUVarInt)
			out[key] = runtimeRead(t, p.r.ReadString)
		}
	}
	_ = readSettings()
	runtimeRead(t, p.r.ReadString)
	runtimeRead(t, p.r.ReadUVarInt)
	runtimeWant(t, runtimeRead(t, p.r.ReadUVarInt), uint64(0))
	sql := runtimeRead(t, p.r.ReadString)
	params := readSettings()
	runtimeWant(t, p.data(t).Rows, 0)
	return id, sql, params
}

func (p runtimeTCPPeer) data(t *testing.T) *nativeblock.Block {
	runtimeWant(t, runtimeRead(t, p.r.ReadUVarInt), uint64(tcp.ClientCodeData))
	runtimeRead(t, p.r.ReadString)
	block := new(nativeblock.Block)
	runtimeMust(t, block.Decode(p.r, nativeblock.RevisionTCP))
	return block
}

func (p runtimeTCPPeer) block(t *testing.T, tag uint64, name string, values ...uint64) {
	col := &nativeblock.ColUInt64{}
	col.Data = values
	block, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: name, Column: col})
	runtimeMust(t, err)
	p.w.WriteUVarInt(tag)
	p.w.WriteString("")
	runtimeMust(t, block.Encode(p.w, nativeblock.RevisionTCP))
	runtimeMust(t, p.w.Flush())
}

func (p runtimeTCPPeer) packet(t *testing.T, fields ...uint64) {
	for _, field := range fields {
		p.w.WriteUVarInt(field)
	}
	runtimeMust(t, p.w.Flush())
}

func runtimeNativeDial(t *testing.T, serve func(runtimeTCPPeer)) func(context.Context, string, string) (net.Conn, error) {
	var children sync.WaitGroup
	t.Cleanup(children.Wait)
	return func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		_ = server.SetDeadline(time.Now().Add(2 * time.Second))
		children.Go(func() {
			defer server.Close()
			peer := runtimeTCPPeer{wire.NewReader(server), wire.NewWriter(server)}
			peer.handshake(t)
			serve(peer)
		})
		return client, nil
	}
}

func TestRuntimeNativeQueryAndPin(t *testing.T) {
	var connections atomic.Int64
	dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
		connections.Add(1)
		id, sql, params := peer.query(t)
		runtimeWant(t, id, "native_test")
		runtimeWant(t, sql, "SELECT {x:UInt64}")
		runtimeWant(t, strings.Contains(params["x"], "9"), true)
		peer.block(t, tcp.ServerCodeData, "x", 9)
		peer.packet(t, tcp.ServerCodeProgress, 1, 2, 3, 4, 5)
		peer.packet(t, tcp.ServerCodeProfileInfo, 1, 1, 2, 1, 10, 1)
		peer.block(t, tcp.ServerCodeTotals, "x", 9)
		peer.block(t, tcp.ServerCodeExtremes, "x", 9, 9)
		peer.packet(t, tcp.ServerCodeEndOfStream)
		runtimeWant(t, runtimeRead(t, peer.r.ReadUVarInt), uint64(tcp.ClientCodePing))
		peer.packet(t, tcp.ServerCodePong)
	})
	c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial, Pool: PoolConfig{MaxIdleConns: 1}})
	_, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
		rows, err := s.QueryRaw(ctx, "SELECT {x:UInt64}", WithTypedExecParam("x", UInt64().TypeInfo(), uint64(9)), WithQueryID("native_test"))
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		runtimeWant(t, rows.Columns()[0].Name, "x")
		runtimeWant(t, rows.Next(), true)
		runtimeWant[any](t, rows.Row()[0], uint64(9))
		runtimeWant(t, rows.Next(), false)
		runtimeMust(t, rows.Err())
		totals, ok := rows.Totals()
		runtimeWant(t, ok, true)
		runtimeWant[any](t, totals[0], uint64(9))
		extremes, ok := rows.Extremes()
		runtimeWant(t, ok, true)
		runtimeWant(t, len(extremes), 2)
		runtimeWant(t, rows.Statistics().RowsBeforeLimitAtLeast, uint64(10))
		runtimeWant(t, rows.Statistics().RowsRead, uint64(1))
		err = s.Exec(ctx, "SELECT 1")
		requireKind(t, err, ErrorKindSession)
		return 1, nil
	}, WithSessionName("native_session"))
	runtimeMust(t, err)
	runtimeWant(t, connections.Load(), int64(1))
	for _, compression := range []Compression{CompressionLZ4, CompressionZSTD} {
		v, err := NewNativeTransport(Config{Compression: compression, ZSTDCompress: func(dst, src []byte) ([]byte, error) { return append(dst, src...), nil },
			ZSTDDecompress: func(dst, src []byte, _ int) ([]byte, error) { return append(dst, src...), nil }})
		runtimeMust(t, err)
		tr := v.(*nativeTransport)
		if tr.cfg.Compression != chframe.MethodLZ4 && tr.cfg.Compression != chframe.MethodZSTD {
			t.Fatal(tr.cfg.Compression)
		}
		runtimeMust(t, tr.Close())
	}
}

func TestRuntimeHTTPZSTDCodecs(t *testing.T) {
	encode := func(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }
	decode := func(dst, src []byte, size int) ([]byte, error) {
		if len(src) != size {
			return nil, errors.New("wrong frame size")
		}
		return append(dst, src...), nil
	}
	roundTripper := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.URL.Path == "/ping" {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Ok."))}, nil
		}
		runtimeWant(t, r.URL.Query().Get("compress"), "1")
		runtimeWant(t, r.URL.Query().Get("decompress"), "1")
		runtimeWant(t, r.URL.Query().Get("network_compression_method"), "ZSTD")
		b, err := io.ReadAll(r.Body)
		runtimeMust(t, err)
		runtimeWant(t, b[chframe.ChecksumSize], byte(chframe.MethodZSTD))
		decoded, err := io.ReadAll(chframe.NewFrameReader(bytes.NewReader(b), chframe.WithZSTD(nil, decode)))
		runtimeMust(t, err)
		runtimeWant(t, string(decoded), "SELECT 1")
		frame, err := chframe.NewFrameWriter(chframe.MethodZSTD, chframe.WithZSTD(encode, nil)).Compress([]byte("response"))
		runtimeMust(t, err)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(frame))}, nil
	})
	c := runtimeClient(t, Config{
		RoundTripper: roundTripper, Compression: CompressionZSTD, RequestCompression: CompressionZSTD,
		ZSTDCompress: encode, ZSTDDecompress: decode,
	})
	res, err := c.ExecRaw(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	runtimeWant(t, string(res.Body), "response")
	runtimeMust(t, c.Ping(t.Context()))
}

func TestRuntimeNativeRequestConfiguration(t *testing.T) {
	transport, err := NewNativeTransport(Config{})
	runtimeMust(t, err)
	tr := transport.(*nativeTransport)
	defer tr.Close()
	unchanged, err := tr.forRequest(TransportRequest{})
	runtimeMust(t, err)
	runtimeWant(t, unchanged, tr)
	opts := TransportRequest{Compression: new(CompressionLZ4), AuthOverride: &Auth{Username: "override"}}
	changed, err := tr.forRequest(opts)
	runtimeMust(t, err)
	runtimeWant(t, changed.cfg.Username, "override")
	runtimeWant(t, changed.cfg.Compression, chframe.MethodLZ4)
	runtimeMust(t, changed.Close())
	pinned, _, err := tr.pin(0)
	runtimeMust(t, err)
	defer pinned.Close()
	_, err = pinned.forRequest(opts)
	requireKind(t, err, ErrorKindSession)
	for _, req := range []TransportRequest{
		{Compression: new(CompressionDeflate)}, {Compression: new(CompressionZSTD)},
		{AuthOverride: &Auth{Mode: AuthHeaders}}, {AuthOverride: &Auth{Mode: AuthMTLS}},
	} {
		_, err := tr.forRequest(req)
		requireKind(t, err, ErrorKindClientValidation)
	}
}
