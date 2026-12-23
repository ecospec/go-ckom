package ckexec

import (
	"context"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/query"
)

type DriverCap uint64

const (
	CapNativeParams DriverCap = 1 << iota
	CapHTTPParams
	CapTotals
	CapExtremes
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
	return CheckDriverCaps(missing, 0)
}
func CheckDriverCaps(required, supported DriverCap) error {
	if missing := required &^ supported; missing != 0 {
		return fmt.Errorf("%w: missing capability bits 0x%x", ErrMissingCapability, uint64(missing))
	}
	return nil
}
func checkExec(drv interface{ Capabilities() DriverCap }, op string, req query.DriverCapabilities) error {
	if drv == nil {
		return validationError(op, "ckexec: nil executor", nil)
	}
	return CheckCapabilities(req, drv.Capabilities())
}

type Progress struct {
	Rows, Bytes, TotalRows, WroteRows, WroteBytes uint64
	Elapsed                                       time.Duration
}
type ProfileInfo struct {
	Rows, Blocks, Bytes, RowsBeforeLimit    uint64
	AppliedLimit, CalculatedRowsBeforeLimit bool
}
type QueryStats struct {
	Elapsed                                                       time.Duration
	Rows, ReadRows, ReadBytes, BlocksRead, RowsBeforeLimitAtLeast uint64
	HasRowsBeforeLimit                                            bool
}
type ExecSummary struct {
	QueryID                   string
	WrittenRows, WrittenBytes uint64
	Stats                     QueryStats
	HTTPStatus                int
}
type ExecConfig struct {
	QueryID, QuotaKey, Format string
	Settings                  map[string]any
	Roles                     []string
	HasRoles                  bool
	Timeout                   time.Duration
	OnProgress                func(Progress)
	OnProfileInfo             func(ProfileInfo)
	OnProfileEvents           func(ColumnBlock)
	OnLogs                    func(ColumnBlock)
}
type ExecOption func(*ExecConfig)

func applyOpts[C any, O ~func(*C)](cfg *C, opts []O) {
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
}
func ResolveExecOptions(opts ...ExecOption) (cfg ExecConfig) { applyOpts(&cfg, opts); return cfg }
func WithQueryID(id string) ExecOption                       { return func(c *ExecConfig) { c.QueryID = id } }
func WithQuotaKey(key string) ExecOption                     { return func(c *ExecConfig) { c.QuotaKey = key } }
func WithFormat(format string) ExecOption                    { return func(c *ExecConfig) { c.Format = format } }
func WithProgress(fn func(Progress)) ExecOption              { return func(c *ExecConfig) { c.OnProgress = fn } }
func WithProfileInfo(fn func(ProfileInfo)) ExecOption {
	return func(c *ExecConfig) { c.OnProfileInfo = fn }
}
func WithProfileEvents(fn func(ColumnBlock)) ExecOption {
	return func(c *ExecConfig) { c.OnProfileEvents = fn }
}
func WithLogs(fn func(ColumnBlock)) ExecOption { return func(c *ExecConfig) { c.OnLogs = fn } }
func WithTimeout(d time.Duration) ExecOption   { return func(c *ExecConfig) { c.Timeout = d } }
func WithRoles(roles ...string) ExecOption {
	r := slices.Clone(roles)
	return func(c *ExecConfig) { c.Roles, c.HasRoles = r, true }
}
func WithSettings(kvs ...query.SettingKV) ExecOption {
	m := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv.Value
	}
	return WithSettingsMap(m)
}
func WithSettingsMap(settings map[string]any) ExecOption {
	cloned := maps.Clone(settings)
	return func(c *ExecConfig) {
		if len(cloned) > 0 {
			if c.Settings == nil {
				c.Settings = make(map[string]any, len(cloned))
			}
			maps.Copy(c.Settings, cloned)
		}
	}
}

type ColumnInfo struct{ Name, Type string }
type ColumnData interface {
	Info() ColumnInfo
	Len() int
	RawSlice() any
	RawTicks() ([]int64, bool)
	RawBytes() (data []byte, offsets []uint32, ok bool)
	Cell(rowIdx int) (any, error)
}
type ColumnBlock interface {
	Rows() int
	Columns() []ColumnInfo
	Column(idx int) (ColumnData, error)
}
type BlockStream interface {
	NextBlock(ctx context.Context) (ColumnBlock, error)
	Totals() (ColumnBlock, bool)
	Extremes() (ColumnBlock, bool)
	Stats() QueryStats
	Close() error
}
type Executor interface {
	Capabilities() DriverCap
	CompileTarget() query.CompileTarget
	QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error)
	ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error)
}
type ColumnSliceSink interface {
	AppendColumnSlice(colIdx int, slice any) error
	AppendColumnTicks(colIdx int, ticks []int64) error
	AppendColumnBytes(colIdx int, data []byte, offsets []uint32) error
	Flush(ctx context.Context) error
	Reset()
	Commit(ctx context.Context) error
	Abort(ctx context.Context) error
	Close() error
}
type BatchExecutor interface {
	Capabilities() DriverCap
	OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error)
}
type JSONStreamExecutor interface {
	Capabilities() DriverCap
	InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error
}
type SessionHandle interface {
	Executor
	SessionID() string
	Retire() error
	Close() error
}
type SessionExecutor interface {
	Executor
	OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error)
}
type Result[R any] struct {
	Rows, Totals, Extremes []R
	Stats                  QueryStats
}
type MemColumn struct {
	ColInfo ColumnInfo
	Slice   any
	Ticks   []int64
	Bytes   []byte
	Offsets []uint32
}

func (c *MemColumn) Info() ColumnInfo                   { return c.ColInfo }
func (c *MemColumn) RawSlice() any                      { return c.Slice }
func (c *MemColumn) RawTicks() ([]int64, bool)          { return c.Ticks, c.Ticks != nil }
func (c *MemColumn) RawBytes() ([]byte, []uint32, bool) { return c.Bytes, c.Offsets, c.Offsets != nil }
func (c *MemColumn) Len() int {
	if c.Slice != nil {
		return reflect.ValueOf(c.Slice).Len()
	}
	if c.Ticks != nil {
		return len(c.Ticks)
	}
	return len(c.Offsets)
}
func (c *MemColumn) Cell(rowIdx int) (any, error) {
	if n := c.Len(); rowIdx < 0 || rowIdx >= n {
		return nil, fmt.Errorf("ckexec: row index %d out of range [0,%d)", rowIdx, n)
	}
	if c.Slice != nil {
		return reflect.ValueOf(c.Slice).Index(rowIdx).Interface(), nil
	}
	if c.Ticks != nil {
		return c.Ticks[rowIdx], nil
	}
	var start uint32
	if rowIdx > 0 {
		start = c.Offsets[rowIdx-1]
	}
	return string(c.Bytes[start:c.Offsets[rowIdx]]), nil
}
func (c *MemColumn) MaterializeSlice(targetType reflect.Type) (any, bool) {
	if c == nil || targetType == nil || targetType.Kind() != reflect.Slice {
		return nil, false
	}
	elemType, n := targetType.Elem(), c.Len()
	if n == 0 {
		if c.Slice != nil || c.Ticks != nil || c.Offsets != nil || c.ColInfo.Type != "" {
			return reflect.MakeSlice(targetType, 0, 0).Interface(), true
		}
		return nil, false
	}
	var rv reflect.Value
	if c.Slice != nil {
		if rv = reflect.ValueOf(c.Slice); rv.Type() == targetType {
			return c.Slice, true
		}
	}
	isSlice := rv.IsValid() && rv.Kind() == reflect.Slice
	if !isSlice && c.Ticks == nil && c.Offsets == nil {
		return nil, false
	}
	var prec uint8
	dtOpts := []cktype.DateTime64Option{cktype.WithWideRange()}
	if !isSlice && c.Ticks != nil {
		if desc, err := chtype.Parse(c.ColInfo.Type); err == nil {
			if spec, err := desc.DateTime64Spec(); err == nil {
				if prec = spec.Precision; spec.Location != nil && spec.Location != time.UTC {
					dtOpts = append(dtOpts, cktype.WithLocation(spec.Location))
				}
			}
		}
	}
	out := reflect.MakeSlice(targetType, n, n)
	for i := range n {
		var cell any
		var err error
		if isSlice {
			cell = rv.Index(i).Interface()
		} else if c.Ticks != nil {
			cell, err = cktype.DateTime64FromTicks(c.Ticks[i], prec, dtOpts...)
		} else {
			cell, err = c.Cell(i)
		}
		if err != nil || assignCellValue(out.Index(i), cell, elemType) != nil {
			return nil, false
		}
	}
	return out.Interface(), true
}

type MemBlock struct {
	RowCount int
	Cols     []*MemColumn
	colInfo  []ColumnInfo
}

func (b *MemBlock) Rows() int { return b.RowCount }
func (b *MemBlock) Columns() []ColumnInfo {
	if len(b.colInfo) == len(b.Cols) && (len(b.Cols) == 0 || b.colInfo[0] == b.Cols[0].ColInfo) {
		return b.colInfo
	}
	out := make([]ColumnInfo, len(b.Cols))
	for i, c := range b.Cols {
		out[i] = c.ColInfo
	}
	b.colInfo = out
	return out
}
func (b *MemBlock) Column(idx int) (ColumnData, error) {
	if idx < 0 || idx >= len(b.Cols) {
		return nil, fmt.Errorf("ckexec: column index %d out of range [0,%d)", idx, len(b.Cols))
	}
	return b.Cols[idx], nil
}
func PackStrings(vals []string) ([]byte, []uint32) {
	total := 0
	for _, s := range vals {
		total += len(s)
	}
	buf, offs := make([]byte, 0, total), make([]uint32, len(vals))
	for i, s := range vals {
		buf = append(buf, s...)
		offs[i] = uint32(len(buf))
	}
	return buf, offs
}
func NewStringColumn(name string, vals []string) *MemColumn {
	data, offs := PackStrings(vals)
	return &MemColumn{ColInfo: ColumnInfo{Name: name, Type: "String"}, Slice: vals, Bytes: data, Offsets: offs}
}
