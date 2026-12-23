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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/nbconv"
	"github.com/ecospec/go-ckom/ckexec/internal/sqlscan"
	"github.com/ecospec/go-ckom/internal/httpch"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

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

func (c *Client) resolveFormat(plan query.CompiledPlan, execFormat string) (string, error) {
	format := execFormat
	if existing, ok := sqllex.TrailingFormat(plan.Statement); ok {
		if format != "" && !strings.EqualFold(format, existing) {
			return "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "SQL FORMAT conflicts with requested format", nil)
		}
		format = existing
	}
	if format == "" {
		if plan.WithTotals || sqlscan.HasTopLevelWithTotals(plan.Statement) {
			format = "JSON"
		} else {
			format = c.cfg.DefaultFormat
		}
	}
	if !validFormat(format) {
		return "", ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("unsupported HTTP query format %q", format), nil)
	}
	return format, nil
}

func (c *Client) queryBlocksOn(
	ctx context.Context,
	tr *httpch.Transport,
	sess sessionMeta,
	endpoint string,
	plan query.CompiledPlan,
	opts ...ckexec.ExecOption,
) (ckexec.BlockStream, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	op := sqllex.ClassifyOperation(plan.Statement)
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, op, execCfg.QueryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	format, err := c.resolveFormat(plan, execCfg.Format)
	if err != nil {
		return nil, err
	}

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
	done := sync.OnceFunc(func() {
		cancel()
		release()
	})
	host, port := endpointHostPort(endpoint)
	opCtx, obs := ckexec.Observe(opCtx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      op,
			Transport:      "http",
			Mode:           "query",
			QueryID:        queryID,
			SessionID:      sess.id,
			Database:       c.cfg.Database,
			ServerAddress:  host,
			ServerPort:     port,
			Format:         format,
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(opCtx); ok {
		req.TraceContext = httpch.TraceContext{TraceParent: trace.Traceparent(), TraceState: trace.Tracestate()}
	}

	opCtx = c.zstdContext(opCtx)

	switch format {
	case "Native":
		ns, err := tr.QueryNative(opCtx, req)
		if err != nil {
			mapped := mapError(opCtx, op, queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
			obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
			c.finishOrRecover(tr, sess, queryID, timeout, opCtx.Err() != nil, cancel, release)
			return nil, mapped
		}
		return &httpNativeStream{
			client: c, tr: tr, sess: sess, stream: ns, ctx: opCtx, cancel: cancel, release: release,
			obs: obs, op: op, queryID: queryID, timeout: timeout,
		}, nil

	case "RowBinary", "RowBinaryWithNamesAndTypes":
		rbs, err := tr.QueryRowBinaryWithNamesAndTypes(opCtx, req)
		if err != nil {
			mapped := mapError(opCtx, op, queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
			obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
			c.finishOrRecover(tr, sess, queryID, timeout, opCtx.Err() != nil, cancel, release)
			return nil, mapped
		}
		return &httpRowBinaryStream{
			client: c, tr: tr, sess: sess, stream: rbs, ctx: opCtx, cancel: cancel, release: release,
			obs: obs, op: op, queryID: queryID, timeout: timeout,
		}, nil

	case "JSONEachRow":
		js, err := tr.QueryJSONEachRow(opCtx, req)
		if err != nil {
			mapped := mapError(opCtx, op, queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
			obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
			c.finishOrRecover(tr, sess, queryID, timeout, opCtx.Err() != nil, cancel, release)
			return nil, mapped
		}
		return &httpJSONEachRowStream{
			client: c, tr: tr, sess: sess, stream: js, ctx: opCtx, cancel: cancel, release: release,
			obs: obs, op: op, queryID: queryID, timeout: timeout,
		}, nil

	case "JSON":
		res, err := tr.QueryJSON(opCtx, req)
		if err != nil {
			mapped := mapError(opCtx, op, queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
			obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
			done()
			return nil, mapped
		}
		blk, totals, extremes, stats, derr := decodeJSONResult(res)
		if derr != nil {
			obs.Finish(0, 0, false, stats, derr)
			done()
			return nil, derr
		}
		done()
		return &staticBlockStream{
			blk:       blk,
			totals:    totals,
			extremes:  extremes,
			stats:     stats,
			obs:       obs,
			delivered: uint64(blk.Rows()),
		}, nil
	}

	done()
	return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("unsupported format %q", format), nil)
}

func (c *Client) finishOrRecover(tr *httpch.Transport, sess sessionMeta, queryID string, timeout time.Duration, needsRecovery bool, cancel, release func()) {
	cancel()
	if needsRecovery && sess.id != "" {
		c.recoverSession(tr, sess, queryID, timeout, release)
		return
	}
	release()
}

type httpNativeStream struct {
	client    *Client
	tr        *httpch.Transport
	sess      sessionMeta
	stream    *httpch.NativeStream
	ctx       context.Context
	cancel    func()
	release   func()
	obs       *ckexec.Observation
	op        string
	queryID   string
	timeout   time.Duration
	delivered atomic.Uint64
	blocks    atomic.Uint64
	exhausted atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func (s *httpNativeStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	for {
		if ctx != nil && ctx.Err() != nil {
			err := mapError(ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
			s.finish(err)
			return nil, err
		}
		if !s.stream.Next() {
			if err := s.stream.Err(); err != nil {
				mapped := mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
				s.finish(mapped)
				return nil, mapped
			}
			s.exhausted.Store(true)
			s.finish(nil)
			return nil, io.EOF
		}
		blk := s.stream.Block()
		if blk == nil || blk.Rows == 0 {
			continue
		}
		s.blocks.Add(1)
		s.delivered.Add(uint64(blk.Rows))
		return nbconv.WrapBlock(blk), nil
	}
}

func (s *httpNativeStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *httpNativeStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *httpNativeStream) Stats() ckexec.QueryStats {
	rr, rb, _, _ := parseSummaryHeader(s.stream.Meta().Headers)
	return ckexec.QueryStats{
		Rows:       s.delivered.Load(),
		ReadRows:   rr,
		ReadBytes:  rb,
		BlocksRead: s.blocks.Load(),
	}
}

func (s *httpNativeStream) finish(err error) {
	s.closeOnce.Do(func() {
		cerr := s.stream.Close()
		if cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		finalErr := cmp.Or(err, s.closeErr)
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, finalErr)
		abandoned := !s.exhausted.Load()
		s.client.finishOrRecover(s.tr, s.sess, s.queryID, s.timeout, abandoned, s.cancel, s.release)
	})
}

func (s *httpNativeStream) Close() error {
	s.finish(nil)
	return s.closeErr
}

func (s *httpNativeStream) CloseWithError(err error) error {
	s.finish(err)
	return s.closeErr
}

type httpRowBinaryStream struct {
	client    *Client
	tr        *httpch.Transport
	sess      sessionMeta
	stream    *httpch.RowBinaryStream
	ctx       context.Context
	cancel    func()
	release   func()
	obs       *ckexec.Observation
	op        string
	queryID   string
	timeout   time.Duration
	delivered atomic.Uint64
	exhausted atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func (s *httpRowBinaryStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if ctx != nil && ctx.Err() != nil {
		err := mapError(ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
		s.finish(err)
		return nil, err
	}
	if !s.stream.Next() {
		if err := s.stream.Err(); err != nil {
			mapped := mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
			s.finish(mapped)
			return nil, mapped
		}
		s.exhausted.Store(true)
		s.finish(nil)
		return nil, io.EOF
	}
	row := s.stream.Row()
	schema := s.stream.Columns()
	cols := make([]*ckexec.MemColumn, len(schema))
	for i, col := range schema {
		cols[i] = &ckexec.MemColumn{
			ColInfo: ckexec.ColumnInfo{Name: col.Name, Type: col.Type.Format()},
			Slice:   []any{row[i]},
		}
	}
	s.delivered.Add(1)
	return &ckexec.MemBlock{RowCount: 1, Cols: cols}, nil
}

func (s *httpRowBinaryStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *httpRowBinaryStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *httpRowBinaryStream) Stats() ckexec.QueryStats {
	rr, rb, _, _ := parseSummaryHeader(s.stream.Meta().Headers)
	n := s.delivered.Load()
	return ckexec.QueryStats{Rows: n, ReadRows: rr, ReadBytes: rb, BlocksRead: n}
}

func (s *httpRowBinaryStream) finish(err error) {
	s.closeOnce.Do(func() {
		cerr := s.stream.Close()
		if cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		finalErr := cmp.Or(err, s.closeErr)
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, finalErr)
		s.client.finishOrRecover(s.tr, s.sess, s.queryID, s.timeout, !s.exhausted.Load(), s.cancel, s.release)
	})
}

func (s *httpRowBinaryStream) Close() error {
	s.finish(nil)
	return s.closeErr
}

func (s *httpRowBinaryStream) CloseWithError(err error) error {
	s.finish(err)
	return s.closeErr
}

type httpJSONEachRowStream struct {
	client    *Client
	tr        *httpch.Transport
	sess      sessionMeta
	stream    *httpch.JSONEachRowStream
	ctx       context.Context
	cancel    func()
	release   func()
	obs       *ckexec.Observation
	op        string
	queryID   string
	timeout   time.Duration
	cols      []ckexec.ColumnInfo
	delivered atomic.Uint64
	exhausted atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func (s *httpJSONEachRowStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if ctx != nil && ctx.Err() != nil {
		err := mapError(ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
		s.finish(err)
		return nil, err
	}
	if !s.stream.Next() {
		if err := s.stream.Err(); err != nil {
			mapped := mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
			s.finish(mapped)
			return nil, mapped
		}
		s.exhausted.Store(true)
		s.finish(nil)
		return nil, io.EOF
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
		cols[i] = &ckexec.MemColumn{
			ColInfo: ci,
			Slice:   []any{cell},
		}
	}
	s.delivered.Add(1)
	return &ckexec.MemBlock{RowCount: 1, Cols: cols}, nil
}

func (s *httpJSONEachRowStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *httpJSONEachRowStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *httpJSONEachRowStream) Stats() ckexec.QueryStats {
	rr, rb, _, _ := parseSummaryHeader(s.stream.Meta().Headers)
	n := s.delivered.Load()
	return ckexec.QueryStats{Rows: n, ReadRows: rr, ReadBytes: rb, BlocksRead: n}
}

func (s *httpJSONEachRowStream) finish(err error) {
	s.closeOnce.Do(func() {
		cerr := s.stream.Close()
		if cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		finalErr := cmp.Or(err, s.closeErr)
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, finalErr)
		s.client.finishOrRecover(s.tr, s.sess, s.queryID, s.timeout, !s.exhausted.Load(), s.cancel, s.release)
	})
}

func (s *httpJSONEachRowStream) Close() error {
	s.finish(nil)
	return s.closeErr
}

func (s *httpJSONEachRowStream) CloseWithError(err error) error {
	s.finish(err)
	return s.closeErr
}

func orderedJSONObject(raw jsontext.Value) (map[string]jsontext.Value, []ckexec.ColumnInfo, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, nil, err
	}
	if tok.Kind() != '{' {
		return nil, nil, errors.New("expected JSON object")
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
		obj[key] = bytes.Clone(val)
		cols = append(cols, ckexec.ColumnInfo{Name: key})
	}
	_, err = dec.ReadToken()
	return obj, cols, err
}

func decodeJSONResult(res *httpch.JSONResult) (ckexec.ColumnBlock, ckexec.ColumnBlock, ckexec.ColumnBlock, ckexec.QueryStats, error) {
	colInfos := make([]ckexec.ColumnInfo, 0, len(res.Meta))
	for _, m := range res.Meta {
		colInfos = append(colInfos, ckexec.ColumnInfo{Name: m.Name, Type: m.Type})
	}
	if len(colInfos) == 0 && len(res.Data) > 0 {
		for _, k := range slices.Sorted(maps.Keys(res.Data[0])) {
			colInfos = append(colInfos, ckexec.ColumnInfo{Name: k})
		}
	}
	decodeRows := func(location string, rows []map[string]jsontext.Value) (ckexec.ColumnBlock, error) {
		if len(colInfos) == 0 {
			return &ckexec.MemBlock{RowCount: len(rows)}, nil
		}
		nativeCols := make([]nativeblock.NamedColumn, len(colInfos))
		allTyped := true
		for i, ci := range colInfos {
			if ci.Type == "" {
				allTyped = false
				break
			}
			nc, err := nativeblock.InferColumn(ci.Type)
			if err != nil {
				allTyped = false
				break
			}
			nativeCols[i] = nativeblock.NamedColumn{Name: ci.Name, Column: nc}
		}
		if allTyped {
			for i, nc := range nativeCols {
				for rIdx, row := range rows {
					raw, ok := row[nc.Name]
					var err error
					if !ok || len(raw) == 0 {
						err = nativeblock.AppendZero(nc.Column)
					} else {
						err = nativeblock.AppendJSON(nc.Column, raw)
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

	primary, err := decodeRows("", res.Data)
	if err != nil {
		return nil, nil, nil, ckexec.QueryStats{}, err
	}
	var totals ckexec.ColumnBlock
	if res.Totals != nil && res.Totals.Kind() != 'n' {
		var totMap map[string]jsontext.Value
		if err := jsonv2.Unmarshal(res.Totals, &totMap); err != nil {
			return nil, nil, nil, ckexec.QueryStats{}, ckexec.NewDecodeError("totals", "", "JSON", -1, nil, err)
		}
		if len(totMap) > 0 {
			totals, err = decodeRows("totals", []map[string]jsontext.Value{totMap})
			if err != nil {
				return nil, nil, nil, ckexec.QueryStats{}, err
			}
		}
	}
	var extremes ckexec.ColumnBlock
	if res.Extremes != nil && res.Extremes.Kind() != 'n' {
		var ext struct {
			Min map[string]jsontext.Value
			Max map[string]jsontext.Value
		}
		if err := jsonv2.Unmarshal(res.Extremes, &ext, jsonv2.MatchCaseInsensitiveNames(true)); err != nil {
			return nil, nil, nil, ckexec.QueryStats{}, ckexec.NewDecodeError("extremes", "", "JSON", -1, nil, err)
		}
		var extRows []map[string]jsontext.Value
		if len(ext.Min) > 0 {
			extRows = append(extRows, ext.Min)
		}
		if len(ext.Max) > 0 {
			extRows = append(extRows, ext.Max)
		}
		if len(extRows) > 0 {
			extremes, err = decodeRows("extremes", extRows)
			if err != nil {
				return nil, nil, nil, ckexec.QueryStats{}, err
			}
		}
	}
	stats := ckexec.QueryStats{
		Rows:       uint64(max(res.Rows, 0)),
		BlocksRead: 1,
	}
	if res.RowsBeforeLimitAtLeast != nil && *res.RowsBeforeLimitAtLeast >= 0 {
		stats.RowsBeforeLimitAtLeast = uint64(*res.RowsBeforeLimitAtLeast)
		stats.HasRowsBeforeLimit = true
	}
	if res.Statistics != nil {
		stats.Elapsed = time.Duration(res.Statistics.Elapsed * float64(time.Second))
		stats.ReadRows = res.Statistics.RowsRead
		stats.ReadBytes = res.Statistics.BytesRead
	}
	return primary, totals, extremes, stats, nil
}

type staticBlockStream struct {
	blk       ckexec.ColumnBlock
	totals    ckexec.ColumnBlock
	extremes  ckexec.ColumnBlock
	stats     ckexec.QueryStats
	obs       *ckexec.Observation
	delivered uint64
	sent      bool
	closeOnce sync.Once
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
func (s *staticBlockStream) Stats() ckexec.QueryStats { return s.stats }
func (s *staticBlockStream) finish(err error) {
	s.closeOnce.Do(func() {
		s.obs.Finish(s.delivered, s.stats.ReadBytes, true, s.stats, err)
	})
}
func (s *staticBlockStream) Close() error {
	s.finish(nil)
	return nil
}
func (s *staticBlockStream) CloseWithError(err error) error {
	s.finish(err)
	return nil
}

func (c *Client) execPlanOn(
	ctx context.Context,
	tr *httpch.Transport,
	sess sessionMeta,
	endpoint string,
	plan query.CompiledPlan,
	opts ...ckexec.ExecOption,
) (ckexec.ExecSummary, error) {
	if ctx == nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	op := sqllex.ClassifyOperation(plan.Statement)
	if err := ctx.Err(); err != nil {
		return ckexec.ExecSummary{}, mapError(ctx, op, execCfg.QueryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}

	req, queryID, err := c.buildQueryRequest(ctx, plan, sess, execCfg)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}

	release, err := c.acquireSessionSlot(ctx, sess.id)
	if err != nil {
		return ckexec.ExecSummary{}, mapError(ctx, op, queryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	defer release()

	opCtx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	defer cancel()

	host, port := endpointHostPort(endpoint)
	opCtx, obs := ckexec.Observe(opCtx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      op,
			Transport:      "http",
			Mode:           "exec",
			QueryID:        queryID,
			SessionID:      sess.id,
			Database:       c.cfg.Database,
			ServerAddress:  host,
			ServerPort:     port,
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(opCtx); ok {
		req.TraceContext = httpch.TraceContext{TraceParent: trace.Traceparent(), TraceState: trace.Tracestate()}
	}

	res, err := tr.Command(c.zstdContext(opCtx), httpch.CommandRequest{QueryRequest: req})
	if err != nil {
		mapped := mapError(opCtx, op, queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
		obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return ckexec.ExecSummary{QueryID: queryID}, mapped
	}
	rr, rb, wr, wb := parseSummaryHeader(res.Meta.Headers)
	stats := ckexec.QueryStats{ReadRows: rr, ReadBytes: rb}
	obs.Finish(wr, wb, false, stats, nil)
	return ckexec.ExecSummary{
		QueryID:      queryID,
		WrittenRows:  wr,
		WrittenBytes: wb,
		Stats:        stats,
		HTTPStatus:   res.Meta.HTTPStatus,
	}, nil
}

type blockPush struct {
	blk *nativeblock.Block
	ack chan error
}

func (c *Client) openInsertOn(
	ctx context.Context,
	tr *httpch.Transport,
	sess sessionMeta,
	endpoint string,
	spec query.InsertSpec,
	opts ...ckexec.ExecOption,
) (ckexec.ColumnSliceSink, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, "INSERT", execCfg.QueryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	staging, err := nbconv.BuildInsertBlock(spec)
	if err != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}

	plan := query.CompiledPlan{
		Statement:    spec.Statement,
		UserSettings: spec.Settings,
	}
	qReq, queryID, err := c.buildQueryRequest(ctx, plan, sess, execCfg)
	if err != nil {
		return nil, err
	}

	release, err := c.acquireSessionSlot(ctx, sess.id)
	if err != nil {
		return nil, mapError(ctx, "INSERT", queryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}

	opCtx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	host, port := endpointHostPort(endpoint)
	opCtx, obs := ckexec.Observe(opCtx, c.plugins, spec.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      "INSERT",
			Transport:      "http",
			Mode:           "batch",
			QueryID:        queryID,
			SessionID:      sess.id,
			Database:       cmp.Or(spec.Database, c.cfg.Database),
			Table:          spec.Table,
			ServerAddress:  host,
			ServerPort:     port,
			Format:         "Native",
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(opCtx); ok {
		qReq.TraceContext = httpch.TraceContext{TraceParent: trace.Traceparent(), TraceState: trace.Tracestate()}
	}

	pushCh := make(chan blockPush)
	resCh := make(chan error, 1)
	uploadCtx := c.zstdContext(opCtx)
	sink := &httpInsertSink{
		client:  c,
		tr:      tr,
		sess:    sess,
		ctx:     opCtx,
		cancel:  cancel,
		release: release,
		obs:     obs,
		queryID: queryID,
		timeout: timeout,
		staging: staging,
		pushCh:  pushCh,
		resCh:   resCh,
	}

	go func() {
		defer close(resCh)
		err := tr.InsertNativeStream(uploadCtx, httpch.InsertRequest{QueryRequest: qReq}, func(pctx context.Context, emit func(*nativeblock.Block) error) error {
			for {
				if sink.aborted.Load() || pctx.Err() != nil {
					return cmp.Or(pctx.Err(), context.Canceled)
				}
				select {
				case <-pctx.Done():
					return pctx.Err()
				case req, ok := <-pushCh:
					if sink.aborted.Load() || pctx.Err() != nil {
						if ok {
							err := cmp.Or(pctx.Err(), context.Canceled)
							req.ack <- err
							return err
						}
						return cmp.Or(pctx.Err(), context.Canceled)
					}
					if !ok {
						return nil
					}
					emitErr := emit(req.blk)
					req.ack <- emitErr
					if emitErr != nil {
						return emitErr
					}
					if sink.aborted.Load() || pctx.Err() != nil {
						return cmp.Or(pctx.Err(), context.Canceled)
					}
				}
			}
		})
		resCh <- err
	}()

	return sink, nil
}

type httpInsertSink struct {
	client     *Client
	tr         *httpch.Transport
	sess       sessionMeta
	ctx        context.Context
	cancel     func()
	release    func()
	obs        *ckexec.Observation
	queryID    string
	timeout    time.Duration
	staging    *nativeblock.Block
	pushCh     chan blockPush
	resCh      chan error
	rowsSent   uint64
	mu         sync.Mutex
	closedPush bool
	aborted    atomic.Bool
	done       bool
}

func (s *httpInsertSink) column(idx int) (nativeblock.Column, error) {
	if idx < 0 || idx >= len(s.staging.Columns) {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("column index %d out of range", idx), nil)
	}
	return s.staging.Columns[idx].Column, nil
}

func (s *httpInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	col, err := s.column(colIdx)
	if err != nil {
		return err
	}
	if err := nbconv.AppendSlice(col, slice); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *httpInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	col, err := s.column(colIdx)
	if err != nil {
		return err
	}
	if err := nbconv.AppendTicks(col, ticks); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *httpInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	col, err := s.column(colIdx)
	if err != nil {
		return err
	}
	if err := nbconv.AppendBytes(col, data, offsets); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *httpInsertSink) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = s.ctx
	}
	if len(s.staging.Columns) == 0 {
		return nil
	}
	rows := s.staging.Columns[0].Column.Rows()
	if rows == 0 {
		return nil
	}
	s.staging.Rows = rows
	if err := s.staging.Validate(); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}

	ack := make(chan error, 1)
	select {
	case s.pushCh <- blockPush{blk: s.staging, ack: ack}:
	case err := <-s.resCh:
		mapped := mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.finalize(mapped, false)
		return mapped
	case <-ctx.Done():
		_ = s.Abort(ctx)
		return mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
	}

	select {
	case err := <-ack:
		if err != nil {
			mapped := mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
			s.finalize(mapped, false)
			return mapped
		}
		s.rowsSent += uint64(rows)
		s.Reset()
		return nil
	case <-ctx.Done():
		_ = s.Abort(ctx)
		return mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, ctx.Err())
	}
}

func (s *httpInsertSink) Reset() {
	for _, c := range s.staging.Columns {
		c.Column.Reset()
	}
	s.staging.Rows = 0
}

func (s *httpInsertSink) closePush() {
	s.mu.Lock()
	if !s.closedPush {
		s.closedPush = true
		close(s.pushCh)
	}
	s.mu.Unlock()
}

func (s *httpInsertSink) Commit(ctx context.Context) error {
	if ctx == nil {
		ctx = s.ctx
	}
	if len(s.staging.Columns) > 0 && s.staging.Columns[0].Column.Rows() > 0 {
		if err := s.Flush(ctx); err != nil {
			return err
		}
	}
	s.closePush()
	var err error
	select {
	case err = <-s.resCh:
	case <-ctx.Done():
		s.cancel()
		err = cmp.Or(<-s.resCh, ctx.Err())
	}
	mapped := mapError(ctx, "INSERT", s.queryID, s.sess.id, s.timeout, ckexec.ExecutionStateUnknown, err)
	s.finalize(mapped, false)
	return mapped
}

func (s *httpInsertSink) Abort(ctx context.Context) error {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return nil
	}
	s.aborted.Store(true)
	s.mu.Unlock()

	s.cancel()
	s.closePush()
	for range s.resCh {
	}
	s.finalize(nil, true)
	return nil
}

func (s *httpInsertSink) Close() error {
	return s.Abort(s.ctx)
}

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
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	return c.insertJSONEachRowStreamOn(ctx, c.tr, sessionMeta{id: c.cfg.SessionID}, singleEndpointStr(c.cfg.Endpoints), spec, r, chunkRows, opts...)
}

func (c *Client) insertJSONEachRowStreamOn(
	ctx context.Context,
	tr *httpch.Transport,
	sess sessionMeta,
	endpoint string,
	spec query.InsertSpec,
	r io.Reader,
	_ int,
	opts ...ckexec.ExecOption,
) error {
	if ctx == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c.ctx.Err() != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	if r == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "nil JSONEachRow reader", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := ctx.Err(); err != nil {
		return mapError(ctx, "INSERT", execCfg.QueryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}

	sqlStmt := sqlscan.StripNativeInsertFormat(spec.Statement)
	plan := query.CompiledPlan{Statement: sqlStmt, UserSettings: spec.Settings}
	qReq, queryID, err := c.buildQueryRequest(ctx, plan, sess, execCfg)
	if err != nil {
		return err
	}

	release, err := c.acquireSessionSlot(ctx, sess.id)
	if err != nil {
		return mapError(ctx, "INSERT", queryID, sess.id, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}

	opCtx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	host, port := endpointHostPort(endpoint)
	opCtx, obs := ckexec.Observe(opCtx, c.plugins, sqlStmt, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      "INSERT",
			Transport:      "http",
			Mode:           "stream",
			QueryID:        queryID,
			SessionID:      sess.id,
			Database:       cmp.Or(spec.Database, c.cfg.Database),
			Table:          spec.Table,
			ServerAddress:  host,
			ServerPort:     port,
			Format:         "JSONEachRow",
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(opCtx); ok {
		qReq.TraceContext = httpch.TraceContext{TraceParent: trace.Traceparent(), TraceState: trace.Tracestate()}
	}

	var rowsWritten uint64
	var bytesWritten uint64
	reader := bufio.NewReaderSize(r, 64<<10)
	err = tr.InsertJSONEachRowStream(
		c.zstdContext(opCtx),
		httpch.InsertRequest{QueryRequest: qReq},
		func(pctx context.Context, emit func([]byte) error) error {
			rowIdx := 0
			for {
				if err := pctx.Err(); err != nil {
					return err
				}
				line, readErr := reader.ReadBytes('\n')
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					v := jsontext.Value(trimmed)
					if v.Kind() != '{' || !v.IsValid() {
						return ckexec.NewDecodeError("", "", "JSONEachRow", rowIdx, nil, errors.New("expected JSON object"))
					}
					if err := emit(trimmed); err != nil {
						return err
					}
					rowsWritten++
					bytesWritten += uint64(len(trimmed)) + 1
					rowIdx++
				}
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				if readErr != nil {
					return readErr
				}
			}
		},
	)
	var mapped error
	if de, ok := ckexec.AsDecodeError(err); ok {
		mapped = de
	} else {
		mapped = mapError(opCtx, "INSERT", queryID, sess.id, timeout, ckexec.ExecutionStateUnknown, err)
	}
	obs.Finish(rowsWritten, bytesWritten, true, ckexec.QueryStats{Rows: rowsWritten}, mapped)
	c.finishOrRecover(tr, sess, queryID, timeout, mapped != nil && sess.id != "", cancel, release)
	return mapped
}
