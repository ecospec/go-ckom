package ckom

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

type ColumnMeta struct {
	Name string
	Type TypeInfo
}

type RawRows struct {
	runtime               runtimeAPI
	ctx                   context.Context
	req                   TransportRequest
	res                   TransportResponse
	done                  func()
	observation           *observation
	once                  sync.Once
	bufferIndex, rowIndex int
	row                   []any
	primed, deferEOF      bool
	typed                 bool
	stopped, exhausted    atomic.Bool
	err                   atomic.Pointer[error]
	closeErr              error
	observedRows          atomic.Uint64
}

type missingColumn struct{}

func canonicalQueryFormat(name string) (string, bool) {
	switch {
	case strings.EqualFold(name, "JSON"):
		return "JSON", true
	case strings.EqualFold(name, "JSONEachRow"):
		return "JSONEachRow", true
	case strings.EqualFold(name, "Native"):
		return "Native", true
	default:
		return "", false
	}
}

func (r runtimeAPI) openRows(ctx context.Context, o execOptions, q CompiledQuery, mode string, typed bool) (*RawRows, error) {
	if r.root != nil && r.root.client != nil {
		if existing, ok := sqllex.TrailingFormat(q.Statement); ok {
			switch r.root.client.cfg.Protocol {
			case ProtocolNative:
				if !strings.EqualFold(existing, "Native") {
					return nil, invalidConfig("unsupported query format")
				}
			case ProtocolHTTP:
				canonical, valid := canonicalQueryFormat(existing)
				if !valid {
					return nil, invalidConfig("unsupported query format")
				}
				if o.request.Format == "" {
					o.request.Format = canonical
				} else if !strings.EqualFold(o.request.Format, canonical) {
					return nil, invalidConfig("SQL FORMAT conflicts with the requested format")
				}
			}
		}
	}
	req, err := r.request(ctx, o, q, mode)
	if err != nil {
		return nil, err
	}
	ctx, done, obs, err := r.begin(ctx, &req)
	if err != nil {
		return nil, err
	}
	req.typedRows = typed
	res, err := r.transport().Execute(ctx, req)
	if err != nil {
		if res.Stream != nil {
			_ = res.Stream.Close()
		}
		err = runtimeError(ctx, req, err, ExecutionStateUnknown)
		obs.end(0, false, res.Statistics, err)
		if req.SessionID != "" && mode == "stream" && ctx.Err() != nil {
			r.recoverSession(req, done)
		} else {
			done()
		}
		return nil, err
	}
	return &RawRows{runtime: r, ctx: ctx, req: req, res: res, done: done, observation: obs, rowIndex: -1, typed: typed && typedStream(res.Stream)}, nil
}

func (r *RawRows) initialized() bool { return r != nil && r.ctx != nil && r.done != nil }

func (r *RawRows) Columns() []ColumnMeta {
	if !r.initialized() {
		return nil
	}
	if len(r.res.Columns) == 0 && r.res.Stream != nil && !r.stopped.Load() {
		r.res.Columns = r.res.Stream.Columns()
		if len(r.res.Columns) == 0 && !r.primed {
			r.primed = r.advance()
		}
	}
	return slices.Clone(r.res.Columns)
}

func (r *RawRows) Next() bool {
	if !r.initialized() {
		return false
	}
	if r.primed && !r.stopped.Load() {
		r.primed = false
		return true
	}
	return r.advance()
}

func (r *RawRows) advance() bool {
	if !r.initialized() || r.stopped.Load() {
		return false
	}
	if err := r.ctx.Err(); err != nil {
		r.finish(runtimeError(r.ctx, r.req, err, ExecutionStateUnknown))
		return false
	}
	switch {
	case r.bufferIndex < len(r.res.Rows):
		r.row = r.res.Rows[r.bufferIndex]
		r.bufferIndex++
	case r.res.Stream != nil && r.res.Stream.Next():
		if !r.typed {
			r.row = r.res.Stream.Row()
		}
		r.res.Columns = r.res.Stream.Columns()
	default:
		var err error
		if r.res.Stream != nil {
			err = runtimeError(r.ctx, r.req, r.res.Stream.Err(), ExecutionStateUnknown)
			if cols := r.res.Stream.Columns(); len(cols) != 0 {
				r.res.Columns = cols
			}
		}
		if err == nil && !r.stopped.Load() {
			r.exhausted.Store(true)
		}
		r.row = nil
		if r.deferEOF && err == nil {
			return false
		}
		r.finish(err)
		return false
	}
	if r.stopped.Load() {
		return false
	}
	r.rowIndex++
	if r.observation != nil {
		r.observedRows.Add(1)
	}
	return true
}

func (r *RawRows) Row() []any {
	if !r.initialized() || r.primed {
		return nil
	}
	return publicCells(r.row)
}

func publicCells(cells []any) []any {
	out := slices.Clone(cells)
	for i, v := range out {
		switch v := v.(type) {
		case jsontext.Value:
			out[i] = rawJSONValue(v)
		case missingColumn:
			out[i] = nil
		case []byte:
			out[i] = bytes.Clone(v)
		}
	}
	return out
}

func rawJSONValue(raw jsontext.Value) any {
	switch raw.Kind() {
	case '0':
		return stdjson.Number(raw)
	case '[':
		var list []jsontext.Value
		_ = json.Unmarshal(raw, &list)
		out := make([]any, len(list))
		for i, v := range list {
			out[i] = rawJSONValue(v)
		}
		return out
	case '{':
		var object map[string]jsontext.Value
		_ = json.Unmarshal(raw, &object)
		out := make(map[string]any, len(object))
		for k, v := range object {
			out[k] = rawJSONValue(v)
		}
		return out
	default:
		var out any
		_ = json.Unmarshal(raw, &out)
		return out
	}
}

func (r *RawRows) ScanRow(dst ...any) error {
	if !r.initialized() || r.rowIndex < 0 || r.primed || r.stopped.Load() {
		return ErrNoRows
	}
	return scanCells(r.row, r.res.Columns, r.rowIndex, dst)
}

func (r *RawRows) totals() []any {
	if s, ok := r.res.Stream.(interface{ totals() []any }); ok {
		return s.totals()
	}
	return r.res.Totals
}

func (r *RawRows) Totals() ([]any, bool) {
	if !r.initialized() {
		return nil, false
	}
	row := r.totals()
	return publicCells(row), row != nil
}

func (r *RawRows) Extremes() ([][]any, bool) {
	if !r.initialized() {
		return nil, false
	}
	data := r.res.Extremes
	if s, ok := r.res.Stream.(interface{ extremes() [][]any }); ok {
		data = s.extremes()
	}
	if data == nil {
		return nil, false
	}
	out := make([][]any, len(data))
	for i, row := range data {
		out[i] = publicCells(row)
	}
	return out, true
}

func (r *RawRows) Statistics() QueryStatistics {
	if !r.initialized() {
		return QueryStatistics{}
	}
	if s, ok := r.res.Stream.(interface{ statistics() QueryStatistics }); ok {
		return s.statistics()
	}
	return r.res.Statistics
}

func (r *RawRows) Err() error {
	if r.initialized() {
		if err := r.err.Load(); err != nil {
			return *err
		}
	}
	return nil
}

func (r *RawRows) Close() error {
	if !r.initialized() {
		return nil
	}
	r.finish(nil)
	return r.closeErr
}

func (r *RawRows) finish(err error) {
	if !r.initialized() {
		return
	}
	r.once.Do(func() {
		err = runtimeError(r.ctx, r.req, err, ExecutionStateUnknown)
		r.stopped.Store(true)
		exhausted := r.exhausted.Load()
		if stream, native := r.res.Stream.(*blockRows); native && stream.native && !exhausted && r.req.SessionID != "" {
			if err != nil {
				r.err.Store(new(err))
			}
			r.observation.end(r.observedRows.Load(), true, r.Statistics(), err)
			r.runtime.recoverSession(r.req, r.done, stream.Close)
			return
		}
		if r.res.Stream != nil {
			r.closeErr = runtimeError(r.ctx, r.req, r.res.Stream.Close(), ExecutionStateUnknown)
		}
		err = cmp.Or(err, r.closeErr)
		if err != nil {
			r.err.Store(new(err))
		}
		r.observation.end(r.observedRows.Load(), true, r.Statistics(), err)
		_, buffered := r.res.Stream.(*jsonEnvelopeRows)
		if !exhausted && !buffered && r.res.Stream != nil && r.req.SessionID != "" {
			r.runtime.recoverSession(r.req, r.done)
		} else {
			r.done()
		}
	})
}

const rawDateTimeSetting = "input_format_read_datetime_number_as_raw_value"

func (t *httpTransport) observeMeta(m httpch.ResponseMeta) {
	if t.sawLiveServer != nil && m.Headers.Get("X-ClickHouse-Summary") != "" {
		t.sawLiveServer.Store(true)
	}
}

func isUnknownRawDateTimeSetting(err error) bool {
	e, ok := errors.AsType[*httpch.Error](err)
	if !ok || e.ClickHouseCode != 115 {
		return false
	}
	return strings.Contains(e.ResponseText, rawDateTimeSetting) || strings.Contains(e.Message, rawDateTimeSetting)
}

func insertHTTPBody(r TransportRequest) io.Reader {
	if r.Source != nil {
		return r.Source
	}
	if r.Body != "" {
		return strings.NewReader(r.Body)
	}
	return nil
}

func cloneSettingsWithRawDateTime(s Settings) Settings {
	cloned := s.Clone()
	if cloned == nil {
		cloned = make(Settings, 1)
	}
	cloned[rawDateTimeSetting] = "1"
	return cloned
}

func (t *httpTransport) probeRawDateTimeSetting(ctx context.Context, r TransportRequest) int32 {
	probeReq := r
	probeReq.Mode = "query"
	probeReq.SQL = "SELECT value FROM system.settings WHERE name = '" + rawDateTimeSetting + "'"
	probeReq.Body = ""
	probeReq.Source = nil
	probeReq.Format = "JSON"
	probeReq.Settings = nil
	probeReq.Params = nil
	probeReq.ParamTypes = nil
	probeReq.HTTPParams = nil
	probeReq.QueryID = ""
	out, err := t.tr.QueryJSON(ctx, t.request(probeReq))
	if err != nil {
		return 0
	}
	t.observeMeta(out.MetaHeaders)
	state := int32(-1)
	if len(out.Data) > 0 {
		state = 1
	}
	t.rawDateTimeState.Store(state)
	return state
}

func (t *httpTransport) execute(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	if r.Mode == "endpoint" {
		out, err := t.tr.Endpoint(ctx, httpch.EndpointRequest{RequestOptions: t.request(r).RequestOptions, Path: "/ping"})
		if err != nil {
			return TransportResponse{}, err
		}
		t.observeMeta(out.Meta)
		return httpResponse(out.Body, out.Meta), nil
	}
	if r.Mode != "query" && r.Mode != "stream" {
		attachedRawDateTime := false
		if r.Mode == "insert" && t.sawLiveServer != nil && t.sawLiveServer.Load() &&
			t.rawDateTimeState != nil && r.Settings[rawDateTimeSetting] == nil {
			state := t.rawDateTimeState.Load()
			if r.Source == nil {
				if state != -1 {
					r.Settings = cloneSettingsWithRawDateTime(r.Settings)
					attachedRawDateTime = true
				}
			} else {
				if state == 0 {
					state = t.probeRawDateTimeSetting(ctx, r)
				}
				if state == 1 {
					r.Settings = cloneSettingsWithRawDateTime(r.Settings)
					attachedRawDateTime = true
				}
			}
		}
		req := t.request(r)
		contentType := ""
		if strings.HasSuffix(r.SQL, " FORMAT JSONEachRow") {
			contentType = "application/x-ndjson"
		}
		out, err := t.tr.Command(ctx, httpch.CommandRequest{QueryRequest: req, Format: r.Format, Body: insertHTTPBody(r), ContentType: contentType})
		if err != nil && attachedRawDateTime && r.Source == nil && isUnknownRawDateTimeSetting(err) {
			t.rawDateTimeState.Store(-1)
			attachedRawDateTime = false
			delete(r.Settings, rawDateTimeSetting)
			out, err = t.tr.Command(ctx, httpch.CommandRequest{QueryRequest: t.request(r), Format: r.Format, Body: insertHTTPBody(r), ContentType: contentType})
		}
		if err != nil {
			if e, ok := errors.AsType[*httpch.Error](err); ok && r.IgnoreErrorResponse && e.ExecutionState == httpch.StateRejected && e.Kind == httpch.KindRequestFailed {
				return TransportResponse{Body: []byte(e.ResponseText), HTTPStatus: e.HTTPStatus}, nil
			}
			return TransportResponse{}, err
		}
		t.observeMeta(out.Meta)
		if attachedRawDateTime {
			t.rawDateTimeState.Store(1)
		}
		return httpResponse(out.Body, out.Meta), nil
	}
	req := t.request(r)
	switch r.Format {
	case "", "JSON":
		if r.typedRows {
			out, err := t.tr.QueryJSONRaw(ctx, req)
			if err != nil {
				return TransportResponse{}, err
			}
			t.observeMeta(out.MetaHeaders)
			return rawJSONResponse(out)
		}
		out, err := t.tr.QueryJSON(ctx, req)
		if err != nil {
			return TransportResponse{}, err
		}
		t.observeMeta(out.MetaHeaders)
		return jsonResponse(out)
	case "JSONEachRow":
		out, err := t.tr.QueryJSONEachRow(ctx, req)
		if err != nil {
			return TransportResponse{}, err
		}
		t.observeMeta(out.Meta())
		return TransportResponse{Stream: &jsonRows{stream: out}}, nil
	case "Native":
		out, err := t.tr.QueryNative(ctx, req)
		if err != nil {
			return TransportResponse{}, err
		}
		t.observeMeta(out.Meta())
		return TransportResponse{Stream: &blockRows{next: out.Next, block: out.Block, close: out.Close, err: out.Err}}, nil
	}
	return TransportResponse{}, invalidConfig("unsupported query format")
}

func httpResponse(body []byte, m httpch.ResponseMeta) TransportResponse {
	return TransportResponse{Body: body, HTTPStatus: m.HTTPStatus, Headers: m.Headers}
}

func jsonResponse(result *httpch.JSONResult) (TransportResponse, error) {
	out := httpResponse(nil, result.MetaHeaders)
	if err := jsonResponseMetadata(&out, result.Meta); err != nil {
		return out, err
	}
	if len(out.Columns) == 0 && len(result.Data) != 0 {
		out.Columns = objectColumns(result.Data[0])
	}
	out.Rows = make([][]any, len(result.Data))
	for i, row := range result.Data {
		out.Rows[i] = objectCells(row, out.Columns)
	}
	err := jsonResponseDetails(&out, result.Totals, result.Extremes, result.Rows, result.RowsBeforeLimitAtLeast, result.Statistics)
	return out, err
}

func jsonResponseMetadata(out *TransportResponse, meta []httpch.JSONMetaColumn) error {
	out.Columns = slices.Grow(out.Columns, len(meta))
	seen := make(map[string]bool, len(meta))
	for _, col := range meta {
		typ, err := ParseTypeInfo(col.Type)
		if err != nil || col.Name == "" || seen[col.Name] {
			return newDecodeError("", col.Name, col.Type, -1, nil, cmp.Or(err, errors.New("invalid JSON column metadata")))
		}
		seen[col.Name] = true
		out.Columns = append(out.Columns, ColumnMeta{col.Name, typ})
	}
	return nil
}

func jsonResponseDetails(out *TransportResponse, totals, extremes jsontext.Value, rows int64, beforeLimit *int64, stats *httpch.JSONStatistics) error {
	if raw := totals; raw != nil && raw.Kind() != 'n' {
		var totals map[string]jsontext.Value
		if err := json.Unmarshal(raw, &totals); err != nil {
			return newDecodeError("totals", "", "", -1, nil, err)
		}
		out.Totals = objectCells(totals, out.Columns)
	}
	if raw := extremes; raw != nil && raw.Kind() != 'n' {
		var extremes struct{ Min, Max map[string]jsontext.Value }
		if err := json.Unmarshal(raw, &extremes, json.MatchCaseInsensitiveNames(true)); err != nil {
			return newDecodeError("extremes", "", "", -1, nil, err)
		}
		out.Extremes = [][]any{objectCells(extremes.Min, out.Columns), objectCells(extremes.Max, out.Columns)}
	}
	out.Statistics.Rows = uint64(max(rows, 0))
	if n := beforeLimit; n != nil && *n >= 0 {
		out.Statistics.RowsBeforeLimitAtLeast, out.Statistics.HasRowsBeforeLimit = uint64(*n), true
	}
	if s := stats; s != nil {
		out.Statistics.Elapsed, out.Statistics.RowsRead, out.Statistics.BytesRead = time.Duration(s.Elapsed*float64(time.Second)), s.RowsRead, s.BytesRead
	}
	return nil
}

func objectColumns(row map[string]jsontext.Value) []ColumnMeta {
	out := make([]ColumnMeta, 0, len(row))
	for _, key := range slices.Sorted(maps.Keys(row)) {
		out = append(out, ColumnMeta{Name: key})
	}
	return out
}

func objectCells(row map[string]jsontext.Value, cols []ColumnMeta) []any {
	out := make([]any, len(cols))
	for i, c := range cols {
		if v, ok := row[c.Name]; ok {
			out[i] = v
		} else {
			out[i] = missingColumn{}
		}
	}
	return out
}

type jsonRows struct {
	stream  *httpch.JSONEachRowStream
	columns []ColumnMeta
	row     []any
	err     error
}

func (s *jsonRows) Columns() []TransportColumn { return s.columns }
func (s *jsonRows) Next() bool {
	if s.err != nil || !s.stream.Next() {
		return false
	}
	row, order, err := orderedJSONObject(s.stream.Row())
	if err != nil {
		s.err = newDecodeError("", "", "", -1, nil, err)
		return false
	}
	if s.columns == nil {
		s.columns = order
	}
	s.row = objectCells(row, s.columns)
	return true
}
func (s *jsonRows) Row() []any   { return s.row }
func (s *jsonRows) Err() error   { return cmp.Or(s.err, s.stream.Err()) }
func (s *jsonRows) Close() error { return s.stream.Close() }

// Keep wire order for unnamed projections and look up later rows by name.
func orderedJSONObject(raw jsontext.Value) (map[string]jsontext.Value, []ColumnMeta, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	start, err := dec.ReadToken()
	if err != nil {
		return nil, nil, err
	}
	if start.Kind() != '{' {
		return nil, nil, errors.New("expected a JSON row object")
	}
	row := make(map[string]jsontext.Value)
	var cols []ColumnMeta
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, nil, err
		}
		key := name.String()
		v, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		row[key] = bytes.Clone(v)
		cols = append(cols, ColumnMeta{Name: key})
	}
	_, err = dec.ReadToken()
	return row, cols, err
}

type blockRows struct {
	next                      func() bool
	block                     func() *nativeblock.Block
	close                     func() error
	err                       func() error
	current                   *nativeblock.Block
	columns                   []ColumnMeta
	index                     int
	decodeErr                 error
	totalsBlock, extremeBlock func() *nativeblock.Block
	stats                     func() QueryStatistics
	native                    bool
}

func (s *blockRows) Columns() []TransportColumn { return s.columns }
func (s *blockRows) Next() bool {
	for s.current == nil || s.index >= s.current.Rows {
		if s.decodeErr != nil || !s.next() {
			return false
		}
		s.current, s.index = s.block(), 0
		if len(s.current.Columns) == 0 {
			continue
		}
		if s.columns == nil {
			for _, c := range s.current.Columns {
				typ, err := ParseTypeInfo(c.Column.Type())
				if err != nil {
					s.decodeErr = newDecodeError("", c.Name, c.Column.Type(), -1, nil, err)
					return false
				}
				s.columns = append(s.columns, ColumnMeta{c.Name, typ})
			}
		} else if len(s.columns) != len(s.current.Columns) {
			s.decodeErr = newDecodeError("", "", "", -1, nil, errors.New("changed Native block schema"))
			return false
		}
	}
	s.index++
	return true
}
func (s *blockRows) Row() []any   { return blockCells(s.current, s.index-1) }
func (s *blockRows) Err() error   { return cmp.Or(s.decodeErr, s.err()) }
func (s *blockRows) Close() error { return s.close() }
func (s *blockRows) totals() []any {
	if s.totalsBlock != nil {
		if b := s.totalsBlock(); b != nil && b.Rows > 0 {
			return blockCells(b, 0)
		}
	}
	return nil
}
func (s *blockRows) extremes() [][]any {
	if s.extremeBlock == nil {
		return nil
	}
	b := s.extremeBlock()
	if b == nil {
		return nil
	}
	out := make([][]any, b.Rows)
	for i := range out {
		out[i] = blockCells(b, i)
	}
	return out
}
func (s *blockRows) statistics() QueryStatistics {
	if s.stats == nil {
		return QueryStatistics{}
	}
	return s.stats()
}

func blockCells(b *nativeblock.Block, i int) []any {
	out := make([]any, len(b.Columns))
	for j, c := range b.Columns {
		out[j] = c.Column.RowAny(i)
	}
	return out
}

func (t *nativeTransport) query(ctx context.Context, r TransportRequest) (TransportResponse, error) {
	req := nativeRequest(r)
	var mu sync.Mutex
	var stats QueryStatistics
	req.OnProgress = func(p tcp.Progress) {
		mu.Lock()
		defer mu.Unlock()
		stats.RowsRead += p.Rows
		stats.BytesRead += p.Bytes
		stats.Elapsed += time.Duration(p.ElapsedNs)
	}
	req.OnProfileInfo = func(p tcp.ProfileInfo) {
		mu.Lock()
		defer mu.Unlock()
		stats.Rows = p.Rows
		stats.RowsBeforeLimitAtLeast, stats.HasRowsBeforeLimit = p.RowsBeforeLimit, p.CalculatedRowsBeforeLimit
	}
	rows, err := t.tr.QueryRows(ctx, req)
	if err != nil {
		return TransportResponse{}, t.transportError(err)
	}
	return TransportResponse{Stream: &blockRows{
		next: func() bool { return rows.Next(ctx) }, block: rows.Block, close: rows.Close,
		err: func() error { return t.transportError(rows.Err()) }, totalsBlock: rows.Totals, extremeBlock: rows.Extremes,
		stats: func() QueryStatistics {
			mu.Lock()
			defer mu.Unlock()
			return stats
		}, native: true,
	}}, nil
}

var (
	ErrNoRows       = errors.New("ckom: no rows")
	ErrMultipleRows = errors.New("ckom: multiple rows")
)

type Row2[A, B any] struct {
	V1 A
	V2 B
}
type Row3[A, B, C any] struct {
	V1 A
	V2 B
	V3 C
}
type Row4[A, B, C, D any] struct {
	V1 A
	V2 B
	V3 C
	V4 D
}
type Row5[A, B, C, D, F any] struct {
	V1 A
	V2 B
	V3 C
	V4 D
	V5 F
}

type TotalsResult[T any] struct {
	Rows       []T
	HasTotals  bool
	Totals     T
	Statistics QueryStatistics
}

type QueryRows[T any] struct {
	compile func(...ToSQLOption) (CompiledQuery, error)
	targets func(*T, []ProjectionInfo) ([]any, error)
	binding *rowBinding[T]
}

func (q Query[E]) Select1[T any](a Expr[T]) QueryRows[T] {
	return QueryRows[T]{q.Select(a).ToSQL, func(row *T, _ []ProjectionInfo) ([]any, error) { return []any{row}, nil }, nil}
}
func (q Query[E]) Select2[A, B any](a Expr[A], b Expr[B]) QueryRows[Row2[A, B]] {
	return QueryRows[Row2[A, B]]{q.Select(a, b).ToSQL, func(row *Row2[A, B], _ []ProjectionInfo) ([]any, error) {
		return []any{&row.V1, &row.V2}, nil
	}, nil}
}
func (q Query[E]) Select3[A, B, C any](a Expr[A], b Expr[B], c Expr[C]) QueryRows[Row3[A, B, C]] {
	return QueryRows[Row3[A, B, C]]{q.Select(a, b, c).ToSQL, func(row *Row3[A, B, C], _ []ProjectionInfo) ([]any, error) {
		return []any{&row.V1, &row.V2, &row.V3}, nil
	}, nil}
}
func (q Query[E]) Select4[A, B, C, D any](a Expr[A], b Expr[B], c Expr[C], d Expr[D]) QueryRows[Row4[A, B, C, D]] {
	return QueryRows[Row4[A, B, C, D]]{q.Select(a, b, c, d).ToSQL, func(row *Row4[A, B, C, D], _ []ProjectionInfo) ([]any, error) {
		return []any{&row.V1, &row.V2, &row.V3, &row.V4}, nil
	}, nil}
}
func (q Query[E]) Select5[A, B, C, D, F any](a Expr[A], b Expr[B], c Expr[C], d Expr[D], f Expr[F]) QueryRows[Row5[A, B, C, D, F]] {
	return QueryRows[Row5[A, B, C, D, F]]{q.Select(a, b, c, d, f).ToSQL, func(row *Row5[A, B, C, D, F], _ []ProjectionInfo) ([]any, error) {
		return []any{&row.V1, &row.V2, &row.V3, &row.V4, &row.V5}, nil
	}, nil}
}

type RowBinder struct {
	// Samples interleave expressions and destinations. Execution keeps only destinations.
	targets []any
	err     error
	shape   *rowBindingShape
	base    uintptr
}

func (b *RowBinder) Bind[T any](expr Expr[T], dst *T) {
	if b.shape != nil {
		b.bindField(expr, dst, reflect.TypeFor[*T](), reflect.ValueOf(dst).Pointer())
		return
	}
	if isNil(expr) || dst == nil {
		b.err = invalidConfig("row binding requires a non-nil expression and field")
		return
	}
	b.targets = append(b.targets, expr, dst)
}

func runBinder[R any](bind func(*RowBinder, *R), row *R) (b RowBinder) {
	defer func() {
		if recover() != nil {
			b.err = invalidConfig("row binder panicked")
		}
	}()
	bind(&b, row)
	if b.err != nil {
		return b
	}
	if len(b.targets) == 0 {
		b.err = invalidConfig("row binder requires at least one binding")
		return b
	}
	rv := reflect.ValueOf(row).Elem()
	seen := make(map[any]bool, len(b.targets)/2)
	for i := 1; i < len(b.targets); i += 2 {
		target := b.targets[i]
		ptr := reflect.ValueOf(target)
		start, address := rv.Addr().Pointer(), ptr.Pointer()
		if seen[target] || address < start || address-start >= rv.Type().Size() {
			b.err = invalidConfig("row bindings must address distinct fields of the supplied row")
			break
		}
		seen[target] = true
	}
	return b
}

func sameBindings(a, b RowBinder) bool {
	if a.err != nil || b.err != nil || len(a.targets) != len(b.targets) {
		return false
	}
	for i := 0; i < len(a.targets); i += 2 {
		if !sameBindingExpression(a.targets[i].(AnyExpr), b.targets[i].(AnyExpr)) || reflect.TypeOf(a.targets[i+1]) != reflect.TypeOf(b.targets[i+1]) {
			return false
		}
		for j := 1; j < len(b.targets); j += 2 {
			if a.targets[i+1] == b.targets[j] {
				return false
			}
		}
	}
	return true
}

func sameBindingExpression(a, b AnyExpr) bool {
	left, right := dataOf(a), dataOf(b)
	if col, ok := left.node.(ir.ColumnRef); ok && left.err == nil && right.err == nil &&
		left.typ == right.typ && left.null == right.null && (left.refs == nil) == (right.refs == nil) {
		if other, ok := right.node.(ir.ColumnRef); ok && col == other && slices.Equal(left.refs, right.refs) {
			return true
		}
	}
	return reflect.DeepEqual(left, right)
}

func bindingOffsets[R any](row *R, b RowBinder) []uintptr {
	start := reflect.ValueOf(row).Pointer()
	out := make([]uintptr, len(b.targets)/2)
	for i := range out {
		out[i] = reflect.ValueOf(b.targets[2*i+1]).Pointer() - start
	}
	return out
}

func (q Query[E]) SelectRow[R any](bind func(*RowBinder, *R)) QueryRows[R] {
	if bind == nil {
		return invalidRows[R](invalidConfig("missing row binder"))
	}
	var first, second R
	a, b := runBinder(bind, &first), runBinder(bind, &second)
	if err := cmp.Or(a.err, b.err); err != nil {
		return invalidRows[R](err)
	}
	offsets := bindingOffsets(&first, a)
	if !sameBindings(a, b) || !slices.Equal(offsets, bindingOffsets(&second, b)) {
		return invalidRows[R](invalidConfig("row binder changed its binding shape"))
	}
	binding := makeRowBinding(bind, a, offsets)
	var fast *rowBinding[R]
	if len(offsets) <= maxFastBindings {
		fast = binding
	}
	return QueryRows[R]{q.Select(binding.shape.exprs...).ToSQL, binding.targets, fast}
}

func invalidRows[T any](err error) QueryRows[T] {
	return QueryRows[T]{compile: func(...ToSQLOption) (CompiledQuery, error) { return CompiledQuery{}, err }}
}

type structField struct {
	path  []int
	depth int
}
type structLayout struct {
	fields map[string]structField
	err    error
}

var structLayouts sync.Map

func scanLayout(typ reflect.Type) structLayout {
	if v, ok := structLayouts.Load(typ); ok {
		return v.(structLayout)
	}
	layout := structLayout{fields: make(map[string]structField)}
	if typ.Kind() != reflect.Struct {
		layout.err = invalidConfig("ScanStructs requires a struct type")
		return layout
	}
	type pending struct {
		typ       reflect.Type
		path      []int
		ancestors []reflect.Type
	}
	queue := []pending{{typ: typ, ancestors: []reflect.Type{typ}}}
	for len(queue) != 0 {
		item := queue[0]
		queue = queue[1:]
		for idx := range item.typ.NumField() {
			f := item.typ.Field(idx)
			if !f.IsExported() && !f.Anonymous {
				continue
			}
			name := cmp.Or(f.Tag.Get("db"), f.Tag.Get("ch"))
			name, _, _ = strings.Cut(name, ",")
			if name == "-" {
				continue
			}
			path := append(slices.Clone(item.path), idx)
			kind := f.Type
			if kind.Kind() == reflect.Pointer {
				kind = kind.Elem()
			}
			if name == "" && f.Anonymous && kind.Kind() == reflect.Struct && !slices.Contains(item.ancestors, kind) {
				queue = append(queue, pending{kind, path, append(slices.Clone(item.ancestors), kind)})
				continue
			}
			if !f.IsExported() {
				continue
			}
			name = cmp.Or(name, f.Name)
			if old, exists := layout.fields[name]; exists {
				if old.depth == len(path) {
					layout.err = invalidConfig("duplicate struct column name " + name)
				}
				continue
			}
			layout.fields[name] = structField{path, len(path)}
		}
	}
	actual, _ := structLayouts.LoadOrStore(typ, layout)
	return actual.(structLayout)
}

func (q Query[E]) ScanStructs[R any](cols ...AnyExpr) QueryRows[R] {
	layout := scanLayout(reflect.TypeFor[R]())
	if layout.err != nil {
		return invalidRows[R](layout.err)
	}
	if len(cols) != 0 {
		q = q.Select(cols...)
	}
	rootOnly := len(q.plan.Projections) == 0 && len(q.plan.Joins) != 0
	paths := func(projections []ProjectionInfo) ([][]int, error) {
		if len(projections) == 0 {
			return nil, invalidConfig("ScanStructs requires named projections")
		}
		seen := make(map[string]bool, len(projections))
		out := make([][]int, len(projections))
		for i, p := range projections {
			name := cmp.Or(p.Alias, p.Key)
			if name == "" || seen[name] {
				return nil, invalidConfig("missing or duplicate projection alias")
			}
			seen[name] = true
			f, ok := layout.fields[name]
			if !ok {
				return nil, invalidConfig("unknown projection alias " + name)
			}
			out[i] = f.path
		}
		if rootOnly {
			for _, name := range slices.Sorted(maps.Keys(layout.fields)) {
				if !seen[name] {
					return nil, validationError("scan", fmt.Errorf("field %q is not in the root table: a joined query needs explicit ScanStructs columns", name))
				}
			}
		}
		return out, nil
	}
	targets := func(row *R, projections []ProjectionInfo) ([]any, error) {
		indices, err := paths(projections)
		if err != nil {
			return nil, err
		}
		out := make([]any, len(indices))
		return out, structTargets(row, indices, out)
	}
	binding := &rowBinding[R]{structPaths: paths}
	return QueryRows[R]{func(opts ...ToSQLOption) (CompiledQuery, error) {
		compiled, err := q.ToSQL(opts...)
		if err == nil {
			_, err = paths(compiled.Metadata.Projections)
		}
		return compiled, err
	}, targets, binding}
}

func structTargets[R any](row *R, indices [][]int, out []any) error {
	value := reflect.ValueOf(row).Elem()
	for i, path := range indices {
		field := value
		for _, index := range path {
			if field.Kind() == reflect.Pointer {
				if field.IsNil() {
					if !field.CanSet() {
						return invalidConfig("cannot initialize unexported embedded struct pointer")
					}
					field.Set(reflect.New(field.Type().Elem()))
				}
				field = field.Elem()
			}
			field = field.Field(index)
		}
		if !field.Addr().CanInterface() {
			return invalidConfig("cannot scan an unexported struct field")
		}
		out[i] = field.Addr().Interface()
	}
	return nil
}

func countTargets(row *uint64, _ []ProjectionInfo) ([]any, error) { return []any{row}, nil }

func (q Query[E]) CountRows() QueryRows[uint64] {
	if q.plan.Distinct || len(q.plan.DistinctOn) != 0 ||
		q.plan.GroupByMode != ir.GroupByOrdinary || len(q.plan.GroupingSets) != 0 ||
		q.plan.WithRollup || q.plan.WithCube || q.plan.WithTotals ||
		len(q.plan.GroupBy)+len(q.plan.Having)+len(q.plan.Qualify)+len(q.plan.Unions) != 0 ||
		q.plan.Format != "" {
		return invalidRows[uint64](invalidConfig("CountRows requires an ungrouped, non-distinct query without UNION"))
	}
	q.plan.OrderBy, q.plan.OrderByAll, q.plan.OrderByAllDir, q.plan.OrderByAllNulls = nil, false, nil, ir.OrderNullsDefault
	q.plan.Interpolate, q.plan.LimitBy, q.plan.Limit, q.plan.Offset, q.plan.LimitWithTies, q.plan.Fetch = nil, nil, nil, nil, false, nil
	q.limitByRefs, q.limitByErr, q.interpolateRefs, q.interpolateErr = nil, nil, nil, nil
	q.limitData, q.offsetData, q.fetchData = expressionData{}, expressionData{}, expressionData{}
	q = q.Select(As(RawExpr[uint64](RawFragment("count()"), UInt64()), "count"))
	return QueryRows[uint64]{q.ToSQL, countTargets, nil}
}

func (q Query[E]) CountQuery() QueryRows[uint64] {
	return QueryRows[uint64]{func(opts ...ToSQLOption) (CompiledQuery, error) {
		return q.compileSQL(true, opts)
	}, countTargets, nil}
}

func (r QueryRows[T]) ToSQL(opts ...ToSQLOption) (CompiledQuery, error) {
	if r.compile == nil {
		return CompiledQuery{}, invalidConfig("missing rows query")
	}
	return r.compile(opts...)
}

func (c *Client) ExecCompiled(ctx context.Context, compiled CompiledQuery, opts ...ExecOption) (ExecResult, error) {
	return c.api().execCompiled(ctx, compiled, opts)
}

func (s *Session) ExecCompiled(ctx context.Context, compiled CompiledQuery, opts ...ExecOption) (ExecResult, error) {
	return s.api().execCompiled(ctx, compiled, opts)
}

func (q Query[E]) ExecRaw(ctx context.Context, runner Runner, opts ...ExecOption) (ExecResult, error) {
	rt, err := runnerAPI(runner)
	if err != nil {
		return ExecResult{}, err
	}
	o := executionOptions(opts)
	settings, err := rt.compilerSettings(o.request.Settings)
	if err != nil {
		return ExecResult{}, err
	}
	var compiled CompiledQuery
	if settings == nil {
		compiled, err = q.ToSQL()
	} else {
		compiled, err = q.ToSQL(settings)
	}
	if err != nil {
		return ExecResult{}, err
	}
	return rt.execCompiled(ctx, compiled, opts)
}

func (r runtimeAPI) execCompiled(ctx context.Context, compiled CompiledQuery, opts []ExecOption) (ExecResult, error) {
	if compiled.Statement == "" {
		return ExecResult{}, invalidConfig("missing compiled SQL statement")
	}
	if !utf8.ValidString(compiled.Statement) || strings.ContainsRune(compiled.Statement, 0) {
		return ExecResult{}, invalidConfig("invalid SQL text")
	}
	q := compiled
	q.Params = maps.Clone(compiled.Params)
	q.ParamTypes = maps.Clone(compiled.ParamTypes)
	q.HTTPParams = maps.Clone(compiled.HTTPParams)
	o := executionOptions(opts)
	if err := r.addRequestParams(&q, o); err != nil {
		return ExecResult{}, err
	}
	mode := "command"
	if q.mode == ir.ModeInsert {
		mode = "insert"
		if q.Body != "" && strings.HasSuffix(q.Statement, " FORMAT Values") {
			if o.request.Format != "" && o.request.Format != "Values" {
				return ExecResult{}, invalidConfig("insert format conflicts with VALUES")
			}
			o.request.Format = "Values"
		}
	}
	req, err := r.request(ctx, o, q, mode)
	if err != nil {
		return ExecResult{}, err
	}
	return r.executeCommand(ctx, req)
}

func (r QueryRows[T]) start(ctx context.Context, runner Runner, mode string, options []ExecOption, typed bool) (*RawRows, []ProjectionInfo, error) {
	rt, err := runnerAPI(runner)
	if err != nil {
		return nil, nil, err
	}
	o := executionOptions(options)
	settings, err := rt.compilerSettings(o.request.Settings)
	if err != nil {
		return nil, nil, err
	}
	var q CompiledQuery
	if typed && r.binding != nil && settings == nil && rt.session == nil && len(o.request.Params) == 0 && typedQueryCacheable(rt.transport()) {
		q, err = r.binding.compile(r.compile)
	} else if settings == nil {
		q, err = r.ToSQL()
	} else {
		q, err = r.ToSQL(settings)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := rt.addRequestParams(&q, o); err != nil {
		return nil, nil, err
	}
	rows, err := rt.openRows(ctx, o, q, mode, typed)
	return rows, q.Metadata.Projections, err
}

func (r QueryRows[T]) decode(cells []any, cols []ColumnMeta, rowIndex int, p []ProjectionInfo) (row T, err error) {
	targets, err := r.targets(&row, p)
	if err != nil {
		return row, err
	}
	if len(p) == len(targets) {
		var storage [maxFastBindings]scanColumn
		var plan []scanColumn
		if len(p) <= len(storage) {
			plan = storage[:len(p)]
		} else {
			plan = make([]scanColumn, len(p))
		}
		scanColumns(plan, p, cols)
		for i, col := range plan {
			var value any = missingColumn{}
			if col.index >= 0 && col.index < len(cells) {
				value = cells[col.index]
			} else {
				col.meta.Type = p[i].Type
			}
			if err := scanCell(targets[i], value, col.meta, rowIndex, i); err != nil {
				return row, err
			}
		}
		return row, nil
	}
	return row, scanCells(cells, cols, rowIndex, targets)
}

func (r QueryRows[T]) All(ctx context.Context, runner Runner, opts ...ExecOption) ([]T, error) {
	out, err := r.AllWithTotals(ctx, runner, opts...)
	return out.Rows, err
}

func (r QueryRows[T]) AllWithTotals(ctx context.Context, runner Runner, opts ...ExecOption) (TotalsResult[T], error) {
	var result TotalsResult[T]
	raw, proj, err := r.start(ctx, runner, "query", opts, r.binding != nil)
	if err != nil {
		return result, err
	}
	defer raw.Close()
	raw.deferEOF = true
	if raw.typed {
		result.Rows, err = r.binding.read(raw, proj)
		if err != nil {
			raw.finish(err)
			return result, raw.Err()
		}
	} else {
		for raw.Next() {
			row, err := r.decode(raw.row, raw.res.Columns, raw.rowIndex, proj)
			if err != nil {
				raw.finish(err)
				return result, raw.Err()
			}
			result.Rows = append(result.Rows, row)
		}
	}
	if err := raw.Err(); err != nil {
		return result, err
	}
	result.Statistics = raw.Statistics()
	if cells := raw.totals(); cells != nil {
		result.Totals, err = r.decode(cells, raw.res.Columns, -1, proj)
		result.HasTotals = err == nil
	}
	raw.finish(err)
	return result, raw.Err()
}

func (r QueryRows[T]) One(ctx context.Context, runner Runner, opts ...ExecOption) (row T, err error) {
	raw, proj, err := r.start(ctx, runner, "query", opts, false)
	if err != nil {
		return row, err
	}
	defer raw.Close()
	if !raw.Next() {
		return row, cmp.Or(raw.Err(), ErrNoRows)
	}
	row, err = r.decode(raw.row, raw.res.Columns, raw.rowIndex, proj)
	if err != nil {
		raw.finish(err)
		return row, raw.Err()
	}
	if raw.Next() {
		raw.finish(ErrMultipleRows)
		return row, raw.Err()
	}
	return row, raw.Err()
}

func (r QueryRows[T]) Stream(ctx context.Context, runner Runner, opts ...ExecOption) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		raw, proj, err := r.start(ctx, runner, "stream", opts, false)
		if err != nil {
			yield(zero, err)
			return
		}
		defer raw.Close()
		for raw.Next() {
			row, err := r.decode(raw.row, raw.res.Columns, raw.rowIndex, proj)
			if err != nil {
				raw.finish(err)
				yield(zero, raw.Err())
				return
			}
			if !yield(row, nil) {
				return
			}
		}
		if err := raw.Err(); err != nil {
			yield(zero, err)
		}
	}
}

func scanCells(cells []any, cols []ColumnMeta, row int, targets []any) error {
	if len(cells) != len(targets) {
		return newDecodeError("", "", "", row, nil, fmt.Errorf("expected %d columns, got %d", len(targets), len(cells)))
	}
	for i, target := range targets {
		var col ColumnMeta
		if i < len(cols) {
			col = cols[i]
		}
		if err := scanCell(target, cells[i], col, row, i); err != nil {
			return err
		}
	}
	return nil
}

func scanCell(target, value any, col ColumnMeta, row, index int) error {
	dst := reflect.ValueOf(target)
	if dst.Kind() != reflect.Pointer || dst.IsNil() {
		return newDecodeError("", col.Name, col.Type.String(), row, value, errors.New("scan destination must be a non-nil pointer"))
	}
	if err := decodeCell(dst.Elem(), value, col.Type); err != nil {
		return newDecodeError(fmt.Sprintf("[%d]", index), col.Name, col.Type.String(), row, value, err)
	}
	return nil
}

func decodeCell(dst reflect.Value, source any, typ TypeInfo) error {
	if _, missing := source.(missingColumn); missing {
		return errors.New("missing JSON column")
	}
	var raw jsontext.Value
	if v, ok := source.(jsontext.Value); ok {
		raw = v
		if raw.Kind() == 'n' {
			source = nil
		}
	}
	if dst.Kind() == reflect.Pointer {
		if source == nil {
			dst.SetZero()
			return nil
		}
		value := reflect.New(dst.Type().Elem())
		if err := decodeCell(value.Elem(), source, typ); err != nil {
			return err
		}
		dst.Set(value)
		return nil
	}
	if isOption(dst) {
		option := dst.Addr().Interface().(interface{ UnmarshalJSON([]byte) error })
		if source == nil {
			return option.UnmarshalJSON([]byte("null"))
		}
		src := reflect.ValueOf(source)
		if src.Type() == dst.Type() {
			dst.Set(src)
			return nil
		}
		get, _ := dst.Type().MethodByName("Get")
		value := reflect.New(get.Type.Out(0)).Elem()
		if err := decodeCell(value, source, typ); err != nil {
			return err
		}
		if scanner, ok := dst.Addr().Interface().(sql.Scanner); ok && scanner.Scan(value.Interface()) == nil {
			return nil
		}
		data, err := json.Marshal(value.Interface())
		if err != nil {
			return err
		}
		return option.UnmarshalJSON(data)
	}
	if source == nil {
		if dst.Kind() == reflect.Interface || dst.Kind() == reflect.Slice || dst.Kind() == reflect.Map {
			dst.SetZero()
			return nil
		}
		if decoder, ok := dst.Addr().Interface().(interface{ UnmarshalJSON([]byte) error }); ok {
			switch dst.Interface().(type) {
			case cktype.Dynamic, cktype.Variant, cktype.JSONDoc, cktype.Geometry:
				return decoder.UnmarshalJSON([]byte("null"))
			}
		}
		return errors.New("NULL for non-nullable destination")
	}
	src := reflect.ValueOf(source)
	if raw == nil && src.Type().AssignableTo(dst.Type()) && dst.Kind() != reflect.Slice && dst.Kind() != reflect.Map &&
		dst.Type() != reflect.TypeFor[cktype.Decimal]() {
		dst.Set(src)
		return nil
	}
	if dst.Kind() == reflect.Interface && dst.NumMethod() == 0 {
		if raw != nil {
			source = rawJSONValue(raw)
			dst.Set(reflect.ValueOf(&source).Elem())
			return nil
		}
		dst.Set(src)
		return nil
	}
	if raw != nil {
		switch raw.Kind() {
		case '"':
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return err
			}
			source = text
		case '0':
			source = stdjson.Number(raw)
		case 't', 'f':
			source = raw.Kind() == 't'
		}
	}
	if handled, err := decodeSpecial(dst, source, raw, typ); handled {
		return err
	}
	if doc, ok := source.(cktype.JSONDoc); ok {
		return decodeCell(dst, jsontext.Value(doc.Bytes()), typ)
	}
	switch dst.Kind() {
	case reflect.Bool:
		if v, ok := source.(bool); ok {
			dst.SetBool(v)
			return nil
		}
		if text, ok := numberText(source); ok && (text == "0" || text == "1") {
			dst.SetBool(text == "1")
			return nil
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if text, ok := numberText(source); ok {
			v, err := strconv.ParseInt(text, 10, dst.Type().Bits())
			if err == nil {
				dst.SetInt(v)
			}
			return err
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if text, ok := numberText(source); ok {
			v, err := strconv.ParseUint(text, 10, dst.Type().Bits())
			if err == nil {
				dst.SetUint(v)
			}
			return err
		}
	case reflect.Float32, reflect.Float64:
		if text, ok := numberText(source); ok {
			v, err := decodeFloat(text, dst.Type().Bits(), typ)
			if err == nil {
				dst.SetFloat(v)
			}
			return err
		}
	case reflect.String:
		v := reflect.ValueOf(source)
		if v.Kind() == reflect.String {
			dst.SetString(v.String())
			return nil
		}
		if buf, ok := source.([]byte); ok {
			dst.SetString(string(buf))
			return nil
		}
	case reflect.Slice, reflect.Array, reflect.Struct, reflect.Map:
		return decodeComposite(dst, source, raw, typ.UnwrapValue())
	}
	return fmt.Errorf("cannot decode %T into %s", source, dst.Type())
}

func numberText(source any) (string, bool) {
	switch v := source.(type) {
	case cktype.Interval:
		return strconv.FormatInt(v.Int64(), 10), true
	case cktype.Decimal, cktype.Int128, cktype.Int256, cktype.UInt128, cktype.UInt256:
		return v.(fmt.Stringer).String(), true
	}
	v := reflect.ValueOf(source)
	switch v.Kind() {
	case reflect.String:
		return v.String(), true
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'f', -1, v.Type().Bits()), true
	default:
		return settingText(source)
	}
}

func decodeSpecial(dst reflect.Value, source any, raw jsontext.Value, typ TypeInfo) (bool, error) {
	out := dst.Addr().Interface()
	text, isText := source.(string)
	switch p := out.(type) {
	case *cktype.JSONDoc:
		if raw != nil {
			// FORMAT JSON pretty-prints empty objects. Use the same empty
			// document representation as the Native codec.
			obj := bytes.TrimSpace(raw)
			if len(obj) >= 2 && obj[0] == '{' && obj[len(obj)-1] == '}' && len(bytes.TrimSpace(obj[1:len(obj)-1])) == 0 {
				*p = cktype.JSONDoc{}
				return true, nil
			}
			return true, p.UnmarshalJSON(raw)
		}
	case *time.Time:
		if isText {
			v, err := parseInstant(text, typ)
			*p = v
			return true, err
		}
		if v, ok := source.(cktype.DateTime64); ok {
			*p = v.Time()
			return true, nil
		}
	case *cktype.DateTime64:
		if isText {
			if !typ.Valid() {
				return true, p.Scan(text)
			}
			v, err := cktype.ParseDateTime64(text, typ.UnwrapValue().Precision())
			*p = v
			return true, err
		}
		if v, ok := source.(time.Time); ok {
			var err error
			*p, err = cktype.NewDateTime64(v, typ.UnwrapValue().Precision())
			return true, err
		}
	case *cktype.Time:
		if isText {
			v, err := cktype.ParseTime(strings.TrimSuffix(text, "Z"))
			*p = v
			return true, err
		}
	case *cktype.Time64:
		if isText {
			text = strings.TrimSuffix(text, "Z")
			if !typ.Valid() {
				return true, p.Scan(text)
			}
			v, err := cktype.ParseTime64(text, typ.UnwrapValue().Precision())
			*p = v
			return true, err
		}
	case *cktype.BFloat16:
		if text, ok := numberText(source); ok {
			f, err := parseFloatText(text, 32)
			*p = cktype.BFloat16FromFloat32(float32(f))
			return true, err
		}
	case *cktype.Decimal:
		var value cktype.Decimal
		var err error
		if raw != nil {
			err = value.UnmarshalJSON(raw)
		} else {
			switch source := source.(type) {
			case stdjson.Number:
				err = value.UnmarshalJSON([]byte(source))
			case float32, float64:
				text, _ := numberText(source)
				value, err = cktype.ParseDecimal(text)
			default:
				err = value.Scan(source)
			}
		}
		if err != nil {
			return true, err
		}
		return true, assignDecimal(p, value, typ)
	case *netip.Addr:
		if isText {
			v, err := netip.ParseAddr(text)
			*p = v
			return true, err
		}
	case *cktype.Interval:
		unit, hasUnit := typ.UnwrapValue().desc.Kind().IntervalUnit()
		if !hasUnit && p.Unit().Valid() {
			unit, hasUnit = p.Unit(), true
		}
		if iv, ok := source.(cktype.Interval); ok {
			if hasUnit && iv.Unit() != unit {
				return true, fmt.Errorf("cannot decode %s into %s", iv.Unit().ClickHouseType(), typ)
			}
			*p = iv
			return true, nil
		}
		if hasUnit {
			tmp, _ := cktype.NewInterval(0, unit)
			if raw != nil {
				if err := tmp.UnmarshalJSON(raw); err != nil {
					return true, err
				}
				*p = tmp
				return true, nil
			}
			if err := tmp.Scan(source); err != nil {
				return true, err
			}
			*p = tmp
			return true, nil
		}
	}
	if raw == nil && reflect.TypeOf(source).AssignableTo(dst.Type()) {
		return false, nil
	}
	if raw != nil {
		if unmarshaler, ok := out.(interface{ UnmarshalJSON([]byte) error }); ok {
			return true, unmarshaler.UnmarshalJSON(raw)
		}
	}
	if isText {
		if unmarshaler, ok := out.(encoding.TextUnmarshaler); ok {
			return true, unmarshaler.UnmarshalText([]byte(text))
		}
	}
	if scanner, ok := out.(sql.Scanner); ok {
		return true, scanner.Scan(source)
	}
	return false, nil
}

func parseFloatText(text string, bits int) (float64, error) {
	if v, ok := chtype.ParseSpecialFloat(text); ok {
		return v, nil
	}
	return strconv.ParseFloat(text, bits)
}

// decodeFloat rejects an integer or Decimal that the float would silently round.
// A value passes when it can be recovered at the scale it was sent with.
func decodeFloat(text string, bits int, typ TypeInfo) (float64, error) {
	v, err := parseFloatText(text, bits)
	if err != nil {
		return 0, err
	}
	desc := chtype.UnwrapValueType(typ.desc)
	kind := desc.Kind()
	if _, interval := kind.IntervalUnit(); !interval && kind != chtype.Decimal && (kind < chtype.Int8 || kind > chtype.UInt256) {
		return v, nil
	}
	scale := 0
	if point := strings.IndexByte(text, '.'); point >= 0 {
		text = strings.TrimSuffix(strings.TrimRight(text, "0"), ".")
		scale = max(0, len(text)-point-1)
	}
	var buf [64]byte
	if string(strconv.AppendFloat(buf[:0], v, 'f', scale, 64)) != text {
		return 0, fmt.Errorf("%s value does not fit float%d without rounding; decode the exact type or cast in SQL", desc, bits)
	}
	return v, nil
}

func assignDecimal(dst *cktype.Decimal, value cktype.Decimal, typ TypeInfo) error {
	if desc := typ.UnwrapValue().desc; desc.Kind() == chtype.Decimal {
		spec := desc.DecimalSpec()
		var err error
		value, err = value.Quantize(int32(spec.Scale), cktype.RoundExact)
		if err != nil {
			return err
		}
		var buf [32]byte
		if _, err := spec.AppendBinary(buf[:0], value); err != nil {
			return err
		}
	}
	*dst = value
	return nil
}

func parseInstant(text string, typ TypeInfo) (time.Time, error) {
	if len(text) <= 10 || text[10] != ' ' {
		if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return t, nil
		}
	}
	loc, err := typ.UnwrapValue().desc.Location()
	if err != nil {
		return time.Time{}, err
	}
	return time.ParseInLocation("2006-01-02 15:04:05", strings.Replace(text, "T", " ", 1), loc)
}

// HTTP may quote numbers within JSON columns. Only numeric destinations opt
// into that representation, leaving strings and custom decoders untouched.
var jsonColumnNumbers = json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, target any) error {
	if dec.PeekKind() != '"' {
		return errors.ErrUnsupported
	}
	switch target.(type) {
	case json.Unmarshaler, json.UnmarshalerFrom, encoding.TextUnmarshaler:
		return errors.ErrUnsupported
	}
	switch reflect.ValueOf(target).Elem().Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		raw, err := dec.ReadValue()
		if err != nil {
			return err
		}
		if elem := reflect.ValueOf(target).Elem(); elem.Kind() == reflect.Float32 || elem.Kind() == reflect.Float64 {
			var text string
			if err := json.Unmarshal(raw, &text); err == nil {
				if v, handled := chtype.ParseSpecialFloat(text); handled {
					elem.SetFloat(v)
					return nil
				}
			}
		}
		return json.Unmarshal(raw, target, json.StringifyNumbers(true))
	default:
		return errors.ErrUnsupported
	}
}))

func decodeComposite(dst reflect.Value, source any, raw jsontext.Value, typ TypeInfo) error {
	if dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Uint8 {
		switch v := source.(type) {
		case string:
			dst.SetBytes([]byte(v))
			return nil
		case []byte:
			dst.SetBytes(bytes.Clone(v))
			return nil
		}
	}
	if typ.desc.Kind() == chtype.Tuple && dst.Kind() == reflect.Map {
		return decodeRecord(dst, source, raw, typ)
	}
	if typ.desc.Kind() == chtype.Map || dst.Kind() == reflect.Map ||
		dst.Kind() == reflect.Slice && strings.HasPrefix(dst.Type().Elem().Name(), "MapEntry[") {
		return decodeMap(dst, source, raw, typ)
	}
	_, tuple := dst.Interface().(interface{ tupleElements() []any })
	if raw.Kind() == '{' && dst.Kind() == reflect.Struct && !tuple {
		switch typ.desc.Kind() {
		case chtype.JSON, chtype.Object, chtype.Invalid:
			return json.Unmarshal(raw, dst.Addr().Interface(), jsonColumnNumbers)
		}
	}
	list, err := compositeItems(source, raw, typ)
	if err != nil {
		return err
	}
	fields := typ.TupleFields()
	if dst.Kind() == reflect.Struct {
		if !tuple || dst.NumField() != list.Len() {
			return errors.New("invalid tuple destination or length")
		}
	} else if dst.Kind() == reflect.Array && dst.Len() != list.Len() {
		return errors.New("invalid array length")
	}
	if dst.Kind() == reflect.Slice {
		dst.Set(reflect.MakeSlice(dst.Type(), list.Len(), list.Len()))
	}
	elem := typ.Elem()
	if typ.desc.Kind() == chtype.Nested && dst.Kind() != reflect.Struct && !jsonStruct(dst.Type().Elem()) {
		elem = TypeInfo{typ.desc.NestedRecord()}
	}
	for i := range list.Len() {
		child := elem
		if i < len(fields) {
			child = fields[i].Type
		}
		if dst.Kind() == reflect.Struct {
			if err := decodeCell(dst.Field(i), list.Index(i).Interface(), child); err != nil {
				return err
			}
		} else if err := decodeCell(dst.Index(i), list.Index(i).Interface(), child); err != nil {
			return err
		}
	}
	return nil
}

// jsonStruct reports whether an element is a caller's struct, which reads Nested
// records from JSON through its own json tags.
func jsonStruct(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Struct && !t.Implements(reflect.TypeFor[interface{ tupleElements() []any }]())
}

// compositeItems lists the elements of an array or the fields of a tuple in
// declaration order. HTTP may send a named tuple as an object.
func compositeItems(source any, raw jsontext.Value, typ TypeInfo) (reflect.Value, error) {
	list := reflect.ValueOf(source)
	switch {
	case raw != nil && raw.Kind() == '[':
		var values []jsontext.Value
		if err := json.Unmarshal(raw, &values); err != nil {
			return list, err
		}
		list = reflect.ValueOf(values)
	case raw != nil && raw.Kind() == '{' && typ.desc.Kind() == chtype.Tuple:
		var values map[string]jsontext.Value
		if err := json.Unmarshal(raw, &values); err != nil {
			return list, err
		}
		fields := typ.TupleFields()
		ordered := make([]any, len(fields))
		for i, f := range fields {
			if val, ok := values[f.Name]; ok {
				ordered[i] = val
			} else {
				ordered[i] = missingColumn{}
			}
		}
		list = reflect.ValueOf(ordered)
	}
	if list.Kind() != reflect.Array && list.Kind() != reflect.Slice {
		return list, fmt.Errorf("expected array or tuple, got %T", source)
	}
	return list, nil
}

// decodeRecord decodes a named tuple, the element of a Nested column, into a
// string-keyed map.
func decodeRecord(dst reflect.Value, source any, raw jsontext.Value, typ TypeInfo) error {
	list, err := compositeItems(source, raw, typ)
	if err != nil {
		return err
	}
	fields := typ.TupleFields()
	if len(fields) != list.Len() {
		return errors.New("invalid record length")
	}
	record := reflect.MakeMapWithSize(dst.Type(), len(fields))
	for i, f := range fields {
		if f.Name == "" {
			return errors.New("record destination requires named tuple fields")
		}
		key, value := reflect.New(dst.Type().Key()).Elem(), reflect.New(dst.Type().Elem()).Elem()
		if err := decodeCell(key, f.Name, TypeInfo{}); err != nil {
			return err
		}
		if item := list.Index(i).Interface(); value.Kind() != reflect.Interface || value.NumMethod() != 0 {
			err = decodeCell(value, item, f.Type)
		} else {
			var v any
			if v, err = decodeCanonical(item, f.Type); v != nil {
				value.Set(reflect.ValueOf(v))
			}
		}
		if err != nil {
			return fmt.Errorf("field %q: %w", f.Name, err)
		}
		record.SetMapIndex(key, value)
	}
	dst.Set(record)
	return nil
}

// decodeCanonical decodes a value whose destination has no Go type of its own,
// so JSON and Native responses yield the same result. NULL is nil. Containers
// that reflection cannot instantiate keep the shape Native columns use. Dynamic
// and Variant differ by transport because JSON does not carry their type tag.
func decodeCanonical(source any, typ TypeInfo) (any, error) {
	raw, _ := source.(jsontext.Value)
	if source == nil || raw.Kind() == 'n' {
		return nil, nil
	}
	typ = typ.UnwrapValue()
	if goType := canonicalGoType(typ.desc); goType != nil {
		value := reflect.New(goType).Elem()
		if err := decodeCell(value, source, typ); err != nil {
			return nil, err
		}
		return value.Interface(), nil
	}
	switch typ.desc.Kind() {
	case chtype.Array, chtype.Tuple:
		list, err := compositeItems(source, raw, typ)
		if err != nil {
			return nil, err
		}
		fields := typ.TupleFields()
		if typ.desc.Kind() == chtype.Tuple && len(fields) != list.Len() {
			return nil, errors.New("invalid tuple length")
		}
		out := make([]any, list.Len())
		for i := range out {
			child := typ.Elem()
			if i < len(fields) {
				child = fields[i].Type
			}
			if out[i], err = decodeCanonical(list.Index(i).Interface(), child); err != nil {
				return nil, err
			}
		}
		return out, nil
	case chtype.Map:
		out := []cktype.MapEntry[any, any]{}
		err := eachMapEntry(source, raw, func(key, value any) error {
			k, err := decodeCanonical(key, typ.Key())
			if err != nil {
				return err
			}
			v, err := decodeCanonical(value, typ.Value())
			out = append(out, cktype.MapEntry[any, any]{Key: k, Value: v})
			return err
		})
		return out, err
	}
	var out any
	err := decodeCell(reflect.ValueOf(&out).Elem(), source, typ)
	return out, err
}

var canonicalGoTypes = map[chtype.Kind]reflect.Type{
	chtype.Bool: reflect.TypeFor[bool](), chtype.String: reflect.TypeFor[string](), chtype.FixedString: reflect.TypeFor[string](),
	chtype.Int8: reflect.TypeFor[int8](), chtype.Int16: reflect.TypeFor[int16](), chtype.Int32: reflect.TypeFor[int32](), chtype.Int64: reflect.TypeFor[int64](),
	chtype.Int128: reflect.TypeFor[cktype.Int128](), chtype.Int256: reflect.TypeFor[cktype.Int256](),
	chtype.UInt8: reflect.TypeFor[uint8](), chtype.UInt16: reflect.TypeFor[uint16](), chtype.UInt32: reflect.TypeFor[uint32](), chtype.UInt64: reflect.TypeFor[uint64](),
	chtype.UInt128: reflect.TypeFor[cktype.UInt128](), chtype.UInt256: reflect.TypeFor[cktype.UInt256](),
	chtype.Float32: reflect.TypeFor[float32](), chtype.Float64: reflect.TypeFor[float64](), chtype.BFloat16: reflect.TypeFor[cktype.BFloat16](),
	chtype.Decimal: reflect.TypeFor[cktype.Decimal](), chtype.UUID: reflect.TypeFor[cktype.UUID](),
	chtype.IPv4: reflect.TypeFor[netip.Addr](), chtype.IPv6: reflect.TypeFor[netip.Addr](),
	chtype.Date: reflect.TypeFor[cktype.Date](), chtype.Date32: reflect.TypeFor[cktype.Date32](),
	chtype.DateTime: reflect.TypeFor[time.Time](), chtype.DateTime32: reflect.TypeFor[time.Time](), chtype.DateTime64: reflect.TypeFor[cktype.DateTime64](),
	chtype.Time: reflect.TypeFor[cktype.Time](), chtype.Time64: reflect.TypeFor[cktype.Time64](),
	chtype.Enum8: reflect.TypeFor[string](), chtype.Enum16: reflect.TypeFor[string](),
	chtype.JSON:  reflect.TypeFor[cktype.JSONDoc](),
	chtype.Point: reflect.TypeFor[cktype.Point](), chtype.Ring: reflect.TypeFor[cktype.Ring](), chtype.LineString: reflect.TypeFor[cktype.LineString](),
	chtype.MultiPoint: reflect.TypeFor[cktype.MultiPoint](), chtype.MultiLineString: reflect.TypeFor[cktype.MultiLineString](),
	chtype.Polygon: reflect.TypeFor[cktype.Polygon](), chtype.MultiPolygon: reflect.TypeFor[cktype.MultiPolygon](), chtype.Geometry: reflect.TypeFor[cktype.Geometry](),
	chtype.Nested: reflect.TypeFor[[]map[string]any](),
}

// canonicalGoType returns the Go type of the column constructor for typ, or nil
// when that type is a generic instance reflection cannot build.
func canonicalGoType(typ chtype.TypeDesc) reflect.Type {
	typ = chtype.UnwrapStorage(typ)
	if _, ok := typ.Kind().IntervalUnit(); ok {
		return reflect.TypeFor[cktype.Interval]()
	}
	switch typ.Kind() {
	case chtype.Array:
		if elem := canonicalGoType(typ.Elem()); elem != nil {
			return reflect.SliceOf(elem)
		}
		return nil
	case chtype.Tuple:
		// A server reports an inner Nested column as an array of named tuples.
		if fields := typ.TupleFields(); len(fields) != 0 && fields[0].Name != "" {
			return reflect.TypeFor[map[string]any]()
		}
		return nil
	}
	return canonicalGoTypes[typ.Kind()]
}

func decodeMap(dst reflect.Value, source any, raw jsontext.Value, typ TypeInfo) error {
	if dst.Kind() == reflect.Map {
		dst.Set(reflect.MakeMap(dst.Type()))
	} else if dst.Kind() == reflect.Slice && dst.Type().Elem().Kind() == reflect.Struct {
		dst.Set(reflect.MakeSlice(dst.Type(), 0, 0))
	} else {
		return errors.New("expected map or map entry slice destination")
	}
	appendEntry := func(key, value any) error {
		if dst.Kind() == reflect.Map {
			k, v := reflect.New(dst.Type().Key()).Elem(), reflect.New(dst.Type().Elem()).Elem()
			if err := decodeCell(k, key, typ.Key()); err != nil {
				return err
			}
			if err := decodeCell(v, value, typ.Value()); err != nil {
				return err
			}
			if !k.Comparable() {
				return errors.New("incomparable map key")
			}
			dst.SetMapIndex(k, v)
			return nil
		}
		entry := reflect.New(dst.Type().Elem()).Elem()
		k, v := entry.FieldByName("Key"), entry.FieldByName("Value")
		if !k.CanSet() || !v.CanSet() {
			return errors.New("invalid map entry destination")
		}
		if err := decodeCell(k, key, typ.Key()); err != nil {
			return err
		}
		if err := decodeCell(v, value, typ.Value()); err != nil {
			return err
		}
		dst.Set(reflect.Append(dst, entry))
		return nil
	}
	return eachMapEntry(source, raw, appendEntry)
}

func eachMapEntry(source any, raw jsontext.Value, appendEntry func(key, value any) error) error {
	if raw != nil && raw.Kind() == '{' {
		dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		for dec.PeekKind() != '}' {
			k, err := dec.ReadToken()
			if err != nil {
				return err
			}
			key := k.String()
			v, err := dec.ReadValue()
			if err != nil {
				return err
			}
			if err := appendEntry(key, v); err != nil {
				return err
			}
		}
		return nil
	}
	v := reflect.ValueOf(source)
	switch v.Kind() {
	case reflect.Map:
		for k, item := range v.Seq2() {
			if err := appendEntry(k.Interface(), item.Interface()); err != nil {
				return err
			}
		}
	case reflect.Slice:
		for i := range v.Len() {
			entry := v.Index(i)
			if entry.Kind() == reflect.Interface {
				entry = entry.Elem()
			}
			if entry.Kind() != reflect.Struct {
				return errors.New("invalid map entry")
			}
			k, item := entry.FieldByName("Key"), entry.FieldByName("Value")
			if !k.IsValid() || !item.IsValid() || !k.CanInterface() || !item.CanInterface() {
				return errors.New("invalid map entry")
			}
			if err := appendEntry(k.Interface(), item.Interface()); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid map value")
	}
	return nil
}

var _ io.Closer = (*RawRows)(nil)
