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

func (c *Client) queryBlocksOn(
	ctx context.Context,
	tr *tcp.Client,
	sessionID string,
	addr string,
	extraSettings []query.SettingKV,
	plan query.CompiledPlan,
	opts ...ckexec.ExecOption,
) (ckexec.BlockStream, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, sqllex.ClassifyOperation(plan.Statement), execCfg.QueryID, sessionID, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	op := sqllex.ClassifyOperation(plan.Statement)
	host, port := splitHostPortInt(addr)

	req, queryID, err := c.buildQueryRequest(ctx, plan, extraSettings, execCfg)
	if err != nil {
		return nil, err
	}

	ctx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	ctx, obs := ckexec.Observe(ctx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      op,
			Transport:      "native",
			Mode:           "query",
			QueryID:        queryID,
			SessionID:      sessionID,
			Database:       c.cfg.Database,
			ServerAddress:  host,
			ServerPort:     port,
			Format:         "Native",
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(ctx); ok {
		req.Info.Trace = tcp.TraceContext{
			TraceID:    trace.TraceID,
			SpanID:     trace.SpanID,
			TraceFlags: trace.TraceFlags,
			TraceState: trace.TraceState,
		}
	}

	var statsMu sync.Mutex
	var stats ckexec.QueryStats
	req.OnProgress = func(p tcp.Progress) {
		statsMu.Lock()
		stats.ReadRows += p.Rows
		stats.ReadBytes += p.Bytes
		stats.Elapsed += time.Duration(p.ElapsedNs)
		statsMu.Unlock()
		if execCfg.OnProgress != nil {
			execCfg.OnProgress(ckexec.Progress{
				Rows:       p.Rows,
				Bytes:      p.Bytes,
				TotalRows:  p.TotalRows,
				WroteRows:  p.WroteRows,
				WroteBytes: p.WroteBytes,
				Elapsed:    time.Duration(p.ElapsedNs),
			})
		}
	}
	req.OnProfileInfo = func(p tcp.ProfileInfo) {
		statsMu.Lock()
		stats.Rows = p.Rows
		stats.RowsBeforeLimitAtLeast = p.RowsBeforeLimit
		stats.HasRowsBeforeLimit = p.CalculatedRowsBeforeLimit
		statsMu.Unlock()
		if execCfg.OnProfileInfo != nil {
			execCfg.OnProfileInfo(ckexec.ProfileInfo{
				Rows:                      p.Rows,
				Blocks:                    p.Blocks,
				Bytes:                     p.Bytes,
				AppliedLimit:              p.AppliedLimit,
				RowsBeforeLimit:           p.RowsBeforeLimit,
				CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit,
			})
		}
	}
	if execCfg.OnProfileEvents != nil {
		req.OnProfileEvents = func(b *nativeblock.Block) {
			execCfg.OnProfileEvents(nbconv.WrapBlock(b))
		}
	}
	if execCfg.OnLogs != nil {
		req.OnLogs = func(b *nativeblock.Block) {
			execCfg.OnLogs(nbconv.WrapBlock(b))
		}
	}

	rows, err := tr.QueryRows(ctx, req)
	if err != nil {
		mapped := mapError(ctx, op, queryID, sessionID, timeout, ckexec.ExecutionStateUnknown, err)
		cancel()
		obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return nil, mapped
	}

	return &nativeBlockStream{
		ctx:       ctx,
		cancel:    cancel,
		rows:      rows,
		obs:       obs,
		op:        op,
		queryID:   queryID,
		sessionID: sessionID,
		timeout:   timeout,
		statsMu:   &statsMu,
		stats:     &stats,
	}, nil
}

type nativeBlockStream struct {
	ctx       context.Context
	cancel    func()
	rows      *tcp.Rows
	obs       *ckexec.Observation
	op        string
	queryID   string
	sessionID string
	timeout   time.Duration
	statsMu   *sync.Mutex
	stats     *ckexec.QueryStats
	delivered atomic.Uint64
	blocks    atomic.Uint64
	closeOnce sync.Once
	closeErr  error
	onClose   func()
}

func (s *nativeBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if ctx == nil {
		ctx = s.ctx
	}
	for {
		if !s.rows.Next(ctx) {
			err := s.rows.Err()
			if err != nil {
				mapped := mapError(ctx, s.op, s.queryID, s.sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
				s.finish(mapped)
				return nil, mapped
			}
			s.finish(nil)
			return nil, io.EOF
		}
		blk := s.rows.Block()
		if blk == nil || blk.Rows == 0 {
			continue
		}
		s.blocks.Add(1)
		s.delivered.Add(uint64(blk.Rows))
		return nbconv.WrapBlock(blk), nil
	}
}

func (s *nativeBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	tb := s.rows.Totals()
	if tb == nil || tb.Rows == 0 {
		return nil, false
	}
	return nbconv.WrapBlock(tb), true
}

func (s *nativeBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	eb := s.rows.Extremes()
	if eb == nil || eb.Rows == 0 {
		return nil, false
	}
	return nbconv.WrapBlock(eb), true
}

func (s *nativeBlockStream) Stats() ckexec.QueryStats {
	s.statsMu.Lock()
	st := *s.stats
	s.statsMu.Unlock()
	st.BlocksRead = s.blocks.Load()
	if st.Rows == 0 {
		st.Rows = s.delivered.Load()
	}
	return st
}

func (s *nativeBlockStream) finish(err error) {
	s.closeOnce.Do(func() {
		cerr := s.rows.Close()
		if cerr != nil {
			s.closeErr = mapError(s.ctx, s.op, s.queryID, s.sessionID, s.timeout, ckexec.ExecutionStateUnknown, cerr)
		}
		finalErr := cmp.Or(err, s.closeErr)
		st := s.Stats()
		s.obs.Finish(s.delivered.Load(), st.ReadBytes, true, st, finalErr)
		s.cancel()
		if s.onClose != nil {
			s.onClose()
		}
	})
}

func (s *nativeBlockStream) Close() error {
	s.finish(nil)
	return s.closeErr
}

func (s *nativeBlockStream) CloseWithError(err error) error {
	s.finish(err)
	return s.closeErr
}

func (c *Client) execPlanOn(
	ctx context.Context,
	tr *tcp.Client,
	sessionID string,
	addr string,
	extraSettings []query.SettingKV,
	plan query.CompiledPlan,
	opts ...ckexec.ExecOption,
) (ckexec.ExecSummary, error) {
	if ctx == nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	op := sqllex.ClassifyOperation(plan.Statement)
	if err := ctx.Err(); err != nil {
		return ckexec.ExecSummary{}, mapError(ctx, op, execCfg.QueryID, sessionID, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	host, port := splitHostPortInt(addr)

	req, queryID, err := c.buildQueryRequest(ctx, plan, extraSettings, execCfg)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}

	ctx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	defer cancel()

	ctx, obs := ckexec.Observe(ctx, c.plugins, req.SQL, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      op,
			Transport:      "native",
			Mode:           "exec",
			QueryID:        queryID,
			SessionID:      sessionID,
			Database:       c.cfg.Database,
			ServerAddress:  host,
			ServerPort:     port,
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(ctx); ok {
		req.Info.Trace = tcp.TraceContext{
			TraceID:    trace.TraceID,
			SpanID:     trace.SpanID,
			TraceFlags: trace.TraceFlags,
			TraceState: trace.TraceState,
		}
	}

	var statsMu sync.Mutex
	var stats ckexec.QueryStats
	var writtenRows, writtenBytes uint64
	req.OnProgress = func(p tcp.Progress) {
		statsMu.Lock()
		stats.ReadRows += p.Rows
		stats.ReadBytes += p.Bytes
		stats.Elapsed += time.Duration(p.ElapsedNs)
		writtenRows += p.WroteRows
		writtenBytes += p.WroteBytes
		statsMu.Unlock()
		if execCfg.OnProgress != nil {
			execCfg.OnProgress(ckexec.Progress{
				Rows: p.Rows, Bytes: p.Bytes, TotalRows: p.TotalRows,
				WroteRows: p.WroteRows, WroteBytes: p.WroteBytes, Elapsed: time.Duration(p.ElapsedNs),
			})
		}
	}
	if execCfg.OnProfileInfo != nil {
		req.OnProfileInfo = func(p tcp.ProfileInfo) {
			execCfg.OnProfileInfo(ckexec.ProfileInfo{
				Rows: p.Rows, Blocks: p.Blocks, Bytes: p.Bytes,
				AppliedLimit: p.AppliedLimit, RowsBeforeLimit: p.RowsBeforeLimit, CalculatedRowsBeforeLimit: p.CalculatedRowsBeforeLimit,
			})
		}
	}

	err = tr.Exec(ctx, req)
	if err != nil {
		mapped := mapError(ctx, op, queryID, sessionID, timeout, ckexec.ExecutionStateUnknown, err)
		obs.Finish(writtenRows, writtenBytes, false, stats, mapped)
		return ckexec.ExecSummary{QueryID: queryID, WrittenRows: writtenRows, WrittenBytes: writtenBytes, Stats: stats}, mapped
	}
	obs.Finish(writtenRows, writtenBytes, false, stats, nil)
	return ckexec.ExecSummary{
		QueryID:      queryID,
		WrittenRows:  writtenRows,
		WrittenBytes: writtenBytes,
		Stats:        stats,
	}, nil
}

func (c *Client) openInsertOn(
	ctx context.Context,
	tr *tcp.Client,
	sessionID string,
	addr string,
	extraSettings []query.SettingKV,
	spec query.InsertSpec,
	opts ...ckexec.ExecOption,
) (ckexec.ColumnSliceSink, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, "INSERT", execCfg.QueryID, sessionID, execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	host, port := splitHostPortInt(addr)

	plan := query.CompiledPlan{
		Statement:    spec.Statement,
		UserSettings: spec.Settings,
	}
	req, queryID, err := c.buildQueryRequest(ctx, plan, extraSettings, execCfg)
	if err != nil {
		return nil, err
	}

	ctx, cancel, timeout := c.withOpTimeout(ctx, execCfg.Timeout)
	ctx, obs := ckexec.Observe(ctx, c.plugins, spec.Statement, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{
			Operation:      "INSERT",
			Transport:      "native",
			Mode:           "batch",
			QueryID:        queryID,
			SessionID:      sessionID,
			Database:       cmp.Or(spec.Database, c.cfg.Database),
			Table:          spec.Table,
			ServerAddress:  host,
			ServerPort:     port,
			Format:         "Native",
			RequestTimeout: timeout,
		}
	})
	if trace, ok := ckexec.TraceFromContext(ctx); ok {
		req.Info.Trace = tcp.TraceContext{
			TraceID:    trace.TraceID,
			SpanID:     trace.SpanID,
			TraceFlags: trace.TraceFlags,
			TraceState: trace.TraceState,
		}
	}

	batch, err := tr.PrepareBatch(ctx, req)
	if err != nil {
		mapped := mapError(ctx, "INSERT", queryID, sessionID, timeout, ckexec.ExecutionStateUnknown, err)
		cancel()
		obs.Finish(0, 0, false, ckexec.QueryStats{}, mapped)
		return nil, mapped
	}
	return &nativeInsertSink{
		ctx:       ctx,
		cancel:    cancel,
		batch:     batch,
		obs:       obs,
		queryID:   queryID,
		sessionID: sessionID,
		timeout:   timeout,
	}, nil
}

type nativeInsertSink struct {
	ctx       context.Context
	cancel    func()
	batch     *tcp.Batch
	obs       *ckexec.Observation
	queryID   string
	sessionID string
	timeout   time.Duration
	rowsSent  uint64
	done      bool
	mu        sync.Mutex
	onClose   func()
}

func (s *nativeInsertSink) AppendColumnSlice(colIdx int, slice any) error {
	col := s.batch.Column(colIdx)
	if col == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("column index %d out of range", colIdx), nil)
	}
	if err := nbconv.AppendSlice(col, slice); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *nativeInsertSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	col := s.batch.Column(colIdx)
	if col == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("column index %d out of range", colIdx), nil)
	}
	if err := nbconv.AppendTicks(col, ticks); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *nativeInsertSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	col := s.batch.Column(colIdx)
	if col == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, fmt.Sprintf("column index %d out of range", colIdx), nil)
	}
	if err := nbconv.AppendBytes(col, data, offsets); err != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	return nil
}

func (s *nativeInsertSink) Flush(ctx context.Context) error {
	if ctx == nil {
		ctx = s.ctx
	}
	var batchRows uint64
	if col := s.batch.Column(0); col != nil {
		batchRows = uint64(col.Rows())
	}
	if err := s.batch.Flush(ctx); err != nil {
		mapped := mapError(ctx, "INSERT", s.queryID, s.sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.finish(mapped)
		return mapped
	}
	s.rowsSent += batchRows
	return nil
}

func (s *nativeInsertSink) Reset() {
	for _, col := range s.batch.Columns() {
		col.Column.Reset()
	}
}

func (s *nativeInsertSink) Commit(ctx context.Context) error {
	if ctx == nil {
		ctx = s.ctx
	}
	var batchRows uint64
	if col := s.batch.Column(0); col != nil {
		batchRows = uint64(col.Rows())
	}
	err := s.batch.Send(ctx)
	if err != nil {
		mapped := mapError(ctx, "INSERT", s.queryID, s.sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
		s.finish(mapped)
		return mapped
	}
	s.rowsSent += batchRows
	s.finish(nil)
	return nil
}

func (s *nativeInsertSink) Abort(ctx context.Context) error {
	err := s.batch.Abort()
	var mapped error
	if err != nil {
		mapped = mapError(ctx, "INSERT", s.queryID, s.sessionID, s.timeout, ckexec.ExecutionStateUnknown, err)
	}
	s.finish(mapped)
	return mapped
}

func (s *nativeInsertSink) abortWithError(err error) {
	_ = s.batch.Abort()
	s.finish(err)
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
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	return c.insertJSONEachRowStreamWith(ctx, c.OpenInsert, spec, r, chunkRows, opts...)
}

func subsetInsertSpec(spec query.InsertSpec, present []bool, presentCount int) (query.InsertSpec, error) {
	if len(spec.Columns) == 0 || presentCount == 0 || presentCount == len(spec.Columns) {
		return spec, nil
	}
	subCols := make([]query.InsertColSpec, 0, presentCount)
	for i, c := range spec.Columns {
		if present[i] {
			cp := c
			cp.Index = len(subCols)
			subCols = append(subCols, cp)
		}
	}
	var b strings.Builder
	if prefix, _, ok := strings.Cut(spec.Statement, " ("); ok && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(prefix)), "INSERT ") {
		b.WriteString(prefix)
	} else if spec.Table != "" {
		b.WriteString("INSERT INTO ")
		if spec.Database != "" {
			qDB, err := sqllex.QuoteBacktick(spec.Database)
			if err != nil {
				return query.InsertSpec{}, err
			}
			b.WriteString(qDB)
			b.WriteByte('.')
		}
		qTbl, err := sqllex.QuoteBacktick(spec.Table)
		if err != nil {
			return query.InsertSpec{}, err
		}
		b.WriteString(qTbl)
	} else {
		return spec, nil
	}
	b.WriteString(" (")
	for i, c := range subCols {
		if i > 0 {
			b.WriteString(", ")
		}
		qCol, err := sqllex.QuoteBacktick(c.Name)
		if err != nil {
			return query.InsertSpec{}, err
		}
		b.WriteString(qCol)
	}
	b.WriteString(") FORMAT Native")
	return query.InsertSpec{
		Database:     spec.Database,
		Table:        spec.Table,
		Statement:    b.String(),
		Columns:      subCols,
		Settings:     spec.Settings,
		RequiredCaps: spec.RequiredCaps,
	}, nil
}

func (c *Client) insertJSONEachRowStreamWith(
	ctx context.Context,
	open func(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error),
	spec query.InsertSpec,
	r io.Reader,
	chunkRows int,
	opts ...ckexec.ExecOption,
) error {
	if ctx == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	if r == nil {
		return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "nil JSONEachRow reader", nil)
	}
	if err := ctx.Err(); err != nil {
		execCfg := ckexec.ResolveExecOptions(opts...)
		return mapError(ctx, "INSERT", execCfg.QueryID, "", execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
	}
	if chunkRows <= 0 {
		chunkRows = 4096
	}

	var (
		sink      ckexec.ColumnSliceSink
		ns        *nativeInsertSink
		cols      []nativeblock.NamedColumn
		activeSig string
		buffered  int
		rowIdx    int
	)
	defer func() {
		if sink != nil {
			_ = sink.Close()
		}
	}()

	// When InsertSpec has no column metadata, open immediately using the exact SQL.
	if len(spec.Columns) == 0 {
		opened, err := open(ctx, spec, opts...)
		if err != nil {
			return err
		}
		sink = opened
		ns = sink.(*nativeInsertSink)
		cols = ns.batch.Columns()
	}

	reportPreOpenErr := func(err error) {
		if len(c.plugins) == 0 {
			return
		}
		execCfg := ckexec.ResolveExecOptions(opts...)
		_, obs := ckexec.Observe(ctx, c.plugins, spec.Statement, func() ckexec.QueryStartEvent {
			return ckexec.QueryStartEvent{
				Operation: "INSERT",
				Transport: "native",
				Mode:      "batch",
				QueryID:   execCfg.QueryID,
				Database:  cmp.Or(spec.Database, c.cfg.Database),
				Table:     spec.Table,
				Format:    "Native",
			}
		})
		obs.Finish(0, 0, true, ckexec.QueryStats{}, err)
	}

	reader := bufio.NewReaderSize(r, 64<<10)
	var present []bool
	var sigBuf []byte
	if len(spec.Columns) > 0 {
		present = make([]bool, len(spec.Columns))
		sigBuf = make([]byte, len(spec.Columns))
	}

	for {
		if err := ctx.Err(); err != nil {
			if ns != nil {
				mapped := mapError(ctx, "INSERT", ns.queryID, ns.sessionID, ns.timeout, ckexec.ExecutionStateUnknown, err)
				ns.abortWithError(mapped)
				return mapped
			}
			execCfg := ckexec.ResolveExecOptions(opts...)
			mapped := mapError(ctx, "INSERT", execCfg.QueryID, "", execCfg.Timeout, ckexec.ExecutionStateNotSent, err)
			reportPreOpenErr(mapped)
			return mapped
		}
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var obj map[string]jsontext.Value
			if err := jsonv2.Unmarshal(trimmed, &obj); err != nil {
				decErr := ckexec.NewDecodeError("", "", "JSONEachRow", rowIdx, nil, err)
				if ns != nil {
					ns.abortWithError(decErr)
				} else {
					reportPreOpenErr(decErr)
				}
				return decErr
			}
			if obj == nil {
				decErr := ckexec.NewDecodeError("", "", "JSONEachRow", rowIdx, nil, errors.New("expected JSON object"))
				if ns != nil {
					ns.abortWithError(decErr)
				} else {
					reportPreOpenErr(decErr)
				}
				return decErr
			}

			sig := ""
			presentCount := 0
			if len(spec.Columns) > 0 {
				for i, colSpec := range spec.Columns {
					if _, exists := obj[colSpec.Name]; exists {
						present[i] = true
						sigBuf[i] = '1'
						presentCount++
					} else {
						present[i] = false
						sigBuf[i] = '0'
					}
				}
				if presentCount > 0 && presentCount < len(spec.Columns) {
					sig = string(sigBuf)
				}
			}

			if sink == nil || sig != activeSig {
				if sink != nil {
					if err := sink.Commit(ctx); err != nil {
						return err
					}
					sink = nil
					ns = nil
					buffered = 0
				}
				batchSpec, err := subsetInsertSpec(spec, present, presentCount)
				if err != nil {
					return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
				}
				opened, err := open(ctx, batchSpec, opts...)
				if err != nil {
					return err
				}
				sink = opened
				ns = sink.(*nativeInsertSink)
				cols = ns.batch.Columns()
				activeSig = sig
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
					decErr := ckexec.NewDecodeError("", nc.Name, nc.Column.Type(), rowIdx, string(raw), appendErr)
					ns.abortWithError(decErr)
					return decErr
				}
			}
			buffered++
			rowIdx++
			if buffered >= chunkRows {
				if err := sink.Flush(ctx); err != nil {
					return err
				}
				buffered = 0
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if ns != nil {
				mapped := mapError(ctx, "INSERT", ns.queryID, ns.sessionID, ns.timeout, ckexec.ExecutionStateUnknown, readErr)
				ns.abortWithError(mapped)
				return mapped
			}
			execCfg := ckexec.ResolveExecOptions(opts...)
			return mapError(ctx, "INSERT", execCfg.QueryID, "", execCfg.Timeout, ckexec.ExecutionStateNotSent, readErr)
		}
	}
	if sink == nil {
		return nil
	}
	err := sink.Commit(ctx)
	sink = nil
	return err
}
