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
	ctx        context.Context
	conn       *sqlConn
	stream     ckexec.BlockStream
	cols       []ckexec.ColumnInfo
	colDescs   []chtype.TypeDesc
	curBlock   ckexec.ColumnBlock
	rowIdx     int
	primaryEOF bool
	resultSet  int // 0 = primary, 1 = totals, 2 = extremes
	totals     ckexec.ColumnBlock
	extremes   ckexec.ColumnBlock
}

func newDriverRows(ctx context.Context, c *sqlConn, stream ckexec.BlockStream) (*driverRows, error) {
	r := &driverRows{
		ctx:    ctx,
		conn:   c,
		stream: stream,
	}
	// Prime the first block so Columns() metadata is immediately available to database/sql.
	blk, err := stream.NextBlock(ctx)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = stream.Close()
		return nil, c.streamError(err)
	}
	if errors.Is(err, io.EOF) {
		r.primaryEOF = true
		r.captureAuxiliary()
		if r.totals != nil {
			r.setSchema(r.totals.Columns())
		}
		return r, nil
	}
	if blk != nil {
		r.curBlock = blk
		r.setSchema(blk.Columns())
	}
	return r, nil
}

func (r *driverRows) setSchema(cols []ckexec.ColumnInfo) {
	r.cols = cols
	r.colDescs = make([]chtype.TypeDesc, len(cols))
	for i, c := range cols {
		if c.Type != "" {
			if td, err := chtype.Parse(c.Type); err == nil {
				r.colDescs[i] = td
			}
		}
	}
}

func (r *driverRows) captureAuxiliary() {
	if r.totals == nil {
		if tb, ok := r.stream.Totals(); ok && tb != nil && tb.Rows() > 0 {
			r.totals = tb
		}
	}
	if r.extremes == nil {
		if eb, ok := r.stream.Extremes(); ok && eb != nil && eb.Rows() > 0 {
			r.extremes = eb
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

func (r *driverRows) Close() error {
	return r.conn.streamError(r.stream.Close())
}

func (r *driverRows) Next(dest []driver.Value) error {
	if len(dest) != len(r.cols) {
		return fmt.Errorf("stdsql: expected %d destinations, got %d", len(r.cols), len(dest))
	}
	for {
		if r.curBlock != nil && r.rowIdx < r.curBlock.Rows() {
			row := r.rowIdx
			r.rowIdx++
			for i := range r.cols {
				cd, err := r.curBlock.Column(i)
				if err != nil {
					return r.conn.streamError(err)
				}
				cell, err := cd.Cell(row)
				if err != nil {
					return r.conn.streamError(err)
				}
				dv, err := cellToDriverValue(cell, r.colDescs[i], r.conn.connector.opts.strictUInt64)
				if err != nil {
					return r.conn.streamError(fmt.Errorf("stdsql: column %q: %w", r.cols[i].Name, err))
				}
				dest[i] = dv
			}
			return nil
		}
		if r.resultSet > 0 || r.primaryEOF {
			return io.EOF
		}
		blk, err := r.stream.NextBlock(r.ctx)
		if errors.Is(err, io.EOF) {
			r.primaryEOF = true
			r.curBlock = nil
			r.captureAuxiliary()
			return io.EOF
		}
		if err != nil {
			return r.conn.streamError(err)
		}
		if blk == nil || blk.Rows() == 0 {
			continue
		}
		r.curBlock = blk
		r.rowIdx = 0
		if len(r.cols) == 0 {
			r.setSchema(blk.Columns())
		}
	}
}

// HasNextResultSet implements driver.RowsNextResultSet so ClickHouse WITH TOTALS
// (and EXTREMES) are surfaced cleanly through (*sql.Rows).NextResultSet().
func (r *driverRows) HasNextResultSet() bool {
	if r.resultSet == 0 {
		if !r.primaryEOF {
			// Drain primary if caller calls NextResultSet() early.
			for {
				blk, err := r.stream.NextBlock(r.ctx)
				if err != nil {
					r.primaryEOF = true
					break
				}
				if blk != nil && len(r.cols) == 0 {
					r.setSchema(blk.Columns())
				}
			}
			r.captureAuxiliary()
		}
		return r.totals != nil || r.extremes != nil
	}
	if r.resultSet == 1 {
		return r.extremes != nil
	}
	return false
}

// NextResultSet advances to ClickHouse WITH TOTALS (result set 1) or EXTREMES (result set 2).
func (r *driverRows) NextResultSet() error {
	if r.resultSet == 0 {
		if !r.primaryEOF {
			for {
				if _, err := r.stream.NextBlock(r.ctx); err != nil {
					r.primaryEOF = true
					break
				}
			}
			r.captureAuxiliary()
		}
		if r.totals != nil {
			r.resultSet = 1
			r.curBlock = r.totals
			r.rowIdx = 0
			r.setSchema(r.totals.Columns())
			return nil
		}
		if r.extremes != nil {
			r.resultSet = 2
			r.curBlock = r.extremes
			r.rowIdx = 0
			r.setSchema(r.extremes.Columns())
			return nil
		}
		return io.EOF
	}
	if r.resultSet == 1 && r.extremes != nil {
		r.resultSet = 2
		r.curBlock = r.extremes
		r.rowIdx = 0
		r.setSchema(r.extremes.Columns())
		return nil
	}
	return io.EOF
}

func (r *driverRows) ColumnTypeDatabaseTypeName(index int) string {
	if index < 0 || index >= len(r.cols) {
		return ""
	}
	if r.colDescs[index].Valid() {
		return r.colDescs[index].Format()
	}
	return r.cols[index].Type
}

func (r *driverRows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if index < 0 || index >= len(r.colDescs) || !r.colDescs[index].Valid() {
		return false, false
	}
	return isNullableDesc(r.colDescs[index]), true
}

func (r *driverRows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	if index < 0 || index >= len(r.colDescs) || !r.colDescs[index].Valid() {
		return 0, 0, false
	}
	td := unwrapTypeDesc(r.colDescs[index])
	if td.Kind() == chtype.Decimal {
		spec := td.DecimalSpec()
		return int64(spec.Precision), int64(spec.Scale), true
	}
	return 0, 0, false
}

func (r *driverRows) ColumnTypeLength(index int) (length int64, ok bool) {
	if index < 0 || index >= len(r.colDescs) || !r.colDescs[index].Valid() {
		return 0, false
	}
	td := unwrapTypeDesc(r.colDescs[index])
	if td.Kind() == chtype.FixedString {
		return int64(td.FixedLen()), true
	}
	return 0, false
}

func (r *driverRows) ColumnTypeScanType(index int) reflect.Type {
	if index < 0 || index >= len(r.colDescs) || !r.colDescs[index].Valid() {
		return reflect.TypeFor[any]()
	}
	td := r.colDescs[index]
	base := reflect.TypeFor[string]()
	switch unwrapTypeDesc(td).Kind() {
	case chtype.Bool:
		base = reflect.TypeFor[bool]()
	case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.UInt8, chtype.UInt16, chtype.UInt32:
		base = reflect.TypeFor[int64]()
	case chtype.UInt64:
		base = reflect.TypeFor[uint64]()
	case chtype.Float32, chtype.Float64, chtype.BFloat16:
		base = reflect.TypeFor[float64]()
	case chtype.Date, chtype.Date32, chtype.DateTime, chtype.DateTime32, chtype.DateTime64:
		base = reflect.TypeFor[time.Time]()
	case chtype.Nothing, chtype.Null:
		base = reflect.TypeFor[any]()
	}
	if isNullableDesc(td) {
		return reflect.PointerTo(base)
	}
	return base
}

func isNullableDesc(td chtype.TypeDesc) bool {
	if td.Kind() == chtype.Nullable {
		return true
	}
	return td.Kind() == chtype.LowCardinality && td.Elem().Kind() == chtype.Nullable
}

func unwrapTypeDesc(td chtype.TypeDesc) chtype.TypeDesc {
	for td.Kind() == chtype.Nullable || td.Kind() == chtype.LowCardinality {
		td = td.Elem()
	}
	return td
}

func cellToDriverValue(val any, td chtype.TypeDesc, strictUInt64 bool) (driver.Value, error) {
	if val == nil {
		return nil, nil
	}
	if raw, ok := val.(jsontext.Value); ok {
		if len(raw) == 0 || raw.Kind() == 'n' {
			return nil, nil
		}
		if raw.Kind() == '0' {
			val = stdjson.Number(raw)
		} else {
			var decoded any
			if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
				return nil, err
			}
			val = decoded
		}
	}
	if val == nil {
		return nil, nil
	}
	if num, ok := val.(stdjson.Number); ok {
		val = num.String()
	}
	if nul, ok := val.(interface {
		IsNull() bool
		AnyValue() (any, bool)
	}); ok {
		if nul.IsNull() {
			return nil, nil
		}
		inner, _ := nul.AnyValue()
		return cellToDriverValue(inner, td, strictUInt64)
	}
	if opt, ok := val.(interface {
		State() cktype.OptionState
		AnyValue() (any, bool)
	}); ok {
		if opt.State() != cktype.Present {
			return nil, nil
		}
		inner, _ := opt.AnyValue()
		return cellToDriverValue(inner, td, strictUInt64)
	}

	switch v := val.(type) {
	case bool, int64, float64, []byte, string, time.Time:
		return v, nil
	case int:
		return int64(v), nil
	case int8:
		return int64(v), nil
	case int16:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case uint8:
		return int64(v), nil
	case uint16:
		return int64(v), nil
	case uint32:
		return int64(v), nil
	case uint:
		return uint64ToDriver(uint64(v), strictUInt64)
	case uint64:
		return uint64ToDriver(v, strictUInt64)
	case float32:
		return float64(v), nil
	case cktype.BFloat16:
		return float64(v.Float32()), nil
	case cktype.Date:
		return v.Time(), nil
	case cktype.Date32:
		return v.Time(), nil
	case cktype.DateTime64:
		return v.Time(), nil
	case cktype.Ticks64:
		return v.Time()
	case cktype.Decimal:
		return v.String(), nil
	case cktype.UUID:
		return v.String(), nil
	case cktype.Int128:
		return v.String(), nil
	case cktype.UInt128:
		return v.String(), nil
	case cktype.Int256:
		return v.String(), nil
	case cktype.UInt256:
		return v.String(), nil
	case cktype.Time:
		return v.String(), nil
	case cktype.Time64:
		return v.String(), nil
	case netip.Addr:
		return v.String(), nil
	}

	if sv, ok := val.(interface{ SQLValue() (any, error) }); ok {
		return sv.SQLValue()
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

func uint64ToDriver(u uint64, strict bool) (driver.Value, error) {
	if u <= math.MaxInt64 {
		return int64(u), nil
	}
	if strict {
		return nil, fmt.Errorf("stdsql: UInt64 %d overflows int64", u)
	}
	return strconv.FormatUint(u, 10), nil
}

var (
	_ driver.Rows                           = (*driverRows)(nil)
	_ driver.RowsNextResultSet              = (*driverRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*driverRows)(nil)
	_ driver.RowsColumnTypeNullable         = (*driverRows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*driverRows)(nil)
	_ driver.RowsColumnTypeLength           = (*driverRows)(nil)
	_ driver.RowsColumnTypeScanType         = (*driverRows)(nil)
)
