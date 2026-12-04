package httpch

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type JSONMetaColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type JSONStatistics struct {
	Elapsed   float64 `json:"elapsed"`
	RowsRead  uint64  `json:"rows_read"`
	BytesRead uint64  `json:"bytes_read"`
}

type jsonResult[Data any] struct {
	Meta                   []JSONMetaColumn `json:"meta"`
	Data                   Data             `json:"data"`
	Rows                   int64            `json:"rows"`
	RowsBeforeLimitAtLeast *int64           `json:"rows_before_limit_at_least"`
	Statistics             *JSONStatistics  `json:"statistics"`
	Totals                 jsontext.Value   `json:"totals"`
	Extremes               jsontext.Value   `json:"extremes"`
	MetaHeaders            ResponseMeta     `json:"-"`
}

type JSONResult = jsonResult[[]map[string]jsontext.Value]
type JSONRawResult = jsonResult[jsontext.Value]

var jsonEnvelopeNumbers = json.WithUnmarshalers(json.JoinUnmarshalers(
	json.UnmarshalFromFunc(unmarshalNumber[int64]),
	json.UnmarshalFromFunc(unmarshalNumber[uint64]),
	json.UnmarshalFromFunc(unmarshalNumber[float64]),
))

func unmarshalNumber[T int64 | uint64 | float64](dec *jsontext.Decoder, out *T) error {
	if dec.PeekKind() != '"' {
		return errors.ErrUnsupported
	}
	return json.UnmarshalDecode(dec, out, json.WithUnmarshalers(nil), json.StringifyNumbers(true))
}

func (t *Transport) QueryJSON(ctx context.Context, req QueryRequest) (*JSONResult, error) {
	return queryJSON[[]map[string]jsontext.Value](t, ctx, req)
}

func (t *Transport) QueryJSONRaw(ctx context.Context, req QueryRequest) (*JSONRawResult, error) {
	return queryJSON[jsontext.Value](t, ctx, req)
}

func queryJSON[Data any](t *Transport, ctx context.Context, req QueryRequest) (*jsonResult[Data], error) {
	p, err := t.statement(ctx, req, "JSON", false, true, false)
	if err != nil {
		return nil, err
	}
	r, err := t.send(ctx, p)
	if err != nil {
		return nil, err
	}
	var doc *struct {
		jsonResult[Data]
		Exception jsontext.Value `json:"exception"`
	}
	if err := json.UnmarshalRead(r, &doc, jsonEnvelopeNumbers); err != nil {
		return nil, r.finish(err)
	}
	if doc == nil {
		return nil, r.finish(errJSONObject)
	}
	if doc.Exception != nil {
		message := string(doc.Exception)
		if doc.Exception.Kind() == '"' {
			_ = json.Unmarshal(doc.Exception, &message)
		}
		err := r.meta.serverError(message, nil)
		_ = r.close()
		return nil, err
	}
	if err := r.finish(nil); err != nil {
		return nil, err
	}
	doc.MetaHeaders = r.meta
	return &doc.jsonResult, nil
}

var errJSONObject = errors.New("expected a JSON object")

const (
	maxResponseBody    = 16 << 20
	maxJSONEachRowLine = 64 << 20
)

var errJSONEachRowLimit = errors.New("JSONEachRow line exceeds size limit")

type streamState struct {
	response  *response
	input     *bufio.Reader
	wire      *wire.Reader
	mu        sync.Mutex
	delivered int64
	err       error
	stopped   atomic.Bool
}

func (s *streamState) stop(err error) bool {
	if !s.stopped.Swap(true) {
		s.err = s.response.finish(err)
	}
	return false
}

func (s *streamState) begin() bool {
	s.mu.Lock()
	if s.stopped.Load() {
		s.mu.Unlock()
		return false
	}
	return true
}

func (s *streamState) end() {
	if s.stopped.Load() && s.input != nil {
		if s.wire != nil {
			pool.PutWireReader(s.wire)
			s.wire = nil
		}
		pool.PutBufferedReader(s.input)
		s.input = nil
	}
	s.mu.Unlock()
}

func (s *streamState) Close() error {
	s.stopped.Store(true)
	err := s.response.close()
	s.mu.Lock()
	s.end()
	return err
}

func (s *streamState) stopAtBoundary(err error) bool {
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return s.stop(err)
}

func (s *streamState) Err() error           { return s.err }
func (s *streamState) DeliveredRows() int64 { return s.delivered }
func (s *streamState) Meta() ResponseMeta   { return s.response.meta }

func (t *Transport) openStream(ctx context.Context, req QueryRequest, format string) (*response, error) {
	p, err := t.statement(ctx, req, format, true, false, false)
	if err != nil {
		return nil, err
	}
	if format == nativeFormat {
		p.query.Set("client_protocol_version", strconv.Itoa(nativeblock.RevisionTCP))
	}
	return t.send(ctx, p)
}

type JSONEachRowStream struct {
	streamState
	row      jsontext.Value
	scratch  []byte
	terminal error
}

func (t *Transport) QueryJSONEachRow(ctx context.Context, req QueryRequest) (*JSONEachRowStream, error) {
	r, err := t.openStream(ctx, req, "JSONEachRow")
	if err != nil {
		return nil, err
	}
	return &JSONEachRowStream{streamState: streamState{response: r, input: pool.BufferedReader(r)}}, nil
}

// Row is valid until the next call to Next.
func (s *JSONEachRowStream) Row() jsontext.Value { return s.row }

func (s *JSONEachRowStream) Next() bool {
	if !s.begin() {
		return false
	}
	defer s.end()
	for {
		if s.terminal != nil {
			return s.stopAtBoundary(s.terminal)
		}
		raw, err := readLine(s.input, s.scratch[:0], maxJSONEachRowLine)
		s.scratch = raw
		line := bytes.TrimSpace(raw)
		if errors.Is(err, errJSONEachRowLimit) {
			message := fmt.Sprintf("JSONEachRow line exceeds %d bytes", maxJSONEachRowLine)
			return s.stop(s.response.meta.err(KindDecode, StateRejected, message, err))
		}
		s.terminal = err
		if len(line) == 0 {
			continue
		}
		row := jsontext.Value(line)
		if s.response.tag == "" && legacyMarker.Match(line) {
			diagnostic, _ := io.ReadAll(io.LimitReader(s.input, tailLimit))
			text := cmp.Or(string(bytes.TrimSpace(diagnostic)), "__exception__")
			return s.stop(s.response.meta.serverError(text, nil))
		}
		if row.Kind() != '{' || !row.IsValid() {
			return s.stop(errJSONObject)
		}
		if s.stopped.Load() {
			return false
		}
		s.row = row
		s.delivered++
		return true
	}
}

func readLine(input *bufio.Reader, dst []byte, limit int) ([]byte, error) {
	for {
		chunk, err := input.ReadSlice('\n')
		if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
			chunk = chunk[:len(chunk)-1]
		}
		if len(chunk) > limit-len(dst) {
			return nil, errJSONEachRowLimit
		}
		dst = append(dst, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return dst, err
		}
	}
}

func (t *Transport) InsertJSONEachRow(ctx context.Context, req InsertRequest, rows [][]byte) error {
	return t.InsertJSONEachRowStream(ctx, req, func(_ context.Context, emit func([]byte) error) error {
		for _, row := range rows {
			if err := emit(row); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *Transport) InsertJSONEachRowStream(ctx context.Context, req InsertRequest, producer func(context.Context, func([]byte) error) error) error {
	if producer == nil {
		return validation("missing JSONEachRow producer")
	}
	return t.insert(ctx, req, "JSONEachRow", "application/x-ndjson", func(ctx context.Context, w io.Writer) error {
		dst := pool.Buffer()
		defer pool.PutBuffer(dst)
		return emitRows(ctx, producer, func(row []byte) error {
			v := jsontext.Value(bytes.TrimSpace(row))
			if v.Kind() != '{' || !v.IsValid() {
				return errJSONObject
			}
			dst.Reset()
			dst.Write(v)
			dst.WriteByte('\n')
			_, err := wire.WriteFull(w, dst.Bytes())
			return err
		})
	})
}

type CommandResult struct {
	Body []byte
	Meta ResponseMeta
}

type EndpointResult struct {
	Body []byte
	Meta ResponseMeta
}

func (t *Transport) Command(ctx context.Context, req CommandRequest) (*CommandResult, error) {
	p, err := t.statement(ctx, req.QueryRequest, req.Format, false, true, req.Body != nil)
	if err != nil {
		return nil, err
	}
	p.legacyOnEOF = true
	if req.Body != nil {
		if err := p.dataBody(req.Body, req.ContentType); err != nil {
			return nil, err
		}
	}
	body, meta, err := t.readResponse(ctx, p, maxResponseBody)
	if err != nil {
		return nil, err
	}
	return &CommandResult{Body: body, Meta: meta}, nil
}

func (t *Transport) Endpoint(ctx context.Context, req EndpointRequest) (*EndpointResult, error) {
	method := cmp.Or(req.Method, http.MethodGet)
	if method != http.MethodGet && method != http.MethodPost || method == http.MethodGet && req.Body != nil {
		return nil, validation("invalid endpoint method or body")
	}
	path, err := endpointPath(req.Path)
	if err != nil {
		return nil, err
	}
	p, err := t.prepare(ctx, req.RequestOptions, false)
	if err != nil {
		return nil, err
	}
	p.method, p.path = method, path
	if p.compression == CompressionLZ4 {
		p.compression = CompressionNone
	}
	if p.requestCompression == CompressionLZ4 {
		p.requestCompression = CompressionNone
	}
	if req.Body != nil {
		if err := p.dataBody(req.Body, req.ContentType); err != nil {
			return nil, err
		}
	}
	p.applyCompression(req.Body != nil)
	body, meta, err := t.readResponse(ctx, p, maxResponseBody)
	if err != nil {
		return nil, err
	}
	return &EndpointResult{Body: body, Meta: meta}, nil
}

func (t *Transport) Ping(ctx context.Context) error {
	_, err := t.Endpoint(ctx, EndpointRequest{Path: "/ping"})
	return err
}

func (t *Transport) ReplicasStatus(ctx context.Context) (*EndpointResult, error) {
	return t.Endpoint(ctx, EndpointRequest{Path: "/replicas_status"})
}

func (t *Transport) readResponse(ctx context.Context, p *requestPlan, limit int64) ([]byte, ResponseMeta, error) {
	r, err := t.send(ctx, p)
	if err != nil {
		return nil, ResponseMeta{}, err
	}
	body, readErr := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(body)) > limit {
		message := fmt.Sprintf("response body exceeds %d bytes", limit)
		readErr = r.meta.err(KindDecode, StateRejected, message, nil)
	}
	if err := r.finish(readErr); err != nil {
		return nil, r.meta, err
	}
	return body, r.meta, nil
}
