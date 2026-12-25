package ckexec

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
)

type DriverCap uint64

const (
	CapNativeParams DriverCap = 1 << iota
	CapHTTPParams
	CapTotals
	CapProgress
	CapExternalTables
	CapSessions
	CapTransactions
	CapColumnarBatch
	CapJSON
	CapVariant
	CapDynamic
	CapQBit
	CapStreaming
)

func (c DriverCap) Has(want DriverCap) bool { return c&want == want }

var queryCapPairs = [...]struct {
	req  query.DriverCapabilities
	need DriverCap
}{
	{query.CapTotals, CapTotals}, {query.CapJSON, CapJSON}, {query.CapVariant, CapVariant},
	{query.CapDynamic, CapDynamic}, {query.CapQBit, CapQBit}, {query.CapStreaming, CapStreaming},
	{query.CapBatch, CapColumnarBatch}, {query.CapExternalTables, CapExternalTables},
}

var driverCapNames = [...]struct {
	bit  DriverCap
	name string
}{
	{CapNativeParams, "CapNativeParams"},
	{CapHTTPParams, "CapHTTPParams"},
	{CapTotals, "CapTotals"},
	{CapProgress, "CapProgress"},
	{CapExternalTables, "CapExternalTables"},
	{CapSessions, "CapSessions"},
	{CapTransactions, "CapTransactions"},
	{CapColumnarBatch, "CapColumnarBatch"},
	{CapJSON, "CapJSON"},
	{CapVariant, "CapVariant"},
	{CapDynamic, "CapDynamic"},
	{CapQBit, "CapQBit"},
	{CapStreaming, "CapStreaming"},
}

func formatDriverCaps(mask DriverCap) string {
	var names []string
	for _, entry := range driverCapNames {
		if mask.Has(entry.bit) {
			names = append(names, entry.name)
		}
	}
	if len(names) == 0 {
		return fmt.Sprintf("0x%x", uint64(mask))
	}
	return strings.Join(names, "|")
}

func CheckCapabilities(required query.DriverCapabilities, supported DriverCap) error {
	var missing DriverCap
	for _, p := range queryCapPairs {
		if required&p.req != 0 && !supported.Has(p.need) {
			missing |= p.need
		}
	}
	if required&query.CapNativeParams != 0 && supported&(CapNativeParams|CapHTTPParams) == 0 {
		missing |= CapNativeParams
	}
	if missing != 0 {
		msg := fmt.Sprintf("%s: missing %s (0x%x)", ErrMissingCapability.Error(), formatDriverCaps(missing), uint64(missing))
		return &Error{
			Kind:           ErrorKindClientValidation,
			ExecutionState: ExecutionStateNotSent,
			Operation:      "capability_check",
			Message:        msg,
			Cause:          ErrMissingCapability,
		}
	}
	return nil
}
func checkExec(drv interface{ Capabilities() DriverCap }, op string, req query.DriverCapabilities) error {
	if drv == nil {
		return validationError(op, "ckexec: nil executor", nil)
	}
	return CheckCapabilities(req, drv.Capabilities())
}

type (
	Progress struct {
		Rows, Bytes, TotalRows, WroteRows, WroteBytes uint64
		Elapsed                                       time.Duration
	}
	ProfileInfo struct {
		Rows, Blocks, Bytes, RowsBeforeLimit    uint64
		AppliedLimit, CalculatedRowsBeforeLimit bool
	}
	QueryStats struct {
		Elapsed                                                       time.Duration
		Rows, ReadRows, ReadBytes, BlocksRead, RowsBeforeLimitAtLeast uint64
		HasRowsBeforeLimit                                            bool
	}
	ExecSummary struct {
		QueryID                   string
		WrittenRows, WrittenBytes uint64
		Stats                     QueryStats
	}
	ExecConfig struct {
		QueryID       string
		Settings      map[string]any
		Timeout       time.Duration
		OnProgress    func(Progress)
		OnProfileInfo func(ProfileInfo)
	}
	ExecOption func(*ExecConfig)
	ColumnInfo struct{ Name, Type string }
	ColumnData interface {
		Info() ColumnInfo
		Len() int
		RawSlice() any
		Cell(rowIdx int) (any, error)
	}
	ColumnBlock interface {
		Rows() int
		Columns() []ColumnInfo
		Column(idx int) (ColumnData, error)
	}
	BlockStream interface {
		NextBlock(ctx context.Context) (ColumnBlock, error)
		Totals() (ColumnBlock, bool)
		Stats() QueryStats
		Close() error
	}
	Executor interface {
		Capabilities() DriverCap
		CompileTarget() query.CompileTarget
		QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error)
		ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error)
	}
	ColumnSliceSink interface {
		AppendColumnSlice(colIdx int, slice any) error
		Flush(ctx context.Context) error
		Reset()
		Commit(ctx context.Context) error
		Abort(ctx context.Context) error
		Close() error
	}
	BatchExecutor interface {
		Capabilities() DriverCap
		OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error)
	}
	SessionHandle interface {
		Executor
		SessionID() string
		Retire() error
		Close() error
	}
	SessionExecutor interface {
		Executor
		OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error)
	}
	Result[R any] struct {
		Rows, Totals []R
		Stats        QueryStats
	}
	MemColumn struct {
		ColInfo ColumnInfo
		Slice   any
	}
	MemBlock struct {
		RowCount int
		Cols     []*MemColumn
		colInfo  []ColumnInfo
	}
)

func applyOpts[C any, O ~func(*C)](cfg *C, opts []O) {
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
}
func ResolveExecOptions(opts ...ExecOption) (cfg ExecConfig) { applyOpts(&cfg, opts); return cfg }
func WithQueryID(id string) ExecOption                       { return func(c *ExecConfig) { c.QueryID = id } }
func WithProgress(fn func(Progress)) ExecOption              { return func(c *ExecConfig) { c.OnProgress = fn } }
func WithProfileInfo(fn func(ProfileInfo)) ExecOption {
	return func(c *ExecConfig) { c.OnProfileInfo = fn }
}
func WithTimeout(d time.Duration) ExecOption { return func(c *ExecConfig) { c.Timeout = d } }
func WithSettings(kvs ...query.SettingKV) ExecOption {
	return func(c *ExecConfig) {
		if c.Settings == nil {
			c.Settings = make(map[string]any, len(kvs))
		}
		for _, kv := range kvs {
			c.Settings[kv.Key] = kv.Value
		}
	}
}

func (c *MemColumn) Info() ColumnInfo { return c.ColInfo }
func (c *MemColumn) RawSlice() any    { return c.Slice }
func (c *MemColumn) Len() int {
	if c.Slice != nil {
		return reflect.ValueOf(c.Slice).Len()
	}
	return 0
}
func (c *MemColumn) Cell(rowIdx int) (any, error) {
	if n := c.Len(); rowIdx < 0 || rowIdx >= n {
		return nil, fmt.Errorf("ckexec: row %d out of range [0,%d)", rowIdx, n)
	}
	v := reflect.ValueOf(c.Slice).Index(rowIdx).Interface()
	if av, ok := v.(interface{ AnyValue() (any, bool) }); ok {
		inner, valid := av.AnyValue()
		if !valid {
			return nil, nil
		}
		return inner, nil
	}
	return v, nil
}
func (c *MemColumn) MaterializeSlice(targetType reflect.Type) (any, bool) {
	if c == nil || c.Slice == nil || targetType == nil || targetType.Kind() != reflect.Slice {
		return nil, false
	}
	rv := reflect.ValueOf(c.Slice)
	if rv.Type() == targetType {
		return c.Slice, true
	}
	if targetType == reflect.TypeFor[[]cktype.Ticks64]() {
		if tms, ok := c.Slice.([]time.Time); ok {
			if prec, tz, ok := parseColDateTime64Meta(c.ColInfo.Type); ok {
				out := make([]cktype.Ticks64, len(tms))
				for i, tm := range tms {
					tk, tErr := ticks64FromTimeMeta(tm, prec, tz)
					if tErr != nil {
						return nil, false
					}
					out[i] = tk
				}
				return out, true
			}
		}
	}
	out := reflect.MakeSlice(targetType, rv.Len(), rv.Len())
	for i := range rv.Len() {
		v, err := c.Cell(i)
		if err != nil || assignCellValue(out.Index(i), v, targetType.Elem()) != nil {
			return nil, false
		}
	}
	return out.Interface(), true
}
func (b *MemBlock) Rows() int { return b.RowCount }
func (b *MemBlock) Columns() []ColumnInfo {
	if len(b.colInfo) != len(b.Cols) {
		b.colInfo = make([]ColumnInfo, len(b.Cols))
		for i, c := range b.Cols {
			b.colInfo[i] = c.ColInfo
		}
	}
	return b.colInfo
}
func (b *MemBlock) Column(idx int) (ColumnData, error) {
	if idx < 0 || idx >= len(b.Cols) {
		return nil, fmt.Errorf("ckexec: column %d out of range", idx)
	}
	return b.Cols[idx], nil
}
