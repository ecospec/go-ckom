package native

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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/nbconv"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/tcp"
	"github.com/ecospec/go-ckom/query"
)

type opSetup struct {
	ctx         context.Context
	cancel      func()
	timeout     time.Duration
	op, queryID string
	execCfg     ckexec.ExecConfig
	req         tcp.QueryRequest
	obs         *ckexec.Observation
}

func (c *Client) prepareOp(
	ctx context.Context, op, mode, format, db, table, sessionID, addr string,
	extraSettings []query.SettingKV, plan query.CompiledPlan, opts ...ckexec.ExecOption,
) (opSetup, error) {
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := c.checkReady(ctx, op, execCfg.QueryID, sessionID, execCfg.Timeout); err != nil {
		return opSetup{}, err
	}
	req, queryID, err := c.buildQueryRequest(ctx, plan, extraSettings, execCfg)
	if err != nil {
		return opSetup{}, err
	}
	host, port := splitHostPortInt(addr)
	ctx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	ctx, obs := ckexec.Observe(ctx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation: op, Transport: "native", Mode: mode, QueryID: queryID, SessionID: sessionID,
			Database: cmp.Or(db, c.cfg.Database), Table: table,
			ServerAddress: host, ServerPort: port, Format: format, RequestTimeout: timeout,
		}
	})
	if tc := traceFromCtx(ctx); tc.TraceID != [16]byte{} || tc.SpanID != [8]byte{} {
		req.Info.Trace = tc
	}
	return opSetup{ctx: ctx, cancel: cancel, timeout: timeout, op: op, queryID: queryID, execCfg: execCfg, req: req, obs: obs}, nil
}

func wireProgress(
	req *tcp.QueryRequest, execCfg ckexec.ExecConfig, statsMu *sync.Mutex, stats *ckexec.QueryStats,
	writtenRows, writtenBytes *uint64, trackProfile, withExtras bool,
) {
	req.OnProgress = func(p tcp.Progress) {
		statsMu.Lock()
		stats.ReadRows += p.Rows
		stats.ReadBytes += p.Bytes
		stats.Elapsed += time.Duration(p.ElapsedNs)
		if writtenRows != nil {
			*writtenRows += p.WroteRows
			*writtenBytes += p.WroteBytes
		}
		statsMu.Unlock()
		if execCfg.OnProgress != nil {
			execCfg.OnProgress(ckexec.Progress{
				Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows,
				WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: time.Duration(p.ElapsedNs),
			})
		}
	}
	if trackProfile || execCfg.OnProfileInfo != nil {
		req.OnProfileInfo = func(p tcp.ProfileInfo) {
			if trackProfile {
				statsMu.Lock()
				stats.Rows, stats.RowsBeforeLimitAtLeast, stats.HasRowsBeforeLimit = p.Rows, p.RowsBeforeLimit, p.CalculatedRowsBeforeLimit
				statsMu.Unlock()
			}
			if execCfg.OnProfileInfo != nil {
				execCfg.OnProfileInfo(ckexec.ProfileInfo{
					Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes, AppliedLimit: p.AppliedLimit,
					RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit,
				})
			}
		}
	}
	if withExtras && execCfg.OnProfileEvents != nil {
		req.OnProfileEvents = func(b *nativeblock.Block) { execCfg.OnProfileEvents(nbconv.WrapBlock(b)) }
	}
	if withExtras && execCfg.OnLogs != nil {
		req.OnLogs = func(b *nativeblock.Block) { execCfg.OnLogs(nbconv.WrapBlock(b)) }
	}
}

func (c *Client) queryBlocksOn(
	ctx context.Context, tr *tcp.Client, sessionID, addr string,
	extraSettings []query.SettingKV, plan query.CompiledPlan, opts ...ckexec.ExecOption,
) (ckexec.BlockStream, error) {
	s, err := c.prepareOp(ctx, sqllex.ClassifyOperation(plan.Statement), "query", "Native", "", "", sessionID, addr, extraSettings, plan, opts...)
	if err != nil {
		return nil, err
	}
	var statsMu sync.Mutex
	var stats ckexec.QueryStats
	wireProgress(&s.req, s.execCfg, &statsMu, &stats, nil, nil, true, true)
	rows, err := tr.QueryRows(s.ctx, s.req)
	if err != nil {
		mapped := mapError(s.ctx, s.op, s.queryID, sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.cancel()
		s.obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return nil, mapped
	}
	return &nativeBlockStream{
		ctx: s.ctx, cancel: s.cancel, rows: rows, obs: s.obs, op: s.op,
		queryID: s.queryID, sessID: sessionID, timeout: s.timeout, statsMu: &statsMu, stats: &stats,
	}, nil
}

type nativeBlockStream struct {
	ctx                 context.Context
	cancel, onClose     func()
	rows                *tcp.Rows
	obs                 *ckexec.Observation
	op, queryID, sessID string
	timeout             time.Duration
	statsMu             *sync.Mutex
	stats               *ckexec.QueryStats
	delivered, blocks   atomic.Uint64
	closeOnce           sync.Once
	closeErr            error
}

func (s *nativeBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	ctx = cmp.Or(ctx, s.ctx)
	for {
		if !s.rows.Next(ctx) {
			if err := s.rows.Err(); err != nil {
				mapped := mapError(ctx, s.op, s.queryID, s.sessID, s.timeout, ckexec.ExecutionStateUnknown, err)
				s.finish(mapped)
				return nil, mapped
			}
			s.finish(nil)
			return nil, io.EOF
		}
		if blk := s.rows.Block(); blk != nil && blk.Rows > 0 {
			s.blocks.Add(1)
			s.delivered.Add(uint64(blk.Rows))
			return nbconv.WrapBlock(blk), nil
		}
	}
}

func wrapNonEmpty(b *nativeblock.Block) (ckexec.ColumnBlock, bool) {
	if b == nil || b.Rows == 0 {
		return nil, false
	}
	return nbconv.WrapBlock(b), true
}

func (s *nativeBlockStream) Totals() (ckexec.ColumnBlock, bool) { return wrapNonEmpty(s.rows.Totals()) }
func (s *nativeBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	return wrapNonEmpty(s.rows.Extremes())
}

func (s *nativeBlockStream) Stats() ckexec.QueryStats {
	s.statsMu.Lock()
	st := *s.stats
	s.statsMu.Unlock()
	st.BlocksRead = s.blocks.Load()
	st.Rows = cmp.Or(st.Rows, s.delivered.Load())
	return st
}

func (s *nativeBlockStream) finish(err error) {
	s.closeOnce.Do(func() {
		if cerr := s.rows.Close(); cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sessID, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, cmp.Or(err, s.closeErr))
		s.cancel()
		if s.onClose != nil {
			s.onClose()
		}
	})
}

func (s *nativeBlockStream) Close() error                   { s.finish(nil); return s.closeErr }
func (s *nativeBlockStream) CloseWithError(err error) error { s.finish(err); return s.closeErr }

func (c *Client) execPlanOn(
	ctx context.Context, tr *tcp.Client, sessionID, addr string,
	extraSettings []query.SettingKV, plan query.CompiledPlan, opts ...ckexec.ExecOption,
) (ckexec.ExecSummary, error) {
	s, err := c.prepareOp(ctx, sqllex.ClassifyOperation(plan.Statement), "exec", "", "", "", sessionID, addr, extraSettings, plan, opts...)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer s.cancel()
	var statsMu sync.Mutex
	var stats ckexec.QueryStats
	var writtenRows, writtenBytes uint64
	wireProgress(&s.req, s.execCfg, &statsMu, &stats, &writtenRows, &writtenBytes, false, false)

	err = tr.Exec(s.ctx, s.req)
	sum := ckexec.ExecSummary{QueryID: s.queryID, WrittenRows: writtenRows, WrittenBytes: writtenBytes, Stats: stats}
	if err != nil {
		mapped := mapError(s.ctx, s.op, s.queryID, sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.obs.Finish(writtenRows, writtenBytes, false, stats, mapped)
		return sum, mapped
	}
	s.obs.Finish(writtenRows, writtenBytes, false, stats, nil)
	return sum, nil
}

func (c *Client) openInsertOn(
	ctx context.Context, tr *tcp.Client, sessionID, addr string,
	extraSettings []query.SettingKV, spec query.InsertSpec, opts ...ckexec.ExecOption,
) (ckexec.ColumnSliceSink, error) {
	plan := query.CompiledPlan{Statement: spec.Statement, UserSettings: spec.Settings}
	s, err := c.prepareOp(ctx, "INSERT", "batch", "Native", spec.Database, spec.Table, sessionID, addr, extraSettings, plan, opts...)
	if err != nil {
		return nil, err
	}
	batch, err := tr.PrepareBatch(s.ctx, s.req)
	if err != nil {
		mapped := mapError(s.ctx, "INSERT", s.queryID, sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.cancel()
		s.obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return nil, mapped
	}
	return &nativeInsertSink{
		ctx: s.ctx, cancel: s.cancel, batch: batch, obs: s.obs,
		queryID: s.queryID, sessID: sessionID, timeout: s.timeout,
	}, nil
}

type nativeInsertSink struct {
	ctx             context.Context
	cancel, onClose func()
	batch           *tcp.Batch
	obs             *ckexec.Observation
	queryID, sessID string
	timeout         time.Duration
	rowsSent        uint64
	done            bool
	mu              sync.Mutex
}

func (s *nativeInsertSink) appendCol(colIdx int, fn func(nativeblock.Column) error) error {
	col := s.batch.Column(colIdx)
	if col == nil {
		return valErr(fmt.Sprintf("column index %d out of range", colIdx), nil)
	}
	if err := fn(col); err != nil {
		return valErr(err.Error(), err)
	}
	return nil
}

func (s *nativeInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendSlice(c, slice) })
}
func (s *nativeInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendTicks(c, ticks) })
}
func (s *nativeInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	return s.appendCol(colIdx, func(c nativeblock.Column) error { return nbconv.AppendBytes(c, data, offsets) })
}

func (s *nativeInsertSink) pendingRows() uint64 {
	if col := s.batch.Column(0); col != nil {
		return uint64(col.Rows())
	}
	return 0
}

func (s *nativeInsertSink) mapErr(ctx context.Context, err error) error {
	return mapError(ctx, "INSERT", s.queryID, s.sessID, s.timeout, ckexec.ExecutionStateUnknown, err)
}

func (s *nativeInsertSink) Flush(ctx context.Context) error {
	ctx, rows := cmp.Or(ctx, s.ctx), s.pendingRows()
	if err := s.batch.Flush(ctx); err != nil {
		mapped := s.mapErr(ctx, err)
		s.finish(mapped)
		return mapped
	}
	s.rowsSent += rows
	return nil
}

func (s *nativeInsertSink) Reset() {
	for _, col := range s.batch.Columns() {
		col.Column.Reset()
	}
}

func (s *nativeInsertSink) Commit(ctx context.Context) error {
	ctx, rows := cmp.Or(ctx, s.ctx), s.pendingRows()
	if err := s.batch.Send(ctx); err != nil {
		mapped := s.mapErr(ctx, err)
		s.finish(mapped)
		return mapped
	}
	s.rowsSent += rows
	s.finish(nil)
	return nil
}

func (s *nativeInsertSink) Abort(ctx context.Context) error {
	mapped := s.mapErr(ctx, s.batch.Abort())
	s.finish(mapped)
	return mapped
}

func (s *nativeInsertSink) Close() error {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done {
		return nil
	}
	return s.Abort(s.ctx)
}

func (s *nativeInsertSink) finish(err error) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.mu.Unlock()
	s.obs.Finish(s.rowsSent, 0, true, ckexec.QueryStats{Rows: s.rowsSent}, err)
	s.cancel()
	if s.onClose != nil {
		s.onClose()
	}
}

// InsertJSONEachRowStream streams newline-delimited JSON objects from r into ClickHouse
// over Native TCP in bounded chunks (never buffering the entire stream via io.ReadAll).
func (c *Client) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ckexec.ExecOption) error {
	if c == nil {
		return valErr("native client is closed", nil)
	}
	return c.insertJSONEachRowStreamWith(ctx, c.OpenInsert, spec, r, chunkRows, opts...)
}

func subsetInsertSpec(spec query.InsertSpec, present []bool, presentCount int) (query.InsertSpec, error) {
	if len(spec.Columns) == 0 || presentCount == 0 || presentCount == len(spec.Columns) {
		return spec, nil
	}
	subCols := make([]query.InsertColSpec, 0, presentCount)
	quoted := make([]string, 0, presentCount)
	for i, c := range spec.Columns {
		if present[i] {
			qCol, err := sqllex.QuoteBacktick(c.Name)
			if err != nil {
				return query.InsertSpec{}, err
			}
			c.Index = len(subCols)
			subCols, quoted = append(subCols, c), append(quoted, qCol)
		}
	}
	var head string
	if prefix, _, ok := strings.Cut(spec.Statement, " ("); ok && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(prefix)), "INSERT ") {
		head = prefix
	} else if spec.Table != "" {
		qTbl, err := sqllex.QuoteBacktick(spec.Table)
		if err != nil {
			return query.InsertSpec{}, err
		}
		if spec.Database != "" {
			qDB, err := sqllex.QuoteBacktick(spec.Database)
			if err != nil {
				return query.InsertSpec{}, err
			}
			qTbl = qDB + "." + qTbl
		}
		head = "INSERT INTO " + qTbl
	} else {
		return spec, nil
	}
	spec.Statement, spec.Columns = head+" ("+strings.Join(quoted, ", ")+") FORMAT Native", subCols
	return spec, nil
}

func (c *Client) insertJSONEachRowStreamWith(
	ctx context.Context,
	open func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error),
	spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ckexec.ExecOption,
) error {
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := c.checkReady(ctx, "INSERT", execCfg.QueryID, "", execCfg.Timeout); err != nil {
		return err
	}
	if r == nil {
		return valErr("nil JSONEachRow reader", nil)
	}
	if chunkRows <= 0 {
		chunkRows = 4096
	}

	var (
		sink            ckexec.ColumnSliceSink
		ns              *nativeInsertSink
		cols            []nativeblock.NamedColumn
		activeSig       string
		buffered, rowID int
	)
	defer func() {
		if sink != nil {
			_ = sink.Close()
		}
	}()

	fail := func(err error, observePreOpen bool) error {
		if ns != nil {
			_ = ns.batch.Abort()
			ns.finish(err)
			return err
		}
		if observePreOpen && len(c.plugins) > 0 {
			_, obs := ckexec.Observe(ctx, c.plugins, spec.Statement, func() ckexec.QueryStartEvent {
				return ckexec.QueryStartEvent{
					Operation: "INSERT", Transport: "native", Mode: "batch", QueryID: execCfg.QueryID,
					Database: cmp.Or(spec.Database, c.cfg.Database), Table: spec.Table, Format: "Native",
				}
			})
			obs.Finish(0, 0, true, ckexec.QueryStats{}, err)
		}
		return err
	}
	failCtx := func(err error, observePreOpen bool) error {
		if ns != nil {
			return fail(ns.mapErr(ctx, err), false)
		}
		return fail(mapError(ctx, "INSERT", execCfg.QueryID, "", execCfg.Timeout, ckexec.ExecutionStateNotSent, err), observePreOpen)
	}

	openSink := func(s query.InsertSpec, sig string) error {
		opened, err := open(ctx, s, opts...)
		if err != nil {
			return err
		}
		sink, ns, activeSig = opened, opened.(*nativeInsertSink), sig
		cols = ns.batch.Columns()
		return nil
	}
	if len(spec.Columns) == 0 {
		if err := openSink(spec, ""); err != nil {
			return err
		}
	}

	reader := bufio.NewReaderSize(r, 64<<10)
	present, sigBuf := make([]bool, len(spec.Columns)), make([]byte, len(spec.Columns))
	for {
		if err := ctx.Err(); err != nil {
			return failCtx(err, true)
		}
		line, readErr := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var obj map[string]jsontext.Value
			if err := jsonv2.Unmarshal(trimmed, &obj); err != nil || obj == nil {
				return fail(ckexec.NewDecodeError("", "", "JSONEachRow", rowID, nil, cmp.Or(err, errors.New("expected JSON object"))), true)
			}
			sig, presentCount := "", 0
			for i, cs := range spec.Columns {
				_, exists := obj[cs.Name]
				present[i] = exists
				if exists {
					sigBuf[i], presentCount = '1', presentCount+1
				} else {
					sigBuf[i] = '0'
				}
			}
			if presentCount > 0 && presentCount < len(spec.Columns) {
				sig = string(sigBuf)
			}
			if sink == nil || sig != activeSig {
				if sink != nil {
					if err := sink.Commit(ctx); err != nil {
						return err
					}
					sink, ns, buffered = nil, nil, 0
				}
				batchSpec, err := subsetInsertSpec(spec, present, presentCount)
				if err != nil {
					return valErr(err.Error(), err)
				}
				if err := openSink(batchSpec, sig); err != nil {
					return err
				}
			}
			startRows := 0
			if len(cols) > 0 {
				startRows = cols[0].Column.Rows()
			}
			for _, nc := range cols {
				raw, exists := obj[nc.Name]
				var appendErr error
				if !exists {
					appendErr = nativeblock.AppendZero(nc.Column)
				} else {
					appendErr = nativeblock.AppendJSON(nc.Column, raw)
				}
				if appendErr != nil {
					for _, col := range cols {
						nativeblock.Truncate(col.Column, startRows)
					}
					return fail(ckexec.NewDecodeError("", nc.Name, nc.Column.Type(), rowID, string(raw), appendErr), false)
				}
			}
			buffered, rowID = buffered+1, rowID+1
			if buffered >= chunkRows {
				if err := sink.Flush(ctx); err != nil {
					return err
				}
				buffered = 0
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return failCtx(readErr, false)
		}
	}
	if sink == nil {
		return nil
	}
	err := sink.Commit(ctx)
	sink = nil
	return err
}
