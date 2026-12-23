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

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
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
		if v, err = jsonValue(c, raw); err != nil {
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
	order       []int // wire index -> member; -1 marks implicit SharedVariant.
	indexes     []int
	null, width uint64
}

func (l denseLayout) forEach(count int, fn func(int) error) error {
	if l.order == nil {
		for i := range count {
			if err := fn(i); err != nil {
				return err
			}
		}
		return nil
	}
	for _, i := range l.order {
		if i >= 0 {
			if err := fn(i); err != nil {
				return err
			}
		}
	}
	return nil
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
	if err := l.forEach(len(d.columns), func(i int) error { return writeColumn(w, d.columns[i]) }); err != nil {
		return err
	}
	return w.Err()
}

func (d *denseColumns) decodeBody(r *wire.Reader, rows int, l denseLayout) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	d.refs = d.refs[:0]
	counts, n := make([]int, len(d.columns)), len(d.columns)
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
			if i = l.order[i]; i < 0 {
				return fmt.Errorf("nativeblock: unsupported Dynamic SharedVariant data")
			}
		}
		d.refs = append(d.refs, denseRef{member: int32(i), row: int32(counts[i])})
		counts[i]++
	}
	return l.forEach(n, func(i int) error { return d.columns[i].DecodeColumn(r, counts[i]) })
}

func findTypeIndex(types []chtype.TypeDesc, target chtype.TypeDesc) int {
	return slices.IndexFunc(types, func(kind chtype.TypeDesc) bool { return kind.Equal(target) })
}

type taggedVal interface {
	IsNull() bool
	Type() string
	Value() any
}

func appendTagged[T taggedVal](d *denseColumns, colType string, types []chtype.TypeDesc, v any) (chtype.TypeDesc, T, bool, error) {
	var zero T
	if v == nil {
		return chtype.TypeDesc{}, zero, true, d.appendDefault()
	}
	x, ok := v.(T)
	if !ok {
		return chtype.TypeDesc{}, zero, true, badValue(colType, v)
	}
	if x.IsNull() {
		return chtype.TypeDesc{}, zero, true, d.appendDefault()
	}
	desc, err := parseType(x.Type())
	if err != nil {
		return chtype.TypeDesc{}, zero, true, err
	}
	if i := findTypeIndex(types, desc); i >= 0 {
		return desc, x, true, d.appendMember(i, x.Value())
	}
	return desc, x, false, nil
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
	if _, x, done, err := appendTagged[cktype.Variant](&c.denseColumns, c.Type(), c.types, v); done {
		return err
	} else {
		return fmt.Errorf("nativeblock: %q is not a member of %s", x.Type(), c.Type())
	}
}
func (c *ColVariant) RowAny(row int) any {
	t, v := c.row(row)
	if t == "" {
		return cktype.NullVariant()
	}
	result, _ := cktype.NewVariant(t, v)
	return result
}
func (c *ColVariant) encode(w output) error { return c.encodeBody(w, variantLayout()) }
func (c *ColVariant) DecodeColumn(r *wire.Reader, n int) error {
	return c.decodeBody(r, n, variantLayout())
}
func (c *ColVariant) encodeState(w output) error { return encodeStateMode(w, 0, c.columns...) }
func (c *ColVariant) decodeState(r *wire.Reader, d int) error {
	return decodeStateMode(r, d, "Variant", 0, c.columns...)
}

func defaultLegacyDynamic(c Column) {
	if d, ok := c.(*ColDynamic); ok && d.Mode == 0 {
		d.Mode = DynamicLegacy
	}
	_ = columnChildren(c, func(child Column) error { defaultLegacyDynamic(child); return nil })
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
func (c *ColDynamic) mode() uint64   { return cmp.Or(c.Mode, uint64(DynamicFlattened)) }
func (c *ColDynamic) legacyMax() int { return cmp.Or(c.wireMax, c.MaxTypes, 32) }
func (c *ColDynamic) limit() int {
	if c.mode() == DynamicLegacy {
		return min(c.legacyMax(), variantNull-1)
	}
	return maxTypes
}
func (c *ColDynamic) layout() denseLayout {
	if c.mode() == DynamicLegacy {
		return legacyLayout(c.names)
	}
	return flatLayout(len(c.columns))
}
func (c *ColDynamic) Reset() {
	c.refs, c.columns, c.types, c.names, c.typeBirth, c.wireMax = c.refs[:0], nil, nil, nil, nil, 0
}
func (c *ColDynamic) truncate(n int) {
	c.denseColumns.truncate(n)
	for i := len(c.typeBirth) - 1; i >= 0 && c.typeBirth[i] >= n; i-- {
		c.columns[i], c.types[i] = nil, chtype.TypeDesc{}
		c.columns, c.types, c.names, c.typeBirth = c.columns[:i], c.types[:i], c.names[:i], c.typeBirth[:i]
	}
}
func (c *ColDynamic) AppendAny(v any) error {
	d, x, done, err := appendTagged[cktype.Dynamic](&c.denseColumns, c.Type(), c.types, v)
	if done {
		return err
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
	c.types, c.names, c.typeBirth = append(c.types, d), append(c.names, col.Type()), append(c.typeBirth, c.Rows()-1)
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
func (c *ColDynamic) encode(w output) error                    { return c.encodeBody(w, c.layout()) }
func (c *ColDynamic) DecodeColumn(r *wire.Reader, n int) error { return c.decodeBody(r, n, c.layout()) }
func (c *ColDynamic) validateEncode() error {
	mode := c.mode()
	if mode != DynamicLegacy && mode != DynamicFlattened {
		return fmt.Errorf("nativeblock: unsupported Dynamic mode %d", mode)
	}
	if (mode == DynamicLegacy && c.legacyMax() > variantNull) || checkCount(len(c.columns), c.limit()) != nil {
		return wire.ErrSizeLimitExceeded
	}
	return nil
}
func (c *ColDynamic) encodeState(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	mode, layout := c.mode(), c.layout()
	_ = w.WriteUInt64(mode)
	if mode == DynamicLegacy {
		_ = w.WriteLen(c.legacyMax())
	}
	if err := w.WriteLen(len(c.names)); err != nil {
		return err
	}
	if err := layout.forEach(len(c.names), func(i int) error { return w.str(c.names[i]) }); err != nil {
		return err
	}
	if mode == DynamicLegacy {
		_ = w.WriteUInt64(0)
	}
	return layout.forEach(len(c.columns), func(i int) error { return encodeStates(w, c.columns[i]) })
}
func (c *ColDynamic) decodeState(r *wire.Reader, depth int) error {
	mode, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	var wireMax int
	limit := maxTypes
	switch mode {
	case DynamicLegacy:
		if wireMax, err = readCount(r, variantNull, false); err != nil {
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
	seen := make(map[string]bool, n)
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
		if key := col.Type(); seen[key] {
			return fmt.Errorf("nativeblock: duplicate Dynamic member %s", t)
		} else {
			seen[key] = true
		}
		c.columns, c.types, c.names, c.typeBirth = append(c.columns, col), append(c.types, desc), append(c.names, t), append(c.typeBirth, -1)
	}
	if mode == DynamicLegacy {
		if err := readStateMode(r, "Dynamic Variant", 0); err != nil {
			return err
		}
	}
	if len(c.columns) == 0 {
		return decodeStates(r, depth)
	}
	return c.layout().forEach(len(c.columns), func(i int) error { return decodeStates(r, depth, c.columns[i]) })
}
