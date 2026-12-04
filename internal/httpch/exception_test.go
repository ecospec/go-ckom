package httpch

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

func tagFrame(tag, message string, offsetZero bool) string {
	start := "\r\n"
	if offsetZero {
		start = ""
	}
	return fmt.Sprintf("%s__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n",
		start, tag, message, len(message), tag)
}

func TestTaggedExceptionScanner(t *testing.T) {
	const tag = "a12"
	const text = "Code: 60. DB::Exception: missing 表 (MISLEADING)\n"
	for _, tc := range []struct {
		name   string
		data   string
		want   string
		tagged bool
	}{
		{"offset zero", tagFrame(tag, text, true), "", true},
		{"initial CRLF", tagFrame(tag, text, false), "", true},
		{"partially delivered", "row1\nrow2\n" + tagFrame(tag, text, false), "row1\nrow2\n", true},
		{"rightmost valid length", tagFrame(tag, text+"123", true), "", true},
		{"fake untagged", "hi\r\n__exception__\r\n" + text, "hi\r\n__exception__\r\n" + text, false},
		{"wrong tag", tagFrame("different", text, false), tagFrame("different", text, false), false},
		{"bad length", "\r\n__exception__\r\na12\r\nfoo4 a12\r\n__exception__\r\n", "\r\n__exception__\r\na12\r\nfoo4 a12\r\n__exception__\r\n", false},
		{"bad footer tag", "\r\n__exception__\r\na12\r\nfoo3 a13\r\n__exception__\r\n", "\r\n__exception__\r\na12\r\nfoo3 a13\r\n__exception__\r\n", false},
		{"missing CRLF", "hi\n__exception__\r\na12\r\n", "hi\n__exception__\r\na12\r\n", false},
		{"partial prefix", "hi\r\n__exception__\r\na1", "hi\r\n__exception__\r\na1", false},
		{"exact marker in JSON", `{"__exception__":"fake","value":"__exception__\r\na12\r\nfoo3 a12"}`, `{"__exception__":"fake","value":"__exception__\r\na12\r\nfoo3 a12"}`, false},
		{"nested wrong length then good", "\r\n__exception__\r\na12\r\nfoo9 a12\r\n__exception__\r\n" + tagFrame(tag, text, false),
			"\r\n__exception__\r\na12\r\nfoo9 a12\r\n__exception__\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTaggedReader(iotest.DataErrReader(iotest.OneByteReader(strings.NewReader(tc.data))), tag,
				ResponseMeta{QueryID: "server_1", HTTPStatus: 200})
			got, err := io.ReadAll(r)
			if string(got) != tc.want {
				t.Fatalf("prefix data = %q, want %q", got, tc.want)
			}
			if tc.tagged {
				e := mustError(t, err, KindRequestFailed, StateRejected)
				if e.QueryID != "server_1" || e.ClickHouseCode != 60 || e.ClickHouseName != "UNKNOWN_TABLE" ||
					!strings.HasPrefix(e.ResponseText, strings.TrimSpace(text)) {
					t.Fatalf("server exception = %#v", e)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}

	sized := "Code: 60. DB::Exception: " + strings.Repeat("x", tailLimit-len("Code: 60. DB::Exception: "))
	for _, data := range []string{tagFrame(tag, sized, false), tagFrame(tag, sized, true)} {
		r := newTaggedReader(strings.NewReader(data), tag, ResponseMeta{})
		got, err := io.ReadAll(r)
		if len(got) != 0 || mustError(t, err, KindRequestFailed, StateRejected).ClickHouseCode != 60 {
			t.Fatal("lost exception at the lookahead limit")
		}
	}
	overLimit := tagFrame(tag, strings.Repeat("x", tailLimit+20), false)
	r := newTaggedReader(strings.NewReader(overLimit+tagFrame(tag, text, false)), tag, ResponseMeta{})
	got, err := io.ReadAll(r)
	if string(got) != overLimit || mustError(t, err, KindRequestFailed, StateRejected).ClickHouseCode != 60 {
		t.Fatal("oversized false candidate did not flush before the next valid frame")
	}
}

func TestTaggedExceptionOnEveryCompletionPath(t *testing.T) {
	const tag = "response-tag"
	const text = "Code: 62. DB::Exception: late failure (SYNTAX_ERROR)\n"
	const expect = "after-1"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("X-ClickHouse-Exception-Tag", tag)
		w.Header().Set("X-ClickHouse-Query-Id", expect)
		switch r.Header.Get("X-Case") {
		case "command", "insert":
			fmt.Fprint(w, tagFrame(tag, text, true))
		case "JSON":
			fmt.Fprint(w, `{"data":[{"n":1}],"rows":1}`+tagFrame(tag, text, false))
		case "JSONEachRow":
			fmt.Fprint(w, `{"n":1}`+"\n"+tagFrame(tag, text, false))
		case "RowBinary":
			w.Write([]byte{1, 0})
			fmt.Fprint(w, tagFrame(tag, text, false))
		case "fake":
			fmt.Fprint(w, "__exception__\r\n"+text)
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	check := func(err error) {
		t.Helper()
		e := mustError(t, err, KindRequestFailed, StateRejected)
		if e.QueryID != expect || e.ClickHouseCode != 62 || e.HTTPStatus != 200 || e.ResponseText != strings.TrimSpace(text) {
			t.Errorf("error metadata = %#v", e)
		}
	}
	for _, which := range []string{"command", "insert", "JSON", "JSONEachRow", "RowBinary", "fake"} {
		t.Run(which, func(t *testing.T) {
			req := QueryRequest{SQL: "SELECT 1", Headers: http.Header{"X-Case": {which}}}
			switch which {
			case "command", "fake":
				v, err := tr.Command(t.Context(), CommandRequest{QueryRequest: req})
				if which == "fake" {
					if err != nil || !strings.Contains(string(v.Body), "__exception__") {
						t.Fatalf("untagged marker treated as failure: %+v, %v", v, err)
					}
				} else {
					check(err)
				}
			case "insert":
				check(tr.InsertJSONEachRow(t.Context(), InsertRequest{Table: "events", Headers: req.Headers}, nil))
			case "JSON":
				_, err := tr.QueryJSON(t.Context(), req)
				check(err)
			case "JSONEachRow":
				stream, err := tr.QueryJSONEachRow(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if !stream.Next() || string(stream.Row()) != `{"n":1}` || stream.Next() || stream.DeliveredRows() != 1 {
					t.Errorf("JSON stream delivery = %d: %q", stream.DeliveredRows(), stream.Row())
				}
				check(stream.Err())
			case "RowBinary":
				cols := []chtype.ColumnSchema{{Name: "n", Type: chtype.MustParse("UInt16")}}
				stream, err := tr.QueryRowBinary(t.Context(), req, cols)
				if err != nil {
					t.Fatal(err)
				}
				if !stream.Next() || stream.Row()[0] != uint16(1) || stream.Next() || stream.DeliveredRows() != 1 {
					t.Errorf("RowBinary delivery = %d: %v", stream.DeliveredRows(), stream.Row())
				}
				check(stream.Err())
			}
		})
	}
}

func TestHTTPErrorBoundedAndDecoded(t *testing.T) {
	const msg = "Code: 123456. DB::Exception: failure (EARLIER) (ACTUAL)."
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ClickHouse-Query-Id", "server-q")
		switch r.Header.Get("X-Case") {
		case "header":
			w.Header().Set("X-ClickHouse-Exception-Code", "60")
			w.Header().Set("X-ClickHouse-Exception-Name", "IGNORED_NAME")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(503)
			encoder := gzip.NewWriter(w)
			fmt.Fprint(encoder, msg, strings.Repeat("x", maxErrorBody))
			_ = encoder.Close()
		case "unknown":
			w.Header().Set("X-ClickHouse-Exception-Code", "123456")
			w.Header().Set("X-ClickHouse-Exception-Name", "HEADER_EXCEPTION")
			w.WriteHeader(400)
			fmt.Fprint(w, msg)
		case "footer":
			w.Header().Set("X-ClickHouse-Exception-Code", "-1")
			w.Header().Set("X-ClickHouse-Exception-Name", "broken-name")
			w.WriteHeader(404)
			fmt.Fprint(w, msg)
		case "corrupt non-2xx":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("X-ClickHouse-Exception-Code", "47")
			w.WriteHeader(500)
			fmt.Fprint(w, "not gzip")
		case "unknown encoding":
			w.Header().Set("Content-Encoding", "exotic")
			fmt.Fprint(w, msg)
		case "corrupt 2xx":
			w.Header().Set("Content-Encoding", "deflate")
			fmt.Fprint(w, "not deflate")
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	for _, tc := range []struct {
		which, name string
		kind        Kind
		code        int
		status      int
	}{
		{"header", "UNKNOWN_TABLE", KindRequestFailed, 60, 503},
		{"unknown", "HEADER_EXCEPTION", KindRequestFailed, 123456, 400},
		{"footer", "ACTUAL", KindRequestFailed, 123456, 404},
		{"corrupt non-2xx", "UNKNOWN_IDENTIFIER", KindRequestFailed, 47, 500},
		{"unknown encoding", "", KindDecode, 0, 200},
		{"corrupt 2xx", "", KindDecode, 0, 200},
	} {
		t.Run(tc.which, func(t *testing.T) {
			_, err := tr.Command(t.Context(), CommandRequest{SQL: "SELECT 1", Headers: http.Header{"X-Case": {tc.which}}})
			e := mustError(t, err, tc.kind, StateRejected)
			if e.ClickHouseName != tc.name || e.ClickHouseCode != tc.code || e.HTTPStatus != tc.status || e.QueryID != "server-q" {
				t.Fatalf("error = %#v", e)
			}
			if tc.kind == KindRequestFailed && (e.Message != "" || strings.Contains(e.Error(), msg)) {
				t.Errorf("server diagnostics leaked in Message or Error(): %q, %q", e.Message, e.Error())
			}
			if len(e.ResponseText) > maxErrorBody || tc.which == "header" &&
				(len(e.ResponseText) != maxErrorBody || !strings.HasPrefix(e.ResponseText, msg)) {
				t.Errorf("unexpected response text length %d", len(e.ResponseText))
			}
		})
	}
}

func TestServerErrorRedaction(t *testing.T) {
	const body = "private query details (PRIVATE_VALUE)"
	for _, test := range []struct {
		code, name, message, formatted string
	}{
		{"60", "", "", "httpch: ClickHouse error 60 (UNKNOWN_TABLE)"},
		{"123456", "CUSTOM_EXCEPTION", "", "httpch: ClickHouse error 123456 (CUSTOM_EXCEPTION)"},
		{"123456", "", "", "httpch: ClickHouse error 123456"},
		{"", "CUSTOM_EXCEPTION", "", "httpch: CUSTOM_EXCEPTION (HTTP 400)"},
		{"", "", "ClickHouse rejected the request", "httpch: request failed (HTTP 400)"},
	} {
		meta := ResponseMeta{HTTPStatus: http.StatusBadRequest, Headers: http.Header{
			"X-Clickhouse-Exception-Code": {test.code},
			"X-Clickhouse-Exception-Name": {test.name},
		}}
		e := meta.serverError(body, nil)
		if e.Message != test.message || e.Error() != test.formatted || e.ResponseText != body {
			t.Errorf("server error = %#v, formatted %q; want Message %q and Error() %q", e, e.Error(), test.message, test.formatted)
		}
	}
}

func TestCorruptCompressionFooters(t *testing.T) {
	for _, truncated := range []bool{true, false} {
		t.Run(fmt.Sprint("truncated=", truncated), func(t *testing.T) {
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			fmt.Fprint(gz, "{\"n\":1}\n")
			_ = gz.Close()
			wireBytes := compressed.Bytes()
			if truncated {
				wireBytes = wireBytes[:len(wireBytes)-1]
			} else {
				wireBytes[len(wireBytes)-8] ^= 0x1
			}

			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(wireBytes)
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL, Compression: CompressionGzip})
			stream, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"})
			if err != nil {
				t.Fatal(err)
			}
			if !stream.Next() || string(stream.Row()) != `{"n":1}` || stream.Next() {
				t.Fatalf("valid prefix row lost: %q, %v", stream.Row(), stream.Err())
			}
			e := mustError(t, stream.Err(), KindDecode, StateRejected)
			want := gzip.ErrChecksum
			if truncated {
				want = io.ErrUnexpectedEOF
			}
			if !errors.Is(e, want) {
				t.Errorf("bad footer cause = %v, want %v", e.Cause, want)
			}
		})
	}
}

func TestLZ4RawExceptionAndZSTDHook(t *testing.T) {
	const tag = "build-45"
	const message = "Code: 241. DB::Exception: memory limit reached (MEMORY_LIMIT_EXCEEDED)"
	row := `{"value":"` + strings.Repeat("x", 2*tailLimit) + "\"}\n"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("compress") != "1" || r.Header.Get("Accept-Encoding") != "" {
			t.Error("missing ClickHouse frame coding")
		}
		switch r.Header.Get("X-Case") {
		case "raw tagged":
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
		case "zstd":
			if r.URL.Query().Get("network_compression_method") != "ZSTD" {
				t.Error("ZSTD setting override lost")
			}
		}

		if r.Header.Get("X-Case") == "zstd" {
			writer := chframe.NewFrameWriter(chframe.MethodZSTD, chframe.WithWriter(w),
				chframe.WithZSTD(func(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }, nil))
			fmt.Fprint(writer, row)
			_ = writer.Close()
			return
		}

		writer := chframe.NewFrameWriter(chframe.MethodLZ4, chframe.WithWriter(w))
		fmt.Fprint(writer, row)
		_ = writer.Close()
		switch r.Header.Get("X-Case") {
		case "raw legacy":
			fmt.Fprint(w, message)
		case "raw tagged":
			frame := tagFrame(tag, message, true)
			fmt.Fprint(w, frame[:27])
			_ = http.NewResponseController(w).Flush()
			fmt.Fprint(w, frame[27:])
		case "decoded legacy":
			writer.Reset(w)
			fmt.Fprint(writer, "\n__exception__\r\n"+message)
			_ = writer.Close()
		case "corrupt":
			fmt.Fprint(w, "bad frame header, no exception")
		case "truncated":
			fmt.Fprint(w, "bad")
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL, Compression: CompressionLZ4,
		ZSTDDecoder: func(dst, src []byte, size int) ([]byte, error) {
			if len(src) != size {
				return nil, errors.New("unexpected test frame size")
			}
			return append(dst, src...), nil
		},
	})
	for _, which := range []string{"raw legacy", "raw tagged", "decoded legacy", "corrupt", "truncated", "zstd"} {
		t.Run(which, func(t *testing.T) {
			req := QueryRequest{SQL: "SELECT value", Headers: http.Header{"X-Case": {which}}}
			if which == "zstd" {
				req.Settings = Settings{"network_compression_method": "ZSTD"}
			}
			stream, err := tr.QueryJSONEachRow(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !stream.Next() || string(stream.Row())+"\n" != row || stream.Next() {
				t.Fatalf("prefix row was lost: %v", stream.Err())
			}
			switch which {
			case "corrupt", "truncated":
				mustError(t, stream.Err(), KindDecode, StateRejected)
			case "zstd":
				if stream.Err() != nil {
					t.Fatal(stream.Err())
				}
			default:
				if e := mustError(t, stream.Err(), KindRequestFailed, StateRejected); e.ClickHouseCode != 241 || e.ResponseText != message {
					t.Fatalf("raw exception lost: %#v", e)
				}
			}
		})
	}
}

func TestLegacyCommandDrainAndTail(t *testing.T) {
	const msg = "Code: 60. DB::Exception: late failure"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, strings.Repeat("x", 2*tailLimit), "\r\n__exception__\r\n", msg)
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	_, err := tr.Command(t.Context(), CommandRequest{SQL: "SELECT 1"})
	if e := mustError(t, err, KindRequestFailed, StateRejected); e.ResponseText != msg {
		t.Errorf("legacy command response = %#v", e)
	}
	err = tr.InsertJSONEachRow(t.Context(), InsertRequest{Table: "t"}, nil)
	if e := mustError(t, err, KindRequestFailed, StateRejected); e.ClickHouseCode != 60 {
		t.Errorf("legacy insert response = %#v", e)
	}

	var r capturingReader
	r.capture([]byte("x" + msg + strings.Repeat("y", tailLimit-len(msg))))
	data, atStart := r.tail()
	if len(data) != tailLimit || atStart || legacyException(data, atStart) != nil {
		t.Fatal("tail fabricated an anchor at the capture boundary")
	}
	r.capture([]byte("\n" + msg))
	data, atStart = r.tail()
	if got := legacyException(data, atStart); string(got) != msg {
		t.Fatalf("wrapped tail diagnostic = %q", got)
	}
	r.capture([]byte("\n"))
	r.capture([]byte(msg + strings.Repeat("x", tailLimit-len(msg))))
	data, atStart = r.tail()
	if !atStart || !bytes.HasPrefix(data, []byte(msg)) {
		t.Fatal("tail lost an anchor at a known line boundary")
	}
	if got := legacyException([]byte("__exception__\r\n"), true); string(got) != "__exception__" {
		t.Fatalf("empty legacy marker diagnostic = %q", got)
	}
}

func TestUnexpectedHTTPEOFVersusTaggedFailure(t *testing.T) {
	for _, tagged := range []bool{true, false} {
		t.Run(fmt.Sprint("tagged=", tagged), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				conn, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				const tag = "cut-off"
				fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nX-ClickHouse-Exception-Tag: ", tag, "\r\n\r\n")
				data := "{\"ok\":true}\n"
				if tagged {
					data += tagFrame(tag, "Code: 60. DB::Exception: missing table\n", false)
				}
				fmt.Fprintf(buf, "%x\r\n%s\r\n", len(data), data)
				// ClickHouse may terminate the socket without a final HTTP chunk.
				_ = buf.Flush()
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL})
			rows, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT 1"})
			if err != nil {
				t.Fatal(err)
			}
			if !rows.Next() || string(rows.Row()) != `{"ok":true}` || rows.Next() {
				t.Fatalf("prefix row/terminal error = %q / %v", rows.Row(), rows.Err())
			}
			if tagged {
				if e := mustError(t, rows.Err(), KindRequestFailed, StateRejected); e.ClickHouseCode != 60 {
					t.Errorf("lost ClickHouse error: %#v", e)
				}
			} else {
				e := mustError(t, rows.Err(), KindRequestFailed, StateUnknown)
				if !errors.Is(e, io.ErrUnexpectedEOF) {
					t.Errorf("wire error cause = %v", e.Cause)
				}
			}
		})
	}
}

func TestServerCredentialDiagnosticsAreSafe(t *testing.T) {
	const secret = "MY_PRIVATE_DSN_OR_PASSWORD"
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			w.Header().Set("X-ClickHouse-Exception-Name", secret)
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, "Server echoed a credential: %s", secret)
		case "/clickhouse":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, "Code: 516. DB::Exception: %s (AUTHENTICATION_FAILED)", secret)
		}
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	for _, path := range []string{"auth", "clickhouse"} {
		_, err := tr.Endpoint(t.Context(), EndpointRequest{Path: path})
		e := mustError(t, err, KindRequestFailed, StateRejected)
		if strings.Contains(fmt.Sprintf("%v %#v", e, e), secret) || e.ResponseText != "" || e.Unwrap() != nil {
			t.Errorf("credential diagnostic was not redacted: %#v", e)
		}
	}
}
