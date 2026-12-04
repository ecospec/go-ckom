package ckom

import (
	"bytes"
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
)

const maxFastBindings = 8

type rowBindingShape struct {
	exprs   []AnyExpr
	offsets []uintptr
	types   []reflect.Type
	cached  []*expressionData
}

type rowBinding[R any] struct {
	bind        func(*RowBinder, *R)
	shape       rowBindingShape
	structPaths func([]ProjectionInfo) ([][]int, error)
	once        sync.Once
	compiled    CompiledQuery
	compileErr  error
}

func (b *rowBinding[R]) compile(run func(...ToSQLOption) (CompiledQuery, error)) (CompiledQuery, error) {
	b.once.Do(func() { b.compiled, b.compileErr = run() })
	return b.compiled, b.compileErr
}

func typedQueryCacheable(transport Transport) bool {
	// Built-in transports only read the compiled parameter maps.
	switch transport.(type) {
	case *httpTransport, *nativeTransport:
		return true
	}
	return false
}

func cachedExpr(expr AnyExpr) *expressionData {
	if e, ok := expr.(interface{ cachedExprData() *expressionData }); ok {
		return e.cachedExprData()
	}
	return nil
}

func makeRowBinding[R any](bind func(*RowBinder, *R), sample RowBinder, offsets []uintptr) *rowBinding[R] {
	if len(offsets) > maxFastBindings {
		return nil
	}
	shape := rowBindingShape{
		exprs: sample.exprs, offsets: offsets, types: make([]reflect.Type, len(offsets)),
		cached: make([]*expressionData, len(offsets)),
	}
	for i, dst := range sample.targets {
		shape.types[i] = reflect.TypeOf(dst)
		shape.cached[i] = cachedExpr(sample.exprs[i])
	}
	return &rowBinding[R]{bind: bind, shape: shape}
}

func (b *RowBinder) bindField(expr AnyExpr, dst any, typ reflect.Type, address uintptr) {
	if b.err != nil {
		return
	}
	i := len(b.targets)
	if address == 0 || isNil(expr) {
		b.err = invalidConfig("row binding requires a non-nil expression and field")
	} else if i >= len(b.shape.exprs) || address-b.base != b.shape.offsets[i] || typ != b.shape.types[i] {
		b.err = invalidConfig("row binder changed its binding shape")
	} else if (b.shape.cached[i] == nil || b.shape.cached[i] != cachedExpr(expr)) && !sameBindingExpression(expr, b.shape.exprs[i]) {
		b.err = invalidConfig("row binder changed its expression")
	} else {
		b.targets = append(b.targets, dst)
	}
}

func (b *rowBinding[R]) rowTargets(row *R, state *RowBinder, fields []any) (err error) {
	defer func() {
		if recover() != nil {
			err = invalidConfig("row binder panicked")
		}
	}()
	state.shape, state.base, state.targets = &b.shape, reflect.ValueOf(row).Pointer(), fields[:0]
	b.bind(state, row)
	if state.err != nil {
		return state.err
	}
	if len(state.targets) != len(b.shape.exprs) {
		return invalidConfig("row binder changed its binding shape")
	}
	return nil
}

func projectionIndex(p ProjectionInfo, columns []ColumnMeta) int {
	name := cmp.Or(p.Alias, p.Key)
	i := slices.IndexFunc(columns, func(c ColumnMeta) bool { return c.Name == name })
	// ClickHouse may qualify an implicitly named projection in a join.
	if c := p.Column; i < 0 && c != nil && c.SourceAlias != "" && name == c.Name {
		qualified := c.SourceAlias + "." + c.Name
		i = slices.IndexFunc(columns, func(c ColumnMeta) bool { return c.Name == qualified })
	}
	return i
}

type scanColumn struct {
	index  int
	meta   ColumnMeta
	native func(any, int) error
}

func (c scanColumn) decodeError(row int, source any, err error) error {
	return newDecodeError("", c.meta.Name, c.meta.Type.String(), row, source, err)
}

func scanColumns(plan []scanColumn, projections []ProjectionInfo, columns []ColumnMeta) {
	for i, p := range projections {
		name := cmp.Or(p.Alias, p.Key)
		index := i
		if name != "" && len(columns) != 0 {
			index = projectionIndex(p, columns)
		}
		typ := p.Type
		if index >= 0 && index < len(columns) && columns[index].Type.Valid() {
			typ = columns[index].Type
		}
		plan[i] = scanColumn{index: index, meta: ColumnMeta{name, typ}}
	}
}

func typedStream(stream TransportStream) bool {
	switch stream.(type) {
	case *blockRows, *jsonEnvelopeRows:
		return true
	}
	return false
}

func (b *rowBinding[R]) read(raw *RawRows, proj []ProjectionInfo) ([]R, error) {
	var out, source []R
	var states []RowBinder
	var binderFields []any
	var storage [maxFastBindings]scanColumn
	var plan []scanColumn
	if len(proj) <= len(storage) {
		plan = storage[:len(proj)]
	} else {
		plan = make([]scanColumn, len(proj))
	}
	types := b.shape.types
	var paths [][]int
	var targetStorage [maxFastBindings]any
	var structFields []any
	if b.structPaths != nil {
		var err error
		paths, err = b.structPaths(proj)
		if err != nil {
			return nil, err
		}
		if len(paths) <= len(targetStorage) {
			structFields = targetStorage[:len(paths)]
		} else {
			structFields = make([]any, len(paths))
		}
		types = make([]reflect.Type, len(paths))
		for i, path := range paths {
			f := reflect.TypeFor[R]().FieldByIndex(path)
			types[i] = reflect.PointerTo(f.Type)
		}
	}
	native, _ := raw.res.Stream.(*blockRows)
	j, _ := raw.res.Stream.(*jsonEnvelopeRows)
	scanJSON := j != nil
	for raw.Next() {
		rowIndex := raw.rowIndex
		hint := 0
		if native != nil && native.index == 1 || scanJSON && rowIndex == 0 {
			scanColumns(plan, proj, raw.res.Columns)
			if native != nil {
				hint = native.current.Rows
				for i := range plan {
					c := &plan[i]
					if c.index >= 0 && c.index < len(native.current.Columns) {
						c.native = nativeAssignment(types[i], native.current.Columns[c.index].Column)
					}
				}
			} else {
				hint = min(int(min(raw.res.Statistics.Rows, 4096)), len(j.data)/2)
			}
		}
		if len(source) == 0 {
			// Each callback still receives a distinct row and binder. The returned
			// rows are value copies, including when the callback retained a pointer.
			n := max(64, min(hint, 4096))
			source = make([]R, n)
			if b.bind != nil {
				states, binderFields = make([]RowBinder, n), make([]any, n*len(types))
			}
			out = slices.Grow(out, n)
		}
		row := &source[0]
		source = source[1:]
		targets := structFields
		if b.bind != nil {
			state := &states[0]
			states = states[1:]
			fields := binderFields[:len(types):len(types)]
			binderFields = binderFields[len(types):]
			if err := b.rowTargets(row, state, fields); err != nil {
				return out, err
			}
			targets = state.targets
		} else if err := structTargets(row, paths, targets); err != nil {
			return out, err
		}
		for i, c := range plan {
			dst := targets[i]
			var err error
			var value any = missingColumn{}
			switch {
			case c.native != nil:
				err = c.native(dst, native.index-1)
				if err != nil {
					value = native.current.Columns[c.index].Column.RowAny(native.index - 1)
				}
			case native != nil && c.index >= 0 && c.index < len(native.current.Columns):
				value = native.current.Columns[c.index].Column.RowAny(native.index - 1)
				err = decodeCell(reflect.ValueOf(dst).Elem(), value, c.meta.Type)
			case scanJSON && c.index >= 0 && c.index < len(j.cells) && j.cells[c.index] != nil:
				err = j.assign(dst, j.cells[c.index], c.meta.Type)
				if err != nil {
					value = j.cells[c.index]
				}
			default:
				err = decodeCell(reflect.ValueOf(dst).Elem(), value, c.meta.Type)
			}
			if err != nil {
				return out, c.decodeError(rowIndex, value, err)
			}
		}
		out = append(out, *row)
	}
	return out, nil
}

func assignNative[T any](col nativeblock.Column) func(any, int) error {
	src, ok := col.(interface{ At(int) T })
	if !ok {
		return nil
	}
	return func(dst any, i int) error {
		*dst.(*T) = src.At(i)
		return nil
	}
}

func nativeAssignment(typ reflect.Type, col nativeblock.Column) func(any, int) error {
	// Decimal and enum columns expose their storage coefficients via At.
	switch col.(type) {
	case *nativeblock.ColDecimal32, *nativeblock.ColDecimal64, *nativeblock.ColDecimal128, *nativeblock.ColDecimal256:
		if typ != reflect.TypeFor[*cktype.Decimal]() {
			return nil
		}
	case *nativeblock.ColEnum8, *nativeblock.ColEnum16:
		return nil
	}
	switch typ {
	case reflect.TypeFor[*uint64]():
		return assignNative[uint64](col)
	case reflect.TypeFor[*uint32]():
		return assignNative[uint32](col)
	case reflect.TypeFor[*uint16]():
		return assignNative[uint16](col)
	case reflect.TypeFor[*uint8]():
		return assignNative[uint8](col)
	case reflect.TypeFor[*int64]():
		return assignNative[int64](col)
	case reflect.TypeFor[*int32]():
		return assignNative[int32](col)
	case reflect.TypeFor[*int16]():
		return assignNative[int16](col)
	case reflect.TypeFor[*int8]():
		return assignNative[int8](col)
	case reflect.TypeFor[*float64]():
		return assignNative[float64](col)
	case reflect.TypeFor[*float32]():
		return assignNative[float32](col)
	case reflect.TypeFor[*bool]():
		return assignNative[bool](col)
	case reflect.TypeFor[*string]():
		return assignNative[string](col)
	case reflect.TypeFor[*time.Time]():
		return assignNative[time.Time](col)
	case reflect.TypeFor[*cktype.DateTime64]():
		return assignNative[cktype.DateTime64](col)
	case reflect.TypeFor[*cktype.Decimal]():
		if decimals, ok := col.(interface {
			DecimalAt(int) (cktype.Decimal, error)
		}); ok {
			return func(dst any, i int) error {
				v, err := decimals.DecimalAt(i)
				*dst.(*cktype.Decimal) = v
				return err
			}
		}
	case reflect.TypeFor[*[]byte]():
		if array, ok := col.(*nativeblock.ColArray); ok {
			if offsets, data, ok := array.ByteValues(); ok {
				if data == nil {
					data = []byte{}
				}
				return func(dst any, i int) error {
					var start uint64
					if i > 0 {
						start = offsets[i-1]
					}
					end := offsets[i]
					*dst.(*[]byte) = data[start:end:end]
					return nil
				}
			}
		}
	}
	return nil
}

type jsonEnvelopeRows struct {
	columns []ColumnMeta
	dec     *jsontext.Decoder
	data    jsontext.Value
	cells   []jsontext.Value
	arena   []byte
	err     error
	done    bool
}

func rawJSONResponse(result *httpch.JSONRawResult) (TransportResponse, error) {
	if len(result.Meta) == 0 {
		out := &httpch.JSONResult{
			MetaHeaders: result.MetaHeaders, Totals: result.Totals, Extremes: result.Extremes,
			Rows: result.Rows, RowsBeforeLimitAtLeast: result.RowsBeforeLimitAtLeast, Statistics: result.Statistics,
		}
		if result.Data != nil {
			if err := json.Unmarshal(result.Data, &out.Data); err != nil {
				return TransportResponse{}, newDecodeError("", "", "", -1, nil, err)
			}
		}
		return jsonResponse(out)
	}
	out := httpResponse(nil, result.MetaHeaders)
	if err := jsonResponseMetadata(&out, result.Meta); err != nil {
		return out, err
	}
	if err := jsonResponseDetails(&out, result.Totals, result.Extremes, result.Rows, result.RowsBeforeLimitAtLeast, result.Statistics); err != nil {
		return out, err
	}
	if result.Data == nil || result.Data.Kind() == 'n' {
		return out, nil
	}
	// The envelope already validated every nested value, including duplicate names.
	dec := jsontext.NewDecoder(bytes.NewBuffer(result.Data), jsontext.AllowDuplicateNames(true))
	t, err := dec.ReadToken()
	if err != nil || t.Kind() != '[' {
		return out, newDecodeError("", "", "", -1, nil, cmp.Or(err, errors.New("expected JSON data array")))
	}
	out.Stream = &jsonEnvelopeRows{columns: out.Columns, dec: dec, data: result.Data, cells: make([]jsontext.Value, len(out.Columns))}
	return out, nil
}

func (s *jsonEnvelopeRows) Columns() []TransportColumn { return s.columns }

func (s *jsonEnvelopeRows) Next() bool {
	if s.done || s.err != nil {
		return false
	}
	clear(s.cells)
	s.err = s.readRow()
	return !s.done && s.err == nil
}

func (s *jsonEnvelopeRows) readRow() error {
	t, err := s.dec.ReadToken()
	if err != nil {
		return err
	}
	switch t.Kind() {
	case ']':
		s.done = true
		return nil
	case 'n':
		return nil
	case '{':
	default:
		return errors.New("expected a JSON row object")
	}
	for pos := 0; s.dec.PeekKind() != '}'; pos++ {
		key, err := s.dec.ReadValue()
		if err != nil {
			return err
		}
		text, err := jsonString(key)
		if err != nil {
			return err
		}
		index := pos
		if index >= len(s.columns) || s.columns[index].Name != text {
			index = slices.IndexFunc(s.columns, func(c ColumnMeta) bool { return c.Name == text })
		}
		value, err := s.dec.ReadValue()
		if err != nil {
			return err
		}
		if index >= 0 {
			end := int(s.dec.InputOffset())
			s.cells[index] = s.data[end-len(value) : end]
		}
	}
	_, err = s.dec.ReadToken()
	return err
}

func (s *jsonEnvelopeRows) Row() []any {
	out := make([]any, len(s.cells))
	for i, cell := range s.cells {
		if cell == nil {
			out[i] = missingColumn{}
		} else {
			out[i] = cell
		}
	}
	return out
}

func (s *jsonEnvelopeRows) Err() error {
	if s.err != nil {
		return newDecodeError("", "", "", -1, nil, s.err)
	}
	return nil
}
func (s *jsonEnvelopeRows) Close() error { return nil }

func jsonString(v jsontext.Value) (string, error) {
	raw := v[1 : len(v)-1]
	if bytes.IndexByte(raw, '\\') < 0 {
		return nativeblock.ImmutableString(raw), nil
	}
	var text string
	err := json.Unmarshal(v, &text)
	return text, err
}

func (s *jsonEnvelopeRows) assign(dst any, raw jsontext.Value, typ TypeInfo) error {
	var text string
	switch raw.Kind() {
	case '"':
		var err error
		text, err = jsonString(raw)
		if err != nil {
			return err
		}
		if p, ok := dst.(*string); ok {
			*p = text
			return nil
		}
	case '0':
		text = nativeblock.ImmutableString(raw)
	}
	if text != "" {
		switch p := dst.(type) {
		case *uint64:
			v, err := strconv.ParseUint(text, 10, 64)
			*p = v
			return err
		case *int64:
			v, err := strconv.ParseInt(text, 10, 64)
			*p = v
			return err
		case *float64:
			v, err := parseFloatText(text, 64)
			*p = v
			return err
		case *time.Time:
			if raw.Kind() == '"' {
				if len(text) > 10 && text[10] == ' ' {
					loc, err := typ.UnwrapValue().desc.Location()
					if err != nil {
						return err
					}
					*p, err = time.ParseInLocation("2006-01-02 15:04:05", text, cmp.Or(loc, time.UTC))
					return err
				}
				v, err := parseInstant(text, typ)
				*p = v
				return err
			}
		case *cktype.Decimal:
			v, err := cktype.ParseDecimal(text)
			if err != nil {
				return err
			}
			if d := typ.UnwrapValue().desc; d.Kind() == chtype.Decimal {
				spec := d.DecimalSpec()
				v, err = v.Quantize(int32(spec.Scale), cktype.RoundExact)
				if err == nil {
					var buf [32]byte
					_, err = spec.AppendBinary(buf[:0], v)
				}
				if err != nil {
					return err
				}
			}
			*p = v
			return nil
		}
	}
	if p, ok := dst.(*[]byte); ok && raw.Kind() == '[' {
		if value, ok := s.arrayBytes(raw); ok {
			*p = value
			return nil
		}
	}
	return decodeCell(reflect.ValueOf(dst).Elem(), raw, typ)
}

func (s *jsonEnvelopeRows) arrayBytes(raw jsontext.Value) ([]byte, bool) {
	if s.arena == nil {
		s.arena = make([]byte, 0, min(len(s.data), 4096))
	}
	start := len(s.arena)
	// ReadValue already checked the JSON grammar. Only bare byte integers use this path.
	for data := bytes.TrimSpace(raw[1 : len(raw)-1]); len(data) != 0; {
		i, n := 0, 0
		for i < len(data) && data[i]-'0' <= 9 && i < 3 {
			n = n*10 + int(data[i]-'0')
			i++
		}
		data = bytes.TrimSpace(data[i:])
		if i == 0 || n > 255 || len(data) != 0 && data[0] != ',' {
			s.arena = s.arena[:start]
			return nil, false
		}
		s.arena = append(s.arena, byte(n))
		if len(data) != 0 {
			data = bytes.TrimSpace(data[1:])
		}
	}
	end := len(s.arena)
	return s.arena[start:end:end], true
}
