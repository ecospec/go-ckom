// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/clickhouse-go at
// 8d1e509ce57219472232d909ea16176470ea36b1, lib/column/variant.go:13-14,232-316,
// lib/column/dynamic.go:16-19,292-480, lib/column/dynamic_deprecated.go:15-183.
// Share bounded dense streams, use explicit typed tags and reject shared data
// before decoding unsupported legacy members.
// Full license: ../../LICENSES/clickhouse-go-Apache-2.0.txt.

package nativeblock

import (
	"cmp"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

const (
	DynamicLegacy    = 1
	DynamicFlattened = 3
	variantNull      = 255
	sharedVariant    = "SharedVariant"
)

type denseRef struct{ member, row int32 }

type denseColumns struct {
	columns []Column
	refs    []denseRef
}

func (d *denseColumns) Rows() int { return len(d.refs) }
func (d *denseColumns) Reset() {
	d.refs = d.refs[:0]
	for _, c := range d.columns {
		c.Reset()
	}
}
func (d *denseColumns) truncate(n int) {
	for len(d.refs) > n {
		last := d.refs[len(d.refs)-1]
		d.refs = d.refs[:len(d.refs)-1]
		if last.member >= 0 {
			truncate(d.columns[last.member], int(last.row))
		}
	}
}
func (d *denseColumns) appendDefault() error {
	if len(d.refs) >= maxItems {
		return wire.ErrSizeLimitExceeded
	}
	d.refs = append(d.refs, denseRef{member: -1})
	return nil
}
func (d *denseColumns) appendMember(i int, v any) error {
	if len(d.refs) >= maxItems {
		return wire.ErrSizeLimitExceeded
	}
	c := d.columns[i]
	if raw, ok := v.(jsontext.Value); ok {
		var err error
		v, err = jsonValue(c, raw)
		if err != nil {
			return err
		}
	}
	n := c.Rows()
	if err := c.AppendAny(v); err != nil {
		return err
	}
	d.refs = append(d.refs, denseRef{member: int32(i), row: int32(n)})
	return nil
}
func (d *denseColumns) row(row int) (string, any) {
	ref := d.refs[row]
	if ref.member < 0 {
		return "", nil
	}
	c := d.columns[ref.member]
	v := c.RowAny(int(ref.row))
	if v == nil {
		v = cktype.Null[any]()
	}
	return c.Type(), v
}

type denseLayout struct {
	// order maps wire indexes to members. -1 marks implicit SharedVariant.
	// A nil order uses the member order directly.
	order       []int
	indexes     []int
	null, width uint64
}

func variantLayout() denseLayout   { return denseLayout{null: variantNull} }
func flatLayout(n int) denseLayout { return denseLayout{null: uint64(n), width: indexWidth(uint64(n))} }

func legacyLayout(names []string) denseLayout {
	l := variantLayout()
	l.order = make([]int, len(names)+1)
	for i := range names {
		l.order[i] = i
	}
	l.order[len(names)] = -1
	name := func(i int) string {
		if i < 0 {
			return sharedVariant
		}
		return names[i]
	}
	slices.SortFunc(l.order, func(a, b int) int { return cmp.Compare(name(a), name(b)) })
	l.indexes = make([]int, len(names))
	for wireIdx, i := range l.order {
		if i >= 0 {
			l.indexes[i] = wireIdx
		}
	}
	return l
}

func (d *denseColumns) encodeBody(w output, l denseLayout) error {
	if err := encodeValues(w, d.refs, func(w output, ref denseRef) error {
		index := l.null
		if ref.member >= 0 {
			index = uint64(ref.member)
			if l.order != nil {
				index = uint64(l.indexes[ref.member])
			}
		}
		return writeIndex(w, l.width, index)
	}); err != nil {
		return err
	}
	for _, c := range d.sortedColumns(l) {
		if err := writeColumn(w, c); err != nil {
			return err
		}
	}

	return w.Err()
}
func (d *denseColumns) decodeBody(r *wire.Reader, rows int, l denseLayout) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	d.refs = d.refs[:0]
	counts := make([]int, len(d.columns))
	n := len(d.columns)
	if l.order != nil {
		n = len(l.order)
	}
	for range rows {
		index, err := readIndex(r, l.width)
		if err != nil {
			return err
		}
		if index == l.null {
			d.refs = append(d.refs, denseRef{member: -1})
			continue
		}
		if index >= uint64(n) {
			return fmt.Errorf("nativeblock: discriminator %d exceeds member count %d", index, n)
		}
		i := int(index)
		if l.order != nil {
			i = l.order[i]
			if i < 0 {
				return fmt.Errorf("nativeblock: unsupported Dynamic SharedVariant data")
			}
		}
		d.refs = append(d.refs, denseRef{member: int32(i), row: int32(counts[i])})
		counts[i]++
	}
	if l.order == nil {
		for i, c := range d.columns {
			if err := c.DecodeColumn(r, counts[i]); err != nil {
				return err
			}
		}
	} else {
		for _, i := range l.order {
			if i >= 0 {
				if err := d.columns[i].DecodeColumn(r, counts[i]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (d *denseColumns) sortedColumns(l denseLayout) []Column {
	if l.order == nil {
		return d.columns
	}
	cols := make([]Column, 0, len(d.columns))
	for _, i := range l.order {
		if i >= 0 {
			cols = append(cols, d.columns[i])
		}
	}
	return cols
}

type ColVariant struct {
	denseColumns
	types []chtype.TypeDesc
}

func (c *ColVariant) Type() string {
	names := make([]string, len(c.columns))
	for i, col := range c.columns {
		names[i] = col.Type()
	}
	return "Variant(" + strings.Join(names, ", ") + ")"
}
func (c *ColVariant) AppendAny(v any) error {
	if v == nil {
		return c.appendDefault()
	}
	x, ok := v.(cktype.Variant)
	if !ok {
		return badValue(c.Type(), v)
	}
	if x.IsNull() {
		return c.appendDefault()
	}
	t, err := parseType(x.Type())
	if err != nil {
		return err
	}
	for i, kind := range c.types {
		if kind.Equal(t) {
			return c.appendMember(i, x.Value())
		}
	}
	return fmt.Errorf("nativeblock: %q is not a member of %s", x.Type(), c.Type())
}
func (c *ColVariant) RowAny(row int) any {
	t, v := c.row(row)
	if t == "" {
		return cktype.NullVariant()
	}
	result, _ := cktype.NewVariant(t, v)
	return result
}
func (c *ColVariant) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColVariant) encode(w output) error             { return c.encodeBody(w, variantLayout()) }
func (c *ColVariant) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeBody(r, rows, variantLayout())
}
func (c *ColVariant) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColVariant) encodeState(w output) error {
	if err := w.WriteUInt64(0); err != nil {
		return err
	}
	return encodeStates(w, c.columns...)
}
func (c *ColVariant) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColVariant) decodeState(r *wire.Reader, depth int) error {
	if err := readStateMode(r, "Variant", 0); err != nil {
		return err
	}
	return decodeStates(r, depth, c.columns...)
}

// A legacy container may introduce Dynamic descendants through a runtime
// type name. They inherit the older layout unless explicitly configured.
func defaultLegacyDynamic(c Column) {
	if d, ok := c.(*ColDynamic); ok && d.Mode == 0 {
		d.Mode = DynamicLegacy
	}
	columnChildren(c, func(child Column) error { defaultLegacyDynamic(child); return nil })
}

type ColDynamic struct {
	denseColumns
	// Mode defaults to flattened. Set DynamicLegacy for older servers.
	Mode      uint64
	MaxTypes  int
	decl      string
	types     []chtype.TypeDesc
	names     []string
	typeBirth []int
	wireMax   int
}

func (c *ColDynamic) Type() string {
	if c.decl != "" {
		return c.decl
	}
	if c.MaxTypes > 0 {
		return fmt.Sprintf("Dynamic(max_types=%d)", c.MaxTypes)
	}
	return "Dynamic"
}
func (c *ColDynamic) mode() uint64 { return cmp.Or(c.Mode, uint64(DynamicFlattened)) }
func (c *ColDynamic) limit() int {
	if c.mode() == DynamicLegacy {
		return min(c.legacyMax(), variantNull-1)
	}
	return maxTypes
}
func (c *ColDynamic) legacyMax() int { return cmp.Or(c.wireMax, c.MaxTypes, 32) }
func (c *ColDynamic) Reset() {
	c.refs = c.refs[:0]
	c.columns = nil
	c.types = nil
	c.names = nil
	c.typeBirth = nil
	c.wireMax = 0
}
func (c *ColDynamic) truncate(n int) {
	c.denseColumns.truncate(n)
	for i := len(c.typeBirth) - 1; i >= 0 && c.typeBirth[i] >= n; i-- {
		c.columns[i] = nil
		c.types[i] = chtype.TypeDesc{}
		c.columns = c.columns[:i]
		c.types = c.types[:i]
		c.names = c.names[:i]
		c.typeBirth = c.typeBirth[:i]
	}
}
func (c *ColDynamic) AppendAny(v any) error {
	if v == nil {
		return c.appendDefault()
	}
	x, ok := v.(cktype.Dynamic)
	if !ok {
		return badValue(c.Type(), v)
	}
	if x.IsNull() {
		return c.appendDefault()
	}
	d, err := parseType(x.Type())
	if err != nil {
		return err
	}
	for i, kind := range c.types {
		if kind.Equal(d) {
			return c.appendMember(i, x.Value())
		}
	}
	if len(c.columns) >= c.limit() {
		return fmt.Errorf("nativeblock: Dynamic type limit reached: %w", wire.ErrSizeLimitExceeded)
	}
	if d.Kind() == chtype.Nothing || d.Kind() == chtype.Null {
		return badValue(c.Type(), v)
	}
	col, err := InferColumnDesc(d)
	if err != nil {
		return err
	}
	if c.mode() == DynamicLegacy {
		defaultLegacyDynamic(col)
	}
	i := len(c.columns)
	c.columns = append(c.columns, col)
	if err := c.appendMember(i, x.Value()); err != nil {
		c.columns = c.columns[:i]
		return err
	}
	c.types = append(c.types, d)
	c.names = append(c.names, col.Type())
	c.typeBirth = append(c.typeBirth, c.Rows()-1)
	return nil
}
func (c *ColDynamic) RowAny(row int) any {
	t, v := c.row(row)
	if t == "" {
		return cktype.NullDynamic()
	}
	result, _ := cktype.NewDynamic(t, v)
	return result
}
func (c *ColDynamic) layout() denseLayout {
	if c.mode() == DynamicLegacy {
		return legacyLayout(c.names)
	}
	return flatLayout(len(c.columns))
}
func (c *ColDynamic) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColDynamic) encode(w output) error             { return c.encodeBody(w, c.layout()) }
func (c *ColDynamic) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeBody(r, rows, c.layout())
}
func (c *ColDynamic) EncodeState(w *wire.Writer) error { return c.encodeState(output{Writer: w}) }
func (c *ColDynamic) encodeState(w output) error {
	mode := c.mode()
	if mode != DynamicLegacy && mode != DynamicFlattened {
		return fmt.Errorf("nativeblock: unsupported Dynamic mode %d", mode)
	}
	limit := c.limit()
	if (mode == DynamicLegacy && c.legacyMax() > variantNull) || checkCount(len(c.columns), limit) != nil {
		return wire.ErrSizeLimitExceeded
	}
	if err := w.WriteUInt64(mode); err != nil {
		return err
	}
	if mode == DynamicLegacy {
		if err := w.WriteLen(c.legacyMax()); err != nil {
			return err
		}
	}
	layout := c.layout()
	if err := w.WriteLen(len(c.names)); err != nil {
		return err
	}
	names := c.names
	if layout.order != nil {
		names = make([]string, 0, len(c.names))
		for _, i := range layout.order {
			if i >= 0 {
				names = append(names, c.names[i])
			}
		}
	}
	for _, name := range names {
		if err := w.str(name); err != nil {
			return err
		}
	}

	if mode == DynamicLegacy {
		if err := w.WriteUInt64(0); err != nil {
			return err
		}
	}
	return encodeStates(w, c.sortedColumns(layout)...)
}
func (c *ColDynamic) DecodeState(r *wire.Reader) error { return c.decodeState(r, 0) }
func (c *ColDynamic) decodeState(r *wire.Reader, depth int) error {
	mode, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	var wireMax int
	limit := maxTypes
	switch mode {
	case DynamicLegacy:
		wireMax, err = readCount(r, variantNull, false)
		if err != nil {
			return err
		}
		limit = min(wireMax, variantNull-1)
	case DynamicFlattened:
	default:
		return fmt.Errorf("nativeblock: unsupported Dynamic mode %d", mode)
	}
	n, err := readCount(r, limit, false)
	if err != nil {
		return err
	}
	c.Reset()
	c.Mode, c.wireMax = mode, wireMax
	seen := make(map[string]struct{})
	for range n {
		t, err := readText(r, maxTypeLen)
		if err != nil {
			return err
		}
		desc, err := chtype.Parse(t)
		if err != nil {
			return err
		}
		if desc.Kind() == chtype.Nothing || desc.Kind() == chtype.Null {
			return fmt.Errorf("nativeblock: invalid Dynamic member %s", t)
		}
		col, err := InferColumnDesc(desc)
		if err != nil {
			return err
		}
		key := col.Type()
		if _, ok := seen[key]; ok {
			return fmt.Errorf("nativeblock: duplicate Dynamic member %s", t)
		}
		seen[key] = struct{}{}
		c.columns = append(c.columns, col)
		c.types = append(c.types, desc)
		c.names = append(c.names, t)
		c.typeBirth = append(c.typeBirth, -1)
	}
	if mode == DynamicLegacy {
		if err := readStateMode(r, "Dynamic Variant", 0); err != nil {
			return err
		}
	}
	return decodeStates(r, depth, c.sortedColumns(c.layout())...)
}
