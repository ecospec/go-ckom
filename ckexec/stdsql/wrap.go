package stdsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

// DBTX is the minimal database/sql execution interface satisfied by *sql.DB, *sql.Conn, and *sql.Tx.
type DBTX interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type txBeginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

var (
	_ DBTX       = (*sql.DB)(nil)
	_ DBTX       = (*sql.Conn)(nil)
	_ DBTX       = (*sql.Tx)(nil)
	_ txBeginner = (*sql.DB)(nil)
	_ txBeginner = (*sql.Conn)(nil)
)

// WrapOption configures a Wrapper returned by Wrap.
type WrapOption func(*Wrapper)

// WithPositional lowers queries using `?` placeholders instead of `{ckp_N:Type}` named args.
func WithPositional() WrapOption {
	return func(w *Wrapper) { w.positional = true }
}

// WithCapabilities overrides the advertised ckexec.DriverCap bitmask on Wrapper.
func WithCapabilities(caps ckexec.DriverCap) WrapOption {
	return func(w *Wrapper) { w.caps = caps; w.capsSet = true }
}

// WithBlockSize sets the maximum number of rows grouped per streamed ColumnBlock (default 1024).
func WithBlockSize(n int) WrapOption {
	return func(w *Wrapper) {
		if n > 0 {
			w.blockSize = n
		}
	}
}

// Wrapper adapts *sql.DB, *sql.Conn, or *sql.Tx to implement ckexec.Executor
// (and ckexec.BatchExecutor when backed by a *sql.DB or *sql.Conn supporting BeginTx).
type Wrapper struct {
	db         DBTX
	positional bool
	caps       ckexec.DriverCap
	capsSet    bool
	blockSize  int
}

var (
	_ ckexec.Executor      = (*Wrapper)(nil)
	_ ckexec.BatchExecutor = (*Wrapper)(nil)
)

// Wrap wraps a *sql.DB, *sql.Conn, or *sql.Tx into a ckexec.Executor.
func Wrap(db DBTX, opts ...WrapOption) *Wrapper {
	w := &Wrapper{
		db:        db,
		blockSize: 1024,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	if !w.capsSet {
		caps := ckexec.CapTotals | ckexec.CapStreaming | ckexec.CapNativeParams | ckexec.CapHTTPParams
		if _, ok := db.(txBeginner); ok {
			caps |= ckexec.CapColumnarBatch
		}
		w.caps = caps
	}
	return w
}

// Capabilities reports the driver capabilities supported by this Wrapper.
func (w *Wrapper) Capabilities() ckexec.DriverCap { return w.caps }

// CompileTarget returns the database/sql-safe CompileTarget (SettingsInlineForced + "ckp_").
func (w *Wrapper) CompileTarget() query.CompileTarget { return Target(w.positional) }

// QueryBlocks executes plan via DBTX.QueryContext, streaming rows in bounded blocks and
// extracting ClickHouse WITH TOTALS from rows.NextResultSet() when present.
func (w *Wrapper) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if w == nil || w.db == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "stdsql: nil DBTX", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	var cancel context.CancelFunc
	if execCfg.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, execCfg.Timeout)
	}
	call, err := Compile(plan, w.positional)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	rows, err := w.db.QueryContext(ctx, call.SQL, call.Args...)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, err
	}
	keepRows := false
	defer func() {
		if !keepRows {
			_ = rows.Close()
			if cancel != nil {
				cancel()
			}
		}
	}()
	colInfos, err := extractSQLColumns(rows)
	if err != nil {
		return nil, err
	}
	keepRows = true
	return &wrappedBlockStream{
		rows:      rows,
		colInfos:  colInfos,
		blockSize: w.blockSize,
		cancel:    cancel,
	}, nil
}

// ExecPlan executes plan via DBTX.ExecContext and returns an ExecSummary.
func (w *Wrapper) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	if ctx == nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if w == nil || w.db == nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "stdsql: nil DBTX", nil)
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if execCfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, execCfg.Timeout)
		defer cancel()
	}
	call, err := Compile(plan, w.positional)
	if err != nil {
		return ckexec.ExecSummary{}, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	res, err := w.db.ExecContext(ctx, call.SQL, call.Args...)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	var sum ckexec.ExecSummary
	sum.QueryID = execCfg.QueryID
	if res != nil {
		if affected, err := res.RowsAffected(); err == nil && affected > 0 {
			sum.WrittenRows = uint64(affected)
		}
	}
	return sum, nil
}

// OpenInsert opens a database/sql transaction-backed batch insert sink when the wrapped
// DBTX supports BeginTx (e.g. *sql.DB or *sql.Conn).
func (w *Wrapper) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if ctx == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if w == nil || w.db == nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "stdsql: nil DBTX", nil)
	}
	beginner, ok := w.db.(txBeginner)
	if !ok {
		return nil, fmt.Errorf("%w: wrapped DBTX does not support BeginTx batch inserts", ckexec.ErrMissingCapability)
	}
	if len(spec.Columns) == 0 {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "stdsql: InsertSpec has no columns", nil)
	}
	insertSQL, err := buildSQLInsertStmt(spec)
	if err != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, err.Error(), err)
	}
	tx, err := beginner.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	stmt, err := tx.PrepareContext(ctx, insertSQL)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return &sqlBatchSink{
		tx:      tx,
		stmt:    stmt,
		spec:    spec,
		colData: make([][]any, len(spec.Columns)),
	}, nil
}

func buildSQLInsertStmt(spec query.InsertSpec) (string, error) {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	if spec.Database != "" {
		qdb, err := sqllex.QuoteBacktick(spec.Database)
		if err != nil {
			return "", err
		}
		b.WriteString(qdb)
		b.WriteByte('.')
	}
	qtbl, err := sqllex.QuoteBacktick(spec.Table)
	if err != nil {
		return "", err
	}
	b.WriteString(qtbl)
	b.WriteString(" (")
	for i, c := range spec.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		qc, err := sqllex.QuoteBacktick(c.Name)
		if err != nil {
			return "", err
		}
		b.WriteString(qc)
	}
	b.WriteString(") VALUES (")
	for i := range spec.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('?')
	}
	b.WriteByte(')')
	return b.String(), nil
}

func extractSQLColumns(rows *sql.Rows) ([]ckexec.ColumnInfo, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	colTypes, _ := rows.ColumnTypes()
	out := make([]ckexec.ColumnInfo, len(names))
	for i, nm := range names {
		var dbType string
		if i < len(colTypes) && colTypes[i] != nil {
			dbType = colTypes[i].DatabaseTypeName()
		}
		out[i] = ckexec.ColumnInfo{Name: nm, Type: dbType}
	}
	return out, nil
}

type wrappedBlockStream struct {
	rows      *sql.Rows
	colInfos  []ckexec.ColumnInfo
	blockSize int
	cancel    context.CancelFunc
	totals    ckexec.ColumnBlock
	extremes  ckexec.ColumnBlock
	stats     ckexec.QueryStats
	eof       bool
	closed    bool
}

func (s *wrappedBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof || s.closed {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	nCols := len(s.colInfos)
	colVals := make([][]any, nCols)
	scanDst := make([]any, nCols)
	rowCount := 0

	for rowCount < s.blockSize && s.rows.Next() {
		vals := make([]any, nCols)
		for i := range vals {
			scanDst[i] = &vals[i]
		}
		if err := s.rows.Scan(scanDst...); err != nil {
			return nil, err
		}
		for i := range nCols {
			colVals[i] = append(colVals[i], vals[i])
		}
		rowCount++
	}
	if err := s.rows.Err(); err != nil {
		return nil, err
	}
	if rowCount == 0 {
		s.eof = true
		if err := s.readAuxiliaryResultSets(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	cols := make([]*ckexec.MemColumn, nCols)
	for i, ci := range s.colInfos {
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: colVals[i]}
	}
	s.stats.Rows += uint64(rowCount)
	s.stats.ReadRows += uint64(rowCount)
	s.stats.BlocksRead++
	return &ckexec.MemBlock{RowCount: rowCount, Cols: cols}, nil
}

func (s *wrappedBlockStream) readAuxiliaryResultSets() error {
	if s.rows.NextResultSet() {
		tb, err := readFullResultSet(s.rows)
		if err != nil {
			return err
		}
		if tb != nil && tb.Rows() > 0 {
			s.totals = tb
		}
		if s.rows.NextResultSet() {
			eb, err := readFullResultSet(s.rows)
			if err != nil {
				return err
			}
			if eb != nil && eb.Rows() > 0 {
				s.extremes = eb
			}
		}
	}
	return s.rows.Err()
}

func readFullResultSet(rows *sql.Rows) (*ckexec.MemBlock, error) {
	colInfos, err := extractSQLColumns(rows)
	if err != nil {
		return nil, err
	}
	nCols := len(colInfos)
	colVals := make([][]any, nCols)
	scanDst := make([]any, nCols)
	rowCount := 0
	for rows.Next() {
		vals := make([]any, nCols)
		for i := range vals {
			scanDst[i] = &vals[i]
		}
		if err := rows.Scan(scanDst...); err != nil {
			return nil, err
		}
		for i := range nCols {
			colVals[i] = append(colVals[i], vals[i])
		}
		rowCount++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	cols := make([]*ckexec.MemColumn, nCols)
	for i, ci := range colInfos {
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: colVals[i]}
	}
	return &ckexec.MemBlock{RowCount: rowCount, Cols: cols}, nil
}

func (s *wrappedBlockStream) Totals() (ckexec.ColumnBlock, bool) {
	return s.totals, s.totals != nil && s.totals.Rows() > 0
}

func (s *wrappedBlockStream) Extremes() (ckexec.ColumnBlock, bool) {
	return s.extremes, s.extremes != nil && s.extremes.Rows() > 0
}

func (s *wrappedBlockStream) Stats() ckexec.QueryStats { return s.stats }

func (s *wrappedBlockStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.rows.Close()
	if s.cancel != nil {
		s.cancel()
	}
	return err
}

type sqlBatchSink struct {
	tx        *sql.Tx
	stmt      *sql.Stmt
	spec      query.InsertSpec
	colData   [][]any
	committed bool
	aborted   bool
	closed    bool
}

func (s *sqlBatchSink) AppendColumnSlice(colIdx int, slice any) error {
	if colIdx < 0 || colIdx >= len(s.colData) {
		return fmt.Errorf("stdsql: column index %d out of range", colIdx)
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return fmt.Errorf("stdsql: expected slice for column %d, got %T", colIdx, slice)
	}
	var colTD chtype.TypeDesc
	if colIdx < len(s.spec.Columns) {
		colTD = s.spec.Columns[colIdx].Type
		if !colTD.Valid() && s.spec.Columns[colIdx].TypeSQL != "" {
			colTD, _ = chtype.Parse(s.spec.Columns[colIdx].TypeSQL)
		}
	}
	dst := s.colData[colIdx]
	for i := range rv.Len() {
		arg, err := toDriverArg(rv.Index(i).Interface(), colTD, "")
		if err != nil {
			return err
		}
		dst = append(dst, arg)
	}
	s.colData[colIdx] = dst
	return nil
}

func (s *sqlBatchSink) AppendColumnTicks(colIdx int, ticks []int64) error {
	if colIdx < 0 || colIdx >= len(s.colData) {
		return fmt.Errorf("stdsql: column index %d out of range", colIdx)
	}
	prec := uint8(3)
	tz := ""
	if colIdx < len(s.spec.Columns) && s.spec.Columns[colIdx].Type.Valid() {
		prec = s.spec.Columns[colIdx].Type.Precision()
		tz = s.spec.Columns[colIdx].Type.Timezone()
	}
	dst := s.colData[colIdx]
	for _, tk := range ticks {
		tm, err := (cktype.Ticks64{Ticks: tk, Precision: prec, TZ: tz}).Time()
		if err != nil {
			return err
		}
		dst = append(dst, tm)
	}
	s.colData[colIdx] = dst
	return nil
}

func (s *sqlBatchSink) AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error {
	if colIdx < 0 || colIdx >= len(s.colData) {
		return fmt.Errorf("stdsql: column index %d out of range", colIdx)
	}
	dst := s.colData[colIdx]
	var prev uint32
	for _, end := range offsets {
		if end < prev || int(end) > len(data) {
			return fmt.Errorf("stdsql: invalid byte offset %d", end)
		}
		dst = append(dst, string(data[prev:end]))
		prev = end
	}
	s.colData[colIdx] = dst
	return nil
}

func (s *sqlBatchSink) Flush(ctx context.Context) error {
	if len(s.colData) == 0 {
		return nil
	}
	nRows := len(s.colData[0])
	if nRows == 0 {
		return nil
	}
	for i, col := range s.colData {
		if len(col) != nRows {
			return fmt.Errorf("stdsql: column %d has %d rows, expected %d", i, len(col), nRows)
		}
	}
	args := make([]any, len(s.colData))
	for r := range nRows {
		for c := range s.colData {
			args[c] = s.colData[c][r]
		}
		if _, err := s.stmt.ExecContext(ctx, args...); err != nil {
			return err
		}
	}
	s.Reset()
	return nil
}

func (s *sqlBatchSink) Reset() {
	for i := range s.colData {
		clear(s.colData[i])
		s.colData[i] = s.colData[i][:0]
	}
}

func (s *sqlBatchSink) Commit(ctx context.Context) error {
	if s.committed {
		return nil
	}
	if err := s.Flush(ctx); err != nil {
		_ = s.Abort(ctx)
		return err
	}
	s.committed = true
	stmtErr := s.stmt.Close()
	commitErr := s.tx.Commit()
	return errors.Join(stmtErr, commitErr)
}

func (s *sqlBatchSink) Abort(_ context.Context) error {
	if s.aborted || s.committed {
		return nil
	}
	s.aborted = true
	s.Reset()
	stmtErr := s.stmt.Close()
	rbErr := s.tx.Rollback()
	return errors.Join(stmtErr, rbErr)
}

func (s *sqlBatchSink) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if !s.committed && !s.aborted {
		return s.Abort(context.Background())
	}
	return nil
}

// Helper to suppress unused import warning if time isn't directly referenced elsewhere in wrap.go.
var _ time.Time
