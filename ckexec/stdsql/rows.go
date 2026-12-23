package stdsql

import (
	"context"
	"database/sql/driver"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"strconv"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
)

type driverRows struct {
	ctx                        context.Context
	conn                       *sqlConn
	stream                     ckexec.BlockStream
	cols                       []ckexec.ColumnInfo
	colDescs                   []chtype.TypeDesc
	curBlock, totals, extremes ckexec.ColumnBlock
	rowIdx, resultSet          int // 0=primary, 1=totals, 2=extremes
	primaryEOF                 bool
}

func newDriverRows(ctx context.Context, c *sqlConn, stream ckexec.BlockStream) (*driverRows, error) {
	r := &driverRows{ctx: ctx, conn: c, stream: stream}
	if err := r.nextPrimaryBlock(true); err != nil && !errors.Is(err, io.EOF) {
		_ = stream.Close()
		return nil, err
	}
	if r.primaryEOF && r.totals != nil {
		r.setSchema(r.totals.Columns())
	}
	return r, nil
}
func nonEmptyBlock(b ckexec.ColumnBlock, ok bool) ckexec.ColumnBlock {
	if ok && b != nil && b.Rows() > 0 {
		return b
	}
	return nil
}
func (r *driverRows) nextPrimaryBlock(allowEmpty bool) error {
	blk, err := r.stream.NextBlock(r.ctx)
	if errors.Is(err, io.EOF) {
		r.primaryEOF, r.curBlock = true, nil
		r.totals, r.extremes = nonEmptyBlock(r.stream.Totals()), nonEmptyBlock(r.stream.Extremes())
		return io.EOF
	}
	if err != nil {
		return r.conn.streamError(err)
	}
	if blk != nil && (allowEmpty || blk.Rows() > 0) {
		r.curBlock, r.rowIdx = blk, 0
		if len(r.cols) == 0 {
			r.setSchema(blk.Columns())
		}
	}
	return nil
}
func (r *driverRows) setSchema(cols []ckexec.ColumnInfo) {
	r.cols, r.colDescs = cols, make([]chtype.TypeDesc, len(cols))
	for i, c := range cols {
		if c.Type != "" {
			r.colDescs[i], _ = chtype.Parse(c.Type)
		}
	}
}
func (r *driverRows) Columns() []string {
	out := make([]string, len(r.cols))
	for i, c := range r.cols {
		out[i] = c.Name
	}
	return out
}
func (r *driverRows) Close() error { return r.conn.streamError(r.stream.Close()) }
func (r *driverRows) Next(dest []driver.Value) error {
	if len(dest) != len(r.cols) {
		return fmt.Errorf("stdsql: expected %d destinations, got %d", len(r.cols), len(dest))
	}
	for r.curBlock == nil || r.rowIdx >= r.curBlock.Rows() {
		if r.resultSet > 0 || r.primaryEOF {
			return io.EOF
		}
		if err := r.nextPrimaryBlock(false); err != nil {
			return err
		}
	}
	row := r.rowIdx
	r.rowIdx++
	for i := range r.cols {
		cd, err := r.curBlock.Column(i)
		var cell any
		if err == nil {
			cell, err = cd.Cell(row)
		}
		if err == nil {
			dest[i], err = cellToDriverValue(cell, r.conn.connector.opts.strictUInt64)
		}
		if err != nil {
			return r.conn.streamError(fmt.Errorf("stdsql: column %q: %w", r.cols[i].Name, err))
		}
	}
	return nil
}
func (r *driverRows) nextAux() (int, ckexec.ColumnBlock) {
	if r.resultSet == 0 {
		for !r.primaryEOF && r.nextPrimaryBlock(true) == nil {
		}
		r.primaryEOF = true
		if r.totals != nil {
			return 1, r.totals
		}
	}
	if r.resultSet <= 1 && r.extremes != nil {
		return 2, r.extremes
	}
	return 0, nil
}
func (r *driverRows) HasNextResultSet() bool { _, b := r.nextAux(); return b != nil }
func (r *driverRows) NextResultSet() error {
	set, b := r.nextAux()
	if b == nil {
		return io.EOF
	}
	r.resultSet, r.curBlock, r.rowIdx = set, b, 0
	r.setSchema(b.Columns())
	return nil
}
func (r *driverRows) descPair(i int) (raw, inner chtype.TypeDesc, ok bool) {
	if i >= 0 && i < len(r.colDescs) && r.colDescs[i].Valid() {
		return r.colDescs[i], chtype.UnwrapValueType(r.colDescs[i]), true
	}
	return chtype.TypeDesc{}, chtype.TypeDesc{}, false
}
func isNullableDesc(td chtype.TypeDesc) bool {
	return td.Kind() == chtype.Nullable || (td.Kind() == chtype.LowCardinality && td.Elem().Kind() == chtype.Nullable)
}
func (r *driverRows) ColumnTypeDatabaseTypeName(i int) string {
	if td, _, ok := r.descPair(i); ok {
		return td.Format()
	}
	if i >= 0 && i < len(r.cols) {
		return r.cols[i].Type
	}
	return ""
}
func (r *driverRows) ColumnTypeNullable(i int) (bool, bool) {
	td, _, ok := r.descPair(i)
	return ok && isNullableDesc(td), ok
}
func (r *driverRows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	if _, u, ok := r.descPair(i); ok && u.Kind() == chtype.Decimal {
		s := u.DecimalSpec()
		return int64(s.Precision), int64(s.Scale), true
	}
	return 0, 0, false
}
func (r *driverRows) ColumnTypeLength(i int) (int64, bool) {
	if _, u, ok := r.descPair(i); ok && u.Kind() == chtype.FixedString {
		return int64(u.FixedLen()), true
	}
	return 0, false
}

var scanTypeMap = map[chtype.Kind]reflect.Type{
	chtype.Bool: reflect.TypeFor[bool](), chtype.Int8: reflect.TypeFor[int64](), chtype.Int16: reflect.TypeFor[int64](), chtype.Int32: reflect.TypeFor[int64](),
	chtype.Int64: reflect.TypeFor[int64](), chtype.UInt8: reflect.TypeFor[int64](), chtype.UInt16: reflect.TypeFor[int64](), chtype.UInt32: reflect.TypeFor[int64](),
	chtype.UInt64: reflect.TypeFor[uint64](), chtype.Float32: reflect.TypeFor[float64](), chtype.Float64: reflect.TypeFor[float64](), chtype.BFloat16: reflect.TypeFor[float64](),
	chtype.Date: reflect.TypeFor[time.Time](), chtype.Date32: reflect.TypeFor[time.Time](), chtype.DateTime: reflect.TypeFor[time.Time](), chtype.DateTime32: reflect.TypeFor[time.Time](),
	chtype.DateTime64: reflect.TypeFor[time.Time](), chtype.Nothing: reflect.TypeFor[any](), chtype.Null: reflect.TypeFor[any](),
}

func (r *driverRows) ColumnTypeScanType(i int) reflect.Type {
	td, u, ok := r.descPair(i)
	if !ok {
		return reflect.TypeFor[any]()
	}
	base := scanTypeMap[u.Kind()]
	if base == nil {
		base = reflect.TypeFor[string]()
	}
	if isNullableDesc(td) {
		return reflect.PointerTo(base)
	}
	return base
}
func scalarToDriverValue(val any, strictUInt64 bool) (driver.Value, bool, error) {
	switch v := val.(type) {
	case bool, int64, float64, []byte, string, time.Time:
		return v, true, nil
	case int, int8, int16, int32:
		return reflect.ValueOf(val).Int(), true, nil
	case uint, uint8, uint16, uint32, uint64:
		if u := reflect.ValueOf(val).Uint(); u <= math.MaxInt64 {
			return int64(u), true, nil
		} else if strictUInt64 {
			return nil, true, fmt.Errorf("stdsql: UInt64 %d overflows int64", u)
		} else {
			return strconv.FormatUint(u, 10), true, nil
		}
	case float32:
		return float64(v), true, nil
	}
	return nil, false, nil
}
func cellToDriverValue(val any, strictUInt64 bool) (driver.Value, error) {
	if raw, ok := val.(jsontext.Value); ok {
		if len(raw) == 0 || raw.Kind() == 'n' {
			return nil, nil
		}
		if raw.Kind() == '0' {
			return string(raw), nil
		}
		if err := jsonv2.Unmarshal(raw, &val); err != nil {
			return nil, err
		}
	}
	if val == nil {
		return nil, nil
	}
	if num, ok := val.(stdjson.Number); ok {
		return num.String(), nil
	}
	if inner, unwrapped, _ := unwrapWrapper(val, false); unwrapped {
		return cellToDriverValue(inner, strictUInt64)
	}
	if dv, ok, err := scalarToDriverValue(val, strictUInt64); ok {
		return dv, err
	}
	switch v := val.(type) {
	case interface{ Time() time.Time }:
		return v.Time(), nil
	case cktype.Ticks64:
		return v.Time()
	case netip.Addr:
		return v.String(), nil
	case interface{ SQLValue() (any, error) }:
		return v.SQLValue()
	}
	text, err := jsonv2.Marshal(val, jsonv2.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("%w: %T: %w", ErrUnsupportedValue, val, err)
	}
	if string(text) == "null" {
		return nil, nil
	}
	return string(text), nil
}
