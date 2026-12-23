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
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"reflect"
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

// ColJSON supports Native object and String layouts (inference defaults to String for inserts).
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
func (c *ColJSON) Type() string         { return cmp.Or(c.decl, "JSON") }
func (c *ColJSON) Rows() int            { return c.rows }
func (c *ColJSON) appendDefault() error { return c.AppendAny(cktype.JSONDoc{}) }
func (c *ColJSON) checkMode() error {
	if c.Mode != JSONLegacy && c.Mode != JSONString && c.Mode != JSONFlattened {
		return fmt.Errorf("nativeblock: unsupported JSON mode %d", c.Mode)
	}
	return nil
}
func (c *ColJSON) Reset() {
	c.rows, c.wireMaxPaths, c.dynamic, c.dynamicBirth = 0, nil, nil, nil
	c.strings.Reset()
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
	_ = visitNamed(func(col Column) error { truncate(col, n); return nil }, c.typed, c.dynamic)
	for i := len(c.dynamicBirth) - 1; i >= 0 && c.dynamicBirth[i] >= n; i-- {
		c.dynamic[i] = NamedColumn{}
		c.dynamic, c.dynamicBirth = c.dynamic[:i], c.dynamicBirth[:i]
	}
}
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
	var raw []byte
	var err error
	switch x := v.(type) {
	case nil:
		row.null = true
	case cktype.JSONDoc:
		row.doc = x
	case string:
		raw = []byte(x)
	case []byte:
		raw = x
	case jsontext.Value:
		raw = x
	default:
		raw, err = json.Marshal(v, json.Deterministic(true))
	}
	if err == nil && raw != nil {
		row, err = newJSONRow(raw)
	}
	if err != nil {
		return err
	}
	if err := c.checkMode(); err != nil {
		return err
	}
	if c.Mode == JSONString {
		c.strings.Data, c.rows = append(c.strings.Data, row), c.rows+1
		return nil
	}
	return c.appendObject(row.doc)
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
	return slices.ContainsFunc(c.skips, func(p string) bool { return p == path || strings.HasPrefix(path, p+".") }) ||
		slices.ContainsFunc(c.regexps, func(re *regexp.Regexp) bool { return re.MatchString(path) })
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
	for i, group := range [2][]NamedColumn{c.typed, c.dynamic} {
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
		col.refs = slices.Repeat([]denseRef{{member: -1}}, c.rows)
		if err := appendJSON(col, raw); err != nil {
			return err
		}
		c.dynamic, c.dynamicBirth = append(c.dynamic, NamedColumn{Name: path, Column: col}), append(c.dynamicBirth, c.rows)
	}
	c.rows++
	return nil
}

// JSONArena allocates strings from shared 16 KiB chunks so JSON string columns
// avoid one heap allocation per row while keeping every returned string immutable.
type JSONArena struct{ chunk []byte }

func (a *JSONArena) allocString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	if len(b) > 4096 {
		return string(b)
	}
	if cap(a.chunk)-len(a.chunk) < len(b) {
		a.chunk = make([]byte, 0, max(16<<10, len(b)))
	}
	start := len(a.chunk)
	a.chunk = append(a.chunk, b...)
	return arenaString(a.chunk[start : start+len(b)])
}

// AppendJSON decodes a single JSON value and appends it to col.
func AppendJSON(col Column, raw jsontext.Value) error { return AppendJSONFast(col, raw, nil) }

// AppendJSONFast decodes raw JSON directly into col without intermediate boxing
// for common scalar/array/temporal/decimal columns, optionally using arena for strings.
func AppendJSONFast(col Column, raw jsontext.Value, arena *JSONArena) error {
	if isNilColumn(col) {
		return fmt.Errorf("nativeblock: nil column")
	}
	if trimmed := trimJSONSpace(raw); len(trimmed) > 0 {
		return appendJSONFast(col, trimmed, arena)
	}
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

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
func trimJSONSpace(b []byte) []byte {
	s, e := 0, len(b)
	for s < e && isJSONSpace(b[s]) {
		s++
	}
	for e > s && isJSONSpace(b[e-1]) {
		e--
	}
	return b[s:e]
}
func unquotePlainJSON(b []byte) ([]byte, bool) {
	if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
		inner := b[1 : len(b)-1]
		return inner, bytes.IndexByte(inner, '\\') < 0
	}
	return b, true
}
func parseASCIIUint64(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, ch := range b {
		d := ch - '0'
		if d > 9 || v > (math.MaxUint64-uint64(d))/10 {
			return 0, false
		}
		v = v*10 + uint64(d)
	}
	return v, true
}
func parseASCIIInt64(b []byte) (int64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := b[0] == '-'
	if neg || b[0] == '+' {
		b = b[1:]
	}
	u, ok := parseASCIIUint64(b)
	if !ok {
		return 0, false
	}
	if neg {
		return -int64(u), u <= 1<<63
	}
	return int64(u), u <= math.MaxInt64
}

var monthDays = [13]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

func parseFastUTCTimestamp(b []byte, allowNoZ bool) (int64, bool) {
	if (len(b) != 20 || b[19] != 'Z') && (len(b) != 19 || !allowNoZ) ||
		(b[10] != 'T' && b[10] != ' ') || b[4] != '-' || b[7] != '-' || b[13] != ':' || b[16] != ':' {
		return 0, false
	}
	var p [7]int
	for idx, off := range [7]int{0, 2, 5, 8, 11, 14, 17} {
		a, c := b[off]-'0', b[off+1]-'0'
		if a > 9 || c > 9 {
			return 0, false
		}
		p[idx] = int(a)*10 + int(c)
	}
	year, mon, day, hr, mn, sc := p[0]*100+p[1], p[2], p[3], p[4], p[5], p[6]
	if mon < 1 || mon > 12 || hr > 23 || mn > 59 || sc > 59 {
		return 0, false
	}
	maxD := monthDays[mon]
	if mon == 2 && year%4 == 0 && (year%100 != 0 || year%400 == 0) {
		maxD = 29
	}
	if day < 1 || day > maxD {
		return 0, false
	}
	y, m := int64(year), int64(mon)-3
	if mon <= 2 {
		y, m = y-1, int64(mon)+9
	}
	era := y / 400
	if y < 0 {
		era = (y - 399) / 400
	}
	yoe := y - era*400
	days := era*146097 + yoe*365 + yoe/4 - yoe/100 + (153*m+2)/5 + int64(day) - 1 - 719468
	return days*86400 + int64(hr)*3600 + int64(mn)*60 + int64(sc), true
}

func parseFastDecimal64(b []byte, prec, scale uint8) (int64, bool) {
	if prec == 0 || prec > 18 || scale > prec || len(b) == 0 {
		return 0, false
	}
	neg := b[0] == '-'
	if neg || b[0] == '+' {
		b = b[1:]
	}
	var mag uint64
	var dot bool
	var frac uint8
	digits := 0
	for _, ch := range b {
		if ch == '.' {
			if dot {
				return 0, false
			}
			dot = true
			continue
		}
		d := ch - '0'
		if d > 9 || (dot && frac >= scale) || mag > (math.MaxInt64-uint64(d))/10 {
			return 0, false
		}
		digits, mag = digits+1, mag*10+uint64(d)
		if dot {
			frac++
		}
	}
	if digits == 0 {
		return 0, false
	}
	for range scale - frac {
		if mag > math.MaxInt64/10 {
			return 0, false
		}
		mag *= 10
	}
	if mag >= decimalBounds[prec][1][0] {
		return 0, false
	}
	if neg {
		return -int64(mag), true
	}
	return int64(mag), true
}

func appendFastUint[T uint8 | uint16 | uint32 | uint64](dst *[]T, raw []byte) bool {
	if b, ok := unquotePlainJSON(raw); ok {
		if v, ok := parseASCIIUint64(b); ok && uint64(T(v)) == v {
			*dst = append(*dst, T(v))
			return true
		}
	}
	return false
}
func appendFastInt[T int8 | int16 | int32 | int64](dst *[]T, raw []byte) bool {
	if b, ok := unquotePlainJSON(raw); ok {
		if v, ok := parseASCIIInt64(b); ok && int64(T(v)) == v {
			*dst = append(*dst, T(v))
			return true
		}
	}
	return false
}
func appendFastFloat[T float32 | float64](dst *[]T, raw []byte, bits int) bool {
	if raw[0] != '"' && raw[0] != 'n' {
		if f, err := strconv.ParseFloat(arenaString(raw), bits); err == nil {
			*dst = append(*dst, T(f))
			return true
		}
	}
	return false
}
func appendFastDecimal[T int32 | int64](dst *[]T, raw []byte, prec, scale uint8) bool {
	if b, plain := unquotePlainJSON(raw); plain && prec <= decimalMaxPrec[fixedWidth[T]()] {
		if v, valid := parseFastDecimal64(b, prec, scale); valid && int64(T(v)) == v {
			*dst = append(*dst, T(v))
			return true
		}
	}
	return false
}

func appendJSONFast(col Column, raw jsontext.Value, arena *JSONArena) error {
	var ok bool
	switch c := col.(type) {
	case *ColUInt64:
		ok = appendFastUint(&c.Data, raw)
	case *ColUInt32:
		ok = appendFastUint(&c.Data, raw)
	case *ColUInt16:
		ok = appendFastUint(&c.Data, raw)
	case *ColUInt8:
		ok = appendFastUint(&c.Data, raw)
	case *ColInt64:
		ok = appendFastInt(&c.Data, raw)
	case *ColInt32:
		ok = appendFastInt(&c.Data, raw)
	case *ColInt16:
		ok = appendFastInt(&c.Data, raw)
	case *ColInt8:
		ok = appendFastInt(&c.Data, raw)
	case *ColFloat64:
		ok = appendFastFloat(&c.Data, raw, 64)
	case *ColFloat32:
		ok = appendFastFloat(&c.Data, raw, 32)
	case *ColBool:
		if bytes.Equal(raw, []byte("true")) {
			c.Data, ok = append(c.Data, true), true
		} else if bytes.Equal(raw, []byte("false")) {
			c.Data, ok = append(c.Data, false), true
		}
	case *ColString:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			if inner := raw[1 : len(raw)-1]; bytes.IndexByte(inner, '\\') < 0 {
				var s string
				if arena != nil {
					s = arena.allocString(inner)
				} else {
					s = string(inner)
				}
				c.Data, ok = append(c.Data, s), true
			}
		}
	case *ColDateTime:
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
			if sec, valid := parseFastUTCTimestamp(raw[1:len(raw)-1], c.Location == nil || c.Location == time.UTC); valid && sec >= 0 && sec <= math.MaxUint32 {
				c.ticks.Data, ok = append(c.ticks.Data, uint32(sec)), true
			}
		}
	case *ColDecimal64:
		ok = appendFastDecimal(&c.Data, raw, c.Precision, c.Scale)
	case *ColDecimal32:
		ok = appendFastDecimal(&c.Data, raw, c.Precision, c.Scale)
	case *ColArray:
		if inner, isBytes := c.Values.(*ColUInt8); isBytes && len(raw) >= 2 && raw[0] == '[' && raw[len(raw)-1] == ']' {
			ok = appendFastUint8Array(c, inner, raw[1:len(raw)-1])
		}
	case *ColNullable:
		if bytes.Equal(raw, []byte("null")) {
			return c.appendDefault()
		}
		if err := appendJSONFast(c.Inner, raw, arena); err != nil {
			return err
		}
		c.Nulls = append(c.Nulls, 0)
		return nil
	case *ColSimpleAggregate:
		return appendJSONFast(c.Column, raw, arena)
	}
	if ok {
		return nil
	}
	return appendJSON(col, raw)
}

func appendFastUint8Array(arr *ColArray, inner *ColUInt8, body []byte) bool {
	start := len(inner.Data)
	if body = trimJSONSpace(body); len(body) == 0 {
		arr.Offsets = append(arr.Offsets, uint64(start))
		return true
	}
	for i := 0; ; {
		var val uint16
		digits := 0
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			if val = val*10 + uint16(body[i]-'0'); val > 255 {
				goto fail
			}
			digits, i = digits+1, i+1
		}
		if digits == 0 {
			goto fail
		}
		inner.Data = append(inner.Data, uint8(val))
		for i < len(body) && isJSONSpace(body[i]) {
			i++
		}
		if i == len(body) {
			arr.Offsets = append(arr.Offsets, uint64(len(inner.Data)))
			return true
		}
		if body[i] != ',' {
			goto fail
		}
		for i++; i < len(body) && isJSONSpace(body[i]); i++ {
		}
	}
fail:
	inner.Data = inner.Data[:start]
	return false
}

// AppendZero appends a valid ClickHouse zero/default cell to col.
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

func (c *primitiveColumn[T]) jsonValue(raw jsontext.Value) (any, error) {
	var z T
	rv := reflect.ValueOf(&z).Elem()
	k, bits := rv.Kind(), fixedWidth[T]()*8
	_, isBF := any(z).(cktype.BFloat16)
	if !isBF && k >= reflect.Int8 && k <= reflect.Uint64 {
		if raw.Kind() != '0' && raw.Kind() != '"' {
			return nil, fmt.Errorf("nativeblock: expected JSON integer, got %q", string(raw))
		}
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		if k <= reflect.Int64 {
			n, err := strconv.ParseInt(s, 10, bits)
			rv.SetInt(n)
			return z, err
		}
		n, err := strconv.ParseUint(s, 10, bits)
		rv.SetUint(n)
		return z, err
	}
	if raw.Kind() == '"' && (isBF || k == reflect.Float32 || k == reflect.Float64) {
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		if isBF {
			var bf cktype.BFloat16
			err = bf.UnmarshalText([]byte(s))
			return bf, err
		}
		f, ok := chtype.ParseSpecialFloat(s)
		if !ok {
			if f, err = strconv.ParseFloat(s, bits); err != nil {
				return nil, err
			}
		}
		rv.SetFloat(f)
		return z, nil
	}
	return decodeJSONAs[T](raw)
}
func (c *enumColumn[T]) jsonValue(raw jsontext.Value) (any, error) {
	if raw.Kind() == '"' {
		return decodeJSONAs[string](raw)
	}
	if raw.Kind() == '0' {
		n, err := strconv.ParseInt(string(raw), 10, fixedWidth[T]()*8)
		return T(n), err
	}
	return nil, badValue(c.Type(), raw)
}
func (c *decimalColumn[T]) jsonValue(raw jsontext.Value) (any, error) {
	return decodeJSONAs[cktype.Decimal](raw)
}

func jsonValue(c Column, raw jsontext.Value) (any, error) {
	if raw = jsontext.Value(bytes.TrimSpace(raw)); len(raw) == 0 {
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
	case *ColDynamic:
		return dynamicJSON(raw)
	case *ColJSON:
		return []byte(raw), nil
	case *ColDateTime, *ColDateTime64, *ColTime64:
		s, err := jsonScalarText(raw)
		if err != nil {
			return nil, err
		}
		switch t := x.(type) {
		case *ColDateTime:
			v, err := cktype.ParseDateTime64(s, 0, cktype.WithLocation(t.Location))
			return v.Time(), err
		case *ColDateTime64:
			return cktype.ParseDateTime64(s, t.Precision, cktype.WithLocation(t.Location), cktype.WithExactSubseconds(), cktype.WithWideRange())
		case *ColTime64:
			return cktype.ParseTime64(s, t.Precision)
		}
	case *ColArray:
		return decodeJSONArray(raw, func(v jsontext.Value) (any, error) { return jsonValue(x.Values, v) })
	case *ColTuple:
		return jsonTuple(x, raw)
	case *ColMap:
		return jsonMap(x, raw)
	case *ColVariant:
		return jsonVariant(x, raw)
	case *ColGeometry:
		return decodeJSONAs[cktype.Geometry](raw)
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
	}
	return nil, badValue(c.Type(), raw)
}

func jsonVariant(x *ColVariant, raw jsontext.Value) (any, error) {
	tryCol := func(col Column, data jsontext.Value) (any, bool) {
		if v, err := jsonValue(col, data); err == nil {
			out, err := cktype.NewVariant(col.Type(), v)
			return out, err == nil
		}
		return nil, false
	}
	for _, stringsOnly := range [2]bool{true, false} {
		if stringsOnly && raw.Kind() != '"' {
			continue
		}
		for _, col := range x.columns {
			if stringsOnly {
				switch col.(type) {
				case *ColString, *ColFixedString:
				default:
					continue
				}
			}
			if out, ok := tryCol(col, raw); ok {
				return out, nil
			}
		}
	}
	if raw.Kind() == '{' {
		var tv cktype.Variant
		if tv.UnmarshalJSON(raw) == nil {
			if tv.IsNull() {
				return tv, nil
			}
			if desc, err := parseType(tv.Type()); err == nil {
				if i := findTypeIndex(x.types, desc); i >= 0 {
					if out, ok := tryCol(x.columns[i], tv.Value().(jsontext.Value)); ok {
						return out, nil
					}
				}
			}
		}
	}
	return nil, badValue(x.Type(), raw)
}

func decodeJSONArray[T any](raw jsontext.Value, convert func(jsontext.Value) (T, error)) ([]T, error) {
	var items []jsontext.Value
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]T, len(items))
	for i, item := range items {
		v, err := convert(item)
		if err != nil {
			return nil, err
		}
		out[i] = v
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
	var pairs [][2]jsontext.Value
	isObj := raw.Kind() == '{'
	if isObj {
		var m map[string]jsontext.Value
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			pairs = append(pairs, [2]jsontext.Value{jsontext.Value(k), m[k]})
		}
	} else if err := json.Unmarshal(raw, &pairs); err != nil {
		return nil, err
	}
	entries := make([]cktype.MapEntry[any, any], 0, len(pairs))
	for _, p := range pairs {
		keyRaw := p[0]
		if isObj {
			keyRaw, _ = json.Marshal(string(p[0]))
		}
		key, err := jsonValue(c.Keys, keyRaw)
		if err != nil && isObj {
			key, err = jsonValue(c.Keys, p[0])
		}
		if err != nil {
			return nil, err
		}
		val, err := jsonValue(c.Values, p[1])
		if err != nil {
			return nil, err
		}
		entries = append(entries, cktype.MapEntry[any, any]{Key: key, Value: val})
	}
	return entries, nil
}

func dynamicJSON(raw jsontext.Value) (cktype.Dynamic, error) {
	var kind string
	var value any
	var err error
	switch raw.Kind() {
	case 'n':
		return cktype.NullDynamic(), nil
	case 't', 'f':
		kind, value = "Bool", raw.Kind() == 't'
	case '"':
		kind = "String"
		value, err = jsonScalarText(raw)
	case '0':
		s := string(raw)
		if n, e := strconv.ParseInt(s, 10, 64); e == nil {
			kind, value = "Int64", n
		} else if n, e := strconv.ParseUint(s, 10, 64); e == nil {
			kind, value = "UInt64", n
		} else if n, e := strconv.ParseFloat(s, 64); e == nil {
			kind, value = "Float64", n
		} else {
			err = e
		}
	case '[':
		kind = "Array(Dynamic)"
		value, err = decodeJSONArray(raw, dynamicJSON)
	case '{':
		kind = "JSON"
		value, err = cktype.ParseJSONDoc(raw)
	default:
		return cktype.Dynamic{}, fmt.Errorf("nativeblock: invalid JSON value")
	}
	if err != nil {
		return cktype.Dynamic{}, err
	}
	return cktype.NewDynamic(kind, value)
}

func (c *ColJSON) RowAny(row int) any {
	if c.Mode == JSONString {
		if r := c.strings.Data[row]; !r.null {
			return r.doc
		}
		return nil
	}
	flat := make(map[string]any, len(c.typed)+len(c.dynamic))
	for _, p := range c.typed {
		flat[p.Name] = projectJSON(p.Column.RowAny(row))
	}
	for _, p := range c.dynamic {
		if v := p.Column.RowAny(row).(cktype.Dynamic); !v.IsNull() {
			flat[p.Name] = projectJSON(v.Value())
		}
	}
	root := make(map[string]any, len(flat))
	for _, path := range slices.Sorted(maps.Keys(flat)) {
		at, parts := root, strings.Split(path, ".")
		for _, part := range parts[:len(parts)-1] {
			if _, present := at[part]; !present {
				at[part] = make(map[string]any)
			}
			child, ok := at[part].(map[string]any)
			if !ok {
				at, parts = root, []string{path}
				break
			}
			at = child
		}
		at[parts[len(parts)-1]] = flat[path]
	}
	if b, err := json.Marshal(root, json.Deterministic(true), jsontext.AllowInvalidUTF8(true)); err == nil {
		if doc, err := cktype.ParseJSONDoc(b); err == nil {
			return doc
		}
	}
	return nil
}

func projectJSON(v any) any {
	switch x := v.(type) {
	case interface {
		Value() any
		IsNull() bool
	}:
		return projectJSON(x.Value())
	case []any:
		for i, item := range x {
			x[i] = projectJSON(item)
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
	if err := c.checkMode(); err != nil {
		return err
	}
	if err := w.WriteUInt64(c.Mode); err != nil || c.Mode == JSONString {
		return err
	}
	if c.Mode == JSONLegacy {
		for _, p := range c.typed {
			defaultLegacyDynamic(p.Column)
		}
		_ = w.WriteLen(c.legacyLimit())
	}
	if err := w.WriteLen(len(c.dynamic)); err != nil {
		return err
	}
	for _, p := range c.dynamic {
		if err := w.str(p.Name); err != nil {
			return err
		}
	}
	return visitNamed(func(col Column) error { return encodeStates(w, col) }, c.typed, c.dynamic)
}

func (c *ColJSON) decodeState(r *wire.Reader, depth int) error {
	mode, err := r.ReadUInt64()
	if err != nil {
		return err
	}
	c.Reset()
	c.Mode = mode
	if err := c.checkMode(); err != nil {
		return err
	}
	if mode == JSONString {
		return nil
	}
	limit := maxJSONPaths
	if mode == JSONLegacy {
		n, err := readCount(r, math.MaxInt, false)
		if err != nil {
			return err
		}
		c.wireMaxPaths, limit = new(n), min(limit, n)
	}
	n, err := readCount(r, limit, false)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(c.typed)+n)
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
		c.dynamic, c.dynamicBirth = append(c.dynamic, NamedColumn{Name: name, Column: c.newDynamic()}), append(c.dynamicBirth, -1)
	}
	return visitNamed(func(col Column) error { return decodeStates(r, depth, col) }, c.typed, c.dynamic)
}

func (c *ColJSON) validateEncode() error {
	if err := c.checkMode(); err != nil {
		return err
	}
	if (c.Mode == JSONString && c.strings.Rows() != c.rows) || (c.Mode != JSONString && c.strings.Rows() != 0) {
		return fmt.Errorf("nativeblock: JSON mode changed after append")
	}
	return nil
}

func (c *ColJSON) encode(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	if c.Mode == JSONString {
		return encodeValues(w, c.strings.Data, func(w output, v jsonRow) error {
			if v.null {
				return w.str("null")
			}
			return w.str(v.doc.String())
		})
	}
	if err := writeNamed(w, c.rows, c.typed, c.dynamic); err != nil {
		return err
	}
	if c.Mode == JSONLegacy {
		return writeZeros(w, c.rows*8)
	}
	return w.Err()
}

func (c *ColJSON) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}

func (c *ColJSON) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if err := c.checkMode(); err != nil {
		return err
	}
	if err := checkCount(rows, maxItems/max(1, len(c.typed)+len(c.dynamic))); err != nil {
		return err
	}
	if c.Mode == JSONString {
		c.strings.Reset()
		c.strings.Data = slices.Grow(c.strings.Data, min(rows, 256))
		for i := range rows {
			size, err := readCount(r, cktype.DefaultMaxJSONDocBytes, false)
			if err != nil {
				return err
			}
			b, err := r.ReadRaw(size)
			if err != nil {
				return err
			}
			row := jsonRow{null: true}
			if nulls == nil || nulls[i] == 0 {
				if row, err = newJSONRow(b); err != nil {
					return err
				}
			}
			c.strings.Data = append(c.strings.Data, row)
		}
	} else {
		if err := visitNamed(func(col Column) error { return col.DecodeColumn(r, rows) }, c.typed, c.dynamic); err != nil {
			return err
		}
		if c.Mode == JSONLegacy {
			for range rows {
				if offset, err := r.ReadUInt64(); err != nil {
					return err
				} else if offset != 0 {
					return fmt.Errorf("nativeblock: unsupported JSON shared data")
				}
			}
		}
	}
	c.rows = rows
	return nil
}
