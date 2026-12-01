// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/col_low_cardinality.go:21-55,94-196,202-231,322-372, and github.com/ClickHouse/clickhouse-go
// at 8d1e509ce57219472232d909ea16176470ea36b1, lib/column/lowcardinality.go:15-33,71-81,128-270.
// Reworked for bounded local dictionaries, checked index widths and nullable index zero.
// Full licenses: ../../LICENSES/ch-go-Apache-2.0.txt and ../../LICENSES/clickhouse-go-Apache-2.0.txt.

package nativeblock

import (
	"fmt"
	"math"
	"reflect"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

const (
	lcAdditional = 1 << 9
	lcUpdate     = 1 << 10
)

// Dictionary is the physical column without a null map. For Nullable the
// first dictionary entry is a placeholder and index zero represents NULL.
type ColLowCardinality struct {
	Dictionary Column
	Nullable   bool
	indexes    []uint64
	dedup      map[any]uint64
}

func (c *ColLowCardinality) Type() string {
	t := c.Dictionary.Type()
	if c.Nullable {
		t = "Nullable(" + t + ")"
	}
	return "LowCardinality(" + t + ")"
}
func (c *ColLowCardinality) Rows() int { return len(c.indexes) }
func (c *ColLowCardinality) Reset() {
	c.Dictionary.Reset()
	c.indexes = c.indexes[:0]
	clear(c.dedup)
}
func (c *ColLowCardinality) truncate(n int) {
	// Unused dictionary entries are valid and can be reused by the next append.
	c.indexes = c.indexes[:n]
}
func (c *ColLowCardinality) RowAny(row int) any {
	index := c.indexes[row]
	if c.Nullable && index == 0 {
		return nil
	}
	return c.Dictionary.RowAny(int(index))
}
func dictionaryKey(v any) (any, bool) {
	switch x := v.(type) {
	case float32:
		return math.Float32bits(x), true
	case float64:
		return math.Float64bits(x), true
	case cktype.Decimal:
		return x.String(), true
	case cktype.DateTime64:
		return x.Ticks(), true
	case cktype.Time64:
		return x.Ticks(), true
	case nil:
		return nil, true
	default:
		return x, reflect.ValueOf(x).Comparable()
	}
}
func (c *ColLowCardinality) appendDefault() error {
	if c.Nullable {
		return c.AppendAny(nil)
	}
	return c.appendValue(nil, true)
}
func (c *ColLowCardinality) AppendAny(v any) error {
	if c.Nullable {
		var err error
		v, err = nullableValue(v)
		if err != nil {
			return err
		}
	}
	return c.appendValue(v, false)
}
func (c *ColLowCardinality) appendValue(v any, useDefault bool) error {
	if len(c.indexes) >= maxItems {
		return wire.ErrSizeLimitExceeded
	}
	if c.Nullable && c.Dictionary.Rows() == 0 {
		if err := appendDefault(c.Dictionary); err != nil {
			return err
		}
	}
	if c.Nullable && v == nil {
		c.indexes = append(c.indexes, 0)
		return nil
	}
	n := c.Dictionary.Rows()
	if n >= maxItems {
		return wire.ErrSizeLimitExceeded
	}
	var err error
	if useDefault {
		err = appendDefault(c.Dictionary)
	} else {
		err = c.Dictionary.AppendAny(v)
	}
	if err != nil {
		return err
	}
	if c.dedup == nil {
		c.dedup = make(map[any]uint64)
		for i := range n {
			if i == 0 && c.Nullable {
				continue
			}
			if key, ok := dictionaryKey(c.Dictionary.RowAny(i)); ok {
				c.dedup[key] = uint64(i)
			}
		}
	}
	index := uint64(n)
	if key, ok := dictionaryKey(c.Dictionary.RowAny(n)); ok {
		if existing, found := c.dedup[key]; found {
			truncate(c.Dictionary, n)
			index = existing
		} else {
			c.dedup[key] = index
		}
	}
	c.indexes = append(c.indexes, index)
	return nil
}

func indexWidth(maxIndex uint64) uint64 {
	switch {
	case maxIndex <= math.MaxUint8:
		return 0
	case maxIndex <= math.MaxUint16:
		return 1
	case maxIndex <= math.MaxUint32:
		return 2
	default:
		return 3
	}
}
func writeIndex(w output, width, index uint64) error {
	switch width {
	case 0:
		return w.WriteUInt8(uint8(index))
	case 1:
		return w.WriteUInt16(uint16(index))
	case 2:
		return w.WriteUInt32(uint32(index))
	default:
		return w.WriteUInt64(index)
	}
}
func readIndex(r *wire.Reader, width uint64) (uint64, error) {
	switch width {
	case 0:
		v, err := r.ReadUInt8()
		return uint64(v), err
	case 1:
		v, err := r.ReadUInt16()
		return uint64(v), err
	case 2:
		v, err := r.ReadUInt32()
		return uint64(v), err
	default:
		return r.ReadUInt64()
	}
}
func (c *ColLowCardinality) EncodeState(w *wire.Writer) error {
	return c.encodeState(output{Writer: w})
}
func (c *ColLowCardinality) encodeState(w output) error {
	if err := w.WriteUInt64(1); err != nil {
		return err
	}
	return encodeStates(w, c.Dictionary)
}
func (c *ColLowCardinality) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColLowCardinality) decodeState(r *wire.Reader, depth int) error {
	if err := readStateMode(r, "LowCardinality", 1); err != nil {
		return err
	}
	return decodeStates(r, depth, c.Dictionary)
}
func (c *ColLowCardinality) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColLowCardinality) encode(w output) error {
	if c.Rows() == 0 {
		return w.Err()
	}
	n := c.Dictionary.Rows()
	if err := checkCount(n, maxItems); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("nativeblock: empty LowCardinality dictionary")
	}
	width := indexWidth(uint64(n - 1))
	if err := w.WriteUInt64(lcAdditional | lcUpdate | width); err != nil {
		return err
	}
	if err := w.WriteUInt64(uint64(n)); err != nil {
		return err
	}
	if err := writeColumn(w, c.Dictionary); err != nil {
		return err
	}
	if err := w.WriteUInt64(uint64(c.Rows())); err != nil {
		return err
	}
	return encodeValues(w, c.indexes, func(w output, i uint64) error {
		if i >= uint64(n) {
			return fmt.Errorf("nativeblock: invalid dictionary index %d", i)
		}
		return writeIndex(w, width, i)
	})
}
func (c *ColLowCardinality) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	c.indexes = c.indexes[:0]
	c.dedup = nil
	if rows == 0 {
		return c.Dictionary.DecodeColumn(r, 0)
	}
	flags, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	if flags&lcAdditional == 0 || flags & ^uint64(lcAdditional|lcUpdate|3) != 0 {
		return fmt.Errorf("nativeblock: unsupported LowCardinality flags %#x", flags)
	}
	n, err := readCount(r, maxItems, true)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("nativeblock: empty LowCardinality dictionary")
	}
	if err := c.Dictionary.DecodeColumn(r, n); err != nil {
		return err
	}
	keys, err := readCount(r, maxItems, true)
	if err != nil {
		return err
	}
	if keys != rows {
		return fmt.Errorf("nativeblock: LowCardinality key count %d, want %d", keys, rows)
	}
	for range rows {
		i, err := readIndex(r, flags&3)
		if err != nil {
			return err
		}
		if i >= uint64(n) {
			return fmt.Errorf("nativeblock: invalid dictionary index %d", i)
		}
		c.indexes = append(c.indexes, i)
	}
	return nil
}
