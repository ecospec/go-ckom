// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/col_qbit.go:12-47,56-95,129-252. Preserve full Float64 and BFloat16
// precision, enforce shape limits and use bounded Native readers and writers.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package nativeblock

import (
	"fmt"
	"math"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type ColQBit struct {
	Element chtype.Kind
	Dim     int
	planes  [][]byte
	rows    int
}

func NewColQBit(element chtype.Kind, dim int) (*ColQBit, error) {
	c := &ColQBit{Element: element, Dim: dim}
	_, _, err := c.shape()
	return c, err
}
func (c *ColQBit) Type() string { return fmt.Sprintf("QBit(%s, %d)", c.Element, c.Dim) }
func (c *ColQBit) Rows() int    { return c.rows }
func (c *ColQBit) Reset()       { c.truncate(0) }
func (c *ColQBit) truncate(n int) {
	for i, p := range c.planes {
		c.planes[i] = p[:n*((c.Dim+7)/8)]
	}
	c.rows = n
}
func (c *ColQBit) shape() (int, int, error) {
	var bits int
	switch c.Element {
	case chtype.Int8:
		bits = 8
	case chtype.BFloat16:
		bits = 16
	case chtype.Float32:
		bits = 32
	case chtype.Float64:
		bits = 64
	default:
		return 0, 0, fmt.Errorf("nativeblock: invalid QBit element %s", c.Element)
	}
	if c.Dim <= 0 || c.Dim > maxColumnDim {
		return 0, 0, fmt.Errorf("nativeblock: invalid QBit dimension %d: %w", c.Dim, wire.ErrSizeLimitExceeded)
	}
	return bits, (c.Dim + 7) / 8, nil
}
func (c *ColQBit) AppendAny(v any) error {
	switch x := v.(type) {
	case cktype.QBit[int8]:
		return c.AppendAny(x.Values())
	case cktype.QBit[cktype.BFloat16]:
		return c.AppendAny(x.Values())
	case cktype.QBit[float32]:
		return c.AppendAny(x.Values())
	case cktype.QBit[float64]:
		return c.AppendAny(x.Values())
	case []int8:
		if c.Element == chtype.Int8 {
			return c.appendBits(len(x), func(i int) uint64 { return uint64(uint8(x[i])) })
		}
	case []cktype.BFloat16:
		if c.Element == chtype.BFloat16 {
			return c.appendBits(len(x), func(i int) uint64 { return uint64(x[i].Bits()) })
		}
	case []float32:
		if c.Element == chtype.Float32 {
			return c.appendBits(len(x), func(i int) uint64 { return uint64(math.Float32bits(x[i])) })
		}
	case []float64:
		if c.Element == chtype.Float64 {
			return c.appendBits(len(x), func(i int) uint64 { return math.Float64bits(x[i]) })
		}
	}
	return badValue(c.Type(), v)
}
func (c *ColQBit) appendDefault() error { return c.appendBits(c.Dim, func(int) uint64 { return 0 }) }
func (c *ColQBit) appendBits(dim int, bitsAt func(int) uint64) error {
	width, bytesPerRow, err := c.shape()
	if err != nil {
		return err
	}
	if dim != c.Dim {
		return fmt.Errorf("nativeblock: QBit dimension %d, want %d", dim, c.Dim)
	}
	if c.rows >= min(maxItems, wire.DefaultMaxBufferLen/(width*bytesPerRow)) {
		return wire.ErrSizeLimitExceeded
	}
	if len(c.planes) == 0 {
		c.planes = make([][]byte, width)
	}
	start := c.rows * bytesPerRow
	for plane := range c.planes {
		c.planes[plane] = append(c.planes[plane], make([]byte, bytesPerRow)...)
	}
	for elem := range dim {
		v := bitsAt(elem)
		offset := start + bytesPerRow - 1 - elem/8
		mask := byte(1 << (elem % 8))
		for plane, p := range c.planes {
			if v>>(width-1-plane)&1 != 0 {
				p[offset] |= mask
			}
		}
	}
	c.rows++
	return nil
}
func (c *ColQBit) RowAny(row int) any {
	width, size, _ := c.shape()
	bitsAt := func(elem int) uint64 {
		off := row*size + size - 1 - elem/8
		var b uint64
		for _, p := range c.planes {
			b = b<<1 | uint64(p[off]>>(elem%8)&1)
		}
		return b
	}
	switch width {
	case 8:
		v := make([]int8, c.Dim)
		for i := range v {
			v[i] = int8(uint8(bitsAt(i)))
		}
		return v
	case 16:
		v := make([]cktype.BFloat16, c.Dim)
		for i := range v {
			v[i] = cktype.BFloat16FromBits(uint16(bitsAt(i)))
		}
		return v
	case 32:
		v := make([]float32, c.Dim)
		for i := range v {
			v[i] = math.Float32frombits(uint32(bitsAt(i)))
		}
		return v
	default:
		v := make([]float64, c.Dim)
		for i := range v {
			v[i] = math.Float64frombits(bitsAt(i))
		}
		return v
	}
}
func (c *ColQBit) encode(w output) error {
	width, size, err := c.shape()
	if err != nil {
		return err
	}
	if c.rows > 0 && len(c.planes) != width {
		return fmt.Errorf("nativeblock: invalid QBit plane count")
	}
	for _, p := range c.planes {
		if len(p) != c.rows*size {
			return fmt.Errorf("nativeblock: invalid QBit plane size")
		}
		if err := w.raw(p); err != nil {
			return err
		}
	}
	return w.Err()
}
func (c *ColQBit) DecodeColumn(r *wire.Reader, rows int) error {
	width, size, err := c.shape()
	if err != nil {
		return err
	}
	if err := checkCount(rows, min(maxItems, wire.DefaultMaxBufferLen/(width*size))); err != nil {
		return err
	}
	c.rows = 0
	if len(c.planes) != width {
		c.planes = make([][]byte, width)
	}
	for i, p := range c.planes {
		b, err := r.ReadRaw(rows * size)
		if err != nil {
			return err
		}
		c.planes[i] = append(p[:0], b...)
	}
	c.rows = rows
	return nil
}
