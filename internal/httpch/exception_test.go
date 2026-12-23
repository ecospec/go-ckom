package httpch

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/wire"
)

func tagFrame(tag, msg string, atZero bool) string {
	pfx := "\r\n"
	if atZero {
		pfx = ""
	}
	return fmt.Sprintf("%s__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n", pfx, tag, msg, len(msg), tag)
}

func TestTaggedExceptionScanner(t *testing.T) {
	const tag, text = "a12", "Code: 60. DB::Exception: missing 表 (MISLEADING)\n"
	for _, tc := range [][2]string{
		{tagFrame(tag, text, true), ""}, {tagFrame(tag, text, false), ""},
		{"r1\nr2\n" + tagFrame(tag, text, false), "r1\nr2\n"}, {tagFrame(tag, text+"123", true), ""},
		{"\r\n__exception__\r\na12\r\nfoo9 a12\r\n__exception__\r\n" + tagFrame(tag, text, false), "\r\n__exception__\r\na12\r\nfoo9 a12\r\n__exception__\r\n"},
	} {
		got, err := io.ReadAll(newTaggedReader(iotest.DataErrReader(iotest.OneByteReader(strings.NewReader(tc[0]))), tag, ResponseMeta{QueryID: "q1", HTTPStatus: 200}))
		e := mustError(t, err, KindRequestFailed, StateRejected)
		assert(t, string(got) == tc[1] && e.QueryID == "q1" && e.ClickHouseCode == 60 && e.ClickHouseName == "UNKNOWN_TABLE", "got=%q err=%#v", got, e)
	}
	for _, data := range []string{
		"hi\r\n__exception__\r\n" + text, tagFrame("x", text, false),
		"\r\n__exception__\r\na12\r\nfoo4 a12\r\n__exception__\r\n", "\r\n__exception__\r\na12\r\nfoo3 a13\r\n__exception__\r\n",
		"hi\n__exception__\r\na12\r\n", "hi\r\n__exception__\r\na1",
	} {
		got, err := io.ReadAll(newTaggedReader(iotest.DataErrReader(iotest.OneByteReader(strings.NewReader(data))), tag, ResponseMeta{}))
		assert(t, err == nil && string(got) == data, "passthrough: got=%q err=%v", got, err)
	}
	sized := "Code: 60. DB::Exception: " + strings.Repeat("x", tailLimit-len("Code: 60. DB::Exception: "))
	for _, d := range []string{tagFrame(tag, sized, false), tagFrame(tag, sized, true)} {
		got, err := io.ReadAll(newTaggedReader(strings.NewReader(d), tag, ResponseMeta{}))
		assert(t, len(got) == 0 && mustError(t, err, KindRequestFailed, StateRejected).ClickHouseCode == 60, "lookahead limit")
	}
	over := tagFrame(tag, strings.Repeat("x", tailLimit+20), false)
	got, err := io.ReadAll(newTaggedReader(strings.NewReader(over+tagFrame(tag, text, false)), tag, ResponseMeta{}))
	assert(t, string(got) == over && mustError(t, err, KindRequestFailed, StateRejected).ClickHouseCode == 60, "oversized flush")
}

func TestCompletionExceptionsLegacyAndErrors(t *testing.T) {
	const tag, text = "t1", "Code: 62. DB::Exception: late (SYNTAX_ERROR)\n"
	const msg, secret, lzMsg = "Code: 123456. DB::Exception: failure (EARLIER) (ACTUAL).", "PRIVATE_CRED_SECRET", "Code: 241. DB::Exception: limit (MEMORY_LIMIT_EXCEEDED)"
	bigRow := `{"v":"` + strings.Repeat("x", 2*tailLimit) + "\"}\n"
	rbHdr := wire.NewWriter(nil)
	_ = chtype.WriteRowBinaryHeader(rbHdr, []chtype.ColumnSchema{{Name: "n", Type: chtype.MustParse("UInt16")}})
	natWire := nativeWire(t, nativeblock.RevisionTCP, nativeBlock(t, "\n__exception__\nCode: 60. DB::Exception: data"))
	lzBig, gzRow := compressBytes(t, CompressionLZ4, []byte(bigRow)), compressBytes(t, CompressionGzip, []byte("{\"n\":1}\n"))
	gzCRC := append([]byte(nil), gzRow...)
	gzCRC[len(gzCRC)-8] ^= 1
	tagHdr := map[string]string{"X-ClickHouse-Exception-Tag": tag}
	static := map[string]struct {
		status int
		hdr    map[string]string
		body   []byte
	}{
		"exec": {200, tagHdr, []byte(tagFrame(tag, text, true))}, "insert": {200, tagHdr, []byte(tagFrame(tag, text, true))},
		"fake": {200, tagHdr, []byte("__exception__\r\n" + text)}, "json_exc": {200, nil, []byte(`{"exception":"Code: 62. DB::Exception: late (SYNTAX_ERROR)"}`)},
		"jer": {200, tagHdr, []byte("{\"n\":1}\n" + tagFrame(tag, text, false))}, "legacy_jer": {200, nil, []byte("{\"n\":1}\n__exception__\r\n" + text)},
		"rb":     {200, tagHdr, append(append(append([]byte(nil), rbHdr.Bytes()...), 1, 0), tagFrame(tag, text, false)...)},
		"native": {200, tagHdr, append(append([]byte(nil), natWire...), tagFrame(tag, text, false)...)}, "legacy_native": {200, nil, append(append([]byte(nil), natWire...), text...)},
		"legacy_exec": {200, nil, []byte(strings.Repeat("x", 2*tailLimit) + "\r\n__exception__\r\n" + text)},
		"header":      {503, map[string]string{"X-ClickHouse-Exception-Code": "60", "X-ClickHouse-Exception-Name": "IGNORED", "Content-Encoding": "gzip"}, compressBytes(t, CompressionGzip, []byte(msg+strings.Repeat("x", maxErrorBody)))},
		"footer":      {404, map[string]string{"X-ClickHouse-Exception-Code": "-1", "X-ClickHouse-Exception-Name": "bad-name"}, []byte(msg)},
		"bad_enc":     {200, map[string]string{"Content-Encoding": "exotic"}, []byte(msg)},
		"auth_401":    {401, map[string]string{"X-ClickHouse-Exception-Name": secret}, []byte("echo " + secret)},
		"auth_516":    {403, nil, []byte("Code: 516. DB::Exception: " + secret + " (AUTHENTICATION_FAILED)")},
		"gz_trunc":    {200, map[string]string{"Content-Encoding": "gzip"}, gzRow[:len(gzRow)-1]}, "gz_crc": {200, map[string]string{"Content-Encoding": "gzip"}, gzCRC},
		"lz_400": {400, nil, compressBytes(t, CompressionLZ4, []byte(lzMsg))}, "lz_legacy": {200, nil, append(append([]byte(nil), lzBig...), lzMsg...)},
		"lz_corrupt": {200, nil, append(append([]byte(nil), lzBig...), "bad frame header"...)},
	}

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("X-ClickHouse-Query-Id", "after-1")
		c := r.Header.Get("X-Case")
		if resp, found := static[c]; found {
			for k, v := range resp.hdr {
				w.Header().Set(k, v)
			}
			w.WriteHeader(resp.status)
			_, _ = w.Write(resp.body)
			return
		}
		switch c {
		case "chunk_eof", "chunk_tag":
			conn, bw, _ := http.NewResponseController(w).Hijack()
			defer conn.Close()
			data := "{\"ok\":true}\n"
			if c == "chunk_tag" {
				data += tagFrame("cut", "Code: 60. DB::Exception: missing\n", false)
			}
			fmt.Fprintf(bw, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nX-ClickHouse-Exception-Tag: cut\r\n\r\n%x\r\n%s\r\n", len(data), data)
			_ = bw.Flush()
		case "lz_zstd":
			fw := chframe.NewFrameWriter(chframe.MethodZSTD, chframe.WithWriter(w), chframe.WithZSTD(func(dst, src []byte) ([]byte, error) { return append(dst, src...), nil }, nil))
			_, _ = io.WriteString(fw, bigRow)
			_ = fw.Close()
		case "lz_tag":
			w.Header().Set("X-ClickHouse-Exception-Tag", "b45")
			_, _ = w.Write(lzBig)
			f := tagFrame("b45", lzMsg, true)
			fmt.Fprint(w, f[:27])
			_ = http.NewResponseController(w).Flush()
			fmt.Fprint(w, f[27:])
		}
	}))
	defer s.Close()

	tr := testTransport(t, Config{Endpoints: []string{s.URL}})
	q := func(c string) QueryRequest {
		return QueryRequest{SQL: "SELECT 1", RequestOptions: RequestOptions{Headers: http.Header{"X-Case": {c}}}}
	}
	check62 := func(err error) {
		e := mustError(t, err, KindRequestFailed, StateRejected)
		assert(t, e.QueryID == "after-1" && e.ClickHouseCode == 62 && e.HTTPStatus == 200, "err = %#v", e)
	}
	must(tr.Exec(t.Context(), CommandRequest{QueryRequest: q("fake")}))(t)
	for _, c := range []string{"exec", "legacy_exec"} {
		_, err := tr.Exec(t.Context(), CommandRequest{QueryRequest: q(c)})
		check62(err)
	}
	check62(tr.InsertJSONEachRowStream(t.Context(), InsertRequest{QueryRequest: QueryRequest{SQL: "INSERT INTO t", RequestOptions: RequestOptions{Headers: http.Header{"X-Case": {"insert"}}}}}, func(context.Context, func([]byte) error) error { return nil }))
	_, err := tr.QueryJSONDecode(t.Context(), q("json_exc"), decodeTestJSONExc)
	check62(err)
	for _, c := range []string{"jer", "legacy_jer"} {
		st := must(tr.QueryJSONEachRow(t.Context(), q(c)))(t)
		assert(t, st.Next() && string(st.Row()) == `{"n":1}` && !st.Next(), "%s: %v", c, st.Err())
		check62(st.Err())
	}
	rbs := must(tr.QueryRowBinaryWithNamesAndTypes(t.Context(), q("rb")))(t)
	assert(t, rbs.Next() && rbs.Row()[0] == uint16(1) && !rbs.Next(), "rb: %v", rbs.Err())
	check62(rbs.Err())
	for _, c := range []string{"native", "legacy_native"} {
		ns := must(tr.QueryNative(t.Context(), q(c)))(t)
		assert(t, ns.Next() && ns.Block().Rows == 1 && !ns.Next(), "%s: %v", c, ns.Err())
		check62(ns.Err())
	}
	var cr capturingReader
	cr.capture([]byte("x" + text + strings.Repeat("y", tailLimit-len(text))))
	d, atStart := cr.tail()
	assert(t, len(d) == tailLimit && !atStart && legacyException(d, atStart) == nil, "tail fabricated anchor")
	cr.capture([]byte("\n" + text))
	d, atStart = cr.tail()
	assert(t, string(legacyException(d, atStart)) == strings.TrimSpace(text) && string(legacyException([]byte("__exception__\r\n"), true)) == "__exception__", "legacy tail")
	cr.release()

	for _, tc := range []struct {
		c, name      string
		kind         Kind
		code, status int
	}{{"header", "UNKNOWN_TABLE", KindRequestFailed, 60, 503}, {"footer", "ACTUAL", KindRequestFailed, 123456, 404}, {"bad_enc", "", KindDecode, 0, 200}} {
		_, err := tr.Exec(t.Context(), CommandRequest{QueryRequest: q(tc.c)})
		e := mustError(t, err, tc.kind, StateRejected)
		assert(t, e.ClickHouseName == tc.name && e.ClickHouseCode == tc.code && e.HTTPStatus == tc.status && len(e.ResponseText) <= maxErrorBody && (tc.kind != KindRequestFailed || !strings.Contains(e.Error(), msg)), "%s: %#v", tc.c, e)
	}
	for _, c := range []string{"auth_401", "auth_516"} {
		_, err := tr.Exec(t.Context(), CommandRequest{QueryRequest: q(c)})
		e := mustError(t, err, KindRequestFailed, StateRejected)
		assert(t, !strings.Contains(fmt.Sprintf("%v %#v", e, e), secret) && e.ResponseText == "" && e.Unwrap() == nil, "%s leaked: %#v", c, e)
	}
	trGz := testTransport(t, Config{Endpoints: []string{s.URL}, Compression: CompressionGzip})
	for i, c := range []string{"gz_trunc", "gz_crc"} {
		st := must(trGz.QueryJSONEachRow(t.Context(), q(c)))(t)
		assert(t, st.Next() && !st.Next() && errors.Is(mustError(t, st.Err(), KindDecode, StateRejected), []error{io.ErrUnexpectedEOF, gzip.ErrChecksum}[i]), "%s: %v", c, st.Err())
	}
	for _, c := range []string{"chunk_eof", "chunk_tag"} {
		st := must(tr.QueryJSONEachRow(t.Context(), q(c)))(t)
		assert(t, st.Next() && !st.Next(), "%s: %v", c, st.Err())
		e := mustError(t, st.Err(), KindRequestFailed, map[string]ExecutionState{"chunk_tag": StateRejected, "chunk_eof": StateUnknown}[c])
		assert(t, c == "chunk_tag" && e.ClickHouseCode == 60 || c == "chunk_eof" && errors.Is(e, io.ErrUnexpectedEOF), "%s: %#v", c, e)
	}
	trLZ := testTransport(t, Config{Endpoints: []string{s.URL}, Compression: CompressionLZ4, ZSTDDecoder: func(dst, src []byte, _ int) ([]byte, error) { return append(dst, src...), nil }})
	_, err = trLZ.QueryNative(t.Context(), q("lz_400"))
	assert(t, mustError(t, err, KindRequestFailed, StateRejected).ClickHouseCode == 241, "non-2xx LZ4 = %v", err)
	for _, c := range []string{"lz_legacy", "lz_tag", "lz_corrupt", "lz_zstd"} {
		req := q(c)
		if c == "lz_zstd" {
			req.Settings = Settings{"network_compression_method": "ZSTD"}
		}
		st := must(trLZ.QueryJSONEachRow(t.Context(), req))(t)
		assert(t, st.Next() && string(st.Row())+"\n" == bigRow && !st.Next(), "%s: %v", c, st.Err())
		switch c {
		case "lz_corrupt":
			mustError(t, st.Err(), KindDecode, StateRejected)
		case "lz_zstd":
			assert(t, st.Err() == nil, "zstd: %v", st.Err())
		default:
			assert(t, mustError(t, st.Err(), KindRequestFailed, StateRejected).ClickHouseCode == 241, "%s: %v", c, st.Err())
		}
	}
}
