package ckhttp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/nbconv"
	"github.com/ecospec/go-ckom/internal/httpch"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/pool"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
)

var httpInsertWriters = pool.NewPool(4, func() *wire.Writer { return wire.NewWriter(nil) })

type preparedOp struct {
	req             httpch.QueryRequest
	ctx             context.Context
	cancel, release func()
	obs             *ckexec.Observation
	op, queryID     string
	timeout         time.Duration
}

func (c *Client) acquireSessionSlot(ctx context.Context, sessionID string) (func(), error) {
	if sessionID == "" {
		return func() {}, ctx.Err()
	}
	queueCtx, cancelQueue := context.WithCancel(ctx)
	stopQueue := context.AfterFunc(c.ctx, cancelQueue)
	release, err := c.slots.Acquire(queueCtx, sessionID, c.cfg.SessionMaxConcurrentRequests)
	stopQueue()
	cancelQueue()
	return release, err
}

func (c *Client) prepareOp(
	ctx context.Context, sess sessionMeta, endpoint, mode, op, db, table, format string,
	plan query.CompiledPlan, execCfg ckexec.ExecConfig,
) (*preparedOp, error) {
	req, queryID, err := c.buildQueryRequest(ctx, plan, sess, execCfg)
	if err != nil {
		return nil, err
	}
	release, err := c.acquireSessionSlot(ctx, sess.id)
	if err != nil {
		return nil, mapError(ctx, op, queryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	if c.ctx.Err() != nil {
		release()
		return nil, mapError(c.ctx, op, queryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, c.ctx.Err())
	}
	opCtx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	opCtx, obs := ckexec.Observe(opCtx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		host, port := endpointHostPort(endpoint)
		return ckexec.QueryStartEvent{
			Operation: op, Transport: "http", Mode: mode, QueryID: queryID, SessionID: sess.id,
			Database: cmp.Or(db, c.cfg.Database), Table: table, ServerAddress: host, ServerPort: port,
			Format: format, RequestTimeout: timeout,
		}
	})
	if tc := traceFromCtx(opCtx); tc.TraceParent != "" || tc.TraceState != "" {
		req.TraceContext = tc
	}
	return &preparedOp{req: req, ctx: opCtx, cancel: cancel, release: release, obs: obs, op: op, queryID: queryID, timeout: timeout}, nil
}

func (c *Client) resolveFormat(plan query.CompiledPlan, format string) (string, error) {
	if existing, ok := sqllex.TrailingFormat(plan.Statement); ok {
		if format != "" && !strings.EqualFold(format, existing) {
			return "", valErr("SQL FORMAT conflicts with requested format", nil)
		}
		format = existing
	}
	if format == "" {
		format = c.cfg.DefaultFormat
		if plan.WithTotals || sqllex.HasTopLevelWithTotals(plan.Statement) {
			format = "JSON"
		}
	}
	if !validFormat(format) {
		return "", valErr(fmt.Sprintf("unsupported HTTP query format %q", format), nil)
	}
	return format, nil
}

func (c *Client) checkReady(ctx context.Context, op, qid, sid string, timeout time.Duration) error {
	if ctx == nil {
		return valErr("missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return valErr("http client is closed", nil)
	}
	if err := ctx.Err(); err != nil {
		return mapError(ctx, op, qid, sid, timeout, ckexec.ExecutionStateNotSent, err)
	}
	return nil
}

func (c *Client) queryBlocksOn(
	ctx context.Context, tr *httpch.Transport, sess sessionMeta, endpoint string,
	plan query.CompiledPlan, opts ...ckexec.ExecOption,
) (ckexec.BlockStream, error) {
	execCfg, op := ckexec.ResolveExecOptions(opts...), sqllex.ClassifyOperation(plan.Statement)
	if err := c.checkReady(ctx, op, execCfg.QueryID, sess.id, execCfg.Timeout); err != nil {
		return nil, err
	}
	format, err := c.resolveFormat(plan, execCfg.Format)
	if err != nil {
		return nil, err
	}
	po, err := c.prepareOp(ctx, sess, endpoint, "query", op, "", "", format, plan, execCfg)
	if err != nil {
		return nil, err
	}
	opCtx := c.zstdContext(po.ctx)
	newBase := func(raw rawHTTPStream) httpStreamBase {
		return httpStreamBase{
			client: c, tr: tr, sess: sess, raw: raw, ctx: opCtx, cancel: po.cancel, release: po.release,
			obs: po.obs, op: op, queryID: po.queryID, timeout: po.timeout,
		}
	}
	failOpen := func(err error) (ckexec.BlockStream, error) {
		mapped := mapError(opCtx, op, po.queryID, sess.id, po.timeout, ckexec.ExecutionStateUnknown, err)
		po.obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		c.finishOrRecover(tr, sess, po.queryID, po.timeout, opCtx.Err() != nil, po.cancel, po.release)
		return nil, mapped
	}
	switch format {
	case "Native":
		if ns, err := tr.QueryNative(opCtx, po.req); err != nil {
			return failOpen(err)
		} else {
			return &httpNativeStream{httpStreamBase: newBase(ns), stream: ns}, nil
		}
	case "RowBinary", "RowBinaryWithNamesAndTypes":
		if rbs, err := tr.QueryRowBinaryWithNamesAndTypes(opCtx, po.req); err != nil {
			return failOpen(err)
		} else {
			return &httpRowBinaryStream{httpStreamBase: newBase(rbs), stream: rbs}, nil
		}
	case "JSONEachRow":
		if js, err := tr.QueryJSONEachRow(opCtx, po.req); err != nil {
			return failOpen(err)
		} else {
			return &httpJSONEachRowStream{httpStreamBase: newBase(js), stream: js}, nil
		}
	case "JSON":
		var blk, totals, extremes ckexec.ColumnBlock
		var stats ckexec.QueryStats
		var cellErr error
		_, err := tr.QueryJSONDecode(opCtx, po.req, func(r io.Reader) (jsontext.Value, error) {
			var exc jsontext.Value
			var derr error
			blk, totals, extremes, stats, exc, derr = decodeJSONStream(r)
			if _, ok := ckexec.AsDecodeError(derr); ok {
				cellErr = derr
			}
			return exc, derr
		})
		po.cancel()
		po.release()
		if err != nil {
			mapped := mapError(opCtx, op, po.queryID, sess.id, po.timeout, ckexec.ExecutionStateUnknown, err)
			if he, ok := errors.AsType[*httpch.Error](err); ok && he.ClickHouseCode == 0 && cellErr != nil {
				mapped = cellErr
			}
			po.obs.Finish(0, 0, false, stats, mapped)
			return nil, mapped
		}
		return &staticBlockStream{blk: blk, totals: totals, extremes: extremes, stats: stats, obs: po.obs, delivered: uint64(blk.Rows())}, nil
	}
	po.cancel()
	po.release()
	return nil, valErr(fmt.Sprintf("unsupported format %q", format), nil)
}

func (c *Client) finishOrRecover(tr *httpch.Transport, sess sessionMeta, queryID string, timeout time.Duration, needsRecovery bool, cancel, release func()) {
	cancel()
	if needsRecovery && sess.id != "" {
		c.recoverSession(tr, sess, queryID, timeout, release)
		return
	}
	release()
}

type rawHTTPStream interface {
	Err() error
	Meta() httpch.ResponseMeta
	Close() error
}

type httpStreamBase struct {
	client            *Client
	tr                *httpch.Transport
	sess              sessionMeta
	raw               rawHTTPStream
	ctx               context.Context
	cancel, release   func()
	obs               *ckexec.Observation
	op, queryID       string
	timeout           time.Duration
	delivered, blocks atomic.Uint64
	exhausted         atomic.Bool
	closeOnce         sync.Once
	closeErr          error
}

func (s *httpStreamBase) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *httpStreamBase) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *httpStreamBase) Stats() ckexec.QueryStats {
	rr, rb, _, _ := parseSummaryHeader(s.raw.Meta().Headers)
	return ckexec.QueryStats{Rows: s.delivered.Load(), ReadRows: rr, ReadBytes: rb, BlocksRead: s.blocks.Load()}
}

func (s *httpStreamBase) finish(err error) {
	s.closeOnce.Do(func() {
		if cerr := s.raw.Close(); cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, cmp.Or(err, s.closeErr))
		s.client.finishOrRecover(s.tr, s.sess, s.queryID, s.timeout, !s.exhausted.Load(), s.cancel, s.release)
	})
}

func (s *httpStreamBase) Close() error                   { s.finish(nil); return s.closeErr }
func (s *httpStreamBase) CloseWithError(err error) error { s.finish(err); return s.closeErr }

func (s *httpStreamBase) checkCtx(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		err := mapError(ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
		s.finish(err)
		return err
	}
	return nil
}

func (s *httpStreamBase) endOfStream() error {
	if err := s.raw.Err(); err != nil {
		mapped := mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.finish(mapped)
		return mapped
	}
	s.exhausted.Store(true)
	s.finish(nil)
	return io.EOF
}

type httpNativeStream struct {
	httpStreamBase
	stream *httpch.NativeStream
}

func (s *httpNativeStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	for {
		if err := s.checkCtx(ctx); err != nil {
			return nil, err
		}
		if !s.stream.Next() {
			return nil, s.endOfStream()
		}
		if blk := s.stream.Block(); blk != nil && blk.Rows > 0 {
			s.blocks.Add(1)
			s.delivered.Add(uint64(blk.Rows))
			return nbconv.WrapBlock(blk), nil
		}
	}
}

type httpRowBinaryStream struct {
	httpStreamBase
	stream *httpch.RowBinaryStream
}

func (s *httpRowBinaryStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if err := s.checkCtx(ctx); err != nil {
		return nil, err
	}
	if !s.stream.Next() {
		return nil, s.endOfStream()
	}
	row, schema := s.stream.Row(), s.stream.Columns()
	cols := make([]*ckexec.MemColumn, len(schema))
	for i, col := range schema {
		cols[i] = &ckexec.MemColumn{ColInfo: ckexec.ColumnInfo{Name: col.Name, Type: col.Type.Format()}, Slice: []any{row[i]}}
	}
	s.blocks.Add(1)
	s.delivered.Add(1)
	return &ckexec.MemBlock{RowCount: 1, Cols: cols}, nil
}

type httpJSONEachRowStream struct {
	httpStreamBase
	stream *httpch.JSONEachRowStream
	cols   []ckexec.ColumnInfo
}

func (s *httpJSONEachRowStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if err := s.checkCtx(ctx); err != nil {
		return nil, err
	}
	if !s.stream.Next() {
		return nil, s.endOfStream()
	}
	obj, order, err := orderedJSONObject(s.stream.Row())
	if err != nil {
		derr := ckexec.NewDecodeError("", "", "JSONEachRow", int(s.delivered.Load()), nil, err)
		s.finish(derr)
		return nil, derr
	}
	if s.cols == nil {
		s.cols = order
	}
	cols := make([]*ckexec.MemColumn, len(s.cols))
	for i, ci := range s.cols {
		var cell any
		if raw, ok := obj[ci.Name]; ok {
			cell = raw
		}
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: []any{cell}}
	}
	s.blocks.Add(1)
	s.delivered.Add(1)
	return &ckexec.MemBlock{RowCount: 1, Cols: cols}, nil
}

func orderedJSONObject(raw jsontext.Value) (map[string]jsontext.Value, []ckexec.ColumnInfo, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, nil, cmp.Or(err, errors.New("expected JSON object"))
	}
	obj := make(map[string]jsontext.Value)
	var cols []ckexec.ColumnInfo
	for dec.PeekKind() != '}' {
		nameTok, err := dec.ReadToken()
		if err != nil {
			return nil, nil, err
		}
		key := nameTok.String()
		val, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		obj[key], cols = bytes.Clone(val), append(cols, ckexec.ColumnInfo{Name: key})
	}
	_, err := dec.ReadToken()
	return obj, cols, err
}

func unquoteJSONNum(raw jsontext.Value) []byte {
	b := bytes.TrimSpace(raw)
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
		return b[1 : len(b)-1]
	}
	return b
}

func decodeJSONKey(raw jsontext.Value) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && bytes.IndexByte(raw[1:len(raw)-1], '\\') < 0 {
		return "", true
	}
	var s string
	_ = jsonv2.Unmarshal(raw, &s)
	return s, false
}

func inferNativeCols(colInfos []ckexec.ColumnInfo) ([]nativeblock.NamedColumn, bool) {
	if len(colInfos) == 0 {
		return nil, false
	}
	out := make([]nativeblock.NamedColumn, len(colInfos))
	for i, ci := range colInfos {
		if ci.Type == "" {
			return nil, false
		}
		nc, err := nativeblock.InferColumn(ci.Type)
		if err != nil {
			return nil, false
		}
		out[i] = nativeblock.NamedColumn{Name: ci.Name, Column: nc}
	}
	return out, true
}

func decodeJSONStream(r io.Reader) (primary, totals, extremes ckexec.ColumnBlock, stats ckexec.QueryStats, exc jsontext.Value, err error) {
	br := pool.BufferedReader(r)
	defer pool.PutBufferedReader(br)
	dec := jsontext.NewDecoder(br, jsontext.AllowDuplicateNames(true))
	stats.BlocksRead = 1
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return nil, nil, nil, ckexec.QueryStats{}, nil, cmp.Or(err, errors.New("expected a JSON object"))
	}

	var (
		colInfos                []ckexec.ColumnInfo
		nativeCols              []nativeblock.NamedColumn
		allTyped                bool
		deferred, totRaw, exRaw jsontext.Value
		rowsCount               int64
	)
	decodeStreamData := func(d *jsontext.Decoder) (ckexec.ColumnBlock, error) {
		t, err := d.ReadToken()
		if err != nil {
			return nil, err
		}
		if t.Kind() == 'n' {
			blk, err := nativeblock.NewBlock(nativeCols...)
			if err != nil {
				return nil, ckexec.NewDecodeError("", "", "JSON", -1, nil, err)
			}
			return nbconv.WrapBlock(blk), nil
		}
		if t.Kind() != '[' {
			return nil, errors.New("expected JSON data array")
		}
		nCols := len(nativeCols)
		var colMap map[string]int
		if nCols > 8 {
			colMap = make(map[string]int, nCols)
			for i, nc := range nativeCols {
				colMap[nc.Name] = i
			}
		}
		seen, gen := make([]uint32, nCols), uint32(0)
		var arena nativeblock.JSONArena
		for rowIdx := 0; d.PeekKind() != ']'; rowIdx++ {
			if rt, err := d.ReadToken(); err != nil || rt.Kind() != '{' {
				return nil, cmp.Or(err, errors.New("expected JSON row object"))
			}
			gen++
			pos, matched := 0, 0
			for d.PeekKind() != '}' {
				rawKey, err := d.ReadValue()
				if err != nil {
					return nil, err
				}
				var kb []byte
				if unesc, plain := decodeJSONKey(rawKey); plain {
					kb = rawKey[1 : len(rawKey)-1]
				} else {
					kb = []byte(unesc)
				}
				idx := -1
				if pos < nCols && string(kb) == nativeCols[pos].Name {
					idx, pos = pos, pos+1
				} else if colMap != nil {
					if j, ok := colMap[string(kb)]; ok {
						idx = j
					}
				} else {
					for j := range nCols {
						if string(kb) == nativeCols[j].Name {
							idx = j
							break
						}
					}
				}
				if idx < 0 {
					if err := d.SkipValue(); err != nil {
						return nil, err
					}
					continue
				}
				rawVal, err := d.ReadValue()
				if err != nil {
					return nil, err
				}
				if seen[idx] != gen {
					seen[idx], matched = gen, matched+1
					if err := nativeblock.AppendJSONFast(nativeCols[idx].Column, rawVal, &arena); err != nil {
						return nil, ckexec.NewDecodeError("", nativeCols[idx].Name, colInfos[idx].Type, rowIdx, string(rawVal), err)
					}
				}
			}
			if _, err := d.ReadToken(); err != nil {
				return nil, err
			}
			for i := 0; matched < nCols && i < nCols; i++ {
				if seen[i] != gen {
					if err := nativeblock.AppendZero(nativeCols[i].Column); err != nil {
						return nil, ckexec.NewDecodeError("", nativeCols[i].Name, colInfos[i].Type, rowIdx, "", err)
					}
				}
			}
		}
		if _, err := d.ReadToken(); err != nil {
			return nil, err
		}
		blk, err := nativeblock.NewBlock(nativeCols...)
		if err != nil {
			return nil, ckexec.NewDecodeError("", "", "JSON", -1, nil, err)
		}
		return nbconv.WrapBlock(blk), nil
	}

	for dec.PeekKind() != '}' {
		kt, err := dec.ReadToken()
		if err != nil {
			return nil, nil, nil, stats, nil, err
		}
		key := kt.String()
		switch key {
		case "meta":
			var meta []httpch.JSONMetaColumn
			if err := jsonv2.UnmarshalDecode(dec, &meta); err != nil {
				return nil, nil, nil, stats, nil, err
			}
			colInfos = make([]ckexec.ColumnInfo, len(meta))
			for i, m := range meta {
				colInfos[i] = ckexec.ColumnInfo{Name: m.Name, Type: m.Type}
			}
			nativeCols, allTyped = inferNativeCols(colInfos)
		case "data":
			if allTyped && primary == nil {
				if primary, err = decodeStreamData(dec); err != nil {
					return nil, nil, nil, stats, nil, err
				}
			} else if val, err := dec.ReadValue(); err != nil {
				return nil, nil, nil, stats, nil, err
			} else {
				deferred = bytes.Clone(val)
			}
		case "totals", "extremes", "rows", "rows_before_limit_at_least", "statistics", "exception":
			val, err := dec.ReadValue()
			if err != nil {
				return nil, nil, nil, stats, nil, err
			}
			switch key {
			case "totals":
				totRaw = bytes.Clone(val)
			case "extremes":
				exRaw = bytes.Clone(val)
			case "exception":
				if val.Kind() != 'n' {
					return nil, nil, nil, stats, bytes.Clone(val), nil
				}
			case "statistics":
				if err := parseJSONStats(val, &stats); err != nil {
					return nil, nil, nil, stats, nil, err
				}
			default:
				if val.Kind() != 'n' {
					n, err := strconv.ParseInt(string(unquoteJSONNum(val)), 10, 64)
					if err != nil {
						return nil, nil, nil, stats, nil, err
					}
					if key == "rows" {
						rowsCount = n
					} else if n >= 0 {
						stats.RowsBeforeLimitAtLeast, stats.HasRowsBeforeLimit = uint64(n), true
					}
				}
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return nil, nil, nil, stats, nil, err
			}
		}
	}
	if _, err = dec.ReadToken(); err != nil {
		return nil, nil, nil, stats, nil, err
	}
	if primary == nil {
		if len(deferred) > 0 && allTyped {
			primary, err = decodeStreamData(jsontext.NewDecoder(bytes.NewReader(deferred)))
		} else {
			var rows []map[string]jsontext.Value
			if len(deferred) > 0 && deferred.Kind() != 'n' {
				err = jsonv2.Unmarshal(deferred, &rows)
			}
			if err == nil {
				if len(colInfos) == 0 && len(rows) > 0 {
					for _, k := range slices.Sorted(maps.Keys(rows[0])) {
						colInfos = append(colInfos, ckexec.ColumnInfo{Name: k})
					}
				}
				primary, err = decodeJSONRowsMap("", colInfos, rows)
			}
		}
		if err != nil {
			return nil, nil, nil, stats, nil, err
		}
	}
	if len(totRaw) > 0 && totRaw.Kind() != 'n' {
		var totMap map[string]jsontext.Value
		if err = jsonv2.Unmarshal(totRaw, &totMap); err != nil {
			return nil, nil, nil, stats, nil, ckexec.NewDecodeError("totals", "", "JSON", -1, nil, err)
		}
		if len(totMap) > 0 {
			if totals, err = decodeJSONRowsMap("totals", colInfos, []map[string]jsontext.Value{totMap}); err != nil {
				return nil, nil, nil, stats, nil, err
			}
		}
	}
	if len(exRaw) > 0 && exRaw.Kind() != 'n' {
		var ext struct{ Min, Max map[string]jsontext.Value }
		if err = jsonv2.Unmarshal(exRaw, &ext, jsonv2.MatchCaseInsensitiveNames(true)); err != nil {
			return nil, nil, nil, stats, nil, ckexec.NewDecodeError("extremes", "", "JSON", -1, nil, err)
		}
		var extRows []map[string]jsontext.Value
		for _, m := range []map[string]jsontext.Value{ext.Min, ext.Max} {
			if len(m) > 0 {
				extRows = append(extRows, m)
			}
		}
		if len(extRows) > 0 {
			if extremes, err = decodeJSONRowsMap("extremes", colInfos, extRows); err != nil {
				return nil, nil, nil, stats, nil, err
			}
		}
	}
	stats.Rows = uint64(max(rowsCount, 0))
	return primary, totals, extremes, stats, nil, nil
}

func parseJSONStats(val jsontext.Value, stats *ckexec.QueryStats) error {
	if val.Kind() != '{' {
		return nil
	}
	sdec := jsontext.NewDecoder(bytes.NewReader(val))
	_, _ = sdec.ReadToken()
	for sdec.PeekKind() != '}' {
		sk, err := sdec.ReadToken()
		if err != nil {
			return err
		}
		name := sk.String()
		sv, err := sdec.ReadValue()
		if err != nil {
			return err
		}
		switch num := string(unquoteJSONNum(sv)); name {
		case "elapsed":
			f, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return err
			}
			stats.Elapsed = time.Duration(f * float64(time.Second))
		case "rows_read":
			if stats.ReadRows, err = strconv.ParseUint(num, 10, 64); err != nil {
				return err
			}
		case "bytes_read":
			if stats.ReadBytes, err = strconv.ParseUint(num, 10, 64); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeJSONRowsMap(location string, colInfos []ckexec.ColumnInfo, rows []map[string]jsontext.Value) (ckexec.ColumnBlock, error) {
	if len(colInfos) == 0 {
		return &ckexec.MemBlock{RowCount: len(rows)}, nil
	}
	if nativeCols, ok := inferNativeCols(colInfos); ok {
		var arena nativeblock.JSONArena
		for i, nc := range nativeCols {
			for rIdx, row := range rows {
				raw := row[nc.Name]
				var err error
				if len(raw) == 0 {
					err = nativeblock.AppendZero(nc.Column)
				} else {
					err = nativeblock.AppendJSONFast(nc.Column, raw, &arena)
				}
				if err != nil {
					return nil, ckexec.NewDecodeError(location, nc.Name, colInfos[i].Type, rIdx, string(raw), err)
				}
			}
		}
		blk, err := nativeblock.NewBlock(nativeCols...)
		if err != nil {
			return nil, ckexec.NewDecodeError(location, "", "JSON", -1, nil, err)
		}
		return nbconv.WrapBlock(blk), nil
	}
	cols := make([]*ckexec.MemColumn, len(colInfos))
	for i, ci := range colInfos {
		vals := make([]any, len(rows))
		for rIdx, row := range rows {
			if v, ok := row[ci.Name]; ok {
				vals[rIdx] = v
			}
		}
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: vals}
	}
	return &ckexec.MemBlock{RowCount: len(rows), Cols: cols}, nil
}

type staticBlockStream struct {
	blk, totals, extremes ckexec.ColumnBlock
	stats                 ckexec.QueryStats
	obs                   *ckexec.Observation
	delivered             uint64
	sent                  bool
	closeOnce             sync.Once
}

func (s *staticBlockStream) NextBlock(_ context.Context) (ckexec.ColumnBlock, error) {
	if s.sent || s.blk == nil || s.blk.Rows() == 0 {
		s.finish(nil)
		return nil, io.EOF
	}
	s.sent = true
	return s.blk, nil
}
func (s *staticBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}
func (s *staticBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	return s.extremes, s.extremes != nil && s.extremes.Rows() > 0
}
func (s *staticBlockStream) Stats() ckexec.QueryStats       { return s.stats }
func (s *staticBlockStream) Close() error                   { s.finish(nil); return nil }
func (s *staticBlockStream) CloseWithError(err error) error { s.finish(err); return nil }
func (s *staticBlockStream) finish(err error) {
	s.closeOnce.Do(func() { s.obs.Finish(s.delivered, s.stats.ReadBytes, true, s.stats, err) })
}

func (c *Client) execPlanOn(
	ctx context.Context, tr *httpch.Transport, sess sessionMeta, endpoint string,
	plan query.CompiledPlan, opts ...ckexec.ExecOption,
) (ckexec.ExecSummary, error) {
	execCfg, op := ckexec.ResolveExecOptions(opts...), sqllex.ClassifyOperation(plan.Statement)
	if err := c.checkReady(ctx, op, execCfg.QueryID, sess.id, execCfg.Timeout); err != nil {
		return ckexec.ExecSummary{}, err
	}
	po, err := c.prepareOp(ctx, sess, endpoint, "exec", op, "", "", "", plan, execCfg)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer po.release()
	defer po.cancel()

	meta, err := tr.Exec(c.zstdContext(po.ctx), httpch.CommandRequest{QueryRequest: po.req})
	if err != nil {
		mapped := mapError(po.ctx, op, po.queryID, sess.id, po.timeout, ckexec.ExecutionStateUnknown, err)
		po.obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return ckexec.ExecSummary{QueryID: po.queryID}, mapped
	}
	rr, rb, wr, wb := parseSummaryHeader(meta.Headers)
	stats := ckexec.QueryStats{ReadRows: rr, ReadBytes: rb}
	po.obs.Finish(wr, wb, false, stats, nil)
	return ckexec.ExecSummary{QueryID: po.queryID, WrittenRows: wr, WrittenBytes: wb, Stats: stats, HTTPStatus: meta.HTTPStatus}, nil
}

type blockPush struct {
	blk *nativeblock.Block
	ack chan error
}

func (c *Client) openInsertOn(
	ctx context.Context, tr *httpch.Transport, sess sessionMeta, endpoint string,
	spec query.InsertSpec, opts ...ckexec.ExecOption,
) (ckexec.ColumnSliceSink, error) {
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := c.checkReady(ctx, "INSERT", execCfg.QueryID, sess.id, execCfg.Timeout); err != nil {
		return nil, err
	}
	staging, err := nbconv.BuildInsertBlock(spec)
	if err != nil {
		return nil, valErr(err.Error(), err)
	}
	po, err := c.prepareOp(ctx, sess, endpoint, "batch", "INSERT", spec.Database, spec.Table, "Native",
		query.CompiledPlan{Statement: spec.Statement, UserSettings: spec.Settings}, execCfg)
	if err != nil {
		return nil, err
	}
	return &httpInsertSink{
		client: c, tr: tr, sess: sess, ctx: po.ctx, uploadCtx: c.zstdContext(po.ctx),
		qReq: po.req, cancel: po.cancel, release: po.release, obs: po.obs,
		queryID: po.queryID, timeout: po.timeout, staging: staging,
		direct: make([]any, len(staging.Columns)),
	}, nil
}

type httpInsertSink struct {
	client                   *Client
	tr                       *httpch.Transport
	sess                     sessionMeta
	ctx, uploadCtx           context.Context
	qReq                     httpch.QueryRequest
	cancel, release          func()
	obs                      *ckexec.Observation
	queryID                  string
	timeout                  time.Duration
	staging                  *nativeblock.Block
	direct                   []any
	directRows               int
	spilled                  bool
	pushCh                   chan blockPush
	resCh                    chan error
	rowsSent                 uint64
	mu                       sync.Mutex
	streaming, done          bool
	closedPush               bool
	aborted                  atomic.Bool
}

func (s *httpInsertSink) mapErr(ctx context.Context, err error) error {
	return mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
}

func (s *httpInsertSink) startStream() {
	s.mu.Lock()
	if s.streaming {
		s.mu.Unlock()
		return
	}
	s.streaming, s.pushCh, s.resCh = true, make(chan blockPush), make(chan error, 1)
	pushCh, resCh := s.pushCh, s.resCh
	s.mu.Unlock()

	go func() {
		defer close(resCh)
		resCh <- s.tr.InsertNativeStream(s.uploadCtx, httpch.InsertRequest{QueryRequest: s.qReq}, func(pctx context.Context, emit func(*nativeblock.Block) error) error {
			for {
				select {
				case <-pctx.Done():
					return pctx.Err()
				case req, ok := <-pushCh:
					if s.aborted.Load() || pctx.Err() != nil {
						err := cmp.Or(pctx.Err(), context.Canceled)
						if ok {
							req.ack <- err
						}
						return err
					}
					if !ok {
						return nil
					}
					err := emit(req.blk)
					req.ack <- err
					if err != nil {
						return err
					}
				}
			}
		})
	}()
}

func (s *httpInsertSink) appendCol(idx int, fn func(nativeblock.Column) error) error {
	if idx < 0 || idx >= len(s.staging.Columns) {
		return valErr(fmt.Sprintf("column index %d out of range", idx), nil)
	}
	if err := fn(s.staging.Columns[idx].Column); err != nil {
		return valErr(err.Error(), err)
	}
	return nil
}

func (s *httpInsertSink) spillDirect() error {
	if s.spilled {
		return nil
	}
	s.spilled = true
	for i, sl := range s.direct {
		if sl != nil {
			s.direct[i] = nil
			if err := nbconv.AppendSlice(s.staging.Columns[i].Column, sl); err != nil {
				return valErr(err.Error(), err)
			}
		}
	}
	s.directRows = 0
	return nil
}

func (s *httpInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	if colIdx < 0 || colIdx >= len(s.staging.Columns) {
		return valErr(fmt.Sprintf("column index %d out of range", colIdx), nil)
	}
	if slice == nil {
		return nil
	}
	if !s.spilled && !s.streaming && s.direct[colIdx] == nil {
		if n, ok := nbconv.CanDirectSlice(s.staging.Columns[colIdx].Column, slice); ok {
			if n == 0 {
				return nil
			}
			s.direct[colIdx] = slice
			if s.directRows == 0 {
				s.directRows = n
			}
			return nil
		}
	}
	if err := s.spillDirect(); err != nil {
		return err
	}
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendSlice(c, slice) })
}
func (s *httpInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	if err := s.spillDirect(); err != nil {
		return err
	}
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendTicks(c, ticks) })
}
func (s *httpInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	if err := s.spillDirect(); err != nil {
		return err
	}
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendBytes(c, data, offsets) })
}

func (s *httpInsertSink) pendingRows() int {
	if !s.spilled {
		return s.directRows
	}
	if len(s.staging.Columns) == 0 {
		return 0
	}
	return s.staging.Columns[0].Column.Rows()
}

func (s *httpInsertSink) Flush(ctx context.Context) error {
	ctx = cmp.Or(ctx, s.ctx)
	if err := s.spillDirect(); err != nil {
		return err
	}
	rows := s.pendingRows()
	if rows == 0 {
		return nil
	}
	s.staging.Rows = rows
	if err := s.staging.Validate(); err != nil {
		return valErr(err.Error(), err)
	}
	s.startStream()

	ack := make(chan error, 1)
	fail := func(err error) error {
		mapped := s.mapErr(ctx, err)
		s.finalize(mapped, false)
		return mapped
	}
	select {
	case s.pushCh <- blockPush{blk: s.staging, ack: ack}:
	case err := <-s.resCh:
		return fail(err)
	case <-ctx.Done():
		_ = s.Abort(ctx)
		return s.mapErr(ctx, ctx.Err())
	}
	select {
	case err := <-ack:
		if err != nil {
			return fail(err)
		}
		s.rowsSent += uint64(rows)
		s.Reset()
		return nil
	case <-ctx.Done():
		_ = s.Abort(ctx)
		return s.mapErr(ctx, ctx.Err())
	}
}

func (s *httpInsertSink) Reset() {
	clear(s.direct)
	s.directRows, s.spilled = 0, false
	for _, c := range s.staging.Columns {
		c.Column.Reset()
	}
	s.staging.Rows = 0
}

func (s *httpInsertSink) closePush() {
	s.mu.Lock()
	if s.streaming && !s.closedPush {
		s.closedPush = true
		close(s.pushCh)
	}
	s.mu.Unlock()
}

func (s *httpInsertSink) Commit(ctx context.Context) error {
	ctx = cmp.Or(ctx, s.ctx)
	s.mu.Lock()
	streaming := s.streaming
	s.mu.Unlock()

	var err error
	if !streaming {
		var payload []byte
		rows := s.pendingRows()
		if rows > 0 {
			ww := httpInsertWriters.Get()
			ww.Reset(nil)
			defer func() {
				if cap(ww.Bytes()) <= 4<<20 {
					ww.Reset(nil)
					httpInsertWriters.Put(ww)
				}
			}()
			if !s.spilled {
				for i, sl := range s.direct {
					if sl == nil {
						return valErr(fmt.Sprintf("column %q has 0 rows, expected %d", s.staging.Columns[i].Name, rows), nil)
					}
					if n, _ := nbconv.CanDirectSlice(s.staging.Columns[i].Column, sl); n != rows {
						return valErr(fmt.Sprintf("column %q has %d rows, expected %d", s.staging.Columns[i].Name, n, rows), nil)
					}
				}
				if err := nbconv.EncodeDirectBlock(ww, s.staging, s.direct, rows); err != nil {
					mapped := valErr(err.Error(), err)
					s.finalize(mapped, false)
					return mapped
				}
			} else {
				s.staging.Rows = rows
				if err := s.staging.Validate(); err != nil {
					return valErr(err.Error(), err)
				}
				if err := s.staging.Encode(ww, nativeblock.RevisionHTTP); err != nil {
					mapped := valErr(err.Error(), err)
					s.finalize(mapped, false)
					return mapped
				}
			}
			payload = ww.Bytes()
		}
		reqCtx := s.uploadCtx
		if ctx != s.ctx {
			if dl, ok := ctx.Deadline(); ok {
				var c context.CancelFunc
				reqCtx, c = context.WithDeadline(reqCtx, dl)
				defer c()
			}
			defer context.AfterFunc(ctx, s.cancel)()
		}
		if _, err = s.tr.InsertNativeBytes(reqCtx, httpch.InsertRequest{QueryRequest: s.qReq}, payload); err == nil {
			s.rowsSent += uint64(rows)
			s.Reset()
		}
	} else {
		if s.pendingRows() > 0 {
			if err := s.Flush(ctx); err != nil {
				return err
			}
		}
		s.closePush()
		select {
		case err = <-s.resCh:
		case <-ctx.Done():
			s.cancel()
			err = cmp.Or(<-s.resCh, ctx.Err())
		}
	}
	mapped := s.mapErr(ctx, err)
	s.finalize(mapped, false)
	return mapped
}

func (s *httpInsertSink) Abort(ctx context.Context) error {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return nil
	}
	streaming := s.streaming
	s.aborted.Store(true)
	s.mu.Unlock()
	s.cancel()
	if streaming {
		s.closePush()
		for range s.resCh {
		}
	}
	s.finalize(nil, streaming)
	return nil
}

func (s *httpInsertSink) Close() error { return s.Abort(s.ctx) }

func (s *httpInsertSink) finalize(err error, aborted bool) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.mu.Unlock()
	s.obs.Finish(s.rowsSent, 0, true, ckexec.QueryStats{Rows: s.rowsSent}, err)
	s.client.finishOrRecover(s.tr, s.sess, s.queryID, s.timeout, aborted && s.sess.id != "", s.cancel, s.release)
}

// InsertJSONEachRowStream streams newline-delimited JSON objects from r over HTTP
// using io.Pipe backpressure without buffering the entire stream in memory.
func (c *Client) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ckexec.ExecOption) error {
	if c == nil {
		return valErr("http client is closed", nil)
	}
	return c.insertJSONEachRowStreamOn(ctx, c.tr, sessionMeta{id: c.cfg.SessionID}, singleEndpointStr(c.cfg.Endpoints), spec, r, chunkRows, opts...)
}

func (c *Client) insertJSONEachRowStreamOn(
	ctx context.Context, tr *httpch.Transport, sess sessionMeta, endpoint string,
	spec query.InsertSpec, r io.Reader, _ int, opts ...ckexec.ExecOption,
) error {
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := c.checkReady(ctx, "INSERT", execCfg.QueryID, sess.id, execCfg.Timeout); err != nil {
		return err
	}
	if r == nil {
		return valErr("nil JSONEachRow reader", nil)
	}
	po, err := c.prepareOp(ctx, sess, endpoint, "stream", "INSERT", spec.Database, spec.Table, "JSONEachRow",
		query.CompiledPlan{Statement: sqllex.StripNativeInsertFormat(spec.Statement), UserSettings: spec.Settings}, execCfg)
	if err != nil {
		return err
	}
	var rowsWritten, bytesWritten uint64
	reader := bufio.NewReaderSize(r, 64<<10)
	err = tr.InsertJSONEachRowStream(c.zstdContext(po.ctx), httpch.InsertRequest{QueryRequest: po.req},
		func(pctx context.Context, emit func([]byte) error) error {
			for rowIdx := 0; ; {
				if err := pctx.Err(); err != nil {
					return err
				}
				line, readErr := reader.ReadBytes('\n')
				if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
					if v := jsontext.Value(trimmed); v.Kind() != '{' || !v.IsValid() {
						return ckexec.NewDecodeError("", "", "JSONEachRow", rowIdx, nil, errors.New("expected JSON object"))
					}
					if err := emit(trimmed); err != nil {
						return err
					}
					rowsWritten, bytesWritten, rowIdx = rowsWritten+1, bytesWritten+uint64(len(trimmed))+1, rowIdx+1
				}
				if readErr != nil {
					if errors.Is(readErr, io.EOF) {
						return nil
					}
					return readErr
				}
			}
		},
	)
	mapped := mapError(po.ctx, "INSERT", po.queryID, sess.id, po.timeout, ckexec.ExecutionStateUnknown, err)
	if de, ok := ckexec.AsDecodeError(err); ok {
		mapped = de
	}
	po.obs.Finish(rowsWritten, bytesWritten, true, ckexec.QueryStats{Rows: rowsWritten}, mapped)
	c.finishOrRecover(tr, sess, po.queryID, po.timeout, mapped != nil && sess.id != "", po.cancel, po.release)
	return mapped
}
