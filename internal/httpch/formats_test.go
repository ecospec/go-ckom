package httpch

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

func TestPlainStreamingFirstRow(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("enable_http_compression") != "0" || q.Has("wait_end_of_query") || r.Header.Get("Accept-Encoding") != "" {
			t.Errorf("streaming request enables buffering or compression: %s", r.URL)
		}
		if got := string(readBody(t, r.Body)); got != "SELECT 1\nFORMAT JSONEachRow" ||
			r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Errorf("SQL body = %q, Content-Type = %q", got, r.Header.Get("Content-Type"))
		}
		fmt.Fprint(w, "\r\n  {\"i\":1} \r\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
			fmt.Fprint(w, `{"i":2}`)
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	tr := testTransport(t, Config{Host: s.URL, RequestTimeout: time.Second})
	stream, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"})
	if err != nil {
		t.Fatal(err)
	}
	if !stream.Next() || string(stream.Row()) != `{"i":1}` || stream.DeliveredRows() != 1 {
		t.Fatalf("first row = %q, err = %v", stream.Row(), stream.Err())
	}
	if stream.Meta().HTTPStatus != 200 {
		t.Errorf("status = %d", stream.Meta().HTTPStatus)
	}
	if err := stream.Close(); err != nil || stream.Next() || stream.Err() != nil {
		t.Fatalf("close = %v, stream error = %v", err, stream.Err())
	}
}

func TestGzipStreamingFirstRow(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		defer gz.Close()
		fmt.Fprintln(gz, `{"i":1}`)
		_ = gz.Flush()
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
			fmt.Fprintln(gz, `{"i":2}`)
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL, Compression: CompressionGzip, RequestTimeout: 2 * time.Second})
	rows, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() || string(rows.Row()) != `{"i":1}` {
		t.Fatalf("first row = %q, err = %v", rows.Row(), rows.Err())
	}
	close(release)
	if !rows.Next() || string(rows.Row()) != `{"i":2}` || rows.Next() || rows.Err() != nil {
		t.Fatalf("gzip stream ended after %d rows: %v", rows.DeliveredRows(), rows.Err())
	}
}

func TestBufferedResponseLimit(t *testing.T) {
	const limit = 128
	for _, size := range []int{limit, limit + 1} {
		var body bytes.Buffer
		gz := gzip.NewWriter(&body)
		want := strings.Repeat("a", size)
		if _, err := io.WriteString(gz, want); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		tr := testTransport(t, Config{RoundTripper: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Encoding": {"gzip"}},
				Body:       io.NopCloser(&body),
			}, nil
		})})
		p, err := tr.prepare(t.Context(), RequestOptions{}, false)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := tr.readResponse(t.Context(), p, limit)
		if size == limit {
			if err != nil || string(got) != want {
				t.Fatalf("exact limit returned %d bytes: %v", len(got), err)
			}
		} else if e := mustError(t, err, KindDecode, StateRejected); got != nil || !strings.Contains(e.Error(), "response body exceeds 128 bytes") {
			t.Fatalf("over limit returned %d bytes: %v", len(got), e)
		}
	}
}

func TestJSONEachRowLineLimit(t *testing.T) {
	const limit = 32
	for _, suffix := range []string{"\n", ""} {
		input := strings.Repeat("x", limit)
		for _, extra := range []string{"", "x"} {
			r := bufio.NewReaderSize(strings.NewReader(input+extra+suffix), 16)
			got, err := readLine(r, nil, limit)
			if extra != "" {
				if got != nil || !errors.Is(err, errJSONEachRowLimit) {
					t.Fatalf("over limit returned %q, %v", got, err)
				}
			} else if string(got) != input || suffix == "" && !errors.Is(err, io.EOF) || suffix != "" && err != nil {
				t.Fatalf("exact limit returned %q, %v", got, err)
			}
		}
	}
}

func TestJSONEachRowLargeAndFragmented(t *testing.T) {
	prefix := `{"body":"` + strings.Repeat("x", scanChunk-len(`{"body":"`)-1)
	want := prefix + "编码" + strings.Repeat("Z", 6*scanChunk) + `"}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := http.NewResponseController(w)
		w.Header().Set("X-ClickHouse-Exception-Tag", "key")
		chunks := []string{"\n\t\r\n", want[:len(prefix)+1], want[len(prefix)+1:], "\n", `{"__exception__":"normal"}`}
		for _, chunk := range chunks {
			fmt.Fprint(w, chunk)
			_ = h.Flush()
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	stream, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT body"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{want, `{"__exception__":"normal"}`} {
		if !stream.Next() || string(stream.Row()) != row {
			t.Fatalf("row mismatch (got %d bytes, want %d), err = %v", len(stream.Row()), len(row), stream.Err())
		}
	}
	if stream.Next() || stream.Err() != nil || stream.DeliveredRows() != 2 {
		t.Fatalf("stream did not complete cleanly: %v", stream.Err())
	}
}

func TestJSONAndStreamInvalidData(t *testing.T) {
	for _, tc := range []struct {
		response string
		stream   bool
		wantKind Kind
		code     int
	}{
		{`{"rows":1,"data":[]} {}`, false, KindDecode, 0},
		{`{"rows":1,"data":[`, false, KindDecode, 0},
		{`{"rows":"bad"}`, false, KindDecode, 0},
		{`null`, false, KindDecode, 0},
		{`{"exception":"Code: 60. DB::Exception: Missing (UNKNOWN_TABLE)"}`, false, KindRequestFailed, 60},
		{`{"exception":""}`, false, KindRequestFailed, 0},
		{`{"exception":{"what":"failed"}}`, false, KindRequestFailed, 0},
		{"{\"n\":1}\n[]", true, KindDecode, 0},
		{"{\"n\":1}\n{\"n\":2", true, KindDecode, 0},
		{"{\"n\":1}\n{\"n\":0,\"n\":1}", true, KindDecode, 0},
		{"{\"n\":1}\n__exception__\r\nCode: 60. DB::Exception: Missing", true, KindRequestFailed, 60},
		{"{\"n\":1}\nCode: 47. DB::Exception: Missing", true, KindRequestFailed, 47},
		{"Code: 60. DB::Exception: Missing", false, KindRequestFailed, 60},
	} {
		t.Run(tc.response, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.response)
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL})
			req := QueryRequest{SQL: "SELECT 1"}
			var err error
			if tc.stream {
				stream, openErr := tr.QueryJSONEachRow(t.Context(), req)
				if openErr != nil {
					t.Fatal(openErr)
				}
				if !stream.Next() || string(stream.Row()) != `{"n":1}` || stream.Next() || stream.Next() || stream.DeliveredRows() != 1 {
					t.Fatal("stream failed to deliver exactly one good row")
				}
				err = stream.Err()
			} else {
				_, err = tr.QueryJSON(t.Context(), req)
			}
			if e := mustError(t, err, tc.wantKind, StateRejected); e.ClickHouseCode != tc.code {
				t.Errorf("clickhouse code = %d, want %d", e.ClickHouseCode, tc.code)
			}
		})
	}
}

func decodeTestBody(t *testing.T, r io.Reader, mode Compression) []byte {
	t.Helper()
	var decoder io.ReadCloser
	var err error
	switch mode {
	case CompressionGzip:
		decoder, err = gzip.NewReader(r)
	case CompressionDeflate:
		decoder, err = zlib.NewReader(r)
	case CompressionLZ4:
		return readBody(t, chframe.NewFrameReader(r))
	default:
		return readBody(t, r)
	}
	if err != nil {
		t.Error(err)
		return nil
	}
	defer decoder.Close()
	return readBody(t, decoder)
}

func TestCompressionAndUpload(t *testing.T) {
	for _, tc := range []struct {
		name, encoding string
		mode           Compression
	}{
		{"plain", "", CompressionNone}, {"gzip", "gzip", CompressionGzip},
		{"deflate", "deflate", CompressionDeflate}, {"LZ4", "", CompressionLZ4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var commandSeen, insertSeen atomic.Bool
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Header.Get("Accept-Encoding") != tc.encoding || r.Header.Get("Content-Encoding") != tc.encoding {
					t.Errorf("content codings = %v", r.Header)
				}
				if tc.encoding != "" && q.Get("enable_http_compression") != "1" ||
					tc.mode == CompressionLZ4 && (q.Get("compress") != "1" || q.Get("decompress") != "1" || q.Get("network_compression_method") != "LZ4") ||
					tc.mode != CompressionLZ4 && (q.Has("compress") || q.Has("decompress")) {
					t.Errorf("compression settings = %v", q)
				}
				input := string(decodeTestBody(t, r.Body, tc.mode))
				switch {
				case strings.HasPrefix(q.Get("query"), "INSERT"):
					insertSeen.Store(true)
					if q.Get("query") != "INSERT INTO `db`.`events` (`i`)\nFORMAT JSONEachRow" ||
						input != "{\"i\":1}\n{\"i\":2}\n" || q.Get("param_x") != "a+b%" ||
						r.Header.Get("Content-Type") != "application/x-ndjson" {
						t.Errorf("insert SQL/params/body = %v, %q", q, input)
					}
				default:
					commandSeen.Store(true)
					if input != "SELECT 1\nFORMAT JSON" || q.Get("wait_end_of_query") != "1" ||
						r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
						t.Errorf("SQL request body = %q, options = %v", input, q)
					}
				}
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				encoder := compressionWriter(w, tc.mode)
				if !strings.HasPrefix(q.Get("query"), "INSERT") {
					_, _ = io.WriteString(encoder, `{"rows":1,"data":[{"x":1}]}`)
				}
				if err := encoder.Close(); err != nil {
					t.Error(err)
				}
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL, Compression: tc.mode, RequestCompression: tc.mode})
			if v, err := tr.QueryJSON(t.Context(), QueryRequest{SQL: "SELECT 1"}); err != nil || v.Rows != 1 {
				t.Fatalf("query result = %+v, %v", v, err)
			}
			err := tr.InsertJSONEachRow(t.Context(), InsertRequest{
				Table: "db.events", Columns: []string{"i"}, RawParams: map[string]string{"x": "a+b%"},
			}, [][]byte{[]byte(`{"i":1}`), []byte(`{"i":2}`)})
			if err != nil || !insertSeen.Load() || !commandSeen.Load() {
				t.Fatalf("insert = %v, seen %v/%v", err, insertSeen.Load(), commandSeen.Load())
			}
		})
	}
}

func TestCommandEndpointAndSessionDisable(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/base%2Fprefix/ping":
			if r.Method != "GET" || len(r.URL.Query()) != 0 {
				t.Error("wrong ping request")
			}
			fmt.Fprint(w, "Ok.\n")
		case "/base%2Fprefix/replicas_status":
			fmt.Fprint(w, "replicas OK")
		case "/base%2Fprefix/info%2Fraw":
			if r.Method != "POST" || r.URL.RawQuery != "query_id=endpoint_1" ||
				r.Header.Get("Content-Type") != "application/custom" || string(readBody(t, r.Body)) != "request" {
				t.Error("wrong raw endpoint request")
			}
			fmt.Fprint(w, "response")
		case "/base%2Fprefix":
			q := r.URL.Query()
			if q.Has("session_id") || q.Has("session_timeout") || q.Has("session_check") || q.Has("wait_end_of_query") ||
				q.Get("http_wait_end_of_query") != "0" || !reflect.DeepEqual(q["role"], []string{"default_role"}) {
				t.Errorf("wrong command options: %v", q)
			}
			if q.Get("query") != "INSERT INTO events FORMAT CSV" || q.Get("param_a") != "hello&world" ||
				string(readBody(t, r.Body)) != "1,2\n" || r.Header.Get("Content-Type") != "text/csv" {
				t.Error("wrong command upload")
			}
			fmt.Fprint(w, "command body")
		default:
			t.Errorf("unexpected path %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{
		Endpoints: []string{s.URL + "/base%2Fprefix"}, Roles: []string{"default_role"},
		Session: SessionOptions{ID: "named", Check: true, Timeout: 4},
	})
	if err := tr.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	if res, err := tr.ReplicasStatus(t.Context()); err != nil || string(res.Body) != "replicas OK" {
		t.Fatalf("replicas status = %+v, %v", res, err)
	}
	res, err := tr.Endpoint(t.Context(), EndpointRequest{
		Path: "/info%2Fraw", Method: "POST", Body: strings.NewReader("request"),
		ContentType: "application/custom", QueryID: "endpoint_1", Settings: Settings{"ignored": 1},
	})
	if err != nil || string(res.Body) != "response" {
		t.Fatalf("raw endpoint = %+v, %v", res, err)
	}
	cmd, err := tr.Command(t.Context(), CommandRequest{
		SQL: "INSERT INTO events FORMAT CSV", Format: "CSV", Body: strings.NewReader("1,2\n"), ContentType: "text/csv",
		RawParams: map[string]string{"a": "hello&world"}, DisableSession: true, Settings: Settings{"http_wait_end_of_query": 0},
	})
	if err != nil || string(cmd.Body) != "command body" || cmd.Meta.SessionID != "" {
		t.Fatalf("command = %+v, %v", cmd, err)
	}

	for _, req := range []EndpointRequest{
		{Method: "DELETE"}, {Body: strings.NewReader("get body")}, {Path: s.URL + "/path"},
		{Path: "//external/path"}, {Path: "../path"}, {Path: "%2E%2E/path"}, {Path: "%zz"}, {Path: "/foo?query=x"},
		{Method: "POST", Body: strings.NewReader("body"), ContentType: "newline\n"},
	} {
		_, err := tr.Endpoint(t.Context(), req)
		mustError(t, err, KindClientValidation, StateNotSent)
	}
}

func TestRowBinaryFormats(t *testing.T) {
	schema := []chtype.ColumnSchema{{Name: "id", Type: chtype.MustParse("UInt16")},
		{Name: "s", Type: chtype.MustParse("Nullable(String)")}, {Name: "arr", Type: chtype.MustParse("Array(Int8)")}}
	rows := [][]any{{uint16(23), "hello", []any{int8(3), int8(-4)}}, {uint16(95), nil, []any{int8(7)}}}
	var inserted atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		sql := q.Get("query")
		if sql != "" {
			rb := wire.NewReader(r.Body)
			if strings.HasSuffix(sql, rowBinaryWithNamesAndTypes) {
				cols, err := chtype.ReadRowBinaryHeader(rb)
				if err != nil || !reflect.DeepEqual(cols, schema) {
					t.Errorf("uploaded schema = %v, %v", cols, err)
				}
			}
			for _, row := range rows {
				for i, col := range schema {
					value, err := chtype.ReadRowBinaryValue(rb, col.Type)
					if err != nil || !reflect.DeepEqual(value, row[i]) {
						t.Errorf("uploaded %s = %#v, %v; want %#v", col.Name, value, err, row[i])
					}
				}
			}
			if _, err := rb.ReadByte(); !errors.Is(err, io.EOF) {
				t.Errorf("expected upload EOF, got %v", err)
			}
			inserted.Add(1)
			return
		}
		sql = string(readBody(t, r.Body))
		if q.Get("enable_http_compression") != "0" {
			t.Error("RowBinary query compression not disabled")
		}
		w.Header().Set("X-ClickHouse-Query-Id", "row-binary-actual")
		wr := wire.NewWriter(w)
		if strings.HasSuffix(sql, rowBinaryWithNamesAndTypes) {
			if err := chtype.WriteRowBinaryHeader(wr, schema); err != nil {
				t.Error(err)
			}
		}
		for _, row := range rows {
			for i, col := range schema {
				if err := chtype.WriteRowBinaryValue(wr, col.Type, row[i]); err != nil {
					t.Error(err)
				}
			}
		}
		if err := wr.Flush(); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	tr := testTransport(t, Config{Host: server.URL})
	for _, withHeader := range []bool{false, true} {
		var stream *RowBinaryStream
		var err error
		if withHeader {
			stream, err = tr.QueryRowBinaryWithNamesAndTypes(t.Context(), QueryRequest{SQL: "SELECT rows"})
		} else {
			stream, err = tr.QueryRowBinary(t.Context(), QueryRequest{SQL: "SELECT rows"}, schema)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(stream.Columns(), schema) || stream.Meta().QueryID != "row-binary-actual" {
			t.Errorf("header = %v, metadata = %+v", stream.Columns(), stream.Meta())
		}
		stream.Columns()[0].Name = "changed"
		for _, row := range rows {
			if !stream.Next() || !reflect.DeepEqual(stream.Row(), row) {
				t.Fatalf("row = %#v, want %#v, err = %v", stream.Row(), row, stream.Err())
			}
		}
		if stream.Next() || stream.Err() != nil || stream.DeliveredRows() != 2 {
			t.Fatalf("row terminal = %v/%d", stream.Err(), stream.DeliveredRows())
		}
		_ = stream.Close()
		err = tr.InsertRowBinary(t.Context(), InsertRequest{Table: "events"}, schema, withHeader,
			func(_ context.Context, emit func([]any) error) error {
				for _, row := range rows {
					if err := emit(row); err != nil {
						return err
					}
				}
				return nil
			})
		if err != nil {
			t.Fatal(err)
		}
	}
	if inserted.Load() != 2 {
		t.Errorf("inserted %d times", inserted.Load())
	}
}

func TestRowBinaryBoundaries(t *testing.T) {
	bytesHeader := wire.NewWriter(nil)
	schema := []chtype.ColumnSchema{{Name: "n", Type: chtype.MustParse("UInt16")}}
	if err := chtype.WriteRowBinaryHeader(bytesHeader, schema); err != nil {
		t.Fatal(err)
	}
	header := bytesHeader.Bytes()
	for _, tc := range []struct {
		name       string
		body       []byte
		withHeader bool
		columns    []chtype.ColumnSchema
		wantRows   int64
		openErr    bool
		fail       bool
	}{
		{"empty", nil, true, nil, 0, false, false},
		{"truncated header", header[:len(header)-1], true, nil, 0, true, true},
		{"type header missing", []byte{1, 1, 'x'}, true, nil, 0, true, true},
		{"header only", header, true, nil, 0, false, false},
		{"zero column header with payload", []byte{0, 1}, true, nil, 0, false, true},
		{"truncated row", []byte{1, 0, 2}, false, schema, 1, false, true},
		{"zero-width row", []byte{1}, false, []chtype.ColumnSchema{{Name: "n", Type: chtype.MustParse("Nothing")}}, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write(tc.body)
			}))
			defer srv.Close()
			tr := testTransport(t, Config{Host: srv.URL})
			var stream *RowBinaryStream
			var err error
			if tc.withHeader {
				stream, err = tr.QueryRowBinaryWithNamesAndTypes(t.Context(), QueryRequest{SQL: "SELECT 1"})
			} else {
				stream, err = tr.QueryRowBinary(t.Context(), QueryRequest{SQL: "SELECT 1"}, tc.columns)
			}
			if tc.openErr {
				mustError(t, err, KindDecode, StateRejected)
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("header error cause = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for stream.Next() {
			}
			if stream.DeliveredRows() != tc.wantRows || (stream.Err() != nil) != tc.fail {
				t.Fatalf("read %d rows, err %v", stream.DeliveredRows(), stream.Err())
			}
			if tc.fail {
				mustError(t, stream.Err(), KindDecode, StateRejected)
			}
		})
	}
	tr := testTransport(t, Config{})
	_, err := tr.QueryRowBinary(t.Context(), QueryRequest{}, nil)
	mustError(t, err, KindClientValidation, StateNotSent)
	_, err = tr.QueryRowBinary(t.Context(), QueryRequest{}, []chtype.ColumnSchema{{Name: "n"}})
	mustError(t, err, KindClientValidation, StateNotSent)
	mustError(t, tr.InsertRowBinary(t.Context(), InsertRequest{}, nil, false, nil), KindClientValidation, StateNotSent)
	mustError(t, tr.InsertRowBinary(t.Context(), InsertRequest{}, nil, false, func(context.Context, func([]any) error) error {
		t.Error("producer ran for invalid schema")
		return nil
	}), KindClientValidation, StateNotSent)
}

type closeErrorBody struct {
	io.Reader
	calls atomic.Int64
	err   error
}

func (c *closeErrorBody) Close() error {
	c.calls.Add(1)
	return c.err
}

func TestUploadErrorPrecedence(t *testing.T) {
	const message = "Code: 241. DB::Exception: limit (MEMORY_LIMIT_EXCEEDED)"
	var code atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if code.Load() != 200 {
			w.WriteHeader(int(code.Load()))
			fmt.Fprint(w, message)
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	closeCause := errors.New("source close error")
	for _, status := range []int32{200, 429} {
		code.Store(status)
		body := &closeErrorBody{Reader: strings.NewReader("input"), err: closeCause}
		_, err := tr.Command(t.Context(), CommandRequest{SQL: "INSERT INTO events FORMAT CSV", Body: body})
		if body.calls.Load() != 1 {
			t.Fatalf("source closed %d times", body.calls.Load())
		}
		if status == 200 {
			mustError(t, err, KindRequestFailed, StateUnknown)
			if !errors.Is(err, closeCause) {
				t.Fatalf("sole close failure lost: %v", err)
			}
		} else if e := mustError(t, err, KindRequestFailed, StateRejected); e.ClickHouseCode != 241 || errors.Is(err, closeCause) {
			t.Fatalf("primary failure lost: %+v", e)
		}
	}

	code.Store(200)
	for _, producerErr := range []error{errors.New("producer failed"), io.EOF} {
		err := tr.InsertJSONEachRowStream(t.Context(), InsertRequest{Table: "events"},
			func(context.Context, func([]byte) error) error { return producerErr })
		mustError(t, err, KindRequestFailed, StateUnknown)
		if !errors.Is(err, producerErr) {
			t.Errorf("producer cause lost: %v", err)
		}
	}
	err := tr.InsertJSONEachRowStream(t.Context(), InsertRequest{Table: "events"},
		func(_ context.Context, emit func([]byte) error) error {
			_ = emit([]byte("bad JSON"))
			return nil
		})
	if !errors.Is(err, errJSONObject) {
		t.Errorf("ignored emit failure lost: %v", err)
	}
	for _, row := range [][]any{{}, {"bad type"}} {
		err = tr.InsertRowBinary(t.Context(), InsertRequest{Table: "events"},
			[]chtype.ColumnSchema{{Name: "n", Type: chtype.MustParse("UInt32")}}, false,
			func(_ context.Context, emit func([]any) error) error { return emit(row) })
		mustError(t, err, KindRequestFailed, StateUnknown)
	}
}

func TestEarlyResponseAndUploadCancellation(t *testing.T) {
	for _, state := range []string{"rejection", "early success", "canceled"} {
		t.Run(state, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			producerDone := make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = http.NewResponseController(w).EnableFullDuplex()
				<-started
				switch state {
				case "canceled":
					cancel()
				case "rejection":
					w.WriteHeader(413)
					fmt.Fprint(w, "Code: 241. DB::Exception: upload limit")
				case "early success":
					w.WriteHeader(200)
				}
				_ = http.NewResponseController(w).Flush()
			}))
			defer s.Close()
			defer close(release)
			tr := testTransport(t, Config{Host: s.URL})
			done := make(chan error, 1)
			go func() {
				done <- tr.InsertJSONEachRowStream(ctx, InsertRequest{Table: "events"}, func(ctx context.Context, _ func([]byte) error) error {
					defer close(producerDone)
					close(started)
					select {
					case <-ctx.Done():
						<-release
						return ctx.Err()
					case <-release:
						return nil
					}
				})
			}()
			select {
			case err := <-done:
				switch state {
				case "rejection":
					if e := mustError(t, err, KindRequestFailed, StateRejected); e.HTTPStatus != 413 || e.ClickHouseCode != 241 {
						t.Errorf("rejection = %#v", e)
					}
				case "early success":
					mustError(t, err, KindRequestFailed, StateUnknown)
					if !errors.Is(err, errIncompleteUpload) {
						t.Errorf("incomplete upload cause = %v", err)
					}
				case "canceled":
					mustError(t, err, KindAborted, StateUnknown)
				}
				select {
				case <-producerDone:
					t.Error("test producer should still be stalled")
				default:
				}
			case <-time.After(2 * time.Second):
				t.Error("request waited for a stalled producer")
			}
		})
	}
}

func TestCommandUsesMultipartWithoutDataBody(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Error(err)
		}
		if r.FormValue("query") != "SET x={p:Int32}" || r.FormValue("param_p") != "-42" ||
			r.URL.Query().Get("wait_end_of_query") != "1" || r.URL.Query().Has("session_id") ||
			r.Header.Get("User-Agent") != "go-ckom" {
			t.Error("wrong command request")
		}
		_, _ = w.Write(bytes.Repeat([]byte{'o'}, 100))
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	result, err := tr.Command(t.Context(), CommandRequest{SQL: "SET x={p:Int32}",
		Params: map[string]Param{"p": {Type: chtype.MustParse("Int32"), Value: int32(-42)}}})
	if err != nil || len(result.Body) != 100 {
		t.Fatalf("command result = %+v, %v", result, err)
	}
}

type encoderFixture struct {
	io.Writer
	closeCount atomic.Int64
}

func (w *encoderFixture) Close() error {
	w.closeCount.Add(1)
	return io.ErrShortWrite
}

func TestUploadEncoderClosesOnce(t *testing.T) {
	raw := &encoderFixture{Writer: io.Discard}
	enc := &uploadEncoder{writer: raw}
	closed := make(chan error, 1)
	go func() { closed <- enc.Close() }()
	err := enc.Close()
	if !errors.Is(err, io.ErrShortWrite) || !errors.Is(<-closed, io.ErrShortWrite) || raw.closeCount.Load() != 1 {
		t.Fatalf("encoder close = %v, calls = %d", err, raw.closeCount.Load())
	}
	if _, err := enc.Write([]byte("late write")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("write after encoder close = %v", err)
	}
}

func TestJSONEachRowCloseWhileReading(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"id":1}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	tr := testTransport(t, Config{Host: server.URL})
	stream, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if !stream.Next() {
		t.Fatal(stream.Err())
	}
	first := stream.Row()
	next := make(chan bool, 1)
	go func() { next <- stream.Next() }()
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if <-next {
		t.Fatal("closed stream delivered a row")
	}
	if string(first) != `{"id":1}` {
		t.Fatalf("released stream row = %q", first)
	}
}
