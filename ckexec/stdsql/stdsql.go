// Package stdsql adapts an existing database/sql DBTX (such as *sql.DB from
// clickhouse-go/v2 clickhouse.OpenDB) to go-ckom's Layer 4 ckexec.Executor contract.
package stdsql

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/internal/drvutil"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
)

// wireParamText carries pre-compiled ClickHouse server-side query parameter
// text verbatim through clickhouse-go/v2's database/sql NamedValue binder
// (which dispatches fmt.Stringer without re-escaping) while remaining compatible
// with standard database/sql drivers via driver.Valuer.
type wireParamText string

func (w wireParamText) String() string               { return string(w) }
func (w wireParamText) Value() (driver.Value, error) { return string(w), nil }

type (
	DBTX interface {
		QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
		ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	}
	Call struct {
		SQL  string
		Args []any
	}
	WrapOption func(*Wrapper)
	Wrapper    struct {
		db         DBTX
		positional bool
		httpMode   bool
		blockSize  int
	}
	wrappedBlockStream struct {
		rows       *sql.Rows
		colInfos   []ckexec.ColumnInfo
		scanTypes  []reflect.Type
		blockSize  int
		withTotals bool
		cancel     context.CancelFunc
		totals     ckexec.ColumnBlock
		stats      ckexec.QueryStats
		eof        bool
	}
	sqlColBuf interface {
		dest() any
		push() error
		slice() any
	}
	typedSQLBuf[T any] struct {
		cur T
		buf []T
	}
	decimalSQLBuf struct {
		scale    int32
		nullable bool
		cur      any
		vals     []cktype.Decimal
		nulls    []cktype.Nullable[cktype.Decimal]
	}
)

const wrapperCaps = ckexec.CapTotals | ckexec.CapStreaming | ckexec.CapNativeParams | ckexec.CapHTTPParams |
	ckexec.CapJSON | ckexec.CapVariant | ckexec.CapDynamic | ckexec.CapQBit

func Target(positional bool) query.CompileTarget { return query.StdSQLTarget(positional) }

// WithPositional switches compiled SQL from ClickHouse server-side named
// parameters ({ckp_1:Type} + sql.Named) to client-side '?' placeholders.
// Leave this unset when wrapping clickhouse.OpenDB so ClickHouse receives typed
// server-side query parameters directly.
func WithPositional() WrapOption { return func(w *Wrapper) { w.positional = true } }

// WithHTTP marks the wrapped database/sql DBTX as using ClickHouse's HTTP
// protocol (such as clickhouse.OpenDB with Protocol: clickhouse.HTTP),
// disabling unsupported Native-only capabilities such as CapTotals upfront.
func WithHTTP() WrapOption { return func(w *Wrapper) { w.httpMode = true } }

func WithBlockSize(n int) WrapOption {
	return func(w *Wrapper) { w.blockSize = cmp.Or(max(n, 0), w.blockSize) }
}
func (w *Wrapper) Capabilities() ckexec.DriverCap {
	if w != nil && w.httpMode {
		return wrapperCaps &^ ckexec.CapTotals
	}
	return wrapperCaps
}
func (w *Wrapper) CompileTarget() query.CompileTarget { return Target(w.positional) }
func valErr(msg string, err error) error {
	return ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, msg, err)
}

func compileCall(plan query.CompiledPlan, positional bool, extra []query.SettingKV) (Call, error) {
	compiled, err := query.CompileForTarget(plan, Target(positional), extra...)
	if err != nil {
		return Call{}, err
	}
	if !positional && len(compiled.OrderedParams) > 0 {
		stmt, keys, vals, err := compiled.WireParams(true)
		if err != nil {
			return Call{}, err
		}
		args := make([]any, len(keys))
		for i, k := range keys {
			if vals[i] == `\N` {
				args[i] = sql.Named(k, nil)
			} else {
				args[i] = sql.Named(k, wireParamText(vals[i]))
			}
		}
		return Call{SQL: stmt, Args: args}, nil
	}
	args := make([]any, 0, len(compiled.OrderedParams))
	for _, p := range compiled.OrderedParams {
		val, err := p.SQLDriverValue(positional)
		if err != nil {
			return Call{}, err
		}
		args = append(args, val)
	}
	return Call{SQL: compiled.Statement, Args: args}, nil
}

// Compile lowers plan to a database/sql Call by delegating all SQL dialect and
// SETTINGS compilation to Layer 3 query.CompileForTarget.
func Compile(plan query.CompiledPlan, positional bool) (Call, error) {
	return compileCall(plan, positional, nil)
}

func Wrap(db DBTX, opts ...WrapOption) *Wrapper {
	w := &Wrapper{db: db, blockSize: 65536}
	for _, opt := range opts {
		if opt != nil {
			opt(w)
		}
	}
	return w
}

// mapStdSQLError enforces SEC-005 redaction and normalizes underlying driver
// exceptions (e.g. clickhouse-go/v2 *proto.Exception) into *ckexec.Error
// without introducing external package dependencies in ckexec/stdsql.
func mapStdSQLError(op string, defaultState ckexec.ExecutionState, err error) error {
	if err == nil || ckexec.IsClickHouseError(err) || ckexec.IsDecodeError(err) {
		return err
	}
	if code, name, msg, stack, ok := extractDriverException(err); ok {
		return drvutil.SanitizeException(op, "", code, name, msg, stack, err)
	}
	if drvutil.IsTimeoutErr(err) {
		return ckexec.NewError(ckexec.ErrorKindTimeout, defaultState, "request timed out", err)
	}
	if errors.Is(err, context.Canceled) {
		return ckexec.NewError(ckexec.ErrorKindAborted, defaultState, "request canceled", err)
	}
	safeMsg := ckexec.RedactDiagnostic(err.Error(), 256)
	if strings.Contains(safeMsg, "'") || strings.Contains(safeMsg, "\"") {
		safeMsg = "stdsql " + op + " failed"
	}
	ce := ckexec.NewError(ckexec.ErrorKindRequestFailed, defaultState, safeMsg, err)
	ce.Operation = op
	ce.Exception = &ckexec.ServerException{Message: err.Error()}
	return ce
}

func extractDriverException(err error) (code int, name, msg, stack string, ok bool) {
	queue := []error{err}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur == nil {
			continue
		}
		rv := reflect.ValueOf(cur)
		for rv.IsValid() && rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				rv = reflect.Value{}
				break
			}
			rv = rv.Elem()
		}
		if rv.IsValid() && rv.Kind() == reflect.Struct {
			fCode := rv.FieldByName("Code")
			fMsg := rv.FieldByName("Message")
			if fCode.IsValid() && fMsg.IsValid() && fMsg.Kind() == reflect.String {
				var c int64
				hasCode := false
				if fCode.CanInt() {
					c, hasCode = fCode.Int(), true
				} else if fCode.CanUint() {
					c, hasCode = int64(fCode.Uint()), true
				}
				if hasCode && c != 0 {
					var codeName, excName, st string
					if fn := rv.FieldByName("CodeName"); fn.IsValid() && fn.Kind() == reflect.String {
						codeName = fn.String()
					}
					if fn := rv.FieldByName("Name"); fn.IsValid() && fn.Kind() == reflect.String {
						excName = fn.String()
					}
					if fs := rv.FieldByName("StackTrace"); fs.IsValid() && fs.Kind() == reflect.String {
						st = fs.String()
					} else if fs := rv.FieldByName("Stack"); fs.IsValid() && fs.Kind() == reflect.String {
						st = fs.String()
					}
					return int(c), cmp.Or(codeName, excName), fMsg.String(), st, true
				}
			}
		}
		if next := errors.Unwrap(cur); next != nil {
			queue = append(queue, next)
		} else if multi, ok := any(cur).(interface{ Unwrap() []error }); ok {
			queue = append(queue, multi.Unwrap()...)
		}
	}
	return 0, "", "", "", false
}

func (w *Wrapper) prepare(ctx context.Context, op string, plan query.CompiledPlan, opts []ckexec.ExecOption) (context.Context, context.CancelFunc, Call, ckexec.ExecConfig, error) {
	if ctx == nil || w == nil || w.db == nil {
		return nil, nil, Call{}, ckexec.ExecConfig{}, valErr("stdsql: missing context or DBTX", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, Call{}, ckexec.ExecConfig{}, mapStdSQLError(op, ckexec.ExecutionStateNotSent, err)
	}
	cfg := ckexec.ResolveExecOptions(opts...)
	if cfg.QueryID != "" {
		if err := query.ValidateName("query_id", cfg.QueryID); err != nil {
			return nil, nil, Call{}, ckexec.ExecConfig{}, valErr(err.Error(), err)
		}
	}
	var extra []query.SettingKV
	if len(cfg.Settings) > 0 {
		extra = make([]query.SettingKV, 0, len(cfg.Settings))
		for _, k := range slices.Sorted(maps.Keys(cfg.Settings)) {
			extra = append(extra, query.Setting(k, cfg.Settings[k]))
		}
	}
	call, err := compileCall(plan, w.positional, extra)
	if err != nil {
		return nil, nil, Call{}, ckexec.ExecConfig{}, valErr(err.Error(), err)
	}
	cancel := func() {}
	if cfg.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, cfg.Timeout)
	}
	return ctx, cancel, call, cfg, nil
}

func (w *Wrapper) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	ctx, cancel, call, _, err := w.prepare(ctx, "query", plan, opts)
	if err != nil {
		return nil, err
	}
	rows, err := w.db.QueryContext(ctx, call.SQL, call.Args...)
	if err != nil {
		cancel()
		return nil, mapStdSQLError("query", ckexec.ExecutionStateUnknown, err)
	}
	keepOpen := false
	defer func() {
		if !keepOpen {
			_ = rows.Close()
			cancel()
		}
	}()
	infos, scanTypes, err := extractSQLColumns(rows)
	if err != nil {
		return nil, mapStdSQLError("query", ckexec.ExecutionStateUnknown, err)
	}
	for i, info := range infos {
		if drvutil.HasQBitFloat64(info.Type) && i < len(scanTypes) && scanTypes[i] == reflect.TypeFor[[]float32]() {
			return nil, valErr(fmt.Sprintf("%s: stdsql underlying driver truncates %s to []float32 (upstream ch-go#1313); use ckexec/chgo for lossless QBit(Float64, N)", ckexec.ErrMissingCapability, info.Type), ckexec.ErrMissingCapability)
		}
	}
	keepOpen = true
	return &wrappedBlockStream{rows: rows, colInfos: infos, scanTypes: scanTypes, blockSize: w.blockSize, withTotals: plan.WithTotals, cancel: cancel}, nil
}

func (w *Wrapper) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	ctx, cancel, call, _, err := w.prepare(ctx, "exec", plan, opts)
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer cancel()
	res, err := w.db.ExecContext(ctx, call.SQL, call.Args...)
	if err != nil {
		return ckexec.ExecSummary{}, mapStdSQLError("exec", ckexec.ExecutionStateUnknown, err)
	}
	// database/sql DBTX cannot transmit an out-of-band ClickHouse query_id
	// without driver-specific context hooks, so report an honest empty QueryID.
	var sum ckexec.ExecSummary
	if res != nil {
		if n, rErr := res.RowsAffected(); rErr == nil && n > 0 {
			sum.WrittenRows = uint64(n)
		}
	}
	return sum, nil
}

func extractSQLColumns(rows *sql.Rows) ([]ckexec.ColumnInfo, []reflect.Type, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	types, _ := rows.ColumnTypes()
	out, scanTypes := make([]ckexec.ColumnInfo, len(names)), make([]reflect.Type, len(names))
	for i, nm := range names {
		out[i].Name = nm
		if i < len(types) && types[i] != nil {
			out[i].Type, scanTypes[i] = types[i].DatabaseTypeName(), types[i].ScanType()
		}
	}
	return out, scanTypes, nil
}

func (b *typedSQLBuf[T]) dest() any   { return &b.cur }
func (b *typedSQLBuf[T]) push() error { b.buf = append(b.buf, b.cur); return nil }
func (b *typedSQLBuf[T]) slice() any  { return b.buf }

func (b *decimalSQLBuf) dest() any {
	b.cur = nil
	return &b.cur
}
func (b *decimalSQLBuf) push() error {
	raw := b.cur
	b.cur = nil
	for raw != nil {
		rv := reflect.ValueOf(raw)
		if rv.Kind() != reflect.Pointer {
			break
		}
		if rv.IsNil() {
			raw = nil
			break
		}
		raw = rv.Elem().Interface()
	}
	if raw == nil {
		if b.nullable {
			b.nulls = append(b.nulls, cktype.Nullable[cktype.Decimal]{})
			return nil
		}
		z, err := (cktype.Decimal{}).Quantize(b.scale, cktype.RoundExact)
		if err != nil {
			return err
		}
		b.vals = append(b.vals, z)
		return nil
	}
	var dec cktype.Decimal
	if err := dec.Scan(raw); err != nil {
		return err
	}
	aligned, err := dec.Quantize(b.scale, cktype.RoundExact)
	if err != nil {
		return err
	}
	if b.nullable {
		b.nulls = append(b.nulls, cktype.Some(aligned))
	} else {
		b.vals = append(b.vals, aligned)
	}
	return nil
}
func (b *decimalSQLBuf) slice() any {
	if b.nullable {
		return b.nulls
	}
	return b.vals
}

func newSQLColBuf(dbType string, st reflect.Type, capHint int) sqlColBuf {
	if base := drvutil.UnwrapTypeSQL(dbType); strings.HasPrefix(base, "Decimal") {
		if _, scale := drvutil.ParseDecimalMeta(base, 0, 255); scale <= cktype.MaxDecimalScale {
			isNull := strings.HasPrefix(strings.TrimSpace(dbType), "Nullable(") ||
				strings.HasPrefix(strings.TrimSpace(dbType), "LowCardinality(Nullable(")
			if isNull {
				return &decimalSQLBuf{scale: int32(scale), nullable: true, nulls: make([]cktype.Nullable[cktype.Decimal], 0, capHint)}
			}
			return &decimalSQLBuf{scale: int32(scale), vals: make([]cktype.Decimal, 0, capHint)}
		}
	}
	switch st {
	case reflect.TypeFor[uint64]():
		return &typedSQLBuf[uint64]{buf: make([]uint64, 0, capHint)}
	case reflect.TypeFor[int64]():
		return &typedSQLBuf[int64]{buf: make([]int64, 0, capHint)}
	case reflect.TypeFor[float64]():
		return &typedSQLBuf[float64]{buf: make([]float64, 0, capHint)}
	case reflect.TypeFor[string]():
		return &typedSQLBuf[string]{buf: make([]string, 0, capHint)}
	case reflect.TypeFor[time.Time]():
		return &typedSQLBuf[time.Time]{buf: make([]time.Time, 0, capHint)}
	}
	return &typedSQLBuf[any]{buf: make([]any, 0, capHint)}
}

func scanSQLBlock(rows *sql.Rows, infos []ckexec.ColumnInfo, scanTypes []reflect.Type, limit int) (*ckexec.MemBlock, bool, error) {
	if infos == nil {
		var err error
		if infos, scanTypes, err = extractSQLColumns(rows); err != nil {
			return nil, false, mapStdSQLError("query", ckexec.ExecutionStateUnknown, err)
		}
	}
	n, capHint := len(infos), min(max(limit, 0), 1024)
	bufs, dst, count := make([]sqlColBuf, n), make([]any, n), 0
	for i := range n {
		var st reflect.Type
		if i < len(scanTypes) {
			st = scanTypes[i]
		}
		bufs[i] = newSQLColBuf(infos[i].Type, st, capHint)
		dst[i] = bufs[i].dest()
	}
	exhausted := false
	for limit <= 0 || count < limit {
		if !rows.Next() {
			exhausted = true
			break
		}
		if err := rows.Scan(dst...); err != nil {
			return nil, false, mapStdSQLError("decode", ckexec.ExecutionStateRejected, err)
		}
		for i, b := range bufs {
			if err := b.push(); err != nil {
				return nil, false, ckexec.NewDecodeError("", infos[i].Name, infos[i].Type, count, nil, err)
			}
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return nil, false, mapStdSQLError("query", ckexec.ExecutionStateUnknown, err)
	}
	cols := make([]*ckexec.MemColumn, n)
	for i, ci := range infos {
		cols[i] = &ckexec.MemColumn{ColInfo: ci, Slice: bufs[i].slice()}
	}
	return &ckexec.MemBlock{RowCount: count, Cols: cols}, exhausted, nil
}

func (s *wrappedBlockStream) Totals() (ckexec.ColumnBlock, bool) { return s.totals, s.totals != nil }
func (s *wrappedBlockStream) Stats() ckexec.QueryStats           { return s.stats }
func (s *wrappedBlockStream) Close() error                       { defer s.cancel(); return s.rows.Close() }
func (s *wrappedBlockStream) NextBlock(ctx context.Context) (ckexec.ColumnBlock, error) {
	if s.eof {
		return nil, io.EOF
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, mapStdSQLError("query", ckexec.ExecutionStateUnknown, ctx.Err())
	}
	blk, exhausted, err := scanSQLBlock(s.rows, s.colInfos, s.scanTypes, s.blockSize)
	if err != nil {
		return nil, err
	}
	if blk.RowCount > 0 {
		s.stats.Rows += uint64(blk.RowCount)
		s.stats.ReadRows += uint64(blk.RowCount)
		s.stats.BlocksRead++
	}
	if exhausted {
		s.eof = true
		if s.rows.NextResultSet() {
			if aux, _, err := scanSQLBlock(s.rows, nil, nil, 0); err != nil {
				return nil, err
			} else if aux.Rows() > 0 {
				s.totals = aux
			}
		}
		if err := s.rows.Err(); err != nil {
			return nil, mapStdSQLError("query", ckexec.ExecutionStateUnknown, err)
		}
		if s.withTotals && s.stats.Rows > 0 && s.totals == nil {
			return nil, valErr(fmt.Sprintf("%s: stdsql underlying DBTX did not return WITH TOTALS result set (HTTP transport lacks CapTotals; pass stdsql.WithHTTP())", ckexec.ErrMissingCapability), ckexec.ErrMissingCapability)
		}
	}
	if blk.RowCount == 0 {
		return nil, io.EOF
	}
	return blk, nil
}
