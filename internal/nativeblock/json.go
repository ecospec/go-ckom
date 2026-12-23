// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/clickhouse-go at
// 8d1e509ce57219472232d909ea16176470ea36b1, lib/column/json.go:19-23,830-915,953-1081
// and lib/column/json_deprecated.go:10-148. Use bounded paths and JSONDoc rows,
// with checked legacy shared offsets and explicit writer modes.
// Full license: ../../LICENSES/clickhouse-go-Apache-2.0.txt.

package nativeblock

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

const (
	JSONLegacy    = 0
	JSONString    = 1
	JSONFlattened = 3
	maxJSONPaths  = 1 << 14
)

type jsonRow struct {
	doc  cktype.JSONDoc
	null bool
}

// ColJSON supports the Native object and String layouts. Inference defaults
// to String for inserts, while decoding the state selects the incoming layout.
type ColJSON struct {
	Mode            uint64
	MaxDynamicPaths int
	MaxDynamicTypes int
	decl            string
	hasMaxPaths     bool
	wireMaxPaths    *int
	skips           []string
	regexps         []*regexp.Regexp
	typed, dynamic  []NamedColumn
	dynamicBirth    []int
	strings         values[jsonRow]
	rows            int
}

func newJSON(d chtype.TypeDesc) (*ColJSON, error) {
	c := &ColJSON{Mode: JSONString, MaxDynamicTypes: d.MaxDynamicTypes(), MaxDynamicPaths: d.MaxDynamicPaths(), hasMaxPaths: d.HasMaxDynamicPaths(), decl: d.String(), skips: d.JSONSkips()}
	for _, p := range d.JSONSkipRegexps() {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		c.regexps = append(c.regexps, re)
	}
	for _, hint := range d.JSONHints() {
		col, err := InferColumnDesc(hint.Type)
		if err != nil {
			return nil, err
		}
		c.typed = append(c.typed, NamedColumn{Name: hint.Path, Column: col})
	}
	return c, nil
}
func (c *ColJSON) Type() string {
	if c.decl != "" {
		return c.decl
	}
	return "JSON"
}
func (c *ColJSON) Rows() int { return c.rows }
func (c *ColJSON) Reset() {
	c.rows = 0
	c.wireMaxPaths = nil
	c.strings.Reset()
	c.dynamic = nil
	c.dynamicBirth = nil
	for _, p := range c.typed {
		p.Column.Reset()
	}
}
func (c *ColJSON) truncate(n int) {
	c.rows = n
	if c.Mode == JSONString {
		c.strings.truncate(n)
		return
	}
	for _, p := range c.typed {
		truncate(p.Column, n)
	}
	for _, p := range c.dynamic {
		truncate(p.Column, n)
	}
	for i := len(c.dynamicBirth) - 1; i >= 0 && c.dynamicBirth[i] >= n; i-- {
		c.dynamic[i] = NamedColumn{}
		c.dynamic = c.dynamic[:i]
		c.dynamicBirth = c.dynamicBirth[:i]
	}
}
func (c *ColJSON) appendDefault() error { return c.AppendAny(cktype.JSONDoc{}) }

func newJSONRow(b []byte) (jsonRow, error) {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return jsonRow{null: true}, nil
	}
	d, err := cktype.ParseJSONDoc(b)
	return jsonRow{doc: d}, err
}
func (c *ColJSON) AppendAny(v any) error {
	if c.rows >= maxItems {
		return wire.ErrSizeLimitExceeded
	}
	var row jsonRow
	var err error
	switch x := v.(type) {
	case nil:
		row.null = true
	case cktype.JSONDoc:
		row.doc = x
	case string:
		row, err = newJSONRow([]byte(x))
	case []byte:
		row, err = newJSONRow(x)
	case jsontext.Value:
		row, err = newJSONRow(x)
	default:
		var b []byte
		b, err = json.Marshal(v, json.Deterministic(true))
		if err == nil {
			row, err = newJSONRow(b)
		}
	}
	if err != nil {
		return err
	}
	switch c.Mode {
	case JSONString:
		c.strings.Data = append(c.strings.Data, row)
		c.rows++
		return nil
	case JSONLegacy, JSONFlattened:
		return c.appendObject(row.doc)
	default:
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", c.Mode)
	}
}

func (c *ColJSON) legacyLimit() int {
	if c.wireMaxPaths != nil {
		return *c.wireMaxPaths
	}
	if c.MaxDynamicPaths > 0 || c.hasMaxPaths {
		return c.MaxDynamicPaths
	}
	return 1024
}
func (c *ColJSON) newDynamic() *ColDynamic {
	mode := uint64(DynamicFlattened)
	if c.Mode == JSONLegacy {
		mode = DynamicLegacy
	}
	return &ColDynamic{Mode: mode, MaxTypes: c.MaxDynamicTypes}
}
func (c *ColJSON) isSkipped(path string) bool {
	for _, p := range c.skips {
		if p == path || strings.HasPrefix(path, p+".") {
			return true
		}
	}
	for _, re := range c.regexps {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}
func (c *ColJSON) flatten(dst map[string]jsontext.Value, prefix string, raw jsontext.Value, typed map[string]bool) error {
	var paths map[string]jsontext.Value
	if err := json.Unmarshal(raw, &paths); err != nil {
		return err
	}
	for name, v := range paths {
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if len(path) > maxPathLen {
			return wire.ErrSizeLimitExceeded
		}
		if c.isSkipped(path) {
			continue
		}
		if v.Kind() == '{' && !typed[path] && !bytes.Equal(v, []byte("{}")) {
			if err := c.flatten(dst, path, v, typed); err != nil {
				return err
			}
			continue
		}
		if _, ok := dst[path]; ok {
			return fmt.Errorf("nativeblock: duplicate JSON path %q", path)
		}
		if len(dst) >= maxJSONPaths {
			return wire.ErrSizeLimitExceeded
		}
		dst[path] = v
	}
	return nil
}
func (c *ColJSON) appendObject(d cktype.JSONDoc) (err error) {
	if c.rows+1 > maxItems/max(1, len(c.typed)+len(c.dynamic)) {
		return wire.ErrSizeLimitExceeded
	}
	typed := make(map[string]bool, len(c.typed))
	for _, p := range c.typed {
		typed[p.Name] = true
	}
	paths := make(map[string]jsontext.Value)
	if err := c.flatten(paths, "", jsontext.Value(d.Bytes()), typed); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			c.truncate(c.rows)
		}
	}()
	for i, group := range [][]NamedColumn{c.typed, c.dynamic} {
		for _, p := range group {
			if i == 0 && c.Mode == JSONLegacy {
				defaultLegacyDynamic(p.Column)
			}
			if raw, ok := paths[p.Name]; ok {
				delete(paths, p.Name)
				if err := appendJSON(p.Column, raw); err != nil {
					if i == 0 {
						return fmt.Errorf("nativeblock: JSON path %q: %w", p.Name, err)
					}
					return err
				}
			} else if err := appendDefault(p.Column); err != nil {
				return err
			}
		}
	}
	limit := maxJSONPaths
	if c.Mode == JSONLegacy {
		limit = min(limit, c.legacyLimit())
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		raw := paths[path]
		if raw.Kind() == 'n' {
			continue
		}
		if len(c.dynamic) >= limit || c.rows+1 > maxItems/(len(c.typed)+len(c.dynamic)+1) {
			return fmt.Errorf("nativeblock: too many JSON dynamic path rows: %w", wire.ErrSizeLimitExceeded)
		}
		col := c.newDynamic()
		col.refs = make([]denseRef, c.rows)
		for i := range col.refs {
			col.refs[i].member = -1
		}
		if err := appendJSON(col, raw); err != nil {
			return err
		}
		c.dynamic = append(c.dynamic, NamedColumn{Name: path, Column: col})
		c.dynamicBirth = append(c.dynamicBirth, c.rows)
	}
	c.rows++
	return nil
}

// AppendJSON decodes a single JSON value (including ClickHouse stringified
// 64-bit integers and ISO/ClickHouse temporals) and appends it to col.
func AppendJSON(col Column, raw jsontext.Value) error {
	if isNilColumn(col) {
		return fmt.Errorf("nativeblock: nil column")
	}
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 {
		switch c := col.(type) {
		case *ColNullable, *ColVariant, *ColDynamic, *ColNothing:
			return col.AppendAny(nil)
		case *ColLowCardinality:
			if c.Nullable {
				return col.AppendAny(nil)
			}
		}
		return fmt.Errorf("nativeblock: empty JSON value for %s", col.Type())
	}
	return appendJSON(col, trimmed)
}

// AppendZero appends a valid ClickHouse zero/default cell to col (NULL for
// Nullable, Variant, Dynamic, or Nothing; zero value or empty container otherwise).
func AppendZero(col Column) error {
	if isNilColumn(col) {
		return fmt.Errorf("nativeblock: nil column")
	}
	return appendDefault(col)
}

func appendJSON(c Column, raw jsontext.Value) error {
	v, err := jsonValue(c, raw)
	if err != nil {
		return err
	}
	return c.AppendAny(v)
}

type jsonValuer interface {
	jsonValue(jsontext.Value) (any, error)
}

func (v *values[T]) jsonValue(raw jsontext.Value) (any, error) { return decodeJSONAs[T](raw) }
func decodeJSONAs[T any](raw jsontext.Value) (any, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}
func (c *enumColumn[T]) jsonValue(raw jsontext.Value) (any, error) {
	if raw.Kind() == '"' {
		return decodeJSONAs[string](raw)
	}
	if raw.Kind() == '0' {
		bits := 8
		var zero T
		if _, ok := any(zero).(int16); ok {
			bits = 16
		}
		n, err := strconv.ParseInt(string(raw), 10, bits)
		if err != nil {
			return nil, err
		}
		return T(n), nil
	}
	return nil, badValue(c.Type(), raw)
}
func (c *decimalColumn[T]) jsonValue(raw jsontext.Value) (any, error) {
	return decodeJSONAs[cktype.Decimal](raw)
}

func decodeJSONInt[T int8 | int16 | int32 | int64](raw jsontext.Value, bits int) (T, error) {
	if raw.Kind() != '0' && raw.Kind() != '"' {
		return 0, fmt.Errorf("nativeblock: expected JSON integer, got %q", string(raw))
	}
	s, err := jsonScalarText(raw)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(s, 10, bits)
	if err != nil {
		return 0, err
	}
	return T(n), nil
}

func decodeJSONUint[T uint8 | uint16 | uint32 | uint64](raw jsontext.Value, bits int) (T, error) {
	if raw.Kind() != '0' && raw.Kind() != '"' {
		return 0, fmt.Errorf("nativeblock: expected JSON unsigned integer, got %q", string(raw))
	}
	s, err := jsonScalarText(raw)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(s, 10, bits)
	if err != nil {
		return 0, err
	}
	return T(n), nil
}

func decodeJSONFloat[T float32 | float64](raw jsontext.Value, bits int) (T, error) {
	if raw.Kind() == '"' {
		s, err := jsonScalarText(raw)
		if err != nil {
			return 0, err
		}
		if f, ok := chtype.ParseSpecialFloat(s); ok {
			return T(f), nil
		}
		f, err := strconv.ParseFloat(s, bits)
		return T(f), err
	}
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

func jsonValue(c Column, raw jsontext.Value) (any, error) {
	raw = jsontext.Value(bytes.TrimSpace(raw))
	if len(raw) == 0 {
		return nil, fmt.Errorf("nativeblock: missing JSON value for %s", c.Type())
	}
	if raw.Kind() == 'n' {
		return nil, nil
	}
	switch x := c.(type) {
	case *ColNullable:
		return jsonValue(x.Inner, raw)
	case *ColLowCardinality:
		return jsonValue(x.Dictionary, raw)
	case *ColSimpleAggregate:
		return jsonValue(x.Column, raw)
	case *ColInt8:
		return decodeJSONInt[int8](raw, 8)
	case *ColInt16:
		return decodeJSONInt[int16](raw, 16)
	case *ColInt32:
		return decodeJSONInt[int32](raw, 32)
	case *ColInt64:
		return decodeJSONInt[int64](raw, 64)
	case *ColUInt8:
		return decodeJSONUint[uint8](raw, 8)
	case *ColUInt16:
		return decodeJSONUint[uint16](raw, 16)
	case *ColUInt32:
		return decodeJSONUint[uint32](raw, 32)
	case *ColUInt64:
		return decodeJSONUint[uint64](raw, 64)
	case *ColFloat32:
		return decodeJSONFloat[float32](raw, 32)
	case *ColFloat64:
		return decodeJSONFloat[float64](raw, 64)
	case *ColBFloat16:
		if raw.Kind() == '"' {
			s, err := jsonScalarText(raw)
			if err != nil {
				return nil, err
			}
			var bf cktype.BFloat16
			err = bf.UnmarshalText([]byte(s))
			return bf, err
		}
		return decodeJSONAs[cktype.BFloat16](raw)
	case *ColDynamic:
		return dynamicJSON(raw)
	case *ColJSON:
		return []byte(raw), nil
	case *ColDateTime:
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		t, err := cktype.ParseDateTime64(s, 0, cktype.WithLocation(x.Location))
		return t.Time(), err
	case *ColDateTime64:
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		return cktype.ParseDateTime64(s, x.Precision, cktype.WithLocation(x.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
	case *ColTime64:
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		return cktype.ParseTime64(s, x.Precision)
	case *ColArray:
		return decodeJSONArray(raw, func(v jsontext.Value) (any, error) { return jsonValue(x.Values, v) })
	case *ColTuple:
		return jsonTuple(x, raw)
	case *ColMap:
		return jsonMap(x, raw)
	case *ColVariant:
		if raw.Kind() == '"' {
			for _, col := range x.columns {
				switch col.(type) {
				case *ColString, *ColFixedString:
					if v, err := jsonValue(col, raw); err == nil {
						return cktype.NewVariant(col.Type(), v)
					}
				}
			}
		}
		for _, col := range x.columns {
			v, err := jsonValue(col, raw)
			if err == nil {
				return cktype.NewVariant(col.Type(), v)
			}
		}
		if raw.Kind() == '{' {
			var tv cktype.Variant
			if err := tv.UnmarshalJSON(raw); err == nil {
				if tv.IsNull() {
					return tv, nil
				}
				if desc, err := parseType(tv.Type()); err == nil {
					for i, kind := range x.types {
						if kind.Equal(desc) {
							if v, err := jsonValue(x.columns[i], tv.Value().(jsontext.Value)); err == nil {
								return cktype.NewVariant(x.columns[i].Type(), v)
							}
						}
					}
				}
			}
		}
		return nil, badValue(c.Type(), raw)
	case *ColGeometry:
		var g cktype.Geometry
		err := json.Unmarshal(raw, &g)
		return g, err
	case *ColQBit:
		switch x.Element {
		case chtype.BFloat16:
			return decodeJSONAs[[]cktype.BFloat16](raw)
		case chtype.Float32:
			return decodeJSONAs[[]float32](raw)
		default:
			return decodeJSONAs[[]float64](raw)
		}
	case jsonValuer:
		return x.jsonValue(raw)
	default:
		return nil, badValue(c.Type(), raw)
	}
}

func decodeJSONArray[T any](raw jsontext.Value, convert func(jsontext.Value) (T, error)) ([]T, error) {
	var values []jsontext.Value
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	out := make([]T, len(values))
	for i, raw := range values {
		value, err := convert(raw)
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

func jsonScalarText(raw jsontext.Value) (string, error) {
	if raw.Kind() != '"' {
		return string(raw), nil
	}
	var s string
	err := json.Unmarshal(raw, &s)
	return s, err
}
func jsonTuple(c *ColTuple, raw jsontext.Value) (any, error) {
	var a []jsontext.Value
	if raw.Kind() == '{' {
		var m map[string]jsontext.Value
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		for _, f := range c.Fields {
			a = append(a, m[f.Name])
		}
	} else if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if len(a) != len(c.Fields) {
		return nil, badValue(c.Type(), raw)
	}
	out := make([]any, len(a))
	for i, f := range c.Fields {
		v, err := jsonValue(f.Column, a[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
func jsonMap(c *ColMap, raw jsontext.Value) (any, error) {
	var entries []cktype.MapEntry[any, any]
	add := func(key any, raw jsontext.Value) error {
		value, err := jsonValue(c.Values, raw)
		if err == nil {
			entries = append(entries, cktype.MapEntry[any, any]{Key: key, Value: value})
		}
		return err
	}
	if raw.Kind() == '{' {
		var m map[string]jsontext.Value
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		for _, s := range slices.Sorted(maps.Keys(m)) {
			quoted, _ := json.Marshal(s)
			key, err := jsonValue(c.Keys, quoted)
			if err != nil {
				key, err = jsonValue(c.Keys, jsontext.Value(s))
			}
			if err != nil {
				return nil, err
			}
			if err := add(key, m[s]); err != nil {
				return nil, err
			}
		}
	} else {
		var pairs [][2]jsontext.Value
		if err := json.Unmarshal(raw, &pairs); err != nil {
			return nil, err
		}
		for _, p := range pairs {
			key, err := jsonValue(c.Keys, p[0])
			if err != nil {
				return nil, err
			}
			if err := add(key, p[1]); err != nil {
				return nil, err
			}
		}
	}
	return entries, nil
}
func dynamicJSON(raw jsontext.Value) (cktype.Dynamic, error) {
	var kind string
	var value any
	switch raw.Kind() {
	case 'n':
		return cktype.NullDynamic(), nil
	case 't', 'f':
		kind, value = "Bool", raw.Kind() == 't'
	case '"':
		s, err := jsonScalarText(raw)
		if err != nil {
			return cktype.Dynamic{}, err
		}
		kind, value = "String", s
	case '0':
		s := string(raw)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			kind, value = "Int64", n
		} else if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			kind, value = "UInt64", n
		} else if n, err := strconv.ParseFloat(s, 64); err == nil {
			kind, value = "Float64", n
		} else {
			return cktype.Dynamic{}, err
		}
	case '[':
		arr, err := decodeJSONArray(raw, dynamicJSON)
		if err != nil {
			return cktype.Dynamic{}, err
		}
		kind, value = "Array(Dynamic)", arr
	case '{':
		d, err := cktype.ParseJSONDoc(raw)
		if err != nil {
			return cktype.Dynamic{}, err
		}
		kind, value = "JSON", d
	default:
		return cktype.Dynamic{}, fmt.Errorf("nativeblock: invalid JSON value")
	}
	return cktype.NewDynamic(kind, value)
}

func (c *ColJSON) RowAny(row int) any {
	if c.Mode == JSONString {
		r := c.strings.Data[row]
		if r.null {
			return nil
		}
		return r.doc
	}
	flat := make(map[string]any, len(c.typed)+len(c.dynamic))
	for _, p := range c.typed {
		flat[p.Name] = projectJSON(p.Column.RowAny(row))
	}
	for _, p := range c.dynamic {
		v := p.Column.RowAny(row).(cktype.Dynamic)
		if !v.IsNull() {
			flat[p.Name] = projectJSON(v.Value())
		}
	}
	root := make(map[string]any, len(flat))
	for _, path := range slices.Sorted(maps.Keys(flat)) {
		at := root
		parts := strings.Split(path, ".")
		for _, part := range parts[:len(parts)-1] {
			if _, present := at[part]; !present {
				at[part] = make(map[string]any)
			}
			child, ok := at[part].(map[string]any)
			if !ok {
				at = root
				parts = []string{path}
				break
			}
			at = child
		}
		at[parts[len(parts)-1]] = flat[path]
	}
	b, err := json.Marshal(root, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil
	}
	doc, err := cktype.ParseJSONDoc(b)
	if err != nil {
		return nil
	}
	return doc
}

func projectJSON(v any) any {
	switch x := v.(type) {
	case cktype.Dynamic:
		return projectJSON(x.Value())
	case cktype.Variant:
		return projectJSON(x.Value())
	case cktype.Geometry:
		return projectJSON(x.Value())
	case []any:
		for i, v := range x {
			x[i] = projectJSON(v)
		}
	case []cktype.MapEntry[any, any]:
		pairs := make([][2]any, len(x))
		for i, e := range x {
			pairs[i] = [2]any{projectJSON(e.Key), projectJSON(e.Value)}
		}
		return pairs
	case float32:
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return nil
		}
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
	case cktype.BFloat16:
		if x.IsNaN() || x.IsInf(0) {
			return nil
		}
	case time.Time:
		return x.Format("2006-01-02 15:04:05")
	}
	return v
}

func (c *ColJSON) encodeState(w output) error {
	if c.Mode != JSONLegacy && c.Mode != JSONString && c.Mode != JSONFlattened {
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", c.Mode)
	}
	if err := w.WriteUInt64(c.Mode); err != nil {
		return err
	}
	if c.Mode == JSONString {
		return nil
	}
	if c.Mode == JSONLegacy {
		for _, p := range c.typed {
			defaultLegacyDynamic(p.Column)
		}
		if err := w.WriteLen(c.legacyLimit()); err != nil {
			return err
		}
	}
	if err := w.WriteLen(len(c.dynamic)); err != nil {
		return err
	}
	for _, p := range c.dynamic {
		if err := w.str(p.Name); err != nil {
			return err
		}
	}
	return encodeNamedStates(w, c.typed, c.dynamic)
}
func (c *ColJSON) decodeState(r *wire.Reader, depth int) error {
	mode, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	c.Reset()
	c.Mode = mode
	limit := maxJSONPaths
	switch mode {
	case JSONString:
		return nil
	case JSONLegacy:
		n, err := readCount(r, math.MaxInt, false)
		if err != nil {
			return err
		}
		c.wireMaxPaths = new(n)
		limit = min(limit, n)
	case JSONFlattened:
	default:
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", mode)
	}
	n, err := readCount(r, limit, false)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, p := range c.typed {
		seen[p.Name] = true
	}
	for range n {
		name, err := readText(r, maxPathLen)
		if err != nil {
			return err
		}
		if seen[name] {
			return fmt.Errorf("nativeblock: duplicate JSON path %q", name)
		}
		seen[name] = true
		c.dynamic = append(c.dynamic, NamedColumn{Name: name, Column: c.newDynamic()})
		c.dynamicBirth = append(c.dynamicBirth, -1)
	}
	return decodeNamedStates(r, depth, c.typed, c.dynamic)
}
func (c *ColJSON) encode(w output) error {
	switch c.Mode {
	case JSONString:
		if c.strings.Rows() != c.rows {
			return fmt.Errorf("nativeblock: JSON mode changed after append")
		}
		return encodeValues(w, c.strings.Data, func(w output, v jsonRow) error {
			if v.null {
				return w.str("null")
			}
			return w.str(v.doc.String())
		})
	case JSONLegacy, JSONFlattened:
		if c.strings.Rows() != 0 {
			return fmt.Errorf("nativeblock: JSON mode changed after append")
		}
		if err := writeNamedColumns(w, c.rows, c.typed, c.dynamic); err != nil {
			return err
		}
		if c.Mode == JSONLegacy {
			for range c.rows {
				if err := w.WriteUInt64(0); err != nil {
					return err
				}
				if err := w.progress(); err != nil {
					return err
				}
			}
		}
		return w.Err()
	default:
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", c.Mode)
	}
}
func (c *ColJSON) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *ColJSON) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if err := checkCount(rows, maxItems/max(1, len(c.typed)+len(c.dynamic))); err != nil {
		return err
	}
	switch c.Mode {
	case JSONString:
		idx := 0
		err := decodeValues(&c.strings, r, rows, func(r *wire.Reader) (jsonRow, error) {
			i := idx
			idx++
			size, err := readCount(r, cktype.DefaultMaxJSONDocBytes, false)
			if err != nil {
				return jsonRow{}, err
			}
			b, err := r.ReadRaw(size)
			if err != nil {
				return jsonRow{}, err
			}
			if nulls != nil && nulls[i] != 0 {
				return jsonRow{null: true}, nil
			}
			return newJSONRow(b)
		})
		if err != nil {
			return err
		}
	case JSONLegacy, JSONFlattened:
		if err := readNamedColumns(r, rows, c.typed, c.dynamic); err != nil {
			return err
		}
		if c.Mode == JSONLegacy {
			for range rows {
				offset, err := r.ReadUInt64()
				if err != nil {
					return err
				}
				if offset != 0 {
					return fmt.Errorf("nativeblock: unsupported JSON shared data")
				}
			}
		}
	default:
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", c.Mode)
	}
	c.rows = rows
	return nil
}
