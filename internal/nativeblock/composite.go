package nativeblock

import (
	"cmp"
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/internal/wire"
)

func checkNullMask(nulls []byte) error {
	for _, b := range nulls {
		if b > 1 {
			return wire.ErrInvalidBool
		}
	}
	return nil
}

type ColNullable struct {
	Nulls []byte
	Inner Column
}

func (c *ColNullable) Type() string                            { return "Nullable(" + c.Inner.Type() + ")" }
func (c *ColNullable) Rows() int                               { return len(c.Nulls) }
func (c *ColNullable) Reset()                                  { c.Nulls = c.Nulls[:0]; c.Inner.Reset() }
func (c *ColNullable) truncate(n int)                          { c.Nulls = c.Nulls[:n]; truncate(c.Inner, n) }
func (c *ColNullable) validateEncode() error                   { return checkNullMask(c.Nulls) }
func (c *ColNullable) encodeState(w output) error              { return encodeStates(w, c.Inner) }
func (c *ColNullable) decodeState(r *wire.Reader, d int) error { return decodeStates(r, d, c.Inner) }
func (c *ColNullable) appendDefault() error {
	if err := appendDefault(c.Inner); err != nil {
		return err
	}
	c.Nulls = append(c.Nulls, 1)
	return nil
}
func (c *ColNullable) AppendAny(v any) error {
	v, err := nullableValue(v)
	if err != nil {
		return err
	}
	if v == nil {
		return c.appendDefault()
	}
	if err := c.Inner.AppendAny(v); err != nil {
		return err
	}
	c.Nulls = append(c.Nulls, 0)
	return nil
}
func (c *ColNullable) RowAny(row int) any {
	if c.Nulls[row] != 0 {
		return nil
	}
	return c.Inner.RowAny(row)
}
func (c *ColNullable) encode(w output) error {
	if err := checkChildren(c.Rows(), c.Inner); err != nil {
		return err
	}
	if err := checkNullMask(c.Nulls); err != nil {
		return err
	}
	if err := w.raw(c.Nulls); err != nil {
		return err
	}
	return writeColumn(w, c.Inner)
}
func (c *ColNullable) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	nulls, err := r.ReadRaw(rows)
	if err != nil {
		return err
	}
	if err := checkNullMask(nulls); err != nil {
		return err
	}
	c.Nulls = append(c.Nulls[:0], nulls...)
	if mc, ok := c.Inner.(maskedColumn); ok {
		return mc.decodeColumnMasked(r, rows, c.Nulls)
	}
	return c.Inner.DecodeColumn(r, rows)
}

func offsetEnd(offsets []uint64, row int) int {
	if row < 0 {
		return 0
	}
	return int(offsets[row])
}
func checkOffsets(offsets []uint64, end *uint64) error {
	for _, offset := range offsets {
		if offset < *end {
			return fmt.Errorf("nativeblock: decreasing cumulative offset")
		}
		if offset > maxItems {
			return wire.ErrSizeLimitExceeded
		}
		*end = offset
	}
	return nil
}
func writeOffsetColumns(w output, offsets []uint64, children ...Column) error {
	var end uint64
	if err := checkOffsets(offsets, &end); err != nil {
		return err
	}
	if err := checkChildren(int(end), children...); err != nil {
		return err
	}
	if err := writeFixed(w, offsets); err != nil {
		return err
	}
	for _, child := range children {
		if err := writeColumn(w, child); err != nil {
			return err
		}
	}
	return w.Err()
}
func readOffsetColumns(r *wire.Reader, rows int, offsets *[]uint64, children ...Column) error {
	v := values[uint64]{Data: (*offsets)[:0]}
	var end uint64
	if err := readFixed(&v, r, rows, func(part []uint64) error { return checkOffsets(part, &end) }); err != nil {
		return err
	}
	*offsets = v.Data
	for _, child := range children {
		if err := child.DecodeColumn(r, int(end)); err != nil {
			return err
		}
	}
	return nil
}

type ColArray struct {
	Offsets []uint64
	Values  Column
	decl    string
}

func (c *ColArray) Type() string { return cmp.Or(c.decl, "Array("+c.Values.Type()+")") }
func (c *ColArray) Rows() int    { return len(c.Offsets) }
func (c *ColArray) Reset()       { c.Offsets = c.Offsets[:0]; c.Values.Reset() }
func (c *ColArray) truncate(n int) {
	truncate(c.Values, offsetEnd(c.Offsets, n-1))
	c.Offsets = c.Offsets[:n]
}
func (c *ColArray) appendDefault() error {
	c.Offsets = append(c.Offsets, uint64(c.Values.Rows()))
	return nil
}
func (c *ColArray) encode(w output) error { return writeOffsetColumns(w, c.Offsets, c.Values) }
func (c *ColArray) DecodeColumn(r *wire.Reader, n int) error {
	return readOffsetColumns(r, n, &c.Offsets, c.Values)
}
func (c *ColArray) encodeState(w output) error              { return encodeStates(w, c.Values) }
func (c *ColArray) decodeState(r *wire.Reader, d int) error { return decodeStates(r, d, c.Values) }

// ByteValues returns row offsets and the contiguous backing data for Array(UInt8).
func (c *ColArray) ByteValues() ([]uint64, []byte, bool) {
	if child, ok := c.Values.(*ColUInt8); ok && child != nil {
		return c.Offsets, child.Values(), true
	}
	return nil, nil, false
}
func (c *ColArray) AppendByteSlices(rows [][]byte) error {
	child, ok := c.Values.(*ColUInt8)
	if !ok || child == nil {
		return fmt.Errorf("nativeblock: byte slices require Array(UInt8)")
	}
	end := child.Rows()
	for _, row := range rows {
		if len(row) > maxItems-end {
			return wire.ErrSizeLimitExceeded
		}
		end += len(row)
	}
	child.Data, c.Offsets = slices.Grow(child.Data, end-child.Rows()), slices.Grow(c.Offsets, len(rows))
	for _, row := range rows {
		child.Data = append(child.Data, row...)
		c.Offsets = append(c.Offsets, uint64(child.Rows()))
	}
	return nil
}
func (c *ColArray) AppendAny(v any) error {
	if row, ok := v.([]byte); ok {
		if child, ok := c.Values.(*ColUInt8); ok && child != nil {
			if len(row) > maxItems-child.Rows() {
				return wire.ErrSizeLimitExceeded
			}
			child.Data = append(child.Data, row...)
			return c.appendDefault()
		}
	}
	seq := reflect.ValueOf(v)
	if !seq.IsValid() || (seq.Kind() != reflect.Array && seq.Kind() != reflect.Slice) {
		return badValue(c.Type(), v)
	}
	start := c.Values.Rows()
	if seq.Len() > maxItems-start {
		return wire.ErrSizeLimitExceeded
	}
	for i := range seq.Len() {
		if err := c.Values.AppendAny(seq.Index(i).Interface()); err != nil {
			truncate(c.Values, start)
			return fmt.Errorf("nativeblock: Array item %d: %w", i, err)
		}
	}
	return c.appendDefault()
}
func (c *ColArray) RowAny(row int) any {
	start, end := offsetEnd(c.Offsets, row-1), offsetEnd(c.Offsets, row)
	out := make([]any, end-start)
	for i := range out {
		out[i] = c.Values.RowAny(start + i)
	}
	return out
}

type ColTuple struct {
	Fields []NamedColumn
	rows   int
}

func (c *ColTuple) Type() string {
	parts := make([]string, len(c.Fields))
	for i, f := range c.Fields {
		parts[i] = f.Column.Type()
		if f.Name != "" {
			name := f.Name
			if sqllex.ValidateIdentifier(name) != nil {
				name, _ = sqllex.QuoteBacktick(name)
			}
			parts[i] = name + " " + parts[i]
		}
	}
	return "Tuple(" + strings.Join(parts, ", ") + ")"
}
func (c *ColTuple) Rows() int {
	if len(c.Fields) > 0 {
		return c.Fields[0].Column.Rows()
	}
	return c.rows
}
func (c *ColTuple) Reset() {
	for _, f := range c.Fields {
		f.Column.Reset()
	}
	c.rows = 0
}
func (c *ColTuple) truncate(n int) {
	for _, f := range c.Fields {
		truncate(f.Column, n)
	}
	c.rows = n
}
func (c *ColTuple) appendDefault() error {
	start := c.Rows()
	for _, f := range c.Fields {
		if err := appendDefault(f.Column); err != nil {
			c.truncate(start)
			return err
		}
	}
	c.rows++
	return nil
}

// Tuple rows accept ordered slices/arrays, structs in field order, and maps keyed by field names.
func (c *ColTuple) AppendAny(v any) error {
	var at func(int) (any, bool)
	if named, ok := v.(map[string]any); ok && len(named) == len(c.Fields) {
		at = func(i int) (any, bool) { x, ok := named[c.Fields[i].Name]; return x, ok && c.Fields[i].Name != "" }
	} else if rv := reflect.ValueOf(v); (rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array) && rv.Len() == len(c.Fields) {
		at = func(i int) (any, bool) { return rv.Index(i).Interface(), true }
	} else if rv.Kind() == reflect.Struct && rv.NumField() == len(c.Fields) {
		at = func(i int) (any, bool) {
			if f := rv.Field(i); f.CanInterface() {
				return f.Interface(), true
			}
			return nil, false
		}
	}
	if at == nil {
		return badValue(c.Type(), v)
	}
	start := c.Rows()
	for i, f := range c.Fields {
		val, ok := at(i)
		if !ok {
			c.truncate(start)
			return fmt.Errorf("nativeblock: missing tuple field %d", i)
		}
		if err := f.Column.AppendAny(val); err != nil {
			c.truncate(start)
			return fmt.Errorf("nativeblock: tuple field %d: %w", i, err)
		}
	}
	c.rows++
	return nil
}
func (c *ColTuple) RowAny(row int) any {
	out := make([]any, len(c.Fields))
	for i, f := range c.Fields {
		out[i] = f.Column.RowAny(row)
	}
	return out
}
func (c *ColTuple) encode(w output) error { return writeNamed(w, c.Rows(), c.Fields) }
func (c *ColTuple) encodeState(w output) error {
	return visitNamed(func(col Column) error { return encodeStates(w, col) }, c.Fields)
}
func (c *ColTuple) decodeState(r *wire.Reader, d int) error {
	return visitNamed(func(col Column) error { return decodeStates(r, d, col) }, c.Fields)
}
func (c *ColTuple) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	if err := visitNamed(func(col Column) error { return col.DecodeColumn(r, rows) }, c.Fields); err != nil {
		return err
	}
	c.rows = rows
	return nil
}

type ColMap struct {
	Offsets      []uint64
	Keys, Values Column
}

func (c *ColMap) Type() string { return "Map(" + c.Keys.Type() + ", " + c.Values.Type() + ")" }
func (c *ColMap) Rows() int    { return len(c.Offsets) }
func (c *ColMap) Reset()       { c.Offsets = c.Offsets[:0]; c.Keys.Reset(); c.Values.Reset() }
func (c *ColMap) appendDefault() error {
	c.Offsets = append(c.Offsets, uint64(c.Keys.Rows()))
	return nil
}
func (c *ColMap) encode(w output) error { return writeOffsetColumns(w, c.Offsets, c.Keys, c.Values) }
func (c *ColMap) DecodeColumn(r *wire.Reader, n int) error {
	return readOffsetColumns(r, n, &c.Offsets, c.Keys, c.Values)
}
func (c *ColMap) encodeState(w output) error { return encodeStates(w, c.Keys, c.Values) }
func (c *ColMap) decodeState(r *wire.Reader, d int) error {
	return decodeStates(r, d, c.Keys, c.Values)
}
func (c *ColMap) truncate(n int) {
	end := offsetEnd(c.Offsets, n-1)
	truncate(c.Keys, end)
	truncate(c.Values, end)
	c.Offsets = c.Offsets[:n]
}
func (c *ColMap) AppendAny(v any) error {
	start := c.Keys.Rows()
	add := func(key, value any) error {
		if c.Keys.Rows() >= maxItems {
			return wire.ErrSizeLimitExceeded
		}
		if err := c.Keys.AppendAny(key); err != nil {
			return err
		}
		return c.Values.AppendAny(value)
	}
	var err error
	if items, ok := v.([]cktype.MapEntry[any, any]); ok {
		for _, e := range items {
			if err = add(e.Key, e.Value); err != nil {
				break
			}
		}
	} else {
		switch rv := reflect.ValueOf(v); rv.Kind() {
		case reflect.Map:
			for it := rv.MapRange(); it.Next(); {
				if err = add(it.Key().Interface(), it.Value().Interface()); err != nil {
					break
				}
			}
		case reflect.Slice:
			t, base := rv.Type().Elem(), reflect.TypeFor[cktype.MapEntry[any, any]]()
			if t.PkgPath() != base.PkgPath() || !strings.HasPrefix(t.Name(), "MapEntry[") {
				return badValue(c.Type(), v)
			}
			for i := range rv.Len() {
				e := rv.Index(i)
				if err = add(e.Field(0).Interface(), e.Field(1).Interface()); err != nil {
					break
				}
			}
		default:
			return badValue(c.Type(), v)
		}
	}
	if err != nil {
		truncate(c.Keys, start)
		truncate(c.Values, start)
		return err
	}
	return c.appendDefault()
}
func (c *ColMap) RowAny(row int) any {
	start, end := offsetEnd(c.Offsets, row-1), offsetEnd(c.Offsets, row)
	out := make([]cktype.MapEntry[any, any], end-start)
	for i := range out {
		out[i] = cktype.MapEntry[any, any]{Key: c.Keys.RowAny(start + i), Value: c.Values.RowAny(start + i)}
	}
	return out
}

type ColSimpleAggregate struct {
	Function string
	Column
}

func (c *ColSimpleAggregate) Type() string {
	return "SimpleAggregateFunction(" + c.Function + ", " + c.Column.Type() + ")"
}
func (c *ColSimpleAggregate) validateEncode() error      { _, err := parseType(c.Type()); return err }
func (c *ColSimpleAggregate) truncate(n int)             { truncate(c.Column, n) }
func (c *ColSimpleAggregate) appendDefault() error       { return appendDefault(c.Column) }
func (c *ColSimpleAggregate) encode(w output) error      { return writeColumn(w, c.Column) }
func (c *ColSimpleAggregate) encodeState(w output) error { return encodeStates(w, c.Column) }
func (c *ColSimpleAggregate) decodeState(r *wire.Reader, d int) error {
	return decodeStates(r, d, c.Column)
}

// ColPoint stores typed rows and writes the Native Tuple(Float64, Float64) layout.
type ColPoint struct{ values[cktype.Point] }

func (*ColPoint) Type() string { return "Point" }
func (c *ColPoint) AppendAny(v any) error {
	p, ok := v.(cktype.Point)
	if !ok {
		return badValue(c.Type(), v)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	return c.values.AppendAny(p)
}
func (c *ColPoint) validateEncode() error {
	for _, p := range c.Data {
		if err := p.Validate(); err != nil {
			return err
		}
	}
	return nil
}
func (c *ColPoint) encode(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	for axis := range 2 {
		if err := encodeValues(w, c.Data, func(w output, p cktype.Point) error { return w.WriteFloat64(p[axis]) }); err != nil {
			return err
		}
	}
	return w.Err()
}
func (c *ColPoint) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	c.Reset()
	c.Data = slices.Grow(c.Data, min(rows, 256))
	for range rows {
		x, err := r.ReadFloat64()
		if err != nil {
			c.Reset()
			return err
		}
		c.Data = append(c.Data, cktype.Point{x, 0})
	}
	for i := range c.Data {
		y, err := r.ReadFloat64()
		if err == nil {
			c.Data[i][1] = y
			err = c.Data[i].Validate()
		}
		if err != nil {
			c.truncate(i)
			return err
		}
	}
	return nil
}

type (
	ColRing            = geoArray[cktype.Ring, cktype.Point, ColPoint]
	ColLineString      = geoArray[cktype.LineString, cktype.Point, ColPoint]
	ColMultiPoint      = geoArray[cktype.MultiPoint, cktype.Point, ColPoint]
	ColMultiLineString = geoArray[cktype.MultiLineString, cktype.LineString, ColLineString]
	ColPolygon         = geoArray[cktype.Polygon, cktype.Ring, ColRing]
	ColMultiPolygon    = geoArray[cktype.MultiPolygon, cktype.Polygon, ColPolygon]
)

type geoArray[G ~[]E, E any, C any] struct {
	arr   ColArray
	child C
}

func (c *geoArray[G, E, C]) init() {
	if c.arr.Values == nil {
		c.arr.Values = any(&c.child).(Column)
	}
}
func (*geoArray[G, E, C]) Type() string            { return reflect.TypeFor[G]().Name() }
func (c *geoArray[G, E, C]) Rows() int             { return c.arr.Rows() }
func (c *geoArray[G, E, C]) Reset()                { c.init(); c.arr.Reset() }
func (c *geoArray[G, E, C]) truncate(n int)        { c.arr.truncate(n) }
func (c *geoArray[G, E, C]) appendDefault() error  { c.init(); return c.arr.appendDefault() }
func (c *geoArray[G, E, C]) encode(w output) error { c.init(); return c.arr.encode(w) }
func (c *geoArray[G, E, C]) DecodeColumn(r *wire.Reader, n int) error {
	c.init()
	return c.arr.DecodeColumn(r, n)
}
func (*geoArray[G, E, C]) jsonValue(raw jsontext.Value) (any, error) { return decodeJSONAs[G](raw) }
func (c *geoArray[G, E, C]) AppendAny(v any) error {
	c.init()
	g, ok := v.(G)
	if !ok {
		s, ok := v.([]E)
		if !ok {
			return badValue(c.Type(), v)
		}
		g = G(s)
	}
	start := c.arr.Values.Rows()
	if len(g) > maxItems-start {
		return wire.ErrSizeLimitExceeded
	}
	for _, p := range g {
		if err := c.arr.Values.AppendAny(p); err != nil {
			truncate(c.arr.Values, start)
			return err
		}
	}
	return c.arr.appendDefault()
}
func (c *geoArray[G, E, C]) RowAny(row int) any {
	start, end := offsetEnd(c.arr.Offsets, row-1), offsetEnd(c.arr.Offsets, row)
	out := make(G, end-start)
	for i := range out {
		out[i] = c.arr.Values.RowAny(start + i).(E)
	}
	return out
}

var geoMemberTypes = [...]reflect.Type{
	reflect.TypeFor[cktype.LineString](), reflect.TypeFor[cktype.MultiLineString](),
	reflect.TypeFor[cktype.MultiPolygon](), reflect.TypeFor[cktype.Point](),
	reflect.TypeFor[cktype.Polygon](), reflect.TypeFor[cktype.Ring](), reflect.TypeFor[cktype.MultiPoint](),
}

// ColGeometry encodes ClickHouse Geometry using the fixed 7-member Variant layout.
type ColGeometry struct{ denseColumns }

func (c *ColGeometry) init() {
	if len(c.columns) == 0 {
		c.columns = []Column{
			&ColLineString{}, &ColMultiLineString{}, &ColMultiPolygon{},
			&ColPoint{}, &ColPolygon{}, &ColRing{}, &ColMultiPoint{},
		}
	}
}
func (*ColGeometry) Type() string                 { return "Geometry" }
func (c *ColGeometry) Reset()                     { c.init(); c.denseColumns.Reset() }
func (c *ColGeometry) appendDefault() error       { c.init(); return c.denseColumns.appendDefault() }
func (c *ColGeometry) At(row int) cktype.Geometry { return c.RowAny(row).(cktype.Geometry) }
func (c *ColGeometry) encode(w output) error      { c.init(); return c.encodeBody(w, variantLayout()) }
func (c *ColGeometry) DecodeColumn(r *wire.Reader, n int) error {
	c.init()
	return c.decodeBody(r, n, variantLayout())
}
func (c *ColGeometry) encodeState(w output) error {
	c.init()
	return encodeStateMode(w, 0, c.columns...)
}
func (c *ColGeometry) decodeState(r *wire.Reader, d int) error {
	c.init()
	return decodeStateMode(r, d, "Geometry", 0, c.columns...)
}
func (c *ColGeometry) RowAny(row int) any {
	if _, v := c.row(row); v != nil {
		g, _ := cktype.NewGeometry(v)
		return g
	}
	return cktype.NullGeometry()
}
func (c *ColGeometry) AppendAny(v any) error {
	c.init()
	if v == nil {
		return c.appendDefault()
	}
	if g, ok := v.(cktype.Geometry); ok {
		if g.IsNull() {
			return c.appendDefault()
		}
		v = g.Value()
	}
	idx := slices.Index(geoMemberTypes[:], reflect.TypeOf(v))
	if idx < 0 {
		return badValue(c.Type(), v)
	}
	return c.appendMember(idx, v)
}
