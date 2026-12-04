package nativeblock

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type ColNullable struct {
	Nulls []byte
	Inner Column
}

func (c *ColNullable) Type() string   { return "Nullable(" + c.Inner.Type() + ")" }
func (c *ColNullable) Rows() int      { return len(c.Nulls) }
func (c *ColNullable) Reset()         { c.Nulls = c.Nulls[:0]; c.Inner.Reset() }
func (c *ColNullable) truncate(n int) { c.Nulls = c.Nulls[:n]; truncate(c.Inner, n) }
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
func (c *ColNullable) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColNullable) encode(w output) error {
	if err := checkChildren(c.Rows(), c.Inner); err != nil {
		return err
	}
	for _, b := range c.Nulls {
		if b > 1 {
			return wire.ErrInvalidBool
		}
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
	for _, b := range nulls {
		if b > 1 {
			return wire.ErrInvalidBool
		}
	}
	c.Nulls = append(c.Nulls[:0], nulls...)
	return c.Inner.DecodeColumn(r, rows)
}
func (c *ColNullable) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColNullable) encodeState(w output) error       { return encodeStates(w, c.Inner) }
func (c *ColNullable) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColNullable) decodeState(r *wire.Reader, depth int) error {
	return decodeStates(r, depth, c.Inner)
}

func offsetEnd(offsets []uint64, row int) int {
	if row < 0 {
		return 0
	}
	return int(offsets[row])
}

func readOffsets(r *wire.Reader, dst []uint64, rows int) ([]uint64, int, error) {
	v := values[uint64]{Data: dst[:0]}
	var prev uint64
	err := readFixed(&v, r, rows, func(offsets []uint64) error {
		for _, o := range offsets {
			if o < prev {
				return fmt.Errorf("nativeblock: decreasing cumulative offset")
			}
			if o > maxItems {
				return wire.ErrSizeLimitExceeded
			}
			prev = o
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return v.Data, int(prev), nil
}

func encodeOffsets(w output, offsets []uint64, children ...Column) error {
	var prev uint64
	for _, o := range offsets {
		if o < prev {
			return fmt.Errorf("nativeblock: decreasing cumulative offset")
		}
		if o > maxItems {
			return wire.ErrSizeLimitExceeded
		}
		prev = o
	}
	if err := checkChildren(int(prev), children...); err != nil {
		return err
	}
	return writeFixed(w, offsets)
}

type ColArray struct {
	Offsets []uint64
	Values  Column
	decl    string
}

func (c *ColArray) Type() string {
	if c.decl != "" {
		return c.decl
	}
	return "Array(" + c.Values.Type() + ")"
}
func (c *ColArray) Rows() int { return len(c.Offsets) }
func (c *ColArray) Reset()    { c.Offsets = c.Offsets[:0]; c.Values.Reset() }
func (c *ColArray) truncate(n int) {
	truncate(c.Values, offsetEnd(c.Offsets, n-1))
	c.Offsets = c.Offsets[:n]
}
func (c *ColArray) appendDefault() error {
	c.Offsets = append(c.Offsets, uint64(c.Values.Rows()))
	return nil
}

// ByteValues returns row offsets and the contiguous backing data for Array(UInt8).
func (c *ColArray) ByteValues() ([]uint64, []byte, bool) {
	child, ok := c.Values.(*ColUInt8)
	if !ok || child == nil {
		return nil, nil, false
	}
	return c.Offsets, child.Values(), true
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
	child.Data = slices.Grow(child.Data, end-child.Rows())
	c.Offsets = slices.Grow(c.Offsets, len(rows))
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
func (c *ColArray) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColArray) encode(w output) error {
	if err := encodeOffsets(w, c.Offsets, c.Values); err != nil {
		return err
	}
	return writeColumn(w, c.Values)
}
func (c *ColArray) DecodeColumn(r *wire.Reader, rows int) error {
	o, n, err := readOffsets(r, c.Offsets, rows)
	if err != nil {
		return err
	}
	c.Offsets = o
	return c.Values.DecodeColumn(r, n)
}
func (c *ColArray) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColArray) encodeState(w output) error       { return encodeStates(w, c.Values) }
func (c *ColArray) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColArray) decodeState(r *wire.Reader, depth int) error {
	return decodeStates(r, depth, c.Values)
}

type ColTuple struct {
	Fields []NamedColumn
	rows   int // Used when the tuple has no fields.
}

func (c *ColTuple) Type() string {
	parts := make([]string, len(c.Fields))
	for i, f := range c.Fields {
		parts[i] = f.Column.Type()
		if f.Name != "" {
			parts[i] = f.Name + " " + parts[i]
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

// Tuple rows accept ordered slices/arrays, structs in field order, and maps
// keyed by tuple field names. RowAny returns ordered []any.
func (c *ColTuple) AppendAny(v any) error {
	if named, ok := v.(map[string]any); ok {
		if len(named) != len(c.Fields) {
			return badValue(c.Type(), v)
		}
		return c.appendFields(func(i int) (any, bool) {
			name := c.Fields[i].Name
			x, ok := named[name]
			return x, ok && name != ""
		})
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Len() != len(c.Fields) {
			return badValue(c.Type(), v)
		}
		return c.appendFields(func(i int) (any, bool) { return rv.Index(i).Interface(), true })
	case reflect.Struct:
		if rv.NumField() != len(c.Fields) {
			return badValue(c.Type(), v)
		}
		return c.appendFields(func(i int) (any, bool) {
			f := rv.Field(i)
			if !f.CanInterface() {
				return nil, false
			}
			return f.Interface(), true
		})
	default:
		return badValue(c.Type(), v)
	}
}
func (c *ColTuple) appendFields(at func(int) (any, bool)) error {
	start := c.Rows()
	for i, f := range c.Fields {
		v, ok := at(i)
		if !ok {
			c.truncate(start)
			return fmt.Errorf("nativeblock: missing tuple field %d", i)
		}
		if err := f.Column.AppendAny(v); err != nil {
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
func (c *ColTuple) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColTuple) encode(w output) error {
	rows := c.Rows()
	for _, f := range c.Fields {
		if err := checkChildren(rows, f.Column); err != nil {
			return err
		}
		if err := writeColumn(w, f.Column); err != nil {
			return err
		}
	}
	return w.Err()
}
func (c *ColTuple) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	for _, f := range c.Fields {
		if err := f.Column.DecodeColumn(r, rows); err != nil {
			return err
		}
	}
	c.rows = rows
	return nil
}
func (c *ColTuple) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColTuple) encodeState(w output) error {
	for _, f := range c.Fields {
		if err := encodeStates(w, f.Column); err != nil {
			return err
		}
	}
	return nil
}
func (c *ColTuple) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColTuple) decodeState(r *wire.Reader, depth int) error {
	for _, f := range c.Fields {
		if err := decodeStates(r, depth, f.Column); err != nil {
			return err
		}
	}
	return nil
}

type ColMap struct {
	Offsets      []uint64
	Keys, Values Column
}

func (c *ColMap) Type() string { return "Map(" + c.Keys.Type() + ", " + c.Values.Type() + ")" }
func (c *ColMap) Rows() int    { return len(c.Offsets) }
func (c *ColMap) Reset()       { c.Offsets = c.Offsets[:0]; c.Keys.Reset(); c.Values.Reset() }
func (c *ColMap) truncate(n int) {
	end := offsetEnd(c.Offsets, n-1)
	truncate(c.Keys, end)
	truncate(c.Values, end)
	c.Offsets = c.Offsets[:n]
}
func (c *ColMap) appendDefault() error {
	c.Offsets = append(c.Offsets, uint64(c.Keys.Rows()))
	return nil
}
func (c *ColMap) AppendAny(v any) error {
	start := c.Keys.Rows()
	appendEntry := func(key, value any) error {
		if c.Keys.Rows() >= maxItems {
			return wire.ErrSizeLimitExceeded
		}
		if err := c.Keys.AppendAny(key); err != nil {
			return err
		}
		return c.Values.AppendAny(value)
	}
	entries, err := mapEntries(v, appendEntry)
	if err != nil {
		truncate(c.Keys, start)
		truncate(c.Values, start)
		return err
	}
	if !entries {
		return badValue(c.Type(), v)
	}
	return c.appendDefault()
}
func mapEntries(v any, appendEntry func(any, any) error) (bool, error) {
	if items, ok := v.([]cktype.MapEntry[any, any]); ok {
		for _, e := range items {
			if err := appendEntry(e.Key, e.Value); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map:
		it := rv.MapRange()
		for it.Next() {
			if err := appendEntry(it.Key().Interface(), it.Value().Interface()); err != nil {
				return true, err
			}
		}
	case reflect.Slice:
		t := rv.Type().Elem()
		base := reflect.TypeFor[cktype.MapEntry[any, any]]()
		if t.PkgPath() != base.PkgPath() || !strings.HasPrefix(t.Name(), "MapEntry[") {
			return false, nil
		}
		for i := range rv.Len() {
			e := rv.Index(i)
			if err := appendEntry(e.Field(0).Interface(), e.Field(1).Interface()); err != nil {
				return true, err
			}
		}
	default:
		return false, nil
	}
	return true, nil
}
func (c *ColMap) RowAny(row int) any {
	start, end := offsetEnd(c.Offsets, row-1), offsetEnd(c.Offsets, row)
	out := make([]cktype.MapEntry[any, any], end-start)
	for i := range out {
		out[i] = cktype.MapEntry[any, any]{Key: c.Keys.RowAny(start + i), Value: c.Values.RowAny(start + i)}
	}
	return out
}
func (c *ColMap) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColMap) encode(w output) error {
	if err := encodeOffsets(w, c.Offsets, c.Keys, c.Values); err != nil {
		return err
	}
	if err := writeColumn(w, c.Keys); err != nil {
		return err
	}
	return writeColumn(w, c.Values)
}
func (c *ColMap) DecodeColumn(r *wire.Reader, rows int) error {
	o, n, err := readOffsets(r, c.Offsets, rows)
	if err != nil {
		return err
	}
	c.Offsets = o
	if err := c.Keys.DecodeColumn(r, n); err != nil {
		return err
	}
	return c.Values.DecodeColumn(r, n)
}
func (c *ColMap) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColMap) encodeState(w output) error       { return encodeStates(w, c.Keys, c.Values) }
func (c *ColMap) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColMap) decodeState(r *wire.Reader, depth int) error {
	return decodeStates(r, depth, c.Keys, c.Values)
}

type ColSimpleAggregate struct {
	Function string
	Inner    Column
}

func (c *ColSimpleAggregate) Type() string {
	return "SimpleAggregateFunction(" + c.Function + ", " + c.Inner.Type() + ")"
}
func (c *ColSimpleAggregate) Rows() int                         { return c.Inner.Rows() }
func (c *ColSimpleAggregate) Reset()                            { c.Inner.Reset() }
func (c *ColSimpleAggregate) truncate(n int)                    { truncate(c.Inner, n) }
func (c *ColSimpleAggregate) AppendAny(v any) error             { return c.Inner.AppendAny(v) }
func (c *ColSimpleAggregate) appendDefault() error              { return appendDefault(c.Inner) }
func (c *ColSimpleAggregate) RowAny(row int) any                { return c.Inner.RowAny(row) }
func (c *ColSimpleAggregate) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColSimpleAggregate) encode(w output) error             { return writeColumn(w, c.Inner) }
func (c *ColSimpleAggregate) DecodeColumn(r *wire.Reader, rows int) error {
	return c.Inner.DecodeColumn(r, rows)
}
func (c *ColSimpleAggregate) EncodeState(w *wire.Writer) error {
	return c.encodeState(output{Writer: w})
}
func (c *ColSimpleAggregate) encodeState(w output) error       { return encodeStates(w, c.Inner) }
func (c *ColSimpleAggregate) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColSimpleAggregate) decodeState(r *wire.Reader, depth int) error {
	return decodeStates(r, depth, c.Inner)
}
