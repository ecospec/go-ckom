package sqlcompat

import (
	"database/sql"
	"database/sql/driver"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

type rows struct {
	conn *conn
	raw  *ckom.RawRows
	cols []ckom.ColumnMeta
}

func (r *rows) Columns() []string {
	names := make([]string, len(r.cols))
	for i, col := range r.cols {
		names[i] = col.Name
	}
	return names
}

func (r *rows) Close() error { return r.conn.streamError(r.raw.Close()) }

func (r *rows) Next(dest []driver.Value) error {
	if len(dest) != len(r.cols) {
		return fmt.Errorf("sqlcompat: expected %d destinations, got %d", len(r.cols), len(dest))
	}
	if !r.raw.Next() {
		if err := r.raw.Err(); err != nil {
			return r.conn.streamError(err)
		}
		return io.EOF
	}
	cells := r.raw.Row()
	if len(cells) != len(r.cols) {
		return r.conn.streamError(fmt.Errorf("sqlcompat: expected %d cells, got %d", len(r.cols), len(cells)))
	}
	for i, cell := range cells {
		col := r.cols[i]
		value, err := sqlValue(cell, col.Type.UnwrapValue(), r.conn.connector.options.strictUInt64)
		if err != nil {
			return r.conn.streamError(fmt.Errorf("sqlcompat: column %q (%s): %w", col.Name, col.Type, err))
		}
		dest[i] = value
	}
	return nil
}

var (
	signedWidths   = map[string]int{"Int8": 8, "Int16": 16, "Int32": 32, "Int64": 64}
	unsignedWidths = map[string]int{"UInt8": 8, "UInt16": 16, "UInt32": 32, "UInt64": 64}
)

func sqlValue(value any, typ ckom.TypeInfo, strictUInt64 bool) (driver.Value, error) {
	if value == nil {
		return nil, nil
	}
	// RawRows exposes HTTP numbers as json.Number. Keep their exact spelling
	// when passing them to the ClickHouse scalar codecs.
	if n, ok := value.(stdjson.Number); ok && typ.Valid() {
		value = n.String()
	}
	kind := typ.Kind()
	if bits := signedWidths[kind]; bits != 0 {
		return strconv.ParseInt(numberText(value), 10, bits)
	}
	if bits := unsignedWidths[kind]; bits != 0 {
		v, err := strconv.ParseUint(numberText(value), 10, bits)
		if err != nil {
			return nil, err
		}
		return sqlUInt64(v, strictUInt64)
	}
	switch kind {
	case "Bool":
		if text := numberText(value); text == "0" || text == "1" {
			return text == "1", nil
		}
		return driver.Bool.ConvertValue(value)
	case "Int128":
		return scanTextValue(new(cktype.Int128), value)
	case "UInt128":
		return scanTextValue(new(cktype.UInt128), value)
	case "Int256":
		return scanTextValue(new(cktype.Int256), value)
	case "UInt256":
		return scanTextValue(new(cktype.UInt256), value)
	case "Decimal":
		return decimalText(value, typ)
	case "Float32", "Float64":
		bits := 64
		if kind == "Float32" {
			bits = 32
		}
		v := reflect.ValueOf(value)
		if v.Kind() == reflect.Float32 || v.Kind() == reflect.Float64 {
			return v.Float(), nil
		}
		return strconv.ParseFloat(numberText(value), bits)
	case "BFloat16":
		var out cktype.BFloat16
		err := out.Scan(value)
		return float64(out.Float32()), err
	case "String", "FixedString", "Enum8", "Enum16":
		if buf, ok := value.([]byte); ok {
			return buf, nil
		}
		if text, ok := value.(string); ok {
			return text, nil
		}
		return nil, unsupportedCell(value)
	case "UUID":
		return scanTextValue(new(cktype.UUID), value)
	case "IPv4", "IPv6":
		addr, ok := value.(netip.Addr)
		if !ok {
			var err error
			addr, err = netip.ParseAddr(numberText(value))
			if err != nil {
				return nil, err
			}
		}
		if kind == "IPv4" && !addr.Is4() || kind == "IPv6" && (!addr.Is6() || addr.Zone() != "") {
			return nil, fmt.Errorf("sqlcompat: invalid %s address", kind)
		}
		return addr.String(), nil
	case "Date", "Date32":
		if t, ok := value.(time.Time); ok {
			y, m, d := t.Date()
			return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), nil
		}
		if kind == "Date" {
			var date cktype.Date
			err := date.Scan(value)
			return date.Time(), err
		}
		if date, ok := value.(cktype.Date32); ok {
			return date.Time(), nil
		}
		date, err := cktype.ParseDate32(numberText(value), cktype.WithWideDateRange())
		return date.Time(), err
	case "DateTime", "DateTime64":
		return instantValue(value, typ)
	case "Time":
		if v, ok := value.(cktype.Time); ok {
			return v.String(), nil
		}
		v, err := cktype.ParseTime(strings.TrimSuffix(numberText(value), "Z"))
		return v.String(), err
	case "Time64":
		if v, ok := value.(cktype.Time64); ok {
			return v.String(), nil
		}
		v, err := cktype.ParseTime64(strings.TrimSuffix(numberText(value), "Z"), typ.Precision())
		return v.String(), err
	case "Nothing", "Null":
		return nil, unsupportedCell(value)
	}
	if !typ.Valid() {
		return unknownValue(value, strictUInt64)
	}
	return compositeText(kind, value)
}

func sqlUInt64(n uint64, strict bool) (driver.Value, error) {
	if n <= math.MaxInt64 {
		return int64(n), nil
	}
	if strict {
		return nil, fmt.Errorf("sqlcompat: UInt64 overflow for int64")
	}
	return strconv.FormatUint(n, 10), nil
}

func numberText(value any) string {
	if b, ok := value.([]byte); ok {
		return string(b)
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.String:
		return v.String()
	default:
		return ""
	}
}

func scanTextValue(dest interface {
	sql.Scanner
	fmt.Stringer
}, value any) (driver.Value, error) {
	if err := dest.Scan(value); err != nil {
		return nil, err
	}
	return dest.String(), nil
}

func decimalText(value any, typ ckom.TypeInfo) (driver.Value, error) {
	var decimal cktype.Decimal
	if err := decimal.Scan(value); err != nil {
		return nil, err
	}
	decimal, err := decimal.Quantize(int32(typ.Scale()), cktype.RoundExact)
	if err != nil {
		return nil, err
	}
	text := decimal.String()
	digits := strings.TrimLeft(strings.ReplaceAll(strings.TrimPrefix(text, "-"), ".", ""), "0")
	if len(digits) > int(typ.Precision()) {
		return nil, fmt.Errorf("sqlcompat: value exceeds %s precision", typ)
	}
	return text, nil
}

func instantValue(value any, typ ckom.TypeInfo) (driver.Value, error) {
	switch v := value.(type) {
	case time.Time:
		return v, nil
	case cktype.DateTime64:
		return v.Time(), nil
	}
	loc := time.UTC
	if zone := typ.Timezone(); zone != "" {
		var err error
		loc, err = time.LoadLocation(zone)
		if err != nil {
			return nil, err
		}
	}
	text := numberText(value)
	if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
		if typ.Timezone() != "" {
			t = t.In(loc)
		}
		return t, nil
	}
	d, err := cktype.ParseDateTime64(text, typ.Precision(), cktype.WithLocation(loc), cktype.WithWideRange())
	return d.Time(), err
}

func unsupportedCell(value any) error { return fmt.Errorf("%w: %T", ErrUnsupportedValue, value) }

func unknownValue(value any, strict bool) (driver.Value, error) {
	switch v := value.(type) {
	case int64, float64, bool, []byte, string, time.Time:
		return v, nil
	case stdjson.Number:
		// Without type metadata the number could be a wide integer or decimal.
		return v.String(), nil
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return sqlUInt64(v.Uint(), strict)
	case reflect.Float32:
		return v.Float(), nil
	}
	return compositeText("", value)
}

// Composite values use JSON text. Native maps retain the ordered entry list
// and Native tagged values retain their type/value envelopes. Pre-serialized
// JSON/Object and opaque aggregate states supplied as text or bytes stay text.
func compositeText(kind string, value any) (driver.Value, error) {
	if v, ok := value.(interface{ IsNull() bool }); ok && v.IsNull() {
		return nil, nil
	}
	switch kind {
	case "JSON", "Object", "AggregateFunction":
		switch v := value.(type) {
		case string:
			return v, nil
		case []byte:
			return string(v), nil
		}
	}
	text, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedValue, err)
	}
	if string(text) == "null" {
		return nil, nil
	}
	return string(text), nil
}

func (r *rows) ColumnTypeDatabaseTypeName(index int) string {
	if typ := r.cols[index].Type; typ.Valid() {
		return typ.String()
	}
	return ""
}

func (r *rows) ColumnTypeNullable(index int) (nullable, ok bool) {
	typ := r.cols[index].Type
	return typ.IsNullable(), typ.Valid()
}

func (r *rows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	typ := r.cols[index].Type.UnwrapValue()
	if typ.Kind() == "Decimal" {
		return int64(typ.Precision()), int64(typ.Scale()), true
	}
	return 0, 0, false
}

func (r *rows) ColumnTypeLength(index int) (length int64, ok bool) {
	typ := r.cols[index].Type.UnwrapValue()
	if typ.Kind() == "FixedString" {
		return int64(typ.FixedLen()), true
	}
	return 0, false
}

func (r *rows) ColumnTypeScanType(index int) reflect.Type {
	typ := r.cols[index].Type
	if !typ.Valid() {
		return reflect.TypeFor[any]()
	}
	base := reflect.TypeFor[string]()
	switch kind := typ.UnwrapValue().Kind(); kind {
	case "Bool":
		base = reflect.TypeFor[bool]()
	case "Int8", "Int16", "Int32", "Int64", "UInt8", "UInt16", "UInt32":
		base = reflect.TypeFor[int64]()
	case "UInt64":
		base = reflect.TypeFor[uint64]()
	case "Float32", "Float64", "BFloat16":
		base = reflect.TypeFor[float64]()
	case "Date", "Date32", "DateTime", "DateTime64":
		base = reflect.TypeFor[time.Time]()
	case "Nothing", "Null":
		base = reflect.TypeFor[any]()
	}
	if typ.IsNullable() {
		return reflect.PointerTo(base)
	}
	return base
}

var (
	_ driver.Rows                           = (*rows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*rows)(nil)
	_ driver.RowsColumnTypeNullable         = (*rows)(nil)
	_ driver.RowsColumnTypePrecisionScale   = (*rows)(nil)
	_ driver.RowsColumnTypeLength           = (*rows)(nil)
	_ driver.RowsColumnTypeScanType         = (*rows)(nil)
)
