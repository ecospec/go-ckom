package ckexec

import (
	"context"
	"errors"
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

// DriverCap is a bitmask of ClickHouse runtime capabilities supported by a Layer 4 driver.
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

// Has reports whether c contains all bits in want.
func (c DriverCap) Has(want DriverCap) bool {
	return c&want == want
}

// CheckCapabilities enforces fail-fast compatibility between Layer 3 CompiledPlan
// required capabilities and a Layer 4 driver's advertised DriverCap bitmask.
func CheckCapabilities(required query.DriverCapabilities, supported DriverCap) error {
	var missing DriverCap
	if required&query.CapTotals != 0 && !supported.Has(CapTotals) {
		missing |= CapTotals
	}
	if required&query.CapJSON != 0 && !supported.Has(CapJSON) {
		missing |= CapJSON
	}
	if required&query.CapVariant != 0 && !supported.Has(CapVariant) {
		missing |= CapVariant
	}
	if required&query.CapDynamic != 0 && !supported.Has(CapDynamic) {
		missing |= CapDynamic
	}
	if required&query.CapQBit != 0 && !supported.Has(CapQBit) {
		missing |= CapQBit
	}
	if required&query.CapStreaming != 0 && !supported.Has(CapStreaming) {
		missing |= CapStreaming
	}
	if required&query.CapBatch != 0 && !supported.Has(CapColumnarBatch) {
		missing |= CapColumnarBatch
	}
	if required&query.CapExternalTables != 0 && !supported.Has(CapExternalTables) {
		missing |= CapExternalTables
	}
	if required&query.CapNativeParams != 0 && !supported.Has(CapNativeParams) && !supported.Has(CapHTTPParams) {
		missing |= CapNativeParams
	}
	if missing != 0 {
		return fmt.Errorf("%w: missing capability bits 0x%x", ErrMissingCapability, uint64(missing))
	}
	return nil
}

// CheckDriverCaps verifies that supported contains all required DriverCap bits.
func CheckDriverCaps(required, supported DriverCap) error {
	missing := required &^ supported
	if missing != 0 {
		return fmt.Errorf("%w: missing capability bits 0x%x", ErrMissingCapability, uint64(missing))
	}
	return nil
}

// Progress reports incremental server-side query progress (Native TCP).
type Progress struct {
	Rows       uint64
	Bytes      uint64
	TotalRows  uint64
	WroteRows  uint64
	WroteBytes uint64
	Elapsed    time.Duration
}

// ProfileInfo reports ClickHouse query execution profile metrics.
type ProfileInfo struct {
	Rows                      uint64
	Blocks                    uint64
	Bytes                     uint64
	AppliedLimit              bool
	RowsBeforeLimit           uint64
	CalculatedRowsBeforeLimit bool
}

// QueryStats aggregates query execution statistics reported by a BlockStream.
type QueryStats struct {
	Elapsed                time.Duration
	Rows                   uint64
	ReadRows               uint64
	ReadBytes              uint64
	BlocksRead             uint64
	RowsBeforeLimitAtLeast uint64
	HasRowsBeforeLimit     bool
}

// ExecSummary summarizes a non-row-returning command, DDL, DML, or admin plan execution.
type ExecSummary struct {
	QueryID      string
	WrittenRows  uint64
	WrittenBytes uint64
	Stats        QueryStats
	HTTPStatus   int
}

// ExecConfig holds resolved per-call execution options consumed by Layer 4 drivers.
type ExecConfig struct {
	QueryID         string
	Settings        map[string]any
	Roles           []string
	HasRoles        bool
	QuotaKey        string
	Format          string
	Timeout         time.Duration
	OnProgress      func(Progress)
	OnProfileInfo   func(ProfileInfo)
	OnProfileEvents func(ColumnBlock)
	OnLogs          func(ColumnBlock)
}

// ExecOption customizes an individual query, command, or batch insert call.
type ExecOption func(*ExecConfig)

// ResolveExecOptions applies opts into a normalized ExecConfig snapshot.
func ResolveExecOptions(opts ...ExecOption) ExecConfig {
	var cfg ExecConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// WithQueryID binds an explicit ClickHouse query_id to the operation.
func WithQueryID(id string) ExecOption {
	return func(c *ExecConfig) { c.QueryID = id }
}

// WithSettings merges per-call ClickHouse settings onto the operation.
func WithSettings(kvs ...query.SettingKV) ExecOption {
	cloned := slices.Clone(kvs)
	return func(c *ExecConfig) {
		if len(cloned) == 0 {
			return
		}
		if c.Settings == nil {
			c.Settings = make(map[string]any, len(cloned))
		}
		for _, kv := range cloned {
			c.Settings[kv.Key] = kv.Value
		}
	}
}

// WithSettingsMap merges a map of ClickHouse settings onto the operation.
func WithSettingsMap(settings map[string]any) ExecOption {
	cloned := maps.Clone(settings)
	return func(c *ExecConfig) {
		if len(cloned) == 0 {
			return
		}
		if c.Settings == nil {
			c.Settings = make(map[string]any, len(cloned))
		}
		maps.Copy(c.Settings, cloned)
	}
}

// WithRoles sets per-call ClickHouse RBAC roles. Passing zero roles explicitly selects NONE.
func WithRoles(roles ...string) ExecOption {
	cloned := slices.Clone(roles)
	return func(c *ExecConfig) {
		c.Roles = cloned
		c.HasRoles = true
	}
}

// WithQuotaKey overrides the ClickHouse quota key for the operation.
func WithQuotaKey(key string) ExecOption {
	return func(c *ExecConfig) { c.QuotaKey = key }
}

// WithFormat selects the response format for drivers that support multiple formats (e.g., ckhttp).
func WithFormat(format string) ExecOption {
	return func(c *ExecConfig) { c.Format = format }
}

// WithProgress registers a synchronous callback for server progress events.
func WithProgress(fn func(Progress)) ExecOption {
	return func(c *ExecConfig) { c.OnProgress = fn }
}

// WithProfileInfo registers a synchronous callback for server ProfileInfo packets.
func WithProfileInfo(fn func(ProfileInfo)) ExecOption {
	return func(c *ExecConfig) { c.OnProfileInfo = fn }
}

// WithProfileEvents registers a synchronous callback for server ProfileEvents blocks.
func WithProfileEvents(fn func(ColumnBlock)) ExecOption {
	return func(c *ExecConfig) { c.OnProfileEvents = fn }
}

// WithLogs registers a synchronous callback for server log blocks.
func WithLogs(fn func(ColumnBlock)) ExecOption {
	return func(c *ExecConfig) { c.OnLogs = fn }
}

// WithTimeout sets an operation-level timeout deadline.
func WithTimeout(d time.Duration) ExecOption {
	return func(c *ExecConfig) { c.Timeout = d }
}

// ColumnInfo describes one result column in a ColumnBlock or DynamicCursor.
type ColumnInfo struct {
	Name string
	Type string // Canonical ClickHouse type string, e.g., "Decimal(20, 5)", "Nullable(Int64)"
}

// ColumnData exposes typed columnar access for a single column inside a ColumnBlock.
// Slices returned by RawSlice, RawTicks, and RawBytes are valid only for the lifetime
// of the current block callback; copy if retaining across blocks.
type ColumnData interface {
	Info() ColumnInfo
	Len() int
	RawSlice() any
	RawTicks() ([]int64, bool)
	RawBytes() (data []byte, offsets []uint32, ok bool)
	Cell(rowIdx int) (any, error)
}

// ColumnBlock represents one columnar ClickHouse data block.
type ColumnBlock interface {
	Rows() int
	Columns() []ColumnInfo
	Column(idx int) (ColumnData, error)
}

// BlockStream streams ColumnBlocks from an Executor (returning io.EOF when finished).
type BlockStream interface {
	NextBlock(ctx context.Context) (ColumnBlock, error)
	Totals() (ColumnBlock, bool)
	Extremes() (ColumnBlock, bool)
	Stats() QueryStats
	Close() error
}

// Executor is the open, unsealed query execution interface implemented by
// ckexec/native, ckexec/ckhttp, ckexec/stdsql, *ckexec.Session, *ckexec.Tx,
// external contrib drivers, or user mocks.
type Executor interface {
	Capabilities() DriverCap
	CompileTarget() query.CompileTarget
	QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (BlockStream, error)
	ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ExecOption) (ExecSummary, error)
}

// ColumnSliceSink is the open zero-copy columnar batch write contract.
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

// BatchExecutor opens columnar batch sinks from a decoupled Layer 3 query.InsertSpec.
type BatchExecutor interface {
	Capabilities() DriverCap
	OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ExecOption) (ColumnSliceSink, error)
}

// JSONStreamExecutor streams newline-delimited JSONEachRow records into a ClickHouse table.
type JSONStreamExecutor interface {
	Capabilities() DriverCap
	InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ExecOption) error
}

// SessionHandle represents a driver-owned pinned session lease (a pinned physical socket
// for Native TCP, or a pinned endpoint + session_id + FIFO slot for HTTP).
// Implementations may also implement BatchExecutor to allow InsertBlock inside sessions.
type SessionHandle interface {
	Executor
	SessionID() string
	Retire() error
	Close() error
}

// SessionExecutor is implemented by drivers capable of pinning a ClickHouse session.
type SessionExecutor interface {
	Executor
	OpenSession(ctx context.Context, cfg SessionConfig) (SessionHandle, error)
}

// Result holds decoded rows alongside optional ClickHouse WITH TOTALS, EXTREMES, and Stats.
type Result[R any] struct {
	Rows     []R
	Totals   []R
	Extremes []R
	Stats    QueryStats
}

// MemColumn is a reusable in-memory columnar ColumnData implementation for drivers and tests.
type MemColumn struct {
	ColInfo ColumnInfo
	Slice   any      // contiguous []T slice
	Ticks   []int64  // optional zero-copy int64 ticks for DateTime64
	Bytes   []byte   // optional zero-copy packed string bytes
	Offsets []uint32 // cumulative byte end-offsets for Bytes
}

func (c *MemColumn) Info() ColumnInfo { return c.ColInfo }

func (c *MemColumn) Len() int {
	if c.Slice != nil {
		return reflect.ValueOf(c.Slice).Len()
	}
	if c.Ticks != nil {
		return len(c.Ticks)
	}
	if c.Offsets != nil {
		return len(c.Offsets)
	}
	return 0
}

func (c *MemColumn) RawSlice() any { return c.Slice }

func (c *MemColumn) RawTicks() ([]int64, bool) {
	if c.Ticks != nil {
		return c.Ticks, true
	}
	return nil, false
}

func (c *MemColumn) RawBytes() ([]byte, []uint32, bool) {
	if c.Offsets != nil {
		return c.Bytes, c.Offsets, true
	}
	return nil, nil, false
}

func (c *MemColumn) Cell(rowIdx int) (any, error) {
	if c.Slice != nil {
		rv := reflect.ValueOf(c.Slice)
		if rowIdx < 0 || rowIdx >= rv.Len() {
			return nil, fmt.Errorf("ckexec: row index %d out of range [0,%d)", rowIdx, rv.Len())
		}
		return rv.Index(rowIdx).Interface(), nil
	}
	if c.Ticks != nil {
		if rowIdx < 0 || rowIdx >= len(c.Ticks) {
			return nil, fmt.Errorf("ckexec: tick row index %d out of range [0,%d)", rowIdx, len(c.Ticks))
		}
		return c.Ticks[rowIdx], nil
	}
	if c.Offsets != nil {
		if rowIdx < 0 || rowIdx >= len(c.Offsets) {
			return nil, fmt.Errorf("ckexec: byte row index %d out of range [0,%d)", rowIdx, len(c.Offsets))
		}
		start := uint32(0)
		if rowIdx > 0 {
			start = c.Offsets[rowIdx-1]
		}
		return string(c.Bytes[start:c.Offsets[rowIdx]]), nil
	}
	return nil, errors.New("ckexec: empty MemColumn")
}

// MaterializeSlice converts MemColumn backing storage into a typed slice []T when targetType is a slice.
func (c *MemColumn) MaterializeSlice(targetType reflect.Type) (any, bool) {
	if c == nil || targetType == nil || targetType.Kind() != reflect.Slice {
		return nil, false
	}
	elemType := targetType.Elem()
	n := c.Len()
	if n == 0 {
		if c.Slice != nil || c.Ticks != nil || c.Offsets != nil || c.ColInfo.Type != "" {
			return reflect.MakeSlice(targetType, 0, 0).Interface(), true
		}
		return nil, false
	}
	if c.Slice != nil {
		rv := reflect.ValueOf(c.Slice)
		if rv.Type() == targetType {
			return c.Slice, true
		}
		if rv.Kind() == reflect.Slice {
			out := reflect.MakeSlice(targetType, n, n)
			for i := range n {
				if err := assignCellValue(out.Index(i), rv.Index(i).Interface(), elemType); err != nil {
					return nil, false
				}
			}
			return out.Interface(), true
		}
	}
	if c.Ticks != nil {
		var prec uint8
		var loc *time.Location
		if c.ColInfo.Type != "" {
			if desc, err := chtype.Parse(c.ColInfo.Type); err == nil && desc.Kind() == chtype.DateTime64 {
				if spec, err := desc.DateTime64Spec(); err == nil {
					prec = spec.Precision
					loc = spec.Location
				}
			}
		}
		var opts []cktype.DateTime64Option
		if loc != nil && loc != time.UTC {
			opts = append(opts, cktype.WithLocation(loc))
		}
		out := reflect.MakeSlice(targetType, n, n)
		for i, tick := range c.Ticks {
			dt, err := cktype.DateTime64FromTicks(tick, prec, append([]cktype.DateTime64Option{cktype.WithWideRange()}, opts...)...)
			if err != nil {
				return nil, false
			}
			if err := assignCellValue(out.Index(i), dt, elemType); err != nil {
				return nil, false
			}
		}
		return out.Interface(), true
	}
	if c.Offsets != nil {
		out := reflect.MakeSlice(targetType, n, n)
		for i := range n {
			v, err := c.Cell(i)
			if err != nil {
				return nil, false
			}
			if err := assignCellValue(out.Index(i), v, elemType); err != nil {
				return nil, false
			}
		}
		return out.Interface(), true
	}
	return nil, false
}

// MemBlock is a reusable in-memory ColumnBlock implementation for drivers and tests.
type MemBlock struct {
	RowCount int
	Cols     []*MemColumn
}

func (b *MemBlock) Rows() int { return b.RowCount }

func (b *MemBlock) Columns() []ColumnInfo {
	out := make([]ColumnInfo, len(b.Cols))
	for i, c := range b.Cols {
		out[i] = c.ColInfo
	}
	return out
}

func (b *MemBlock) Column(idx int) (ColumnData, error) {
	if idx < 0 || idx >= len(b.Cols) {
		return nil, fmt.Errorf("ckexec: column index %d out of range [0,%d)", idx, len(b.Cols))
	}
	return b.Cols[idx], nil
}

// PackStrings packs []string into a contiguous byte slice and end-offsets for RawBytes().
func PackStrings(vals []string) ([]byte, []uint32) {
	total := 0
	for _, s := range vals {
		total += len(s)
	}
	buf := make([]byte, 0, total)
	offs := make([]uint32, len(vals))
	for i, s := range vals {
		buf = append(buf, s...)
		offs[i] = uint32(len(buf))
	}
	return buf, offs
}

// NewStringColumn creates a MemColumn exposing both []string RawSlice and packed RawBytes.
func NewStringColumn(name string, vals []string) *MemColumn {
	data, offs := PackStrings(vals)
	return &MemColumn{
		ColInfo: ColumnInfo{Name: name, Type: "String"},
		Slice:   vals,
		Bytes:   data,
		Offsets: offs,
	}
}
