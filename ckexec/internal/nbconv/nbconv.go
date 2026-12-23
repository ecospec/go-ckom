// Package nbconv bridges internal/nativeblock columnar blocks to ckexec's open
// ColumnBlock, ColumnData, and ColumnSliceSink contracts without exposing internal
// wire types in public APIs.
package nbconv

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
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
	"github.com/ecospec/go-ckom/query"
)

// WrapBlock adapts a *nativeblock.Block into a ckexec.ColumnBlock.
func WrapBlock(blk *nativeblock.Block) ckexec.ColumnBlock {
	if blk == nil {
		return nil
	}
	cols := make([]*wrappedCol, len(blk.Columns))
	for i, nc := range blk.Columns {
		cols[i] = &wrappedCol{
			info: ckexec.ColumnInfo{Name: nc.Name, Type: nc.Column.Type()},
			col:  nc.Column,
		}
	}
	return &wrappedBlock{rows: blk.Rows, cols: cols}
}

type wrappedBlock struct {
	rows int
	cols []*wrappedCol
}

func (b *wrappedBlock) Rows() int { return b.rows }

func (b *wrappedBlock) Columns() []ckexec.ColumnInfo {
	out := make([]ckexec.ColumnInfo, len(b.cols))
	for i, c := range b.cols {
		out[i] = c.info
	}
	return out
}

func (b *wrappedBlock) Column(idx int) (ckexec.ColumnData, error) {
	if idx < 0 || idx >= len(b.cols) {
		return nil, fmt.Errorf("nbconv: column index %d out of range [0,%d)", idx, len(b.cols))
	}
	return b.cols[idx], nil
}

type wrappedCol struct {
	info        ckexec.ColumnInfo
	col         nativeblock.Column
	cachedSlice any
	cachedTicks []int64
	cachedBytes []byte
	cachedOffs  []uint32
}

func (c *wrappedCol) Info() ckexec.ColumnInfo { return c.info }
func (c *wrappedCol) Len() int                { return c.col.Rows() }

func unwrapCol(col nativeblock.Column) nativeblock.Column {
	for {
		sa, ok := col.(*nativeblock.ColSimpleAggregate)
		if !ok || sa == nil {
			return col
		}
		col = sa.Column
	}
}

func dateTime64ToTicks64(v cktype.DateTime64) cktype.Ticks64 {
	tz := ""
	if loc := v.Location(); loc != nil && loc != time.UTC {
		tz = loc.String()
	}
	return cktype.Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: tz}
}

func (c *wrappedCol) RawSlice() any {
	if c.cachedSlice != nil {
		return c.cachedSlice
	}
	switch col := unwrapCol(c.col).(type) {
	case *nativeblock.ColString:
		return col.Values()
	case *nativeblock.ColFixedString:
		return col.Values()
	case *nativeblock.ColInt8:
		return col.Values()
	case *nativeblock.ColInt16:
		return col.Values()
	case *nativeblock.ColInt32:
		return col.Values()
	case *nativeblock.ColInt64:
		return col.Values()
	case *nativeblock.ColUInt8:
		return col.Values()
	case *nativeblock.ColUInt16:
		return col.Values()
	case *nativeblock.ColUInt32:
		return col.Values()
	case *nativeblock.ColUInt64:
		return col.Values()
	case *nativeblock.ColFloat32:
		return col.Values()
	case *nativeblock.ColFloat64:
		return col.Values()
	case *nativeblock.ColBool:
		return col.Values()
	case *nativeblock.ColUUID:
		return col.Values()
	case *nativeblock.ColDate:
		return col.Values()
	case *nativeblock.ColDate32:
		return col.Values()
	case *nativeblock.ColDateTime64:
		return col.Values()
	case *nativeblock.ColInt128:
		return col.Values()
	case *nativeblock.ColUInt128:
		return col.Values()
	case *nativeblock.ColInt256:
		return col.Values()
	case *nativeblock.ColUInt256:
		return col.Values()
	case *nativeblock.ColBFloat16:
		return col.Values()
	case *nativeblock.ColIPv4:
		return col.Values()
	case *nativeblock.ColIPv6:
		return col.Values()
	case *nativeblock.ColTime:
		return col.Values()
	case *nativeblock.ColTime64:
		return col.Values()
	case *nativeblock.ColVariant:
		n := col.Rows()
		out := make([]cktype.Variant, n)
		for i := range n {
			if v, ok := col.RowAny(i).(cktype.Variant); ok {
				out[i] = v
			}
		}
		c.cachedSlice = out
		return out
	case *nativeblock.ColDynamic:
		n := col.Rows()
		out := make([]cktype.Dynamic, n)
		for i := range n {
			if v, ok := col.RowAny(i).(cktype.Dynamic); ok {
				out[i] = v
			}
		}
		c.cachedSlice = out
		return out
	case *nativeblock.ColEnum8, *nativeblock.ColEnum16:
		n := col.Rows()
		out := make([]string, n)
		for i := range n {
			out[i], _ = col.RowAny(i).(string)
		}
		c.cachedSlice = out
		return out
	case *nativeblock.ColDateTime:
		n := col.Rows()
		out := make([]time.Time, n)
		for i := range n {
			out[i] = col.At(i)
		}
		c.cachedSlice = out
		return out
	case *nativeblock.ColDecimal32:
		c.cachedSlice = materializeDecimals(col.Rows(), col.DecimalAt)
		return c.cachedSlice
	case *nativeblock.ColDecimal64:
		c.cachedSlice = materializeDecimals(col.Rows(), col.DecimalAt)
		return c.cachedSlice
	case *nativeblock.ColDecimal128:
		c.cachedSlice = materializeDecimals(col.Rows(), col.DecimalAt)
		return c.cachedSlice
	case *nativeblock.ColDecimal256:
		c.cachedSlice = materializeDecimals(col.Rows(), col.DecimalAt)
		return c.cachedSlice
	case *nativeblock.ColLowCardinality:
		if !col.Nullable {
			dictRaw := (&wrappedCol{col: col.Dictionary}).RawSlice()
			if dictRaw != nil {
				n := col.Rows()
				sliceType := reflect.TypeOf(dictRaw)
				elemType := sliceType.Elem()
				out := reflect.MakeSlice(sliceType, n, n)
				for i := range n {
					v := col.RowAny(i)
					if v == nil {
						continue
					}
					rv := reflect.ValueOf(v)
					if !rv.Type().AssignableTo(elemType) {
						return nil
					}
					out.Index(i).Set(rv)
				}
				c.cachedSlice = out.Interface()
				return c.cachedSlice
			}
		}
	}
	return nil
}

func (c *wrappedCol) MaterializeSlice(targetType reflect.Type) (any, bool) {
	if c == nil || targetType == nil || targetType.Kind() != reflect.Slice {
		return nil, false
	}
	return materializeNativeColumn(c.info, c.col, targetType)
}

func materializeNativeColumn(info ckexec.ColumnInfo, rawCol nativeblock.Column, targetType reflect.Type) (any, bool) {
	col := unwrapCol(rawCol)
	if direct := (&wrappedCol{info: info, col: col}).RawSlice(); direct != nil && reflect.TypeOf(direct) == targetType {
		return direct, true
	}

	elemType := targetType.Elem()
	n := col.Rows()

	switch c := col.(type) {
	case *nativeblock.ColDateTime64:
		switch elemType {
		case reflect.TypeFor[time.Time]():
			out := make([]time.Time, n)
			for i, v := range c.Values() {
				out[i] = v.Time()
			}
			return out, true
		case reflect.TypeFor[cktype.Ticks64]():
			out := make([]cktype.Ticks64, n)
			for i, v := range c.Values() {
				out[i] = dateTime64ToTicks64(v)
			}
			return out, true
		}
	case *nativeblock.ColDate:
		if elemType == reflect.TypeFor[time.Time]() {
			out := make([]time.Time, n)
			for i, v := range c.Values() {
				out[i] = v.Time()
			}
			return out, true
		}
	case *nativeblock.ColDate32:
		if elemType == reflect.TypeFor[time.Time]() {
			out := make([]time.Time, n)
			for i, v := range c.Values() {
				out[i] = v.Time()
			}
			return out, true
		}
	case *nativeblock.ColNullable:
		if isNullableStructType(elemType) {
			innerSliceType := reflect.SliceOf(elemType.Field(0).Type)
			if innerRaw, ok := materializeNativeColumn(ckexec.ColumnInfo{}, c.Inner, innerSliceType); ok {
				innerRv := reflect.ValueOf(innerRaw)
				out := reflect.MakeSlice(targetType, n, n)
				for i := range n {
					if i < len(c.Nulls) && c.Nulls[i] != 0 {
						continue
					}
					dst := out.Index(i)
					dst.Field(0).Set(innerRv.Index(i))
					dst.Field(1).SetBool(true)
				}
				return out.Interface(), true
			}
		}
	case *nativeblock.ColLowCardinality:
		if !c.Nullable {
			dictRaw, ok := materializeNativeColumn(ckexec.ColumnInfo{}, c.Dictionary, targetType)
			if ok && dictRaw != nil {
				dictRv := reflect.ValueOf(dictRaw)
				if dictRv.Len() == c.Dictionary.Rows() {
					// ColLowCardinality doesn't export indexes directly; RowAny resolves each row.
					cells := make([]any, n)
					for i := range n {
						cells[i] = c.RowAny(i)
					}
					return (&ckexec.MemColumn{ColInfo: info, Slice: cells}).MaterializeSlice(targetType)
				}
			}
		}
	case *nativeblock.ColArray:
		if elemType.Kind() == reflect.Slice {
			if n == 0 {
				return reflect.MakeSlice(targetType, 0, 0).Interface(), true
			}
			flatRaw, ok := materializeNativeColumn(ckexec.ColumnInfo{}, c.Values, elemType)
			if ok && flatRaw != nil {
				flatRv := reflect.ValueOf(flatRaw)
				out := reflect.MakeSlice(targetType, n, n)
				var start uint64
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
		switch elemType {
		case reflect.TypeFor[cktype.QBit[cktype.BFloat16]]():
			out := make([]cktype.QBit[cktype.BFloat16], n)
			for i := range n {
				vals, ok := c.RowAny(i).([]cktype.BFloat16)
				if !ok {
					return nil, false
				}
				qb, err := cktype.NewQBit(vals)
				if err != nil {
					return nil, false
				}
				out[i] = qb
			}
			return out, true
		case reflect.TypeFor[cktype.QBit[float32]]():
			out := make([]cktype.QBit[float32], n)
			for i := range n {
				vals, ok := c.RowAny(i).([]float32)
				if !ok {
					return nil, false
				}
				qb, err := cktype.NewQBit(vals)
				if err != nil {
					return nil, false
				}
				out[i] = qb
			}
			return out, true
		case reflect.TypeFor[cktype.QBit[float64]]():
			out := make([]cktype.QBit[float64], n)
			for i := range n {
				vals, ok := c.RowAny(i).([]float64)
				if !ok {
					return nil, false
				}
				qb, err := cktype.NewQBit(vals)
				if err != nil {
					return nil, false
				}
				out[i] = qb
			}
			return out, true
		case reflect.TypeFor[[]cktype.BFloat16]():
			out := make([][]cktype.BFloat16, n)
			for i := range n {
				out[i], _ = c.RowAny(i).([]cktype.BFloat16)
			}
			return out, true
		case reflect.TypeFor[[]float32]():
			out := make([][]float32, n)
			for i := range n {
				out[i], _ = c.RowAny(i).([]float32)
			}
			return out, true
		case reflect.TypeFor[[]float64]():
			out := make([][]float64, n)
			for i := range n {
				out[i], _ = c.RowAny(i).([]float64)
			}
			return out, true
		}
	}

	cells := make([]any, n)
	for i := range n {
		cells[i] = col.RowAny(i)
	}
	return (&ckexec.MemColumn{ColInfo: info, Slice: cells}).MaterializeSlice(targetType)
}

var cktypePkgPath = reflect.TypeFor[cktype.Decimal]().PkgPath()

func isNullableStructType(t reflect.Type) bool {
	return t != nil &&
		t.Kind() == reflect.Struct &&
		t.PkgPath() == cktypePkgPath &&
		strings.HasPrefix(t.Name(), "Nullable[") &&
		t.NumField() == 2 &&
		t.Field(0).Name == "Val" &&
		t.Field(1).Name == "Valid"
}

func materializeDecimals(n int, at func(int) (cktype.Decimal, error)) []cktype.Decimal {
	out := make([]cktype.Decimal, n)
	for i := range n {
		d, err := at(i)
		if err == nil {
			out[i] = d
		}
	}
	return out
}

func (c *wrappedCol) RawTicks() ([]int64, bool) {
	if c.cachedTicks != nil {
		return c.cachedTicks, true
	}
	dt64, ok := unwrapCol(c.col).(*nativeblock.ColDateTime64)
	if !ok {
		return nil, false
	}
	vals := dt64.Values()
	ticks := make([]int64, len(vals))
	for i, v := range vals {
		ticks[i] = v.Ticks()
	}
	c.cachedTicks = ticks
	return ticks, true
}

func (c *wrappedCol) RawBytes() ([]byte, []uint32, bool) {
	if c.cachedOffs != nil {
		return c.cachedBytes, c.cachedOffs, true
	}
	var strs []string
	switch col := unwrapCol(c.col).(type) {
	case *nativeblock.ColString:
		strs = col.Values()
	case *nativeblock.ColFixedString:
		strs = col.Values()
	case *nativeblock.ColEnum8, *nativeblock.ColEnum16:
		strs, _ = c.RawSlice().([]string)
	case *nativeblock.ColLowCardinality:
		if s, ok := c.RawSlice().([]string); ok {
			strs = s
		} else {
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

// AppendSlice bulk-appends a typed Go slice into a nativeblock.Column.
func AppendSlice(col nativeblock.Column, slice any) error {
	if col == nil {
		return errors.New("nbconv: nil nativeblock column")
	}
	if slice == nil {
		return nil
	}
	// Fast bulk paths for common native column types.
	switch dst := unwrapCol(col).(type) {
	case *nativeblock.ColInt8:
		if s, ok := slice.([]int8); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColInt16:
		if s, ok := slice.([]int16); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColInt32:
		if s, ok := slice.([]int32); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColInt64:
		if s, ok := slice.([]int64); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt8:
		if s, ok := slice.([]uint8); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt16:
		if s, ok := slice.([]uint16); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt32:
		if s, ok := slice.([]uint32); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt64:
		if s, ok := slice.([]uint64); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColFloat32:
		if s, ok := slice.([]float32); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColFloat64:
		if s, ok := slice.([]float64); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColBool:
		if s, ok := slice.([]bool); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColString:
		if s, ok := slice.([]string); ok {
			return dst.AppendStrings(s)
		}
	case *nativeblock.ColUUID:
		if s, ok := slice.([]cktype.UUID); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColDate:
		if s, ok := slice.([]cktype.Date); ok {
			dst.AppendSlice(s)
			return nil
		}
		if s, ok := slice.([]time.Time); ok {
			return dst.AppendTimes(s)
		}
	case *nativeblock.ColDate32:
		if s, ok := slice.([]cktype.Date32); ok {
			dst.AppendSlice(s)
			return nil
		}
		if s, ok := slice.([]time.Time); ok {
			return dst.AppendTimes(s)
		}
	case *nativeblock.ColDateTime:
		if s, ok := slice.([]time.Time); ok {
			return dst.AppendTimes(s)
		}
	case *nativeblock.ColDateTime64:
		if s, ok := slice.([]time.Time); ok {
			return dst.AppendTimes(s)
		}
		if s, ok := slice.([]cktype.Ticks64); ok {
			ticks := make([]int64, len(s))
			for i, t := range s {
				if t.Precision != dst.Precision {
					return fmt.Errorf("nbconv: Ticks64 precision %d does not match column %s precision %d", t.Precision, dst.Type(), dst.Precision)
				}
				ticks[i] = t.Ticks
			}
			return AppendTicks(dst, ticks)
		}
	case *nativeblock.ColDecimal32:
		if s, ok := slice.([]cktype.Decimal); ok {
			return dst.AppendDecimals(s)
		}
	case *nativeblock.ColDecimal64:
		if s, ok := slice.([]cktype.Decimal); ok {
			return dst.AppendDecimals(s)
		}
	case *nativeblock.ColDecimal128:
		if s, ok := slice.([]cktype.Decimal); ok {
			return dst.AppendDecimals(s)
		}
	case *nativeblock.ColDecimal256:
		if s, ok := slice.([]cktype.Decimal); ok {
			return dst.AppendDecimals(s)
		}
	case *nativeblock.ColInt128:
		if s, ok := slice.([]cktype.Int128); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt128:
		if s, ok := slice.([]cktype.UInt128); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColInt256:
		if s, ok := slice.([]cktype.Int256); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColUInt256:
		if s, ok := slice.([]cktype.UInt256); ok {
			dst.AppendSlice(s)
			return nil
		}
	case *nativeblock.ColBFloat16:
		if s, ok := slice.([]cktype.BFloat16); ok {
			dst.AppendSlice(s)
			return nil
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

// AppendValue appends a single Go value (unwrapping cktype.Nullable[T], cktype.Option[T],
// and cktype.Ticks64) into col, coercing range-checked scalar integers and canonical string
// inputs when col requires typed representations.
func AppendValue(col nativeblock.Column, val any) error {
	val, err := unwrapWrapperValue(val)
	if err != nil {
		return err
	}
	if val == nil {
		return col.AppendAny(nil)
	}
	val, err = coerceColumnValue(col, val)
	if err != nil {
		return err
	}
	return col.AppendAny(val)
}

func unwrapAppendTarget(col nativeblock.Column) nativeblock.Column {
	for col != nil {
		switch c := col.(type) {
		case *nativeblock.ColNullable:
			col = c.Inner
		case *nativeblock.ColLowCardinality:
			col = c.Dictionary
		case *nativeblock.ColSimpleAggregate:
			col = c.Column
		default:
			return col
		}
	}
	return nil
}

func coerceColumnValue(col nativeblock.Column, val any) (any, error) {
	target := unwrapAppendTarget(col)
	if t64, ok := val.(cktype.Ticks64); ok {
		if dtCol, ok := target.(*nativeblock.ColDateTime64); ok {
			if t64.Precision != dtCol.Precision {
				return nil, fmt.Errorf("nbconv: Ticks64 precision %d does not match column %s precision %d", t64.Precision, dtCol.Type(), dtCol.Precision)
			}
			loc := dtCol.Location
			if t64.TZ != "" {
				loaded, err := time.LoadLocation(t64.TZ)
				if err != nil {
					return nil, err
				}
				loc = loaded
			}
			return cktype.DateTime64FromTicks(t64.Ticks, dtCol.Precision, cktype.WithWideRange(), cktype.WithLocation(loc))
		}
		return t64.Time()
	}

	switch dst := target.(type) {
	case *nativeblock.ColDateTime64:
		if s, ok := val.(string); ok {
			return cktype.ParseDateTime64(s, dst.Precision, cktype.WithLocation(dst.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
		}
	case *nativeblock.ColDateTime:
		if s, ok := val.(string); ok {
			dt, err := cktype.ParseDateTime64(s, 0, cktype.WithLocation(dst.Location))
			if err != nil {
				return nil, err
			}
			return dt.Time(), nil
		}
	case *nativeblock.ColDate:
		if s, ok := val.(string); ok {
			return cktype.ParseDate(s)
		}
	case *nativeblock.ColDate32:
		if s, ok := val.(string); ok {
			return cktype.ParseDate32(s)
		}
	case *nativeblock.ColTime:
		if s, ok := val.(string); ok {
			return cktype.ParseTime(s)
		}
	case *nativeblock.ColTime64:
		if s, ok := val.(string); ok {
			return cktype.ParseTime64(s, dst.Precision)
		}
	case *nativeblock.ColUUID:
		if s, ok := val.(string); ok {
			return cktype.ParseUUID(s)
		}
		if b, ok := val.([16]byte); ok {
			return cktype.UUID(b), nil
		}
	case *nativeblock.ColIPv4, *nativeblock.ColIPv6:
		if s, ok := val.(string); ok {
			return netip.ParseAddr(s)
		}
	case *nativeblock.ColDecimal32, *nativeblock.ColDecimal64, *nativeblock.ColDecimal128, *nativeblock.ColDecimal256:
		if s, ok := val.(string); ok {
			return cktype.ParseDecimal(s)
		}
	case *nativeblock.ColInt128:
		if s, ok := val.(string); ok {
			return cktype.ParseInt128(s)
		}
	case *nativeblock.ColUInt128:
		if s, ok := val.(string); ok {
			return cktype.ParseUInt128(s)
		}
	case *nativeblock.ColInt256:
		if s, ok := val.(string); ok {
			return cktype.ParseInt256(s)
		}
	case *nativeblock.ColUInt256:
		if s, ok := val.(string); ok {
			return cktype.ParseUInt256(s)
		}
	case *nativeblock.ColInt8:
		return coerceIntExact[int8](val, -128, 127)
	case *nativeblock.ColInt16:
		return coerceIntExact[int16](val, -32768, 32767)
	case *nativeblock.ColInt32:
		return coerceIntExact[int32](val, -2147483648, 2147483647)
	case *nativeblock.ColInt64:
		return coerceIntExact[int64](val, -9223372036854775808, 9223372036854775807)
	case *nativeblock.ColUInt8:
		return coerceUintExact[uint8](val, 255)
	case *nativeblock.ColUInt16:
		return coerceUintExact[uint16](val, 65535)
	case *nativeblock.ColUInt32:
		return coerceUintExact[uint32](val, 4294967295)
	case *nativeblock.ColUInt64:
		return coerceUintExact[uint64](val, ^uint64(0))
	case *nativeblock.ColFloat64:
		if f, ok := val.(float32); ok {
			return float64(f), nil
		}
	}
	return val, nil
}

func coerceIntExact[T ~int8 | ~int16 | ~int32 | ~int64](val any, minV, maxV int64) (any, error) {
	if _, ok := val.(T); ok {
		return val, nil
	}
	var n int64
	switch x := val.(type) {
	case int:
		n = int64(x)
	case int8:
		n = int64(x)
	case int16:
		n = int64(x)
	case int32:
		n = int64(x)
	case int64:
		n = x
	case uint:
		if uint64(x) > uint64(maxV) {
			return nil, fmt.Errorf("nbconv: integer %d overflows %T", x, T(0))
		}
		n = int64(x)
	case uint8:
		n = int64(x)
	case uint16:
		n = int64(x)
	case uint32:
		n = int64(x)
	case uint64:
		if x > uint64(maxV) {
			return nil, fmt.Errorf("nbconv: integer %d overflows %T", x, T(0))
		}
		n = int64(x)
	default:
		return val, nil
	}
	if n < minV || n > maxV {
		return nil, fmt.Errorf("nbconv: integer %d overflows %T", n, T(0))
	}
	return T(n), nil
}

func coerceUintExact[T ~uint8 | ~uint16 | ~uint32 | ~uint64](val any, maxV uint64) (any, error) {
	if _, ok := val.(T); ok {
		return val, nil
	}
	var u uint64
	switch x := val.(type) {
	case uint:
		u = uint64(x)
	case uint8:
		u = uint64(x)
	case uint16:
		u = uint64(x)
	case uint32:
		u = uint64(x)
	case uint64:
		u = x
	case int:
		if x < 0 {
			return nil, fmt.Errorf("nbconv: negative integer %d overflows %T", x, T(0))
		}
		u = uint64(x)
	case int8:
		if x < 0 {
			return nil, fmt.Errorf("nbconv: negative integer %d overflows %T", x, T(0))
		}
		u = uint64(x)
	case int16:
		if x < 0 {
			return nil, fmt.Errorf("nbconv: negative integer %d overflows %T", x, T(0))
		}
		u = uint64(x)
	case int32:
		if x < 0 {
			return nil, fmt.Errorf("nbconv: negative integer %d overflows %T", x, T(0))
		}
		u = uint64(x)
	case int64:
		if x < 0 {
			return nil, fmt.Errorf("nbconv: negative integer %d overflows %T", x, T(0))
		}
		u = uint64(x)
	default:
		return val, nil
	}
	if u > maxV {
		return nil, fmt.Errorf("nbconv: integer %d overflows %T", u, T(0))
	}
	return T(u), nil
}

func unwrapWrapperValue(val any) (any, error) {
	if val == nil {
		return nil, nil
	}
	if opt, ok := val.(interface {
		State() cktype.OptionState
		AnyValue() (any, bool)
	}); ok {
		switch opt.State() {
		case cktype.Unset:
			return nil, errors.New("nbconv: cannot write unset cktype.Optional into columnar batch")
		case cktype.NullState:
			return nil, nil
		default:
			inner, _ := opt.AnyValue()
			return inner, nil
		}
	}
	if nul, ok := val.(interface {
		IsNull() bool
		AnyValue() (any, bool)
	}); ok {
		if nul.IsNull() {
			return nil, nil
		}
		inner, _ := nul.AnyValue()
		return inner, nil
	}
	return val, nil
}

// AppendTicks appends raw int64 DateTime64 ticks directly into a ColDateTime64
// (or ColNullable wrapping ColDateTime64).
func AppendTicks(col nativeblock.Column, ticks []int64) error {
	if len(ticks) == 0 {
		return nil
	}
	col = unwrapCol(col)
	if nc, ok := col.(*nativeblock.ColNullable); ok {
		start := nc.Rows()
		if err := AppendTicks(nc.Inner, ticks); err != nil {
			nativeblock.Truncate(nc, start)
			return err
		}
		nc.Nulls = slices.Grow(nc.Nulls, len(ticks))
		for range len(ticks) {
			nc.Nulls = append(nc.Nulls, 0)
		}
		return nil
	}
	dt, ok := col.(*nativeblock.ColDateTime64)
	if !ok {
		return fmt.Errorf("nbconv: AppendTicks requires DateTime64 column, got %s", col.Type())
	}
	start := dt.Rows()
	dt.Data = slices.Grow(dt.Data, len(ticks))
	for _, tk := range ticks {
		v, err := cktype.DateTime64FromTicks(tk, dt.Precision, cktype.WithWideRange(), cktype.WithLocation(dt.Location))
		if err != nil {
			nativeblock.Truncate(dt, start)
			return err
		}
		dt.Data = append(dt.Data, v)
	}
	return nil
}

// AppendBytes appends packed string bytes + cumulative end-offsets into a string-like column.
func AppendBytes(col nativeblock.Column, data []byte, offsets []uint32) error {
	if len(offsets) == 0 {
		return nil
	}
	start := col.Rows()
	var prev uint32
	for i, end := range offsets {
		if end < prev || int(end) > len(data) {
			nativeblock.Truncate(col, start)
			return fmt.Errorf("nbconv: invalid byte offset %d at row %d", end, i)
		}
		s := string(data[prev:end])
		prev = end
		if err := col.AppendAny(s); err != nil {
			nativeblock.Truncate(col, start)
			return err
		}
	}
	return nil
}

// BuildInsertBlock constructs an empty *nativeblock.Block matching a query.InsertSpec.
func BuildInsertBlock(spec query.InsertSpec) (*nativeblock.Block, error) {
	cols := make([]nativeblock.NamedColumn, len(spec.Columns))
	for i, c := range spec.Columns {
		var nc nativeblock.Column
		var err error
		if c.Type.Valid() {
			nc, err = nativeblock.InferColumnDesc(c.Type)
		} else {
			nc, err = nativeblock.InferColumn(c.TypeSQL)
		}
		if err != nil {
			return nil, fmt.Errorf("nbconv: insert column %q: %w", c.Name, err)
		}
		cols[i] = nativeblock.NamedColumn{Name: c.Name, Column: nc}
	}
	return nativeblock.NewBlock(cols...)
}

// ExternalTableBlock converts a Layer 3 query.ExternalTableSpec into a *nativeblock.Block
// for Native TCP external table transmission.
func ExternalTableBlock(ext query.ExternalTableSpec) (*nativeblock.Block, error) {
	if strings.EqualFold(ext.Format, "Native") {
		var blk nativeblock.Block
		if err := blk.DecodeFrom(bytes.NewReader(ext.Data), nativeblock.RevisionTCP); err != nil {
			return nil, err
		}
		return &blk, nil
	}
	cols := make([]nativeblock.NamedColumn, len(ext.Columns))
	descs := make([]chtype.TypeDesc, len(ext.Columns))
	for i, c := range ext.Columns {
		td := c.Type
		if !td.Valid() {
			var err error
			td, err = chtype.Parse(c.TypeSQL)
			if err != nil {
				return nil, fmt.Errorf("nbconv: external table %q column %q: %w", ext.Name, c.Name, err)
			}
		}
		descs[i] = td
		nc, err := nativeblock.InferColumnDesc(td)
		if err != nil {
			return nil, fmt.Errorf("nbconv: external table %q column %q: %w", ext.Name, c.Name, err)
		}
		cols[i] = nativeblock.NamedColumn{Name: c.Name, Column: nc}
	}
	if len(ext.Data) == 0 {
		return nativeblock.NewBlock(cols...)
	}
	format := ext.Format
	if format == "" {
		format = "TabSeparated"
	}
	switch {
	case strings.EqualFold(format, "JSONEachRow"):
		sc := bufio.NewScanner(bytes.NewReader(ext.Data))
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var obj map[string]jsontext.Value
			if err := jsonv2.Unmarshal(line, &obj); err != nil {
				return nil, fmt.Errorf("nbconv: external table %q JSONEachRow: %w", ext.Name, err)
			}
			if obj == nil {
				return nil, fmt.Errorf("nbconv: external table %q JSONEachRow: expected JSON object", ext.Name)
			}
			for i, c := range ext.Columns {
				raw, exists := obj[c.Name]
				if !exists {
					if err := nativeblock.AppendZero(cols[i].Column); err != nil {
						return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, c.Name, err)
					}
					continue
				}
				if err := nativeblock.AppendJSON(cols[i].Column, raw); err != nil {
					return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, c.Name, err)
				}
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	case strings.EqualFold(format, "TabSeparated"), strings.EqualFold(format, "TSV"):
		sc := bufio.NewScanner(bytes.NewReader(ext.Data))
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) != len(cols) {
				return nil, fmt.Errorf("nbconv: external table %q row has %d fields, expected %d", ext.Name, len(parts), len(cols))
			}
			for i, part := range parts {
				val, err := parseTSVCell(part, descs[i])
				if err != nil {
					return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, ext.Columns[i].Name, err)
				}
				if err := cols[i].Column.AppendAny(val); err != nil {
					return nil, fmt.Errorf("nbconv: external table %q col %q: %w", ext.Name, ext.Columns[i].Name, err)
				}
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("nbconv: unsupported external table format %q for Native TCP", format)
	}
	return nativeblock.NewBlock(cols...)
}

func unwrapTSVType(td chtype.TypeDesc) (base chtype.TypeDesc, isNullable bool) {
	base = td
	for {
		switch base.Kind() {
		case chtype.Nullable:
			isNullable = true
			base = base.Elem()
		case chtype.LowCardinality, chtype.SimpleAggregateFunction:
			base = base.Elem()
		default:
			return base, isNullable
		}
	}
}

func parseTSVCell(s string, rawTD chtype.TypeDesc) (any, error) {
	td, isNullable := unwrapTSVType(rawTD)
	if isNullable && s == `\N` {
		return nil, nil
	}
	if unit, ok := td.Kind().IntervalUnit(); ok {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, err
		}
		return cktype.NewInterval(n, unit)
	}
	switch td.Kind() {
	case chtype.String, chtype.FixedString, chtype.Enum8, chtype.Enum16:
		return unescapeTSV(s), nil
	case chtype.Int8:
		v, err := strconv.ParseInt(s, 10, 8)
		return int8(v), err
	case chtype.Int16:
		v, err := strconv.ParseInt(s, 10, 16)
		return int16(v), err
	case chtype.Int32:
		v, err := strconv.ParseInt(s, 10, 32)
		return int32(v), err
	case chtype.Int64:
		return strconv.ParseInt(s, 10, 64)
	case chtype.Int128:
		return cktype.ParseInt128(s)
	case chtype.Int256:
		return cktype.ParseInt256(s)
	case chtype.UInt8:
		v, err := strconv.ParseUint(s, 10, 8)
		return uint8(v), err
	case chtype.UInt16:
		v, err := strconv.ParseUint(s, 10, 16)
		return uint16(v), err
	case chtype.UInt32:
		v, err := strconv.ParseUint(s, 10, 32)
		return uint32(v), err
	case chtype.UInt64:
		return strconv.ParseUint(s, 10, 64)
	case chtype.UInt128:
		return cktype.ParseUInt128(s)
	case chtype.UInt256:
		return cktype.ParseUInt256(s)
	case chtype.Float32:
		if f, ok := chtype.ParseSpecialFloat(s); ok {
			return float32(f), nil
		}
		v, err := strconv.ParseFloat(s, 32)
		return float32(v), err
	case chtype.Float64:
		if f, ok := chtype.ParseSpecialFloat(s); ok {
			return f, nil
		}
		return strconv.ParseFloat(s, 64)
	case chtype.BFloat16:
		var bf cktype.BFloat16
		err := bf.UnmarshalText([]byte(s))
		return bf, err
	case chtype.Bool:
		if s == "1" || strings.EqualFold(s, "true") {
			return true, nil
		}
		if s == "0" || strings.EqualFold(s, "false") {
			return false, nil
		}
		return false, fmt.Errorf("nbconv: invalid Bool TSV value %q", s)
	case chtype.Decimal:
		return cktype.ParseDecimal(s)
	case chtype.UUID:
		return cktype.ParseUUID(s)
	case chtype.IPv4:
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Addr{}, err
		}
		if !addr.Is4() {
			return netip.Addr{}, fmt.Errorf("nbconv: %q is not IPv4", s)
		}
		return addr, nil
	case chtype.IPv6:
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return netip.Addr{}, err
		}
		if !addr.Is6() || addr.Zone() != "" {
			return netip.Addr{}, fmt.Errorf("nbconv: %q is not unzoned IPv6", s)
		}
		return addr, nil
	case chtype.Date:
		return cktype.ParseDate(s)
	case chtype.Date32:
		return cktype.ParseDate32(s)
	case chtype.DateTime, chtype.DateTime32:
		loc, err := td.Location()
		if err != nil {
			return nil, err
		}
		dt, err := cktype.ParseDateTime64(s, 0, cktype.WithLocation(loc))
		if err != nil {
			return nil, err
		}
		return dt.Time(), nil
	case chtype.DateTime64:
		spec, err := td.DateTime64Spec()
		if err != nil {
			return nil, err
		}
		return cktype.ParseDateTime64(s, spec.Precision, cktype.WithLocation(spec.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
	case chtype.Time:
		return cktype.ParseTime(s)
	case chtype.Time64:
		return cktype.ParseTime64(s, td.Precision())
	case chtype.JSON, chtype.Object:
		return cktype.ParseJSONDoc([]byte(s))
	default:
		return s, nil
	}
}

func unescapeTSV(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '0':
			b.WriteByte(0)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case 'a':
			b.WriteByte('\a')
		case 'e':
			b.WriteByte(0x1b)
		case '\\':
			b.WriteByte('\\')
		case '\'':
			b.WriteByte('\'')
		case 'x':
			if i+2 < len(s) {
				if hi, ok1 := unhex(s[i+1]); ok1 {
					if lo, ok2 := unhex(s[i+2]); ok2 {
						b.WriteByte((hi << 4) | lo)
						i += 2
						continue
					}
				}
			}
			b.WriteByte('x')
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
