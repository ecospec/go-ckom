// Package nativeblock encodes and decodes ClickHouse Native column blocks.
package nativeblock

import (
	"fmt"
	"reflect"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

const (
	maxRows      = 1 << 24
	maxItems     = 1 << 24
	maxColumns   = 1 << 14
	maxTypes     = 1 << 14
	maxPathLen   = 1 << 16
	maxTypeLen   = 1 << 16
	maxColumnDim = 1 << 20
	flushSize    = 64 << 10
)

type Column interface {
	Type() string
	Rows() int
	Reset()
	DecodeColumn(r *wire.Reader, rows int) error
	AppendAny(any) error
	RowAny(row int) any
}

type StateEncoder interface{ EncodeState(*wire.Writer) error }
type StateDecoder interface{ DecodeState(*wire.Reader) error }
type maskedColumn interface {
	decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error
}

type output struct {
	*wire.Writer
	stream bool
}

func (w output) progress() error {
	if w.stream && w.Len() >= flushSize {
		return w.Flush()
	}
	return w.Err()
}
func (w output) raw(b []byte) error       { return writeChunks(w, b, w.WriteRaw) }
func (w output) rawString(s string) error { return writeChunks(w, s, w.WriteRawString) }
func (w output) str(s string) error {
	if !w.stream {
		return w.WriteString(s)
	}
	if len(s) > wire.DefaultMaxStringLen {
		return wire.ErrSizeLimitExceeded
	}
	if err := w.WriteLen(len(s)); err != nil {
		return err
	}
	return w.rawString(s)
}

func writeChunks[S []byte | string](w output, data S, write func(S) error) error {
	if !w.stream {
		return write(data)
	}
	for len(data) != 0 {
		if err := w.progress(); err != nil {
			return err
		}
		n := min(len(data), flushSize-w.Len())
		if err := write(data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return w.progress()
}

func writeColumn(w output, c Column) error {
	if x, ok := c.(interface{ encode(output) error }); ok {
		return x.encode(w)
	}
	if enc, ok := c.(interface{ EncodeColumn(*wire.Writer) error }); ok {
		if err := enc.EncodeColumn(w.Writer); err != nil {
			return err
		}
		return w.progress()
	}
	return fmt.Errorf("nativeblock: column %s has no encoder", c.Type())
}

func encodeStates(w output, cols ...Column) error {
	for _, c := range cols {
		var err error
		if x, ok := c.(interface{ encodeState(output) error }); ok {
			err = x.encodeState(w)
		} else if x, ok := c.(StateEncoder); ok {
			err = x.EncodeState(w.Writer)
		}
		if err != nil {
			return err
		}
		if err = w.progress(); err != nil {
			return err
		}
	}
	return nil
}

func decodeStates(r *wire.Reader, depth int, cols ...Column) error {
	if depth > chtype.MaxNestingDepth {
		return fmt.Errorf("nativeblock: state nesting exceeds %d", chtype.MaxNestingDepth)
	}
	for _, c := range cols {
		var err error
		if x, ok := c.(interface{ decodeState(*wire.Reader, int) error }); ok {
			err = x.decodeState(r, depth+1)
		} else if x, ok := c.(StateDecoder); ok {
			err = x.DecodeState(r)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func encodeStateMode(w output, mode uint64, cols ...Column) error {
	if err := w.WriteUInt64(mode); err != nil {
		return err
	}
	return encodeStates(w, cols...)
}
func readStateMode(r *wire.Reader, kind string, want uint64) error {
	if got, err := r.ReadUInt64(); err != nil {
		return err
	} else if got != want {
		return fmt.Errorf("nativeblock: unsupported %s mode %d", kind, got)
	}
	return nil
}
func decodeStateMode(r *wire.Reader, depth int, kind string, mode uint64, cols ...Column) error {
	if err := readStateMode(r, kind, mode); err != nil {
		return err
	}
	return decodeStates(r, depth, cols...)
}

func visitNamed(visit func(Column) error, groups ...[]NamedColumn) error {
	for _, fields := range groups {
		for _, f := range fields {
			if err := visit(f.Column); err != nil {
				return err
			}
		}
	}
	return nil
}
func writeNamed(w output, rows int, groups ...[]NamedColumn) error {
	if err := visitNamed(func(col Column) error {
		if err := checkChildren(rows, col); err != nil {
			return err
		}
		return writeColumn(w, col)
	}, groups...); err != nil {
		return err
	}
	return w.Err()
}

func checkCount(n, limit int) error {
	if n < 0 || n > limit {
		return fmt.Errorf("nativeblock: count %d outside [0,%d]: %w", n, limit, wire.ErrSizeLimitExceeded)
	}
	return nil
}
func readCount(r *wire.Reader, limit int, fixed bool) (int, error) {
	read := r.ReadUVarInt
	if fixed {
		read = r.ReadUInt64
	}
	n, err := read()
	if err != nil {
		return 0, err
	}
	if n > uint64(limit) {
		return 0, fmt.Errorf("nativeblock: count %d exceeds %d: %w", n, limit, wire.ErrSizeLimitExceeded)
	}
	return int(n), nil
}
func readText(r *wire.Reader, limit int) (string, error) {
	n, err := readCount(r, limit, false)
	if err != nil {
		return "", err
	}
	b, err := r.ReadRaw(n)
	return string(b), err
}
func badValue(kind string, v any) error {
	return fmt.Errorf("nativeblock: %s cannot append %T", kind, v)
}
func checkChildren(rows int, cols ...Column) error {
	for _, c := range cols {
		if isNilColumn(c) || c.Rows() != rows {
			return fmt.Errorf("nativeblock: missing child or child has wrong row count (want %d)", rows)
		}
	}
	return nil
}
func isNilColumn(c Column) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	return v.Kind() == reflect.Pointer && v.IsNil()
}
func appendDefault(c Column) error {
	if x, ok := c.(interface{ appendDefault() error }); ok {
		return x.appendDefault()
	}
	return c.AppendAny(nil)
}

// Truncate rolls a column back to a previously valid row count.
func Truncate(c Column, n int) { truncate(c, n) }

func truncate(c Column, n int) {
	if c.Rows() <= n {
		return
	}
	if x, ok := c.(interface{ truncate(int) }); ok {
		x.truncate(n)
		return
	}
	rows := make([]any, n)
	for i := range rows {
		rows[i] = c.RowAny(i)
	}
	c.Reset()
	for _, v := range rows {
		if err := c.AppendAny(v); err != nil {
			panic(fmt.Sprintf("nativeblock: cannot restore custom column %s: %v", c.Type(), err))
		}
	}
}

func nullableValue(v any) (any, error) {
	for range chtype.MaxNestingDepth {
		if v == nil {
			return nil, nil
		}
		p := reflect.ValueOf(v)
		if p.Kind() == reflect.Pointer {
			if p.IsNil() {
				return nil, nil
			}
			v = p.Elem().Interface()
			continue
		}
		opt, ok := v.(interface{ State() cktype.OptionState })
		if !ok {
			return v, nil
		}
		switch opt.State() {
		case cktype.NullState:
			return nil, nil
		case cktype.Present:
			if av, ok := v.(interface{ AnyValue() (any, bool) }); ok {
				v, _ = av.AnyValue()
				continue
			}
			if get := p.MethodByName("Get"); get.IsValid() && get.Type().NumIn() == 0 && get.Type().NumOut() == 2 {
				v = get.Call(nil)[0].Interface()
				continue
			}
		}
		return nil, fmt.Errorf("nativeblock: unset or invalid Option has no column value")
	}
	if v == nil {
		return nil, nil
	}
	return nil, fmt.Errorf("nativeblock: excessive nullable value indirection")
}

type values[T any] struct{ Data []T }

// Values returns the typed backing slice, valid until the column is modified.
func (v *values[T]) Values() []T        { return v.Data }
func (v *values[T]) At(row int) T       { return v.Data[row] }
func (v *values[T]) Rows() int          { return len(v.Data) }
func (v *values[T]) Reset()             { v.truncate(0) }
func (v *values[T]) RowAny(row int) any { return v.Data[row] }
func (v *values[T]) truncate(n int)     { clear(v.Data[n:]); v.Data = v.Data[:n] }
func (v *values[T]) appendDefault() error {
	var zero T
	v.Data = append(v.Data, zero)
	return nil
}
func (v *values[T]) AppendAny(x any) error {
	t, ok := x.(T)
	if !ok {
		var zero T
		return fmt.Errorf("nativeblock: expected %T, got %T", zero, x)
	}
	v.Data = append(v.Data, t)
	return nil
}

func encodeValues[T any](w output, data []T, write func(output, T) error) error {
	for _, v := range data {
		if err := write(w, v); err != nil {
			return err
		}
		if err := w.progress(); err != nil {
			return err
		}
	}
	return w.Err()
}

func parseType(typeExpr string) (chtype.TypeDesc, error) {
	if len(typeExpr) > maxTypeLen {
		return chtype.TypeDesc{}, wire.ErrSizeLimitExceeded
	}
	return chtype.Parse(typeExpr)
}
func InferColumn(typeExpr string) (Column, error) {
	desc, err := parseType(typeExpr)
	if err != nil {
		return nil, err
	}
	return InferColumnDesc(desc)
}
func makeColumn[C any, P interface {
	*C
	Column
}]() Column {
	return P(new(C))
}

var simpleColumns = [...]func() Column{
	chtype.Int8: makeColumn[ColInt8], chtype.Int16: makeColumn[ColInt16],
	chtype.Int32: makeColumn[ColInt32], chtype.Int64: makeColumn[ColInt64],
	chtype.Int128: makeColumn[ColInt128], chtype.Int256: makeColumn[ColInt256],
	chtype.UInt8: makeColumn[ColUInt8], chtype.UInt16: makeColumn[ColUInt16],
	chtype.UInt32: makeColumn[ColUInt32], chtype.UInt64: makeColumn[ColUInt64],
	chtype.UInt128: makeColumn[ColUInt128], chtype.UInt256: makeColumn[ColUInt256],
	chtype.Float32: makeColumn[ColFloat32], chtype.Float64: makeColumn[ColFloat64],
	chtype.BFloat16: makeColumn[ColBFloat16], chtype.Bool: makeColumn[ColBool],
	chtype.String: makeColumn[ColString], chtype.UUID: makeColumn[ColUUID],
	chtype.IPv4: makeColumn[ColIPv4], chtype.IPv6: makeColumn[ColIPv6],
	chtype.Date: makeColumn[ColDate], chtype.Date32: makeColumn[ColDate32],
	chtype.Time: makeColumn[ColTime], chtype.Point: makeColumn[ColPoint],
	chtype.Ring: makeColumn[ColRing], chtype.LineString: makeColumn[ColLineString],
	chtype.MultiPoint: makeColumn[ColMultiPoint], chtype.MultiLineString: makeColumn[ColMultiLineString],
	chtype.Polygon: makeColumn[ColPolygon], chtype.MultiPolygon: makeColumn[ColMultiPolygon],
	chtype.Nothing: makeColumn[ColNothing], chtype.Null: makeColumn[ColNothing],
}

func InferColumnDesc(d chtype.TypeDesc) (Column, error) {
	if k := int(d.Kind()); k < len(simpleColumns) && simpleColumns[k] != nil {
		return simpleColumns[k](), nil
	}
	if unit, ok := d.Kind().IntervalUnit(); ok {
		return &ColInterval{Unit: unit}, nil
	}
	switch d.Kind() {
	case chtype.FixedString:
		c := &ColFixedString{Size: d.FixedLen()}
		return c, c.size()
	case chtype.DateTime, chtype.DateTime32:
		loc, err := descriptorLocation(d)
		return &ColDateTime{Location: loc, decl: d.String()}, err
	case chtype.Geometry:
		c := &ColGeometry{}
		c.init()
		return c, nil
	case chtype.DateTime64:
		loc, err := descriptorLocation(d)
		return &ColDateTime64{Precision: d.Precision(), Location: loc, zone: d.Timezone(), decl: d.String()}, err
	case chtype.Time64:
		return &ColTime64{Precision: d.Precision()}, nil
	case chtype.Decimal:
		spec := d.DecimalSpec()
		width, err := spec.ByteWidth()
		if err != nil {
			return nil, err
		}
		switch width {
		case 4:
			return &ColDecimal32{newDecimal[int32](d, spec)}, nil
		case 8:
			return &ColDecimal64{newDecimal[int64](d, spec)}, nil
		case 16:
			return &ColDecimal128{newDecimal[cktype.Int128](d, spec)}, nil
		default:
			return &ColDecimal256{newDecimal[cktype.Int256](d, spec)}, nil
		}
	case chtype.Enum8:
		c := &ColEnum8{}
		c.setMembers(d.EnumMembers())
		return c, nil
	case chtype.Enum16:
		c := &ColEnum16{}
		c.setMembers(d.EnumMembers())
		return c, nil
	case chtype.Nullable, chtype.LowCardinality, chtype.Array:
		elem := d.Elem()
		nullableDict := d.Kind() == chtype.LowCardinality && elem.Kind() == chtype.Nullable
		if nullableDict {
			elem = elem.Elem()
		}
		inner, err := InferColumnDesc(elem)
		if err != nil {
			return nil, err
		}
		switch d.Kind() {
		case chtype.Nullable:
			return &ColNullable{Inner: inner}, nil
		case chtype.LowCardinality:
			return &ColLowCardinality{Dictionary: inner, Nullable: nullableDict}, nil
		default:
			return &ColArray{Values: inner, decl: d.String()}, nil
		}
	case chtype.Tuple:
		return inferTuple(d.TupleFields())
	case chtype.Nested:
		t, err := inferTuple(d.NestedFields())
		return &ColArray{Values: t, decl: d.String()}, err
	case chtype.Map:
		k, err := InferColumnDesc(d.Key())
		if err != nil {
			return nil, err
		}
		v, err := InferColumnDesc(d.Value())
		return &ColMap{Keys: k, Values: v}, err
	case chtype.SimpleAggregateFunction:
		inner, err := InferColumnDesc(d.AggArgs()[0])
		return &ColSimpleAggregate{Function: d.AggFunc(), Column: inner}, err
	case chtype.Variant:
		c := &ColVariant{types: d.Variants()}
		if err := checkCount(len(c.types), variantNull); err != nil {
			return nil, err
		}
		for _, t := range c.types {
			col, err := InferColumnDesc(t)
			if err != nil {
				return nil, err
			}
			c.columns = append(c.columns, col)
		}
		return c, nil
	case chtype.Dynamic:
		return &ColDynamic{MaxTypes: d.MaxDynamicTypes(), decl: d.String()}, nil
	case chtype.JSON:
		return newJSON(d)
	case chtype.QBit:
		return NewColQBit(d.Elem().Kind(), d.QBitDim())
	}
	return nil, fmt.Errorf("nativeblock: unsupported type %q", d.String())
}
func newDecimal[T coefficient](d chtype.TypeDesc, s cktype.DecimalSpec) decimalColumn[T] {
	return decimalColumn[T]{Precision: s.Precision, Scale: s.Scale, decl: d.String()}
}
func inferTuple(fields []chtype.Field) (*ColTuple, error) {
	if err := checkCount(len(fields), maxColumns); err != nil {
		return nil, err
	}
	c := &ColTuple{Fields: make([]NamedColumn, 0, len(fields))}
	for _, f := range fields {
		col, err := InferColumnDesc(f.Type)
		if err != nil {
			return nil, err
		}
		c.Fields = append(c.Fields, NamedColumn{Name: f.Name, Column: col})
	}
	return c, nil
}
