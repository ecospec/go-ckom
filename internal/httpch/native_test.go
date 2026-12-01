package httpch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
)

func nativeTestBlock(t *testing.T, values ...string) *nativeblock.Block {
	t.Helper()
	col := new(nativeblock.ColString)
	col.Data = values
	block, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "s", Column: col})
	if err != nil {
		t.Fatal(err)
	}
	block.Info = nativeblock.BlockInfo{Overflows: true, BucketNum: 7}
	return block
}

func nativeTestWire(t *testing.T, revision int, blocks ...*nativeblock.Block) []byte {
	t.Helper()
	var buf bytes.Buffer
	for _, block := range blocks {
		if err := block.EncodeTo(&buf, revision); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func nativeTestCompressed(t *testing.T, mode Compression, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := compressionWriter(&buf, mode)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func nativeTestFrames(t *testing.T, body []byte) []byte {
	t.Helper()
	r := chframe.NewFrameReader(bytes.NewReader(body))
	var all []byte
	frames := 0
	for {
		chunk, err := r.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Error(err)
			return nil
		}
		if len(chunk) > chframe.DefaultMaxChunkSize {
			t.Errorf("frame size = %d", len(chunk))
		}
		all = append(all, chunk...)
		frames++
	}
	if frames < 2 {
		t.Errorf("got %d frames for %d plain bytes", frames, len(all))
	}
	return all
}

func TestNativeWireAndCompression(t *testing.T) {
	for _, tc := range []struct {
		name, encoding string
		mode           Compression
	}{
		{"plain", "", CompressionNone},
		{"gzip", "gzip", CompressionGzip},
		{"deflate", "deflate", CompressionDeflate},
		{"LZ4", "", CompressionLZ4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := "__exception__"
			if tc.mode == CompressionLZ4 {
				value += strings.Repeat("x", chframe.DefaultMaxChunkSize)
			}
			first := nativeTestBlock(t, "a")
			blocks := []*nativeblock.Block{first, nativeTestBlock(t), nativeTestBlock(t, value, "z")}
			wantUpload := nativeTestWire(t, nativeblock.RevisionHTTP, blocks...)
			// Column count, row count, name, type, then the first String.
			const firstHTTP = "\x01\x01\x01s\x06String\x01a"
			if !bytes.HasPrefix(wantUpload, []byte(firstHTTP)) {
				t.Fatal("bad HTTP fixture")
			}
			plainDownload := nativeTestWire(t, nativeblock.RevisionTCP, blocks...)
			// BlockInfo, then the same metadata with the custom serialization flag.
			const firstTCP = "\x01\x01\x02\x07\x00\x00\x00\x00\x01\x01\x01s\x06String\x00\x01a"
			if !bytes.HasPrefix(plainDownload, []byte(firstTCP)) {
				t.Fatal("bad TCP fixture")
			}
			download := nativeTestCompressed(t, tc.mode, plainDownload)
			if tc.mode == CompressionLZ4 && !bytes.Equal(nativeTestFrames(t, download), plainDownload) {
				t.Fatal("bad framed fixture")
			}
			start := httptest.NewServer
			if tc.mode == CompressionGzip {
				start = httptest.NewTLSServer
			}
			var queries, inserts atomic.Int64
			s := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Header.Get("Accept-Encoding") != tc.encoding || r.Header.Get("Content-Encoding") != tc.encoding {
					t.Errorf("content coding headers = %v", r.Header)
				}
				if tc.mode == CompressionLZ4 && (q.Get("compress") != "1" || q.Get("decompress") != "1") ||
					tc.mode != CompressionLZ4 && (q.Has("compress") || q.Has("decompress")) {
					t.Errorf("framing options = %v", q)
				}
				if sql := q.Get("query"); sql != "" {
					inserts.Add(1)
					var got []byte
					if tc.mode == CompressionLZ4 {
						got = nativeTestFrames(t, readBody(t, r.Body))
					} else {
						got = decodeTestBody(t, r.Body, tc.mode)
					}
					if sql != "INSERT INTO `events`\nFORMAT Native" || r.Header.Get("Content-Type") != "application/octet-stream" ||
						!bytes.Equal(got, wantUpload) || !bytes.HasPrefix(got, []byte(firstHTTP)) {
						t.Errorf("insert = %q, %d bytes", sql, len(got))
					}
					return
				}
				queries.Add(1)
				if !reflect.DeepEqual(q["client_protocol_version"], []string{"54460"}) || q.Has("CLIENT_PROTOCOL_VERSION") ||
					q.Has("wait_end_of_query") || string(decodeTestBody(t, r.Body, tc.mode)) != "SELECT s\nFORMAT Native" {
					t.Errorf("query settings = %v", q)
				}
				w.Header().Set("X-ClickHouse-Format", "Native")
				w.Header().Set("X-ClickHouse-Exception-Tag", "tag")
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = w.Write(download)
			}))
			defer s.Close()
			cfg := Config{Host: s.URL, Compression: tc.mode, RequestCompression: tc.mode,
				Settings: Settings{"client_protocol_version": 0}}
			if cert := s.Certificate(); cert != nil {
				roots := x509.NewCertPool()
				roots.AddCert(cert)
				cfg.TLSConfig = &tls.Config{RootCAs: roots}
			}
			tr := testTransport(t, cfg)
			stream, err := tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT s", ForcedSettings: Settings{"CLIENT_PROTOCOL_VERSION": 54401}})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			for i, want := range blocks {
				if !stream.Next() {
					t.Fatalf("block %d missing: %v", i, stream.Err())
				}
				got := stream.Block()
				if got.Rows != want.Rows || len(got.Columns) != 1 || got.Columns[0].Name != "s" ||
					got.Columns[0].Column.Type() != "String" || !got.Info.Overflows || !got.Info.HasBucket || got.Info.BucketNum != 7 {
					t.Fatalf("block %d metadata = %+v", i, got)
				}
				for row := range want.Rows {
					if got.Columns[0].Column.RowAny(row) != want.Columns[0].Column.RowAny(row) {
						t.Fatalf("block %d row %d mismatch", i, row)
					}
				}
			}
			if stream.Next() || stream.Err() != nil || stream.DeliveredBlocks() != 3 || stream.DeliveredRows() != 3 ||
				stream.Meta().Format != "Native" || stream.Meta().HTTPStatus != http.StatusOK {
				t.Fatalf("end = %v, %d blocks, %d rows, metadata %+v", stream.Err(), stream.DeliveredBlocks(), stream.DeliveredRows(), stream.Meta())
			}
			req := InsertRequest{Table: "events"}
			if err := tr.InsertNative(t.Context(), req, blocks...); err != nil {
				t.Fatal(err)
			}
			if err := tr.InsertNativeStream(t.Context(), req, func(_ context.Context, emit func(*nativeblock.Block) error) error {
				for _, block := range blocks {
					if err := emit(block); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if queries.Load() != 1 || inserts.Load() != 2 {
				t.Fatalf("sent %d queries and %d inserts", queries.Load(), inserts.Load())
			}
		})
	}
}

func TestNativeInsertKeepsExplicitFormat(t *testing.T) {
	const sql = "INSERT INTO `events` (`s`) fOrMaT\tNaTiVe"
	req := QueryRequest{SQL: sql + " ; \n"}
	block := nativeTestBlock(t, "value")
	body := nativeTestWire(t, nativeblock.RevisionHTTP, block)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.URL.Query().Get("query"); got != sql {
			t.Errorf("query = %q, want %q", got, sql)
		}
		if got := readBody(t, r.Body); !bytes.Equal(got, body) {
			t.Errorf("body = %x, want %x", got, body)
		}
	}))
	defer server.Close()
	tr := testTransport(t, Config{Host: server.URL})
	if err := tr.InsertNativeStream(t.Context(), InsertRequest{QueryRequest: req},
		func(_ context.Context, emit func(*nativeblock.Block) error) error { return emit(block) }); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"", "Native"} {
		if _, err := tr.Command(t.Context(), CommandRequest{QueryRequest: req, Format: format, Body: bytes.NewReader(body)}); err != nil {
			t.Fatal(err)
		}
	}
	if n := requests.Load(); n != 3 {
		t.Fatalf("got %d requests, want 3", n)
	}
}

func TestNativeStreamBoundaries(t *testing.T) {
	const tag = "native-test"
	const diagnostic = "Code: 62. DB::Exception: late failure (SYNTAX_ERROR)\n"
	valid := nativeTestWire(t, nativeblock.RevisionTCP, nativeTestBlock(t, "\n__exception__\nCode: 60. DB::Exception: ordinary data"))
	truncated := nativeTestWire(t, nativeblock.RevisionTCP, nativeTestBlock(t, "incomplete"))
	truncated = truncated[:len(truncated)-1]

	for _, tc := range []struct {
		name, tag, suffix string
		prefix            []byte
		mode              Compression
		split             bool
		kind              Kind
	}{
		{name: "empty"},
		{name: "untagged string", prefix: valid},
		{name: "tagged", prefix: valid, tag: tag, suffix: tagFrame(tag, diagnostic, false), kind: KindRequestFailed},
		{name: "LZ4 tagged", prefix: nativeTestCompressed(t, CompressionLZ4, valid), tag: tag,
			mode: CompressionLZ4, suffix: tagFrame(tag, diagnostic, false), kind: KindRequestFailed},
		{name: "legacy", prefix: valid, suffix: diagnostic, kind: KindRequestFailed},
		{name: "legacy split", prefix: valid, suffix: diagnostic, split: true, kind: KindRequestFailed},
		{name: "truncated after valid", prefix: valid, suffix: string(truncated), kind: KindDecode},
		{name: "legacy drain bounded", prefix: valid, suffix: "\x7f" + strings.Repeat("x", 2*tailLimit) + "\n" + diagnostic, kind: KindDecode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			afterPrefix := make(chan struct{})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-ClickHouse-Exception-Tag", tc.tag)
				_, _ = w.Write(tc.prefix)
				if tc.split {
					_, _ = io.WriteString(w, tc.suffix[:1])
					_ = http.NewResponseController(w).Flush()
					select {
					case <-afterPrefix:
						_, _ = io.WriteString(w, tc.suffix[1:])
					case <-r.Context().Done():
					}
					return
				}
				_, _ = io.WriteString(w, tc.suffix)
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL, Compression: tc.mode, RequestTimeout: 3 * time.Second})
			stream, err := tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT s"})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			var delivered int64
			if len(tc.prefix) != 0 {
				if !stream.Next() || stream.Block().Rows != 1 || stream.Err() != nil {
					t.Fatalf("valid prefix missing: %v", stream.Err())
				}
				delivered++
			}
			close(afterPrefix)
			if stream.Next() || stream.Next() || stream.DeliveredBlocks() != delivered || stream.DeliveredRows() != delivered ||
				stream.Meta().Headers.Get("X-ClickHouse-Exception-Tag") != tc.tag {
				t.Fatalf("unexpected stream state: %d blocks, %d rows, error %v", stream.DeliveredBlocks(), stream.DeliveredRows(), stream.Err())
			}
			if tc.kind == "" {
				if stream.Err() != nil || (delivered == 0 && stream.Block() != nil) {
					t.Fatalf("clean end = %v, block = %v", stream.Err(), stream.Block())
				}
				return
			}
			e := mustError(t, stream.Err(), tc.kind, StateRejected)
			if tc.kind == KindRequestFailed && (e.ClickHouseCode != 62 || e.ClickHouseName != "SYNTAX_ERROR" || e.HTTPStatus != 200) {
				t.Fatalf("late exception = %#v", e)
			}
			if tc.name == "truncated after valid" && !errors.Is(e, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated column error = %v", e.Cause)
			}
		})
	}
}

func TestNativeUploadValidationAndLateError(t *testing.T) {
	const tag = "upload"
	const diagnostic = "Code: 60. DB::Exception: late error (UNKNOWN_TABLE)"
	var requests atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			return
		}
		w.Header().Set("X-ClickHouse-Exception-Tag", tag)
		_, _ = io.WriteString(w, tagFrame(tag, diagnostic, true))
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL})
	req := InsertRequest{Table: "events"}
	block := nativeTestBlock(t, "a")
	for _, bad := range []*nativeblock.Block{nil, {Rows: block.Rows + 1, Columns: block.Columns}} {
		mustError(t, tr.InsertNative(t.Context(), req, block, bad), KindClientValidation, StateNotSent)
	}
	mustError(t, tr.InsertNativeStream(t.Context(), req, nil), KindClientValidation, StateNotSent)
	producerCalls := 0
	mustError(t, tr.InsertNativeStream(t.Context(), InsertRequest{SQL: "SELECT 1"}, func(context.Context, func(*nativeblock.Block) error) error {
		producerCalls++
		return nil
	}), KindClientValidation, StateNotSent)
	_, err := tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT 1 FORMAT JSON"})
	mustError(t, err, KindClientValidation, StateNotSent)
	if requests.Load() != 0 || producerCalls != 0 {
		t.Fatal("invalid request acquired an upload")
	}

	err = tr.InsertNative(t.Context(), req, block)
	if e := mustError(t, err, KindRequestFailed, StateRejected); e.ClickHouseCode != 60 || e.HTTPStatus != 200 {
		t.Fatalf("late insert error = %#v", e)
	}
}

func TestNativeUploadDisconnectWithStalledProducer(t *testing.T) {
	block := nativeTestBlock(t, "first")
	want := nativeTestWire(t, nativeblock.RevisionHTTP, block)
	stalled := make(chan struct{})
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(io.LimitReader(r.Body, int64(len(want))))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("first uploaded block = %x, %v", got, err)
		}
		select {
		case <-stalled:
		case <-release:
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer s.Close()
	defer close(release)
	tr := testTransport(t, Config{Host: s.URL, RequestTimeout: 3 * time.Second})
	var started atomic.Int64
	err := tr.InsertNativeStream(t.Context(), InsertRequest{Table: "events"}, func(_ context.Context, emit func(*nativeblock.Block) error) error {
		started.Add(1)
		err := emit(block)
		close(stalled)
		<-release
		return err
	})
	mustError(t, err, KindRequestFailed, StateUnknown)
	if got := started.Load(); got != 1 {
		t.Fatalf("producer started %d times", got)
	}
}

func TestNativeNonSuccessLZ4(t *testing.T) {
	const diagnostic = "Code: 47. DB::Exception: missing (UNKNOWN_IDENTIFIER)"
	for _, name := range []string{"framed", "raw", "bounded framed"} {
		t.Run(name, func(t *testing.T) {
			data := []byte(diagnostic)
			if name == "bounded framed" {
				data = append(data, strings.Repeat("x", maxErrorBody)...)
			}
			if name != "raw" {
				data = nativeTestCompressed(t, CompressionLZ4, data)
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(data)
			}))
			defer s.Close()
			tr := testTransport(t, Config{Host: s.URL, Compression: CompressionLZ4})
			stream, err := tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT x"})
			e := mustError(t, err, KindRequestFailed, StateRejected)
			if stream != nil || e.HTTPStatus != 400 || e.ClickHouseCode != 47 || e.ClickHouseName != "UNKNOWN_IDENTIFIER" ||
				!strings.HasPrefix(e.ResponseText, diagnostic) || len(e.ResponseText) > maxErrorBody {
				t.Fatalf("HTTP error = %#v", e)
			}
		})
	}
}

func TestNativeDeliversBeforeResponseEnds(t *testing.T) {
	block := nativeTestWire(t, nativeblock.RevisionTCP, nativeTestBlock(t, "first"))
	done := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(block)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(done)
	}))
	defer s.Close()
	tr := testTransport(t, Config{Host: s.URL, RequestTimeout: 3 * time.Second})
	stream, err := tr.QueryNative(t.Context(), QueryRequest{SQL: "SELECT s"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if !stream.Next() || stream.Block().Columns[0].Column.RowAny(0) != "first" {
		t.Fatalf("first block stalled: %v", stream.Err())
	}
	if err := stream.Close(); err != nil || stream.Next() || stream.Err() != nil {
		t.Fatalf("close = %v, stream error = %v", err, stream.Err())
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("server did not observe close")
	}
}
