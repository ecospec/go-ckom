package httpch

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
)

const traceExample = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testTransport(t *testing.T, cfg Config) *Transport {
	t.Helper()
	tr, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func mustError(t *testing.T, err error, kind Kind, state ExecutionState) *Error {
	t.Helper()
	e, ok := errors.AsType[*Error](err)
	if !ok || e.Kind != kind || e.ExecutionState != state {
		t.Fatalf("want %s / %s, got %#v (%v)", kind, state, err, err)
	}
	return e
}

func readBody(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Error(err)
	}
	return b
}

func TestStatementWire(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantQuery := url.Values{
			"query_id": {"request_1"}, "session_id": {"session-2"}, "session_check": {"1"},
			"session_timeout": {"17"}, "database": {"default"}, "role": {"reader", "analyst"},
			"quota_key": {"team/a"}, "setting": {"4"}, "client_only": {"1"},
			"date_time_output_format": {"iso"}, "http_write_exception_in_output_format": {"0"},
			"output_format_json_quote_64bit_integers": {"1"}, "output_format_json_quote_decimals": {"1"},
			"http_wait_end_of_query": {"0"}, "async_insert": {"1"}, "wait_for_async_insert": {"1"},
		}
		if q := r.URL.Query(); !reflect.DeepEqual(q, wantQuery) {
			t.Errorf("URL query = %v, want %v", q, wantQuery)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/proxy/ch" {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
		}
		wantHeaders := map[string]string{
			"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("café:密码")),
			"X-Layer":       "request", "X-Plugin": "plugin", "X-Client": "client",
			"X-Session": "session", tagHeader: "replica-2", "User-Agent": "request-app",
			"traceparent": traceExample, "tracestate": "acme=abc",
		}
		for key, want := range wantHeaders {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		for _, key := range []string{userHeader, keyHeader, certHeader, "Content-Encoding", "Accept-Encoding"} {
			if r.Header.Get(key) != "" {
				t.Errorf("unexpected header %s", key)
			}
		}
		if values := r.Header.Values("Authorization"); len(values) != 1 {
			t.Errorf("auth values = %q", values)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.FormValue("query"); got != "SELECT {arg:String}, {ts:DateTime('UTC')} /* trailing */\nFORMAT JSON" {
			t.Errorf("SQL = %q", got)
		}
		for key, want := range map[string]string{
			"param_arg": "a\\tb\\n", "param_raw": "x&y=+", "param_ts": "2024-01-02 01:04:05", "param_orm_param1": "13",
		} {
			if got := r.FormValue(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		w.Header().Set("X-ClickHouse-Query-Id", "actual_1")
		w.Header().Set("X-ClickHouse-Format", "JSON")
		w.Header().Set("X-ClickHouse-Timezone", "UTC")
		w.Header().Set("X-ClickHouse-Summary", `{"read_rows":"1"}`)
		fmt.Fprint(w, `{"meta":[{"name":"i","type":"UInt64"}],"data":[{"i":"18446744073709551615"}],"rows":"1","rows_before_limit_at_least":2,"statistics":{"elapsed":"0.125","rows_read":"18446744073709551615","bytes_read":9},"totals":{"i":"2"},"extremes":{"min":{},"max":{}}}`)
	}))
	defer s.Close()

	tr := testTransport(t, Config{
		Host: s.URL, Pathname: "proxy/ch", Database: "analytics", Username: "café", Password: "密码",
		Application: "app", Roles: []string{"unused"}, QuotaKey: "team/a",
		Settings:      Settings{"setting": 1, "async_insert": false, "client_only": true},
		Headers:       http.Header{"x-layer": {"client"}, "x-client": {"client"}},
		PluginHeaders: http.Header{"x-Layer": {"plugin"}, "x-plugin": {"plugin"}, "aUtHoRiZaTiOn": {"plugin"}},
		Session: SessionOptions{ID: "inherited", ReplicaTag: "base-replica", Settings: Settings{"setting": 2},
			Headers: http.Header{"X-LaYeR": {"session"}, "x-session": {"session"}}},
	})
	got, err := tr.QueryJSON(t.Context(), QueryRequest{
		SQL: "SELECT {arg:String}, {ts:DateTime('UTC')}; /* trailing */",
		RequestOptions: RequestOptions{
			Session: SessionOptions{ID: "session-2", Check: true, Timeout: 17, Settings: Settings{"setting": 3}},
			QueryID: "request_1", Database: "default", Roles: []string{"reader", "analyst"}, ReplicaTag: "replica-2",
			Settings: Settings{"setting": "request", "async_insert": float64(1)},
			ForcedSettings: Settings{"setting": uint32(4), "http_wait_end_of_query": float32(0),
				"Http_Write_Exception_In_Output_Format": 99, "output_format_json_quote_decimals": false},
			Headers: http.Header{"x-layer": {"request"}, "user-AGENT": {"request-app"}, "aUtHoRiZaTiOn": {"Bearer bypass"},
				"x-CLICKHOUSE-User": {"wrong"}, "X-ClickHouse-Key": {"wrong"}, certHeader: {"on"},
				"x-CLICKHOUSE-REPLICA-TAG": {"wrong"}, "cOnTeNt-tYpE": {"wrong"}, "ACCEPT-encoding": {"gzip"}, "Content-encoding": {"gzip"}},
			TraceContext: TraceContext{TraceParent: traceExample, TraceState: "acme=abc"},
		},
		Params: map[string]Param{
			"arg":        {Type: chtype.MustParse("String"), Value: "a\tb\n"},
			"ts":         {Type: chtype.MustParse("DateTime('Asia/Singapore')"), Value: time.Date(2024, 1, 2, 9, 4, 5, 0, time.FixedZone("+08", 8*3600))},
			"orm_param1": {Type: chtype.MustParse("UInt8"), Value: uint8(9)},
		},
		RawParams:      map[string]string{"arg": "raw loses", "raw": "x&y=+"},
		InternalParams: map[string]Param{"orm_param1": {Type: chtype.MustParse("UInt8"), Value: uint8(13)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Meta) != 1 || got.Meta[0].Type != "UInt64" || len(got.Data) != 1 ||
		string(got.Data[0]["i"]) != `"18446744073709551615"` || got.Rows != 1 || *got.RowsBeforeLimitAtLeast != 2 ||
		*got.Statistics != (JSONStatistics{0.125, ^uint64(0), 9}) || string(got.Totals) != `{"i":"2"}` ||
		string(got.Extremes) != `{"min":{},"max":{}}` {
		t.Fatalf("JSON envelope = %+v", got)
	}
	meta := got.MetaHeaders
	if meta.QueryID != "actual_1" || meta.SessionID != "session-2" || meta.Format != "JSON" ||
		meta.Timezone != "UTC" || meta.Summary != `{"read_rows":"1"}` || meta.HTTPStatus != 200 {
		t.Errorf("metadata = %+v", meta)
	}
}

func TestRequestValidationBeforeUpload(t *testing.T) {
	var calls atomic.Int64
	tr := testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("unexpected request")
	})})
	producer := func(context.Context, func([]byte) error) error {
		calls.Add(1)
		return nil
	}
	for _, req := range []InsertRequest{
		{Table: "bad; DROP TABLE x"}, {Table: "too.many.parts"}, {Table: "t", Columns: []string{"bad column"}},
		{Table: "t", SQL: "INSERT INTO t"}, {SQL: "SELECT 1"}, {SQL: "INSERT INTO t; SELECT 1"},
		{SQL: "INSERT INTO t FORMAT CSV"}, {SQL: "INSERT INTO t /*"},
		{Table: "t", QueryID: "bad id"}, {Table: "t", SessionID: "bad id"},
		{Table: "t", SessionTimeout: -1}, {Table: "t", SessionCheck: true},
		{Table: "t", SessionID: "id", SessionCheck: true, DisableSession: true},
		{Table: "t", Headers: http.Header{"x-bad\n": {"safe"}}},
		{Table: "t", Headers: http.Header{"": {"safe"}}},
		{Table: "t", Headers: http.Header{"X-Test": {"a\x00b"}}},
		{Table: "t", Headers: http.Header{"X-Test": {"a\rb"}}},
		{Table: "t", TraceContext: TraceContext{TraceParent: "bad"}},
		{Table: "t", TraceContext: TraceContext{TraceParent: "00-00000000000000000000000000000000-00f067aa0ba902b7-01"}},
		{Table: "t", TraceContext: TraceContext{TraceState: "bad\n"}},
		{Table: "t", Headers: http.Header{"traceparent": {traceExample, traceExample}}},
		{Table: "t", ReplicaTag: "bad\n"}, {Table: "t", RequestTimeout: -time.Second},
		{Table: "t", Compression: new(Compression(255))},
		{Table: "t", AuthOverride: &Auth{Mode: AuthBasic, Username: "u:bad"}},
		{Table: "t", AuthOverride: &Auth{Mode: AuthBearer, JWTProvider: func(context.Context) (string, error) { return "", nil }}},
		{Table: "t", AuthOverride: &Auth{Mode: AuthBearer, JWTProvider: func(context.Context) (string, error) {
			return "", errors.New("sensitive provider error")
		}}},
		{Table: "t", Settings: Settings{"bad setting": 1}},
		{Table: "t", Settings: Settings{"nil": nil}},
		{Table: "t", RawParams: map[string]string{"foo.bar": "value"}},
		{Table: "t", RawParams: map[string]string{"ORM_param1": "value"}},
		{Table: "t", Params: map[string]Param{"broken-key": {}}},
		{Table: "t", Params: map[string]Param{"n": {Type: chtype.MustParse("UInt8"), Value: "NaN"}}},
		{Table: "t", Params: map[string]Param{"d": {Type: chtype.MustParse("Array(DateTime)"), Value: []any{time.Now(), "bad"}}}},
		{Table: "t", Settings: Settings{"async_insert": 1, "wait_for_async_insert": false}},
		{Table: "t", Settings: Settings{"async_insert": true, "wait_for_async_insert": float64(0)}},
		{Table: "t", Settings: Settings{"ASYNC_INSERT": "TrUe", "wait_for_async_insert": "FaLsE"}},
		{Table: "t", Settings: Settings{"async_insert": uint8(1), "wait_for_async_insert": int8(0)}},
		{Table: "t", Settings: Settings{"enable_http_compression": "true"}},
		{Table: "t", Compression: new(CompressionGzip), Settings: Settings{"enable_http_compression": 0}},
	} {
		err := tr.InsertJSONEachRowStream(t.Context(), req, producer)
		if err == nil {
			t.Errorf("accepted invalid request %+v", req)
		} else {
			mustError(t, err, KindClientValidation, StateNotSent)
			if strings.Contains(fmt.Sprintf("%+v %#v", err, err), "sensitive provider error") {
				t.Error("provider cause leaked")
			}
		}
	}
	for _, name := range []string{"quERy", "Query_ID", "DaTaBaSe", "SESSION_ID", "Session_Timeout",
		"session_check", "Role", "Default_Format", "User", "Username", "Password", "PaRaM_v"} {
		req := InsertRequest{Table: "events", ForcedSettings: Settings{name: "value"}}
		mustError(t, tr.InsertJSONEachRowStream(t.Context(), req, producer), KindClientValidation, StateNotSent)
	}
	mustError(t, tr.InsertJSONEachRowStream(t.Context(), InsertRequest{}, nil), KindClientValidation, StateNotSent)
	if got := calls.Load(); got != 0 {
		t.Fatalf("preflight touched producer or network %d times", got)
	}
}

func TestRequestMetadataValidation(t *testing.T) {
	tr := testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid metadata reached the transport")
		return nil, nil
	})})
	for _, value := range []string{"a\r\nb", "a\x00b", "a\x1fb", "a\x7fb", "a\xffb", "a\tb"} {
		configs := []Config{
			{Application: value}, {QuotaKey: value}, {Roles: []string{value}},
			{Settings: Settings{"custom": value}}, {Session: SessionOptions{Settings: Settings{"custom": value}}},
		}
		requests := []RequestOptions{
			{QuotaKey: value}, {Roles: []string{value}}, {Settings: Settings{"custom": value}},
			{Session: SessionOptions{Settings: Settings{"custom": value}}}, {ForcedSettings: Settings{"custom": value}},
		}
		if value != "a\tb" {
			header := http.Header{"X-Test": {value}}
			configs = append(configs, Config{Headers: header})
			requests = append(requests, RequestOptions{Headers: header, PluginHeaders: header})
		}
		for _, cfg := range configs {
			_, err := New(cfg)
			mustError(t, err, KindClientValidation, StateNotSent)
		}
		for _, opts := range requests {
			_, err := tr.Command(t.Context(), CommandRequest{SQL: "SELECT 1", RequestOptions: opts})
			mustError(t, err, KindClientValidation, StateNotSent)
		}
	}
	_, err := New(Config{Roles: []string{"default-role"}})
	mustError(t, err, KindClientValidation, StateNotSent)
	_, err = tr.Endpoint(t.Context(), EndpointRequest{Path: "/ping", Roles: []string{"default-role"}})
	mustError(t, err, KindClientValidation, StateNotSent)
	testTransport(t, Config{
		Application: "应用", QuotaKey: "team/组", Roles: []string{"default_role"},
		Settings: Settings{"custom": "✓"}, Headers: http.Header{"X-Test": {"a\tb"}},
	})
}

func TestEmptyRolesFailBeforeHTTP(t *testing.T) {
	for _, test := range []struct {
		name              string
		defaults, request []string
	}{
		{name: "empty default", defaults: []string{}},
		{name: "empty override", defaults: []string{"reader"}, request: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var paths, roles []string
			tr := testTransport(t, Config{Roles: test.defaults, RoundTripper: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.URL.Path)
				roles = append(roles, r.URL.Query()["role"]...)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
			})})
			ctx := t.Context()
			q := QueryRequest{SQL: "SELECT 1", Roles: test.request}
			ins := InsertRequest{Table: "events", Roles: test.request}
			var uploads atomic.Int64
			check := func(err error) {
				t.Helper()
				e := mustError(t, err, KindClientValidation, StateNotSent)
				if !strings.Contains(e.Error(), "SET ROLE NONE") {
					t.Fatalf("unexpected validation error: %v", e)
				}
			}
			_, err := tr.Command(ctx, CommandRequest{QueryRequest: q})
			check(err)
			_, err = tr.QueryJSON(ctx, q)
			check(err)
			_, err = tr.QueryJSONEachRow(ctx, q)
			check(err)
			_, err = tr.QueryNative(ctx, q)
			check(err)
			_, err = tr.QueryRowBinaryWithNamesAndTypes(ctx, q)
			check(err)
			check(tr.InsertJSONEachRowStream(ctx, ins, func(context.Context, func([]byte) error) error {
				uploads.Add(1)
				return nil
			}))
			check(tr.InsertNativeStream(ctx, ins, func(context.Context, func(*nativeblock.Block) error) error {
				uploads.Add(1)
				return nil
			}))
			_, err = tr.Endpoint(ctx, EndpointRequest{Path: "/ping", Roles: []string{}})
			check(err)
			_, err = tr.prepare(ctx, q.RequestOptions, true)
			check(err)
			if len(paths) != 0 || uploads.Load() != 0 {
				t.Fatalf("validation reached HTTP or an upload: paths=%v, uploads=%d", paths, uploads.Load())
			}

			if err := tr.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			q.Roles = []string{"analyst"}
			if _, err := tr.Command(ctx, CommandRequest{QueryRequest: q}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(paths, []string{"/ping", "/"}) || !slices.Equal(roles, []string{"analyst"}) {
				t.Fatalf("unexpected requests: paths=%v, roles=%v", paths, roles)
			}
		})
	}
}

func TestSQLFormat(t *testing.T) {
	for _, tc := range []struct{ sql, format, want string }{
		{"SELECT * FORMAT json /* x */; -- tail", "JSON", "SELECT * FORMAT json /* x */ -- tail"},
		{"SELECT (1)FORMAT JSON", "JSON", "SELECT (1)FORMAT JSON"},
		{"SELECT 1 FORMAT\"JSON\"", "JSON", "SELECT 1 FORMAT\"JSON\""},
		{"SELECT 1 FORMAT /* nested /* */ comment */ `JSON` # tail", "JSON", "SELECT 1 FORMAT /* nested /* */ comment */ `JSON` # tail"},
		{"SELECT 'x FORMAT CSV'; -- comment", "JSON", "SELECT 'x FORMAT CSV' -- comment\nFORMAT JSON"},
		{"SELECT 'x' -- FORMAT CSV", "JSON", "SELECT 'x' -- FORMAT CSV\nFORMAT JSON"},
		{"SELECT \"some FORMAT CSV\"", "JSON", "SELECT \"some FORMAT CSV\"\nFORMAT JSON"},
		{"SELECT $t$ FORMAT CSV$t$", "JSON", "SELECT $t$ FORMAT CSV$t$\nFORMAT JSON"},
		{"SELECT format test", "JSON", "SELECT format test\nFORMAT JSON"},
		{"SELECT 2 * format alias FROM events", "JSON", "SELECT 2 * format alias FROM events\nFORMAT JSON"},
		{"SELECT x * format alias", "JSON", "SELECT x * format alias\nFORMAT JSON"},
		{"SELECT t.* FORMAT JSON", "JSON", "SELECT t.* FORMAT JSON"},
		{"SELECT * FROM format test", "JSON", "SELECT * FROM format test\nFORMAT JSON"},
		{"SELECT t.format test FROM t", "JSON", "SELECT t.format test FROM t\nFORMAT JSON"},
		{"SELECT 1 FORMAT CSV", "", "SELECT 1 FORMAT CSV"},
		{"SELECT 1 FORMAT CSV", "CSV", "SELECT 1 FORMAT CSV"},
		{"SELECT 1 FORMAT JSONEachRow", "JSONEachRow", "SELECT 1 FORMAT JSONEachRow"},
		{"SELECT 1 FORMAT Native", "Native", "SELECT 1 FORMAT Native"},
		{"SELECT 1", "Parquet", "SELECT 1\nFORMAT Parquet"},
		{"SELECT * FROM t GROUP BY ALL FORMAT JSON", "JSON", "SELECT * FROM t GROUP BY ALL FORMAT JSON"},
		{"SELECT * FROM t ORDER BY ALL FORMAT JSON", "JSON", "SELECT * FROM t ORDER BY ALL FORMAT JSON"},
		{"SELECT 1 /* FORMAT CSV */", "JSON", "SELECT 1 /* FORMAT CSV */\nFORMAT JSON"},
	} {
		got, err := statementSQL(tc.sql, tc.format)
		if err != nil || got != tc.want {
			t.Errorf("statementSQL(%q) = %q, %v, want %q", tc.sql, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ sql, format string }{
		{"SELECT 1 FORMAT CSV", "JSON"}, {"SELECT 1 FORMAT CSV", "JSONEachRow"}, {"SELECT * FORMAT CSV", "JSON"}, {"SELECT 1", "bad format"},
		{"SELECT '\x00'", "JSON"}, {"SELECT 1; SELECT 2", "JSON"}, {"/* only */", "JSON"},
	} {
		_, err := statementSQL(tc.sql, tc.format)
		mustError(t, err, KindClientValidation, StateNotSent)
	}
}

func TestDSNAndAuth(t *testing.T) {
	var providers atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, basic := r.BasicAuth()
		switch r.Header.Get("X-Case") {
		case "dsn":
			if !basic || user != "a@b" || pass != "p:é" || r.URL.User != nil ||
				r.URL.Path != "/" || r.URL.Query().Get("database") != "db name" || r.URL.Query().Has("old") {
				t.Errorf("DSN request mismatch")
			}
		case "headers":
			if basic || r.Header.Get("Authorization") != "" || r.Header.Get(userHeader) != "header-user" ||
				!slices.Equal(r.Header.Values(keyHeader), []string{""}) || r.Header.Get(certHeader) != "" {
				t.Errorf("password header auth mismatch")
			}
		case "bearer":
			if r.Header.Get("Authorization") != fmt.Sprintf("Bearer t%d", providers.Load()) ||
				r.Header.Get(userHeader) != "" || r.Header.Get(keyHeader) != "" {
				t.Errorf("bearer auth mismatch")
			}
		case "static":
			if r.Header.Get("Authorization") != "Bearer static.token" {
				t.Errorf("static bearer auth mismatch")
			}
		case "auto":
			if r.Header.Get("Authorization") != "Custom auth" {
				t.Errorf("custom auth mismatch")
			}
		}
		if r.Header.Get("User-Agent") != "application" {
			t.Errorf("User-Agent: %q", r.Header.Get("User-Agent"))
		}
		if id, err := uuid.Parse(r.URL.Query().Get("query_id")); err != nil || id[6]>>4 != 4 {
			t.Errorf("query_id is not a UUIDv4: %v, %v", id, err)
		}
		fmt.Fprint(w, "ok")
	}))
	defer s.Close()
	dsn := "http://a%40b:p%3A%C3%A9@" + strings.TrimPrefix(s.URL, "http://") + "/db%20name?old=1"
	tr := testTransport(t, Config{DatabaseURL: dsn, Application: "application"})
	command := func(tr *Transport, which string, override *Auth) error {
		_, err := tr.Command(t.Context(), CommandRequest{
			SQL: "SELECT 1", Headers: http.Header{"X-Case": {which}, "aUThorization": {"Custom auth"}},
			AuthOverride: override,
		})
		return err
	}
	if err := command(tr, "dsn", nil); err != nil {
		t.Fatal(err)
	}
	if tr.endpoints[0].User != nil || tr.cfg.DatabaseURL != "" {
		t.Fatal("stored URL contains credentials")
	}
	mustError(t, command(tr, "dsn", &Auth{Username: "other"}), KindClientValidation, StateNotSent)

	tr = testTransport(t, Config{DatabaseURL: s.URL, Application: "application"})
	for _, tc := range []struct {
		name string
		auth *Auth
	}{
		{"headers", &Auth{Mode: AuthHeaders, Username: "header-user"}},
		{"static", &Auth{BearerToken: "static.token"}},
		{"auto", nil},
	} {
		if err := command(tr, tc.name, tc.auth); err != nil {
			t.Fatal(err)
		}
	}
	key := new(int)
	ctx := context.WithValue(t.Context(), key, "caller")
	tr = testTransport(t, Config{Host: s.URL, Application: "application", AuthMode: AuthBearer,
		JWTProvider: func(ctx context.Context) (string, error) {
			if ctx.Value(key) != "caller" {
				t.Error("lost caller context")
			}
			return fmt.Sprintf("t%d", providers.Add(1)), nil
		},
	})
	for range 2 {
		_, err := tr.Command(ctx, CommandRequest{SQL: "SELECT 1", Headers: http.Header{"X-Case": {"bearer"},
			userHeader: {"bypass"}, keyHeader: {"bypass"}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if providers.Load() != 2 {
		t.Fatal("JWT provider was not invoked per request")
	}
}

func TestDSNErrorsAreSafe(t *testing.T) {
	const secret = "MARKER_CREDENTIAL_SECRET"
	for _, cfg := range []Config{
		{DatabaseURL: "http://" + secret + ":%xx@localhost/db"},
		{DatabaseURL: "http://user:" + secret + "@[::1/db"},
		{DatabaseURL: "ftp://user:" + secret + "@localhost/db"},
		{DatabaseURL: "http://user:" + secret + "@localhost:99999/db"},
		{DatabaseURL: "http://:" + secret + "@localhost/db"},
		{DatabaseURL: "http://user%3Aname:" + secret + "@localhost/db"},
		{DatabaseURL: "http://user:%0a" + secret + "@localhost/db"},
		{DatabaseURL: "http://user:%ff" + secret + "@localhost/db"},
		{DatabaseURL: "http://user:" + secret + "@localhost/db", Username: "other"},
		{Host: "http://user:" + secret + "@localhost"},
		{Endpoints: []string{"http://user:" + secret + "@localhost"}},
		{Endpoints: []string{"http://localhost"}, Pathname: secret},
		{Host: "http://localhost", Pathname: "../" + secret},
		{Host: "http://localhost", Password: "\n" + secret},
		{Host: "http://localhost", BearerToken: "a " + secret},
		{AuthMode: AuthBearer, BearerToken: secret, JWTProvider: func(context.Context) (string, error) { return "", nil }},
		{AuthMode: AuthMode(255)},
		{Failover: Failover(255)}, {Compression: Compression(255)}, {RequestTimeout: -1},
		{ProxyURL: &url.URL{Scheme: "unsupported", User: url.UserPassword("user", secret)}},
		{TransportFunc: func(*http.Transport) http.RoundTripper { return nil }},
		{RoundTripper: http.DefaultTransport, TransportFunc: func(tr *http.Transport) http.RoundTripper { return tr }},
	} {
		_, err := New(cfg)
		e := mustError(t, err, KindClientValidation, StateNotSent)
		if e.Unwrap() != nil || strings.Contains(fmt.Sprintf("%v %+v %#v", e, e, e), secret) {
			t.Errorf("unsafe configuration error: %#v", e)
		}
	}
}

func TestExternalTablesMultipartAndValidation(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("ext_ids_structure") != "id UInt64, tag String" || q.Get("ext_ids_format") != "TabSeparated" {
			t.Errorf("external table query params = %v", q)
		}
		if r.Header.Get("Content-Encoding") != "" || q.Has("decompress") {
			t.Errorf("unexpected body compression on external table multipart: hdr=%v q=%v", r.Header, q)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.FormValue("query"); got != "SELECT id FROM ext_ids WHERE id > {min_id:UInt64}\nFORMAT JSON" {
			t.Errorf("query = %q", got)
		}
		if got := r.FormValue("param_min_id"); got != "10" {
			t.Errorf("param_min_id = %q", got)
		}
		f, hdr, err := r.FormFile("ext_ids")
		if err != nil {
			t.Errorf("missing file part ext_ids: %v", err)
			return
		}
		defer f.Close()
		if hdr.Filename != "ext_ids" {
			t.Errorf("filename = %q", hdr.Filename)
		}
		data := readBody(t, f)
		if string(data) != "11\talpha\n22\tbeta\n" {
			t.Errorf("file data = %q", string(data))
		}
		fmt.Fprint(w, `{"meta":[{"name":"id","type":"UInt64"}],"data":[{"id":"11"}],"rows":1}`)
	}))
	defer s.Close()

	tr := testTransport(t, Config{Host: s.URL, RequestCompression: CompressionLZ4})
	got, err := tr.QueryJSON(t.Context(), QueryRequest{
		SQL:    "SELECT id FROM ext_ids WHERE id > {min_id:UInt64}",
		Params: map[string]Param{"min_id": {Type: chtype.MustParse("UInt64"), Value: uint64(10)}},
		ExternalTables: []ExternalTable{{
			Name:      "ext_ids",
			Structure: "id UInt64, tag String",
			Format:    "TabSeparated",
			Data:      []byte("11\talpha\n22\tbeta\n"),
		}},
	})
	if err != nil || got.Rows != 1 {
		t.Fatalf("external table query = %+v, %v", got, err)
	}

	// Validation errors fail before hitting HTTP.
	for _, bad := range [][]ExternalTable{
		{{Name: "bad name", Structure: "id UInt64"}},
		{{Name: "dup", Structure: "id UInt64"}, {Name: "dup", Structure: "id UInt64"}},
		{{Name: "t", Structure: ""}},
		{{Name: "t", Structure: "id\nUInt64"}},
		{{Name: "t", Structure: "id UInt64", Format: "bad format"}},
	} {
		_, err := tr.QueryJSON(t.Context(), QueryRequest{SQL: "SELECT 1", ExternalTables: bad})
		mustError(t, err, KindClientValidation, StateNotSent)
	}
	err = tr.InsertJSONEachRow(t.Context(), InsertRequest{
		Table: "events",
		QueryRequest: QueryRequest{
			ExternalTables: []ExternalTable{{Name: "t", Structure: "id UInt64", Data: []byte("1\n")}},
		},
	}, [][]byte{[]byte(`{"id":1}`)})
	mustError(t, err, KindClientValidation, StateNotSent)
}

func TestParameterizedMultipartSkipsRequestCompression(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           Compression
		wantAcceptEnc  string
		wantCompressQ  bool
	}{
		{"gzip", CompressionGzip, "gzip", false},
		{"deflate", CompressionDeflate, "deflate", false},
		{"lz4", CompressionLZ4, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Content-Encoding") != "" {
					t.Errorf("Content-Encoding set on multipart body: %q", r.Header.Get("Content-Encoding"))
				}
				if r.URL.Query().Has("decompress") {
					t.Errorf("decompress query param set on multipart body: %v", r.URL.Query())
				}
				if r.Header.Get("Accept-Encoding") != tc.wantAcceptEnc {
					t.Errorf("Accept-Encoding = %q, want %q", r.Header.Get("Accept-Encoding"), tc.wantAcceptEnc)
				}
				if r.URL.Query().Has("compress") != tc.wantCompressQ {
					t.Errorf("compress param = %v, want %v", r.URL.Query().Has("compress"), tc.wantCompressQ)
				}
				if err := r.ParseMultipartForm(1 << 20); err != nil {
					t.Errorf("multipart parse failed (body compressed?): %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				if r.FormValue("param_n") != "42" {
					t.Errorf("param_n = %q", r.FormValue("param_n"))
				}
				if tc.wantAcceptEnc != "" {
					w.Header().Set("Content-Encoding", tc.wantAcceptEnc)
				}
				enc := compressionWriter(w, tc.mode)
				_, _ = io.WriteString(enc, `{"meta":[{"name":"n","type":"Int32"}],"data":[{"n":42}],"rows":1}`)
				if err := enc.Close(); err != nil {
					t.Error(err)
				}
			}))
			defer s.Close()

			tr := testTransport(t, Config{Host: s.URL, Compression: tc.mode, RequestCompression: tc.mode})
			res, err := tr.QueryJSON(t.Context(), QueryRequest{
				SQL:    "SELECT {n:Int32}",
				Params: map[string]Param{"n": {Type: chtype.MustParse("Int32"), Value: int32(42)}},
			})
			if err != nil || res.Rows != 1 {
				t.Fatalf("query with %s = %+v, %v", tc.name, res, err)
			}
		})
	}
}

func TestAbortedUploadNeverEmitsEOFOrZeroChunk(t *testing.T) {
	t.Run("upload.Read never converts closed pipe to EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		up := newUpload(ctx, CompressionNone, func(_ context.Context, w io.Writer) error {
			_, _ = w.Write([]byte(`{"id":1}` + "\n"))
			close(started)
			<-release
			return nil
		}, nil)
		buf := make([]byte, 64)
		n, err := up.Read(buf)
		if err != nil || n == 0 {
			t.Fatalf("first Read = %d, %v", n, err)
		}
		<-started
		cancel()
		up.abort()
		_, err = up.Read(buf)
		if err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("aborted upload.Read returned %v, must never return nil or io.EOF", err)
		}
	})

	for _, mode := range []string{"context_cancel", "producer_error", "producer_eof"} {
		t.Run("raw_tcp_"+mode, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()

			receivedChunk := make(chan struct{})
			serverRaw := make(chan []byte, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					serverRaw <- nil
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
				var raw bytes.Buffer
				buf := make([]byte, 4096)
				signaled := false
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						raw.Write(buf[:n])
						if !signaled && bytes.Contains(raw.Bytes(), []byte(`{"id":1}`)) {
							signaled = true
							close(receivedChunk)
						}
					}
					if err != nil {
						break
					}
				}
				serverRaw <- raw.Bytes()
			}()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tr := testTransport(t, Config{Host: "http://" + ln.Addr().String(), DisableProxy: true})
			err = tr.InsertJSONEachRowStream(ctx, InsertRequest{Table: "events"}, func(ctx context.Context, emit func([]byte) error) error {
				if err := emit([]byte(`{"id":1}`)); err != nil {
					return err
				}
				// Wait until the first chunk is flushed onto the TCP wire.
				select {
				case <-receivedChunk:
				case <-time.After(2 * time.Second):
					return errors.New("timed out waiting for first chunk")
				}
				switch mode {
				case "context_cancel":
					cancel()
					<-ctx.Done()
					return ctx.Err()
				case "producer_eof":
					return io.EOF
				default:
					return errors.New("producer boom")
				}
			})
			if err == nil {
				t.Fatalf("expected upload error for %s", mode)
			}
			raw := <-serverRaw
			if bytes.Contains(raw, []byte("\r\n0\r\n\r\n")) || bytes.HasSuffix(raw, []byte("0\r\n\r\n")) {
				t.Fatalf("aborted upload (%s) emitted HTTP/1.1 final chunk terminator 0\\r\\n\\r\\n! raw=%q", mode, raw)
			}
		})
	}
}
