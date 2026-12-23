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
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

type JSONMetaColumn struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

const (
	nativeFormat               = "Native"
	rowBinaryWithNamesAndTypes = "RowBinaryWithNamesAndTypes"
	maxResponseBody            = 16 << 20
	maxJSONEachRowLine         = 64 << 20
)

var (
	errJSONObject       = errors.New("expected a JSON object")
	errJSONEachRowLimit = errors.New("JSONEachRow line exceeds size limit")
)

func (t *Transport) QueryJSONDecode(ctx context.Context, req QueryRequest, decode func(io.Reader) (jsontext.Value, error)) (ResponseMeta, error) {
	p, err := t.statement(ctx, req, "JSON", false, true, false)
	if err != nil {
		return ResponseMeta{}, err
	}
	r, err := t.send(ctx, p)
	if err != nil {
		return ResponseMeta{}, err
	}
	exc, err := decode(r)
	if err != nil {
		return ResponseMeta{}, r.finish(err)
	}
	if exc != nil {
		msg := string(exc)
		if exc.Kind() == '"' {
			_ = json.Unmarshal(exc, &msg)
		}
		err := r.meta.serverError(msg, nil)
		_ = r.close()
		return ResponseMeta{}, err
	}
	return r.meta, r.finish(nil)
}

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
		if errors.Is(err, errJSONEachRowLimit) {
			return s.stop(s.response.meta.err(KindDecode, StateRejected, fmt.Sprintf("JSONEachRow line exceeds %d bytes", maxJSONEachRowLine), err))
		}
		s.terminal = err
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		if s.response.tag == "" && isLegacyMarkerLine(line) {
			diagnostic, _ := io.ReadAll(io.LimitReader(s.input, tailLimit))
			return s.stop(s.response.meta.serverError(cmp.Or(string(bytes.TrimSpace(diagnostic)), "__exception__"), nil))
		}
		if row := jsontext.Value(line); row.Kind() != '{' || !row.IsValid() {
			return s.stop(errJSONObject)
		} else if !s.stopped.Load() {
			s.row = row
			s.delivered++
			return true
		}
		return false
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

type NativeStream struct {
	streamState
	block  *nativeblock.Block
	blocks int64
}

func (t *Transport) QueryNative(ctx context.Context, req QueryRequest) (*NativeStream, error) {
	r, err := t.openStream(ctx, req, nativeFormat)
	if err != nil {
		return nil, err
	}
	input := pool.BufferedReader(r)
	return &NativeStream{streamState: streamState{response: r, input: input, wire: pool.WireReader(input)}}, nil
}

func (s *NativeStream) Block() *nativeblock.Block { return s.block }
func (s *NativeStream) DeliveredBlocks() int64    { return s.blocks }

func (s *NativeStream) Next() bool {
	if !s.begin() {
		return false
	}
	defer s.end()
	if s.response.tag == "" {
		s.response.legacyStart = s.response.tail.total - int64(s.input.Buffered())
	}
	if _, err := s.input.Peek(1); err != nil {
		return s.stopAtBoundary(err)
	}
	block := new(nativeblock.Block)
	if err := block.Decode(s.wire, nativeblock.RevisionTCP); err != nil {
		return s.stop(nonEOFPipeErr(err))
	}
	if s.stopped.Load() {
		return false
	}
	s.block, s.blocks, s.delivered = block, s.blocks+1, s.delivered+int64(block.Rows)
	return true
}

type RowBinaryStream struct {
	streamState
	pos     *readPosition
	columns []chtype.ColumnSchema
	row     []any
}

type readPosition struct {
	io.Reader
	total int64
}

func (r *readPosition) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.total += int64(n)
	return n, err
}

func (t *Transport) QueryRowBinaryWithNamesAndTypes(ctx context.Context, req QueryRequest) (*RowBinaryStream, error) {
	r, err := t.openStream(ctx, req, rowBinaryWithNamesAndTypes)
	if err != nil {
		return nil, err
	}
	pos := &readPosition{Reader: r}
	input := pool.BufferedReader(pos)
	s := &RowBinaryStream{streamState: streamState{response: r, input: input, wire: pool.WireReader(input)}, pos: pos}
	if _, err := input.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			s.stop(nil)
			_ = s.Close()
			return s, s.Err()
		}
		s.stop(err)
		_ = s.Close()
		return nil, s.Err()
	}
	if s.columns, err = chtype.ReadRowBinaryHeader(s.wire); err != nil {
		s.stop(nonEOFPipeErr(err))
		_ = s.Close()
		return nil, s.Err()
	}
	return s, nil
}

func (s *RowBinaryStream) Columns() []chtype.ColumnSchema { return slices.Clone(s.columns) }
func (s *RowBinaryStream) Row() []any                     { return s.row }

func (s *RowBinaryStream) Next() bool {
	if !s.begin() {
		return false
	}
	defer s.end()
	if _, err := s.input.Peek(1); err != nil {
		return s.stopAtBoundary(err)
	}
	start, row := s.pos.total-int64(s.input.Buffered()), make([]any, len(s.columns))
	for i, col := range s.columns {
		val, err := chtype.ReadRowBinaryValue(s.wire, col.Type)
		if err != nil {
			return s.stop(nonEOFPipeErr(err))
		}
		row[i] = val
	}
	if s.pos.total-int64(s.input.Buffered()) == start {
		return s.stop(errors.New("RowBinary row consumed no data"))
	}
	if s.stopped.Load() {
		return false
	}
	s.row, s.delivered = row, s.delivered+1
	return true
}

func (t *Transport) insertPlan(ctx context.Context, req InsertRequest, format, contentType string) (*requestPlan, error) {
	if req.SQL == "" || sqllex.ClassifyOperation(req.SQL) != "INSERT" {
		return nil, validation("insert requires INSERT SQL")
	}
	p, err := t.statement(ctx, req.QueryRequest, format, false, false, true)
	if err != nil {
		return nil, err
	}
	p.legacyOnEOF = true
	p.headers.Set("Content-Type", contentType)
	return p, nil
}

func (t *Transport) insert(ctx context.Context, req InsertRequest, format, contentType string, produce func(context.Context, io.Writer) error) error {
	p, err := t.insertPlan(ctx, req, format, contentType)
	if err != nil {
		return err
	}
	p.produce = produce
	r, err := t.send(ctx, p)
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, r)
	return r.finish(readErr)
}

func (t *Transport) InsertNativeBytes(ctx context.Context, req InsertRequest, payload []byte) (ResponseMeta, error) {
	p, err := t.insertPlan(ctx, req, nativeFormat, "application/octet-stream")
	if err != nil {
		return ResponseMeta{}, err
	}
	if len(payload) != 0 {
		if p.requestCompression != CompressionNone {
			if err := compressPayload(ctx, p, payload); err != nil {
				return ResponseMeta{}, err
			}
		} else {
			p.payloadBytes = payload
		}
	}
	r, err := t.send(ctx, p)
	if err != nil {
		return ResponseMeta{}, err
	}
	_, readErr := io.Copy(io.Discard, r)
	return r.meta, r.finish(readErr)
}

func (t *Transport) InsertNativeStream(ctx context.Context, req InsertRequest, producer func(context.Context, func(*nativeblock.Block) error) error) error {
	if producer == nil {
		return validation("missing Native producer")
	}
	return t.insert(ctx, req, nativeFormat, "application/octet-stream", func(ctx context.Context, w io.Writer) error {
		return emitRows(ctx, producer, func(block *nativeblock.Block) error {
			if block == nil {
				return errors.New("missing Native block")
			}
			return block.EncodeTo(w, nativeblock.RevisionHTTP)
		})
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

func emitRows[T any](ctx context.Context, producer func(context.Context, func(T) error) error, write func(T) error) error {
	var emitErr error
	err := producer(ctx, func(row T) error {
		if emitErr = cmp.Or(emitErr, ctx.Err()); emitErr == nil {
			emitErr = write(row)
		}
		return emitErr
	})
	return cmp.Or(err, emitErr)
}

func (t *Transport) Exec(ctx context.Context, req CommandRequest) (ResponseMeta, error) {
	p, err := t.statement(ctx, req.QueryRequest, req.Format, false, true, false)
	if err != nil {
		return ResponseMeta{}, err
	}
	p.legacyOnEOF = true
	return t.drainLimited(ctx, p, maxResponseBody)
}

func (t *Transport) Endpoint(ctx context.Context, req EndpointRequest) (ResponseMeta, error) {
	method := cmp.Or(req.Method, http.MethodGet)
	if method != http.MethodGet && method != http.MethodPost {
		return ResponseMeta{}, validation("invalid endpoint method")
	}
	path, err := endpointPath(req.Path)
	if err != nil {
		return ResponseMeta{}, err
	}
	p, err := t.prepare(ctx, req.RequestOptions, false)
	if err != nil {
		return ResponseMeta{}, err
	}
	p.method, p.path = method, path
	if p.compression == CompressionLZ4 {
		p.compression = CompressionNone
	}
	p.applyCompression(false)
	return t.drainLimited(ctx, p, maxResponseBody)
}

func (t *Transport) drainLimited(ctx context.Context, p *requestPlan, limit int64) (ResponseMeta, error) {
	r, err := t.send(ctx, p)
	if err != nil {
		return ResponseMeta{}, err
	}
	n, readErr := io.Copy(io.Discard, io.LimitReader(r, limit+1))
	if n > limit {
		readErr = r.meta.err(KindDecode, StateRejected, fmt.Sprintf("response body exceeds %d bytes", limit), nil)
	}
	return r.meta, r.finish(readErr)
}
