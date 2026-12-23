// Package nativeblock encodes and decodes ClickHouse Native column blocks.
package nativeblock

import (
	"fmt"
	"reflect"
	"slices"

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

// maskedColumn is implemented by columns that validate decoded values so
// Nullable and LowCardinality(Nullable(...)) can skip domain/range checks on
// NULL placeholder slots.
type maskedColumn interface {
	decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error
}

type output struct {
	*wire.Writer
	stream     bool
	validating bool
}

const flushSize = 64 << 10

func (w output) progress() error {
	if w.stream && w.Len() >= flushSize {
		return w.Flush()
	}
	return w.Err()
}

func (w output) raw(b []byte) error       { return writeChunks(w, b, w.WriteRaw) }
func (w output) rawString(s string) error { return writeChunks(w, s, w.WriteRawString) }

func writeChunks[S []byte | string](w output, data S, write func(S) error) error {
	if w.validating {
		return w.Err()
	}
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

func (w output) str(s string) error {
	if !w.stream {
		return w.WriteString(s)
	}
	if len(s) > wire.DefaultMaxStringLen {
		return wire.ErrSizeLimitExceeded
	}
	if !w.validating {
		if err := w.WriteLen(len(s)); err != nil {
			return err
		}
	}
	return w.rawString(s)
}

func writeColumn(w output, c Column) error {
	if x, ok := c.(interface{ encode(output) error }); ok {
		return x.encode(w)
	}
	encoder, ok := c.(interface{ EncodeColumn(*wire.Writer) error })
	if !ok {
		return fmt.Errorf("nativeblock: column %s has no encoder", c.Type())
	}
	if err := encoder.EncodeColumn(w.Writer); err != nil {
		return err
	}
	return w.progress()
}

func encodeStates(w output, cols ...Column) error {
	for _, c := range cols {
		if x, ok := c.(interface{ encodeState(output) error }); ok {
			if err := x.encodeState(w); err != nil {
				return err
			}
		} else if x, ok := c.(StateEncoder); ok {
			if err := x.EncodeState(w.Writer); err != nil {
				return err
			}
		}
		if err := w.progress(); err != nil {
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
		if x, ok := c.(interface{ decodeState(*wire.Reader, int) error }); ok {
			if err := x.decodeState(r, depth+1); err != nil {
				return err
			}
		} else if x, ok := c.(StateDecoder); ok {
			if err := x.DecodeState(r); err != nil {
				return err
			}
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

func decodeStateMode(r *wire.Reader, depth int, kind string, mode uint64, cols ...Column) error {
	if err := readStateMode(r, kind, mode); err != nil {
		return err
	}
	return decodeStates(r, depth, cols...)
}

func visitNamedColumns(visit func(Column) error, groups ...[]NamedColumn) error {
	for _, fields := range groups {
		for _, field := range fields {
			if err := visit(field.Column); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeNamedColumns(w output, rows int, groups ...[]NamedColumn) error {
	if err := visitNamedColumns(func(col Column) error {
		if err := checkChildren(rows, col); err != nil {
			return err
		}
		return writeColumn(w, col)
	}, groups...); err != nil {
		return err
	}
	return w.Err()
}

func readNamedColumns(r *wire.Reader, rows int, groups ...[]NamedColumn) error {
	return visitNamedColumns(func(col Column) error { return col.DecodeColumn(r, rows) }, groups...)
}

func encodeNamedStates(w output, groups ...[]NamedColumn) error {
	return visitNamedColumns(func(col Column) error { return encodeStates(w, col) }, groups...)
}

func decodeNamedStates(r *wire.Reader, depth int, groups ...[]NamedColumn) error {
	return visitNamedColumns(func(col Column) error { return decodeStates(r, depth, col) }, groups...)
}

func readStateMode(r *wire.Reader, kind string, want uint64) error {
	got, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("nativeblock: unsupported %s mode %d", kind, got)
	}
	return nil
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
	// Custom columns can still participate in rollback through the public API.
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

// ReusableColumns bounds the retained memory for pooled batch columns.
func ReusableColumns(cols []NamedColumn) bool {
	if len(cols) > 32 {
		return false
	}
	for _, col := range cols {
		if !reusableColumn(col.Column) {
			return false
		}
	}
	return true
}

func reusableColumn(col Column) bool {
	switch c := col.(type) {
	case *ColArray:
		return cap(c.Offsets) <= 16384 && reusableColumn(c.Values)
	case interface{ capacity() int }:
		return c.capacity() <= 32768
	default:
		return false
	}
}

func nullableValue(v any) (any, error) {
	for depth := range chtype.MaxNestingDepth + 1 {
		if v == nil {
			return nil, nil
		}
		if depth == chtype.MaxNestingDepth {
			break
		}
		p := reflect.ValueOf(v)
		if p.Kind() == reflect.Pointer {
			if p.IsNil() {
				return nil, nil
			}
			v = p.Elem().Interface()
			continue
		}
		if opt, ok := v.(interface{ State() cktype.OptionState }); ok {
			switch opt.State() {
			case cktype.NullState:
				return nil, nil
			case cktype.Present:
				// Option.Get has a different signature for each T.
				get := p.MethodByName("Get")
				if get.IsValid() && get.Type().NumIn() == 0 && get.Type().NumOut() == 2 {
					v = get.Call(nil)[0].Interface()
					continue
				}
			}
			return nil, fmt.Errorf("nativeblock: unset or invalid Option has no column value")
		}
		return v, nil
	}
	return nil, fmt.Errorf("nativeblock: excessive nullable value indirection")
}

type values[T any] struct{ Data []T }

// Values returns the typed backing slice, valid until the column is modified.
func (v *values[T]) Values() []T  { return v.Data }
func (v *values[T]) At(row int) T { return v.Data[row] }

func (v *values[T]) capacity() int { return cap(v.Data) }

func (v *values[T]) Rows() int          { return len(v.Data) }
func (v *values[T]) Reset()             { v.truncate(0) }
func (v *values[T]) RowAny(row int) any { return v.Data[row] }
func (v *values[T]) truncate(n int) {
	clear(v.Data[n:])
	v.Data = v.Data[:n]
}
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

func encodeValues[T any](w output, values []T, write func(output, T) error) error {
	for _, v := range values {
		if err := write(w, v); err != nil {
			return err
		}
		if err := w.progress(); err != nil {
			return err
		}
	}
	return w.Err()
}

func decodeValues[T any](v *values[T], r *wire.Reader, rows int, read func(*wire.Reader) (T, error)) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	v.Reset()
	v.Data = slices.Grow(v.Data, min(rows, 256))
	for range rows {
		x, err := read(r)
		if err != nil {
			return err
		}
		v.Data = append(v.Data, x)
	}
	return nil
}
