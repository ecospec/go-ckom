// Package nbconv bridges internal/nativeblock columnar blocks to ckexec's open
// ColumnBlock, ColumnData, and ColumnSliceSink contracts without exposing internal wire types.
package nbconv

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
)

var (
	cktypePkgPath = reflect.TypeFor[cktype.Decimal]().PkgPath()
	timeType      = reflect.TypeFor[time.Time]()
	ticks64Type   = reflect.TypeFor[cktype.Ticks64]()
)

func rawVals[C interface{ Values() []T }, T any](c nativeblock.Column) any { return c.(C).Values() }
func fastAppend[T any](dst nativeblock.Column, slice any) bool {
	if a, ok := dst.(interface{ AppendSlice([]T) }); ok {
		a.AppendSlice(slice.([]T))
		return true
	}
	return false
}
func parseI[T ~int8 | ~int16 | ~int32 | ~int64](s string) (any, error) {
	v, err := strconv.ParseInt(s, 10, reflect.TypeFor[T]().Bits())
	return T(v), err
}
func parseU[T ~uint8 | ~uint16 | ~uint32 | ~uint64](s string) (any, error) {
	v, err := strconv.ParseUint(s, 10, reflect.TypeFor[T]().Bits())
	return T(v), err
}
func parseF[T ~float32 | ~float64](s string) (any, error) {
	if f, ok := chtype.ParseSpecialFloat(s); ok {
		return T(f), nil
	}
	v, err := strconv.ParseFloat(s, reflect.TypeFor[T]().Bits())
	return T(v), err
}
func wrapP[T any](fn func(string) (T, error)) func(string) (any, error) {
	return func(s string) (any, error) { return fn(s) }
}
func rowAnySlice[T any](col nativeblock.Column) []T {
	out := make([]T, col.Rows())
	for i := range out {
		out[i], _ = col.RowAny(i).(T)
	}
	return out
}
func materializeQBit[T cktype.BFloat16 | float32 | float64](col nativeblock.Column) (any, bool) {
	out := make([]cktype.QBit[T], col.Rows())
	for i := range out {
		vals, ok := col.RowAny(i).([]T)
		if !ok {
			return nil, false
		}
		var err error
		if out[i], err = cktype.NewQBit(vals); err != nil {
			return nil, false
		}
	}
	return out, true
}
func coerceInt[T ~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64](val any) (any, error) {
	if _, ok := val.(T); ok {
		return val, nil
	}
	rv := reflect.ValueOf(val)
	if !rv.CanInt() && !rv.CanUint() {
		return val, nil
	}
	var dst T
	dv := reflect.ValueOf(&dst).Elem()
	if rv.CanInt() {
		if n := rv.Int(); (dv.CanInt() && !dv.OverflowInt(n)) || (dv.CanUint() && n >= 0 && !dv.OverflowUint(uint64(n))) {
			return T(n), nil
		}
	} else if u := rv.Uint(); (dv.CanUint() && !dv.OverflowUint(u)) || (dv.CanInt() && u <= math.MaxInt64 && !dv.OverflowInt(int64(u))) {
		return T(u), nil
	}
	return nil, fmt.Errorf("nbconv: integer %v overflows %T", val, dst)
}

var (
	directRawSlice = map[reflect.Type]func(nativeblock.Column) any{
		reflect.TypeFor[*nativeblock.ColString](): rawVals[*nativeblock.ColString, string], reflect.TypeFor[*nativeblock.ColFixedString](): rawVals[*nativeblock.ColFixedString, string],
		reflect.TypeFor[*nativeblock.ColInt8](): rawVals[*nativeblock.ColInt8, int8], reflect.TypeFor[*nativeblock.ColInt16](): rawVals[*nativeblock.ColInt16, int16],
		reflect.TypeFor[*nativeblock.ColInt32](): rawVals[*nativeblock.ColInt32, int32], reflect.TypeFor[*nativeblock.ColInt64](): rawVals[*nativeblock.ColInt64, int64],
		reflect.TypeFor[*nativeblock.ColUInt8](): rawVals[*nativeblock.ColUInt8, uint8], reflect.TypeFor[*nativeblock.ColUInt16](): rawVals[*nativeblock.ColUInt16, uint16],
		reflect.TypeFor[*nativeblock.ColUInt32](): rawVals[*nativeblock.ColUInt32, uint32], reflect.TypeFor[*nativeblock.ColUInt64](): rawVals[*nativeblock.ColUInt64, uint64],
		reflect.TypeFor[*nativeblock.ColFloat32](): rawVals[*nativeblock.ColFloat32, float32], reflect.TypeFor[*nativeblock.ColFloat64](): rawVals[*nativeblock.ColFloat64, float64],
		reflect.TypeFor[*nativeblock.ColBool](): rawVals[*nativeblock.ColBool, bool], reflect.TypeFor[*nativeblock.ColUUID](): rawVals[*nativeblock.ColUUID, cktype.UUID],
		reflect.TypeFor[*nativeblock.ColDate](): rawVals[*nativeblock.ColDate, cktype.Date], reflect.TypeFor[*nativeblock.ColDate32](): rawVals[*nativeblock.ColDate32, cktype.Date32],
		reflect.TypeFor[*nativeblock.ColInt128](): rawVals[*nativeblock.ColInt128, cktype.Int128], reflect.TypeFor[*nativeblock.ColUInt128](): rawVals[*nativeblock.ColUInt128, cktype.UInt128],
		reflect.TypeFor[*nativeblock.ColInt256](): rawVals[*nativeblock.ColInt256, cktype.Int256], reflect.TypeFor[*nativeblock.ColUInt256](): rawVals[*nativeblock.ColUInt256, cktype.UInt256],
		reflect.TypeFor[*nativeblock.ColBFloat16](): rawVals[*nativeblock.ColBFloat16, cktype.BFloat16], reflect.TypeFor[*nativeblock.ColIPv4](): rawVals[*nativeblock.ColIPv4, netip.Addr],
		reflect.TypeFor[*nativeblock.ColIPv6](): rawVals[*nativeblock.ColIPv6, netip.Addr], reflect.TypeFor[*nativeblock.ColTime](): rawVals[*nativeblock.ColTime, cktype.Time],
		reflect.TypeFor[*nativeblock.ColTime64](): rawVals[*nativeblock.ColTime64, cktype.Time64],
	}
	directAppendSlice = map[reflect.Type]func(nativeblock.Column, any) bool{
		reflect.TypeFor[[]int8](): fastAppend[int8], reflect.TypeFor[[]int16](): fastAppend[int16],
		reflect.TypeFor[[]int32](): fastAppend[int32], reflect.TypeFor[[]int64](): fastAppend[int64],
		reflect.TypeFor[[]uint8](): fastAppend[uint8], reflect.TypeFor[[]uint16](): fastAppend[uint16],
		reflect.TypeFor[[]uint32](): fastAppend[uint32], reflect.TypeFor[[]uint64](): fastAppend[uint64],
		reflect.TypeFor[[]float32](): fastAppend[float32], reflect.TypeFor[[]float64](): fastAppend[float64],
		reflect.TypeFor[[]bool](): fastAppend[bool], reflect.TypeFor[[]cktype.UUID](): fastAppend[cktype.UUID],
		reflect.TypeFor[[]cktype.Date](): fastAppend[cktype.Date], reflect.TypeFor[[]cktype.Date32](): fastAppend[cktype.Date32],
		reflect.TypeFor[[]cktype.Int128](): fastAppend[cktype.Int128], reflect.TypeFor[[]cktype.UInt128](): fastAppend[cktype.UInt128],
		reflect.TypeFor[[]cktype.Int256](): fastAppend[cktype.Int256], reflect.TypeFor[[]cktype.UInt256](): fastAppend[cktype.UInt256],
		reflect.TypeFor[[]cktype.BFloat16](): fastAppend[cktype.BFloat16],
	}
	intCoercers = map[reflect.Type]func(any) (any, error){
		reflect.TypeFor[*nativeblock.ColInt8](): coerceInt[int8], reflect.TypeFor[*nativeblock.ColInt16](): coerceInt[int16],
		reflect.TypeFor[*nativeblock.ColInt32](): coerceInt[int32], reflect.TypeFor[*nativeblock.ColInt64](): coerceInt[int64],
		reflect.TypeFor[*nativeblock.ColUInt8](): coerceInt[uint8], reflect.TypeFor[*nativeblock.ColUInt16](): coerceInt[uint16],
		reflect.TypeFor[*nativeblock.ColUInt32](): coerceInt[uint32], reflect.TypeFor[*nativeblock.ColUInt64](): coerceInt[uint64],
	}
	qbitMaterializers = map[reflect.Type]func(nativeblock.Column) (any, bool){
		reflect.TypeFor[cktype.QBit[cktype.BFloat16]](): materializeQBit[cktype.BFloat16],
		reflect.TypeFor[cktype.QBit[float32]]():         materializeQBit[float32],
		reflect.TypeFor[cktype.QBit[float64]]():         materializeQBit[float64],
		reflect.TypeFor[[]cktype.BFloat16]():            func(c nativeblock.Column) (any, bool) { return rowAnySlice[[]cktype.BFloat16](c), true },
		reflect.TypeFor[[]float32]():                    func(c nativeblock.Column) (any, bool) { return rowAnySlice[[]float32](c), true },
		reflect.TypeFor[[]float64]():                    func(c nativeblock.Column) (any, bool) { return rowAnySlice[[]float64](c), true },
	}
	textKindParsers = map[chtype.Kind]func(string) (any, error){
		chtype.Int8: parseI[int8], chtype.Int16: parseI[int16], chtype.Int32: parseI[int32], chtype.Int64: parseI[int64],
		chtype.UInt8: parseU[uint8], chtype.UInt16: parseU[uint16], chtype.UInt32: parseU[uint32], chtype.UInt64: parseU[uint64],
		chtype.Float32: parseF[float32], chtype.Float64: parseF[float64],
		chtype.Int128: wrapP(cktype.ParseInt128), chtype.UInt128: wrapP(cktype.ParseUInt128),
		chtype.Int256: wrapP(cktype.ParseInt256), chtype.UInt256: wrapP(cktype.ParseUInt256),
		chtype.Decimal: wrapP(cktype.ParseDecimal), chtype.UUID: wrapP(cktype.ParseUUID),
		chtype.Date: wrapP(cktype.ParseDate), chtype.Time: wrapP(cktype.ParseTime),
		chtype.Date32: func(s string) (any, error) { return cktype.ParseDate32(s) },
		chtype.JSON:   func(s string) (any, error) { return cktype.ParseJSONDoc([]byte(s)) },
		chtype.Object: func(s string) (any, error) { return cktype.ParseJSONDoc([]byte(s)) },
		chtype.BFloat16: func(s string) (any, error) {
			var bf cktype.BFloat16
			return bf, bf.UnmarshalText([]byte(s))
		},
	}
)

func WrapBlock(blk *nativeblock.Block) ckexec.ColumnBlock {
	if blk == nil {
		return nil
	}
	wb := &wrappedBlock{rows: blk.Rows}
	n := len(blk.Columns)
	if n <= len(wb.inlineCols) {
		wb.cols, wb.infos = wb.inlineCols[:n], wb.inlineInfos[:n]
	} else {
		wb.cols, wb.infos = make([]wrappedCol, n), make([]ckexec.ColumnInfo, n)
	}
	for i, nc := range blk.Columns {
		wb.infos[i] = ckexec.ColumnInfo{Name: nc.Name, Type: nc.Column.Type()}
		wb.cols[i] = wrappedCol{info: wb.infos[i], col: nc.Column}
	}
	return wb
}

type wrappedBlock struct {
	rows        int
	cols        []wrappedCol
	infos       []ckexec.ColumnInfo
	inlineCols  [8]wrappedCol
	inlineInfos [8]ckexec.ColumnInfo
}

func (b *wrappedBlock) Rows() int                    { return b.rows }
func (b *wrappedBlock) Columns() []ckexec.ColumnInfo { return b.infos }
func (b *wrappedBlock) Column(idx int) (ckexec.ColumnData, error) {
	if idx < 0 || idx >= len(b.cols) {
		return nil, fmt.Errorf("nbconv: column index %d out of range [0,%d)", idx, len(b.cols))
	}
	return &b.cols[idx], nil
}

type wrappedCol struct {
	info        ckexec.ColumnInfo
	col         nativeblock.Column
	cachedSlice any
	cachedBytes []byte
	cachedOffs  []uint32
}

func (c *wrappedCol) Info() ckexec.ColumnInfo { return c.info }
func (c *wrappedCol) Len() int                { return c.col.Rows() }
func unwrapCol(col nativeblock.Column) nativeblock.Column {
	for sa, ok := col.(*nativeblock.ColSimpleAggregate); ok && sa != nil; sa, ok = col.(*nativeblock.ColSimpleAggregate) {
		col = sa.Column
	}
	return col
}
func (c *wrappedCol) RawSlice() any {
	if c.cachedSlice != nil {
		return c.cachedSlice
	}
	u := unwrapCol(c.col)
	if fn, ok := directRawSlice[reflect.TypeOf(u)]; ok {
		return fn(u)
	}
	switch col := u.(type) {
	case *nativeblock.ColDateTime64:
		c.cachedSlice = col.Values()
	case *nativeblock.ColDateTime:
		c.cachedSlice = col.Times()
	case interface{ Decimals() []cktype.Decimal }:
		c.cachedSlice = col.Decimals()
	case *nativeblock.ColVariant:
		c.cachedSlice = rowAnySlice[cktype.Variant](col)
	case *nativeblock.ColDynamic:
		c.cachedSlice = rowAnySlice[cktype.Dynamic](col)
	case *nativeblock.ColEnum8, *nativeblock.ColEnum16:
		c.cachedSlice = rowAnySlice[string](col)
	case *nativeblock.ColArray:
		if offs, data, ok := col.ByteValues(); ok {
			out, start := make([][]byte, len(offs)), uint64(0)
			for i, end := range offs {
				if out[i] = []byte{}; start < end {
					out[i] = data[start:end:end]
				}
				start = end
			}
			c.cachedSlice = out
		}
	case *nativeblock.ColLowCardinality:
		if !col.Nullable {
			if dictRaw := (&wrappedCol{col: col.Dictionary}).RawSlice(); dictRaw != nil {
				st, out := reflect.TypeOf(dictRaw), reflect.MakeSlice(reflect.TypeOf(dictRaw), col.Rows(), col.Rows())
				for i := range col.Rows() {
					if v := col.RowAny(i); v != nil {
						if rv := reflect.ValueOf(v); !rv.Type().AssignableTo(st.Elem()) {
							return nil
						} else {
							out.Index(i).Set(rv)
						}
					}
				}
				c.cachedSlice = out.Interface()
			}
		}
	}
	return c.cachedSlice
}
func (c *wrappedCol) MaterializeSlice(targetType reflect.Type) (any, bool) {
	if c == nil || targetType == nil || targetType.Kind() != reflect.Slice {
		return nil, false
	}
	return materializeNativeColumn(c.info, c.col, targetType)
}
func timesFromDates[T interface{ Time() time.Time }](vals []T) []time.Time {
	out := make([]time.Time, len(vals))
	for i, v := range vals {
		out[i] = v.Time()
	}
	return out
}
func materializeNativeColumn(info ckexec.ColumnInfo, rawCol nativeblock.Column, targetType reflect.Type) (any, bool) {
	col := unwrapCol(rawCol)
	if direct := (&wrappedCol{info: info, col: col}).RawSlice(); direct != nil && reflect.TypeOf(direct) == targetType {
		return direct, true
	}
	elemType, n := targetType.Elem(), col.Rows()
	switch c := col.(type) {
	case *nativeblock.ColDateTime64:
		if elemType == timeType {
			return c.Times(), true
		}
		if elemType == ticks64Type {
			ticks, tz := c.Ticks(), ""
			if c.Location != nil && c.Location != time.UTC {
				tz = c.Location.String()
			}
			out := make([]cktype.Ticks64, len(ticks))
			for i, tk := range ticks {
				out[i] = cktype.Ticks64{Ticks: tk, Precision: c.Precision, TZ: tz}
			}
			return out, true
		}
	case *nativeblock.ColDate:
		if elemType == timeType {
			return timesFromDates(c.Values()), true
		}
	case *nativeblock.ColDate32:
		if elemType == timeType {
			return timesFromDates(c.Values()), true
		}
	case *nativeblock.ColNullable:
		if elemType.Kind() == reflect.Struct && elemType.PkgPath() == cktypePkgPath && strings.HasPrefix(elemType.Name(), "Nullable[") && elemType.NumField() == 2 && elemType.Field(0).Name == "Val" {
			if innerRaw, ok := materializeNativeColumn(ckexec.ColumnInfo{}, c.Inner, reflect.SliceOf(elemType.Field(0).Type)); ok {
				innerRv, out := reflect.ValueOf(innerRaw), reflect.MakeSlice(targetType, n, n)
				for i := range n {
					if i >= len(c.Nulls) || c.Nulls[i] == 0 {
						out.Index(i).Field(0).Set(innerRv.Index(i))
						out.Index(i).Field(1).SetBool(true)
					}
				}
				return out.Interface(), true
			}
		}
	case *nativeblock.ColArray:
		if elemType.Kind() == reflect.Slice {
			if n == 0 {
				return reflect.MakeSlice(targetType, 0, 0).Interface(), true
			}
			if flatRaw, ok := materializeNativeColumn(ckexec.ColumnInfo{}, c.Values, elemType); ok && flatRaw != nil {
				flatRv, out, start := reflect.ValueOf(flatRaw), reflect.MakeSlice(targetType, n, n), uint64(0)
				for i := range n {
					end := c.Offsets[i]
					if end < start || end > uint64(flatRv.Len()) {
						return nil, false
					}
					if start == end {
						out.Index(i).Set(reflect.MakeSlice(elemType, 0, 0))
					} else {
						out.Index(i).Set(flatRv.Slice3(int(start), int(end), int(end)))
					}
					start = end
				}
				return out.Interface(), true
			}
		}
	case *nativeblock.ColQBit:
		if fn, ok := qbitMaterializers[elemType]; ok {
			return fn(c)
		}
	}
	cells := make([]any, n)
	for i := range n {
		cells[i] = col.RowAny(i)
	}
	return (&ckexec.MemColumn{ColInfo: info, Slice: cells}).MaterializeSlice(targetType)
}
func (c *wrappedCol) RawTicks() ([]int64, bool) {
	if dt64, ok := unwrapCol(c.col).(*nativeblock.ColDateTime64); ok {
		return dt64.Ticks(), true
	}
	return nil, false
}
func (c *wrappedCol) RawBytes() ([]byte, []uint32, bool) {
	if c.cachedOffs != nil {
		return c.cachedBytes, c.cachedOffs, true
	}
	var strs []string
	switch col := unwrapCol(c.col).(type) {
	case interface{ Values() []string }:
		strs = col.Values()
	case *nativeblock.ColEnum8, *nativeblock.ColEnum16, *nativeblock.ColLowCardinality:
		var ok bool
		if strs, ok = c.RawSlice().([]string); !ok {
			return nil, nil, false
		}
	default:
		return nil, nil, false
	}
	c.cachedBytes, c.cachedOffs = ckexec.PackStrings(strs)
	return c.cachedBytes, c.cachedOffs, true
}
func (c *wrappedCol) Cell(rowIdx int) (any, error) {
	if rowIdx < 0 || rowIdx >= c.col.Rows() {
		return nil, fmt.Errorf("nbconv: row index %d out of range [0,%d)", rowIdx, c.col.Rows())
	}
	return c.col.RowAny(rowIdx), nil
}

func AppendSlice(col nativeblock.Column, slice any) error {
	if col == nil {
		return errors.New("nbconv: nil nativeblock column")
	}
	if slice == nil {
		return nil
	}
	dst := unwrapCol(col)
	if fn, ok := directAppendSlice[reflect.TypeOf(slice)]; ok && fn(dst, slice) {
		return nil
	}
	switch s := slice.(type) {
	case []string:
		if cs, ok := dst.(*nativeblock.ColString); ok {
			return cs.AppendStrings(s)
		}
	case [][]byte:
		if ca, ok := dst.(*nativeblock.ColArray); ok {
			return ca.AppendByteSlices(s)
		}
	case []time.Time:
		if a, ok := dst.(interface{ AppendTimes([]time.Time) error }); ok {
			return a.AppendTimes(s)
		}
	case []cktype.Decimal:
		if a, ok := dst.(interface{ AppendDecimals([]cktype.Decimal) error }); ok {
			return a.AppendDecimals(s)
		}
	case []cktype.Ticks64:
		if dt, ok := dst.(*nativeblock.ColDateTime64); ok {
			ticks := make([]int64, len(s))
			for i, t := range s {
				if t.Precision != dt.Precision {
					return fmt.Errorf("nbconv: Ticks64 precision %d does not match column %s precision %d", t.Precision, dt.Type(), dt.Precision)
				}
				ticks[i] = t.Ticks
			}
			return AppendTicks(dt, ticks)
		}
	}
	rv := reflect.ValueOf(slice)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return fmt.Errorf("nbconv: expected slice for column %s, got %T", col.Type(), slice)
	}
	start := col.Rows()
	for i := range rv.Len() {
		if err := AppendValue(col, rv.Index(i).Interface()); err != nil {
			nativeblock.Truncate(col, start)
			return err
		}
	}
	return nil
}

func AppendValue(col nativeblock.Column, val any) error {
	if o, ok := val.(interface{ State() cktype.OptionState }); ok && o.State() == cktype.Unset {
		return errors.New("nbconv: cannot write unset cktype.Optional into columnar batch")
	}
	if av, ok := val.(interface{ AnyValue() (any, bool) }); ok {
		val, _ = av.AnyValue()
	}
	if val == nil {
		return col.AppendAny(nil)
	}
	var err error
	if val, err = coerceColumnValue(col, val); err != nil {
		return err
	}
	return col.AppendAny(val)
}

func coerceColumnValue(col nativeblock.Column, val any) (any, error) {
	target := col
	for target != nil {
		switch c := target.(type) {
		case *nativeblock.ColNullable:
			target = c.Inner
		case *nativeblock.ColLowCardinality:
			target = c.Dictionary
		case *nativeblock.ColSimpleAggregate:
			target = c.Column
		default:
			goto done
		}
	}
done:
	if t64, ok := val.(cktype.Ticks64); ok {
		dtCol, ok := target.(*nativeblock.ColDateTime64)
		if !ok {
			return t64.Time()
		}
		if t64.Precision != dtCol.Precision {
			return nil, fmt.Errorf("nbconv: Ticks64 precision %d does not match column %s precision %d", t64.Precision, dtCol.Type(), dtCol.Precision)
		}
		loc := dtCol.Location
		if t64.TZ != "" {
			var err error
			if loc, err = time.LoadLocation(t64.TZ); err != nil {
				return nil, err
			}
		}
		return cktype.DateTime64FromTicks(t64.Ticks, dtCol.Precision, cktype.WithWideRange(), cktype.WithLocation(loc))
	}
	if s, ok := val.(string); ok {
		switch target.(type) {
		case *nativeblock.ColString, *nativeblock.ColFixedString, *nativeblock.ColEnum8, *nativeblock.ColEnum16, *nativeblock.ColJSON, *nativeblock.ColDynamic, *nativeblock.ColVariant:
		default:
			if td, err := chtype.Parse(target.Type()); err == nil {
				return parseTypedText(s, td, false)
			}
		}
	}
	if fn, ok := intCoercers[reflect.TypeOf(target)]; ok {
		return fn(val)
	}
	if _, ok := target.(*nativeblock.ColUUID); ok {
		if b, ok := val.([16]byte); ok {
			return cktype.UUID(b), nil
		}
	}
	if _, ok := target.(*nativeblock.ColFloat64); ok {
		if f, ok := val.(float32); ok {
			return float64(f), nil
		}
	}
	return val, nil
}

func appendNullableFast(nc *nativeblock.ColNullable, n int, fn func() error) error {
	start := nc.Rows()
	if err := fn(); err != nil {
		nativeblock.Truncate(nc, start)
		return err
	}
	old := len(nc.Nulls)
	nc.Nulls = slices.Grow(nc.Nulls, n)[:old+n]
	clear(nc.Nulls[old:])
	return nil
}

func AppendTicks(col nativeblock.Column, ticks []int64) error {
	if len(ticks) == 0 {
		return nil
	}
	switch u := unwrapCol(col).(type) {
	case *nativeblock.ColNullable:
		return appendNullableFast(u, len(ticks), func() error { return AppendTicks(u.Inner, ticks) })
	case *nativeblock.ColDateTime64:
		return u.AppendTicks(ticks)
	}
	return fmt.Errorf("nbconv: AppendTicks requires DateTime64 column, got %s", col.Type())
}

func AppendBytes(col nativeblock.Column, data []byte, offsets []uint32) error {
	if len(offsets) == 0 {
		return nil
	}
	switch u := unwrapCol(col).(type) {
	case *nativeblock.ColString:
		return u.AppendPackedBytes(data, offsets)
	case *nativeblock.ColNullable:
		if cs, ok := u.Inner.(*nativeblock.ColString); ok {
			return appendNullableFast(u, len(offsets), func() error { return cs.AppendPackedBytes(data, offsets) })
		}
	}
	start, prev := col.Rows(), uint32(0)
	for i, end := range offsets {
		if end < prev || int(end) > len(data) {
			nativeblock.Truncate(col, start)
			return fmt.Errorf("nbconv: invalid byte offset %d at row %d", end, i)
		}
		if err := col.AppendAny(string(data[prev:end])); err != nil {
			nativeblock.Truncate(col, start)
			return err
		}
		prev = end
	}
	return nil
}

func inferCol(td chtype.TypeDesc, typeSQL string) (chtype.TypeDesc, nativeblock.Column, error) {
	var err error
	if !td.Valid() {
		if td, err = chtype.Parse(typeSQL); err != nil {
			return td, nil, err
		}
	}
	nc, err := nativeblock.InferColumnDesc(td)
	return td, nc, err
}

func BuildInsertBlock(spec query.InsertSpec) (*nativeblock.Block, error) {
	cols := make([]nativeblock.NamedColumn, len(spec.Columns))
	for i, c := range spec.Columns {
		_, nc, err := inferCol(c.Type, c.TypeSQL)
		if err != nil {
			return nil, fmt.Errorf("nbconv: insert column %q: %w", c.Name, err)
		}
		cols[i] = nativeblock.NamedColumn{Name: c.Name, Column: nc}
	}
	return nativeblock.NewBlock(cols...)
}

// CanDirectSlice reports whether slice can be encoded directly into Native HTTP wire
// format for col without staging through an intermediate nativeblock column.
func CanDirectSlice(col nativeblock.Column, slice any) (int, bool) {
	u := unwrapCol(col)
	switch s := slice.(type) {
	case []uint64:
		_, ok := u.(*nativeblock.ColUInt64)
		return len(s), ok
	case []int64:
		_, ok := u.(*nativeblock.ColInt64)
		return len(s), ok
	case []uint32:
		_, ok := u.(*nativeblock.ColUInt32)
		return len(s), ok
	case []int32:
		_, ok := u.(*nativeblock.ColInt32)
		return len(s), ok
	case []float64:
		_, ok := u.(*nativeblock.ColFloat64)
		return len(s), ok
	case []string:
		_, ok := u.(*nativeblock.ColString)
		return len(s), ok
	case [][]byte:
		ca, ok := u.(*nativeblock.ColArray)
		if !ok {
			return 0, false
		}
		_, isU8 := ca.Values.(*nativeblock.ColUInt8)
		return len(s), isU8
	case []time.Time:
		_, ok := u.(*nativeblock.ColDateTime)
		return len(s), ok
	case []cktype.Decimal:
		switch u.(type) {
		case *nativeblock.ColDecimal64, *nativeblock.ColDecimal32:
			return len(s), true
		}
	}
	return 0, false
}

// EncodeDirectBlock writes a single Native HTTP block directly from caller slices into w.
func EncodeDirectBlock(w *wire.Writer, blk *nativeblock.Block, colSlices []any, rows int) error {
	if err := w.WriteLen(len(blk.Columns)); err != nil {
		return err
	}
	if err := w.WriteLen(rows); err != nil {
		return err
	}
	for i, nc := range blk.Columns {
		if err := w.WriteString(nc.Name); err != nil {
			return err
		}
		if err := w.WriteString(nc.Column.Type()); err != nil {
			return err
		}
		if rows == 0 {
			continue
		}
		u := unwrapCol(nc.Column)
		var err error
		switch s := colSlices[i].(type) {
		case []uint64:
			err = w.WriteUint64s(s)
		case []int64:
			err = w.AppendDirect(len(s)*8, func(dst []byte) ([]byte, error) {
				for _, v := range s {
					dst = binary.LittleEndian.AppendUint64(dst, uint64(v))
				}
				return dst, nil
			})
		case []uint32:
			err = w.AppendDirect(len(s)*4, func(dst []byte) ([]byte, error) {
				for _, v := range s {
					dst = binary.LittleEndian.AppendUint32(dst, v)
				}
				return dst, nil
			})
		case []int32:
			err = w.AppendDirect(len(s)*4, func(dst []byte) ([]byte, error) {
				for _, v := range s {
					dst = binary.LittleEndian.AppendUint32(dst, uint32(v))
				}
				return dst, nil
			})
		case []float64:
			err = w.AppendDirect(len(s)*8, func(dst []byte) ([]byte, error) {
				for _, v := range s {
					dst = binary.LittleEndian.AppendUint64(dst, math.Float64bits(v))
				}
				return dst, nil
			})
		case []string:
			err = w.WriteStrings(s)
		case [][]byte:
			total := 0
			for _, b := range s {
				total += len(b)
			}
			err = w.AppendDirect(len(s)*8+total, func(dst []byte) ([]byte, error) {
				var off uint64
				for _, b := range s {
					off += uint64(len(b))
					dst = binary.LittleEndian.AppendUint64(dst, off)
				}
				for _, b := range s {
					dst = append(dst, b...)
				}
				return dst, nil
			})
		case []time.Time:
			err = w.AppendDirect(len(s)*4, func(dst []byte) ([]byte, error) {
				for _, t := range s {
					sec := t.Unix()
					if sec < 0 || sec > math.MaxUint32 {
						return dst, fmt.Errorf("nativeblock: DateTime %s out of uint32 range", t)
					}
					dst = binary.LittleEndian.AppendUint32(dst, uint32(sec))
				}
				return dst, nil
			})
		case []cktype.Decimal:
			var spec cktype.DecimalSpec
			width := 8
			if c64, ok := u.(*nativeblock.ColDecimal64); ok {
				spec = cktype.DecimalSpec{Precision: c64.Precision, Scale: c64.Scale}
			} else if c32, ok := u.(*nativeblock.ColDecimal32); ok {
				spec, width = cktype.DecimalSpec{Precision: c32.Precision, Scale: c32.Scale}, 4
			}
			err = w.AppendDirect(len(s)*width, func(dst []byte) ([]byte, error) {
				var aErr error
				for _, d := range s {
					if dst, aErr = spec.AppendBinary(dst, d); aErr != nil {
						return dst, aErr
					}
				}
				return dst, nil
			})
		default:
			return fmt.Errorf("nbconv: unsupported direct slice %T for column %q", colSlices[i], nc.Name)
		}
		if err != nil {
			return fmt.Errorf("nativeblock: column %q body: %w", nc.Name, err)
		}
	}
	return w.Err()
}

func ExternalTableBlock(ext query.ExternalTableSpec) (*nativeblock.Block, error) {
	if strings.EqualFold(ext.Format, "Native") {
		var blk nativeblock.Block
		return &blk, blk.DecodeFrom(bytes.NewReader(ext.Data), nativeblock.RevisionTCP)
	}
	cols, descs := make([]nativeblock.NamedColumn, len(ext.Columns)), make([]chtype.TypeDesc, len(ext.Columns))
	for i, c := range ext.Columns {
		td, nc, err := inferCol(c.Type, c.TypeSQL)
		if err != nil {
			return nil, fmt.Errorf("nbconv: external table %q column %q: %w", ext.Name, c.Name, err)
		}
		descs[i], cols[i] = td, nativeblock.NamedColumn{Name: c.Name, Column: nc}
	}
	if len(ext.Data) == 0 {
		return nativeblock.NewBlock(cols...)
	}
	format := cmp.Or(ext.Format, "TabSeparated")
	isJSON := strings.EqualFold(format, "JSONEachRow")
	if !isJSON && !strings.EqualFold(format, "TabSeparated") && !strings.EqualFold(format, "TSV") {
		return nil, fmt.Errorf("nbconv: unsupported external table format %q for Native TCP", format)
	}
	sc := bufio.NewScanner(bytes.NewReader(ext.Data))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		rawLine := sc.Bytes()
		if isJSON {
			if line := bytes.TrimSpace(rawLine); len(line) > 0 {
				var obj map[string]jsontext.Value
				if err := jsonv2.Unmarshal(line, &obj); err != nil {
					return nil, fmt.Errorf("nbconv: external table %q JSONEachRow: %w", ext.Name, err)
				}
				if obj == nil {
					return nil, fmt.Errorf("nbconv: external table %q JSONEachRow: expected JSON object", ext.Name)
				}
				for i, c := range ext.Columns {
					var err error
					if raw, ok := obj[c.Name]; ok {
						err = nativeblock.AppendJSON(cols[i].Column, raw)
					} else {
						err = nativeblock.AppendZero(cols[i].Column)
					}
					if err != nil {
						return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, c.Name, err)
					}
				}
			}
			continue
		}
		if len(rawLine) == 0 {
			continue
		}
		parts := strings.Split(string(rawLine), "\t")
		if len(parts) != len(cols) {
			return nil, fmt.Errorf("nbconv: external table %q row has %d fields, expected %d", ext.Name, len(parts), len(cols))
		}
		for i, part := range parts {
			val, err := parseTypedText(part, descs[i], true)
			if err == nil {
				err = cols[i].Column.AppendAny(val)
			}
			if err != nil {
				return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, ext.Columns[i].Name, err)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nativeblock.NewBlock(cols...)
}

func parseTypedText(s string, td chtype.TypeDesc, tsv bool) (any, error) {
	isNullable := false
	for ; ; td = td.Elem() {
		if td.Kind() == chtype.Nullable {
			isNullable = true
		} else if td.Kind() != chtype.LowCardinality && td.Kind() != chtype.SimpleAggregateFunction {
			break
		}
	}
	if tsv && isNullable && s == `\N` {
		return nil, nil
	}
	if unit, ok := td.Kind().IntervalUnit(); ok {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}
		return cktype.NewInterval(n, unit)
	}
	if fn, ok := textKindParsers[td.Kind()]; ok {
		return fn(s)
	}
	switch td.Kind() {
	case chtype.String, chtype.FixedString, chtype.Enum8, chtype.Enum16:
		if tsv {
			return unescapeTSV(s), nil
		}
	case chtype.Bool:
		if s == "1" || strings.EqualFold(s, "true") {
			return true, nil
		}
		if s == "0" || strings.EqualFold(s, "false") {
			return false, nil
		}
		return false, fmt.Errorf("nbconv: invalid Bool value %q", s)
	case chtype.IPv4, chtype.IPv6:
		addr, err := netip.ParseAddr(s)
		if err != nil || (td.Kind() == chtype.IPv4 && !addr.Is4()) || (td.Kind() == chtype.IPv6 && (!addr.Is6() || addr.Zone() != "")) {
			return netip.Addr{}, cmp.Or(err, fmt.Errorf("nbconv: %q is not valid %s", s, td.Kind()))
		}
		return addr, nil
	case chtype.DateTime, chtype.DateTime32:
		loc, err := td.Location()
		if err != nil {
			return nil, err
		}
		dt, err := cktype.ParseDateTime64(s, 0, cktype.WithLocation(loc))
		return dt.Time(), err
	case chtype.DateTime64:
		spec, err := td.DateTime64Spec()
		if err != nil {
			return nil, err
		}
		return cktype.ParseDateTime64(s, spec.Precision, cktype.WithLocation(spec.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
	case chtype.Time64:
		return cktype.ParseTime64(s, td.Precision())
	}
	return s, nil
}

func unescapeTSV(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	const keys, vals = "ntr0bfvae\\'", "\n\t\r\x00\b\f\v\a\x1b\\'"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		if s[i] == 'x' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		if idx := strings.IndexByte(keys, s[i]); idx >= 0 {
			b.WriteByte(vals[idx])
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}
