package chgo

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ClickHouse/ch-go/proto"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
)

func splitTopLevelTypeArgs(s string) []string {
	var out []string
	depth, start := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if part := strings.TrimSpace(s[start:i]); part != "" {
					out = append(out, part)
				}
				start = i + 1
			}
		}
	}
	if part := strings.TrimSpace(s[start:]); part != "" {
		out = append(out, part)
	}
	return out
}

func parseTupleField(item string) (fieldName, typeSQL string) {
	item = strings.TrimSpace(item)
	if item == "" {
		return "", item
	}
	if item[0] == '`' {
		var name strings.Builder
		for i := 1; i < len(item); i++ {
			if item[i] == '\\' && i+1 < len(item) {
				i++
				name.WriteByte(item[i])
				continue
			}
			if item[i] == '`' {
				if i+1 < len(item) && item[i+1] == '`' {
					i++
					name.WriteByte('`')
					continue
				}
				rest := strings.TrimSpace(item[i+1:])
				if rest != "" {
					return name.String(), rest
				}
				return "", item
			}
			name.WriteByte(item[i])
		}
		return "", item
	}
	sp := strings.IndexAny(item, " \t")
	if sp < 0 {
		return "", item
	}
	paren := strings.IndexByte(item, '(')
	if paren >= 0 && paren < sp {
		return "", item
	}
	return strings.TrimSpace(item[:sp]), strings.TrimSpace(item[sp+1:])
}

func decodeColState(col proto.Column, r *proto.Reader) error {
	if sd, ok := col.(proto.StateDecoder); ok {
		return sd.DecodeState(r)
	}
	return nil
}
func encodeColState(col proto.Column, b *proto.Buffer) {
	if se, ok := col.(proto.StateEncoder); ok {
		se.EncodeState(b)
	}
}
func prepareCol(col proto.Column) error {
	if p, ok := col.(proto.Preparable); ok {
		return p.Prepare()
	}
	return nil
}

type colDynNull struct {
	nulls    proto.ColUInt8
	values   proto.Column
	innerSQL string
	rawType  proto.ColumnType
}

func (c *colDynNull) Type() proto.ColumnType            { return c.rawType }
func (c *colDynNull) Rows() int                         { return c.nulls.Rows() }
func (c *colDynNull) DecodeState(r *proto.Reader) error { return decodeColState(c.values, r) }
func (c *colDynNull) EncodeState(b *proto.Buffer)       { encodeColState(c.values, b) }
func (c *colDynNull) Prepare() error                    { return prepareCol(c.values) }
func (c *colDynNull) Reset()                            { c.nulls.Reset(); c.values.Reset() }
func (c *colDynNull) EncodeColumn(b *proto.Buffer) {
	if c.Rows() == 0 {
		return
	}
	c.nulls.EncodeColumn(b)
	c.values.EncodeColumn(b)
}
func (c *colDynNull) WriteColumn(w *proto.Writer) {
	if c.Rows() == 0 {
		return
	}
	c.nulls.WriteColumn(w)
	c.values.WriteColumn(w)
}
func (c *colDynNull) DecodeColumn(r *proto.Reader, rows int) error {
	if err := c.nulls.DecodeColumn(r, rows); err != nil {
		return err
	}
	return c.values.DecodeColumn(r, rows)
}
func (c *colDynNull) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	vals := make([]any, rows)
	if rows == 0 {
		return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
	}
	inner, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name, Type: c.innerSQL}, c.values, rows)
	if err != nil {
		return nil, err
	}
	rv := reflect.ValueOf(inner.Slice)
	for i := range rows {
		if c.nulls[i] == 0 {
			vals[i] = rv.Index(i).Interface()
		}
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: vals}, nil
}

type colDynArr struct {
	offsets proto.ColUInt64
	data    proto.Column
	elemSQL string
	rawType proto.ColumnType
}

func (c *colDynArr) Type() proto.ColumnType            { return c.rawType }
func (c *colDynArr) Rows() int                         { return c.offsets.Rows() }
func (c *colDynArr) DecodeState(r *proto.Reader) error { return decodeColState(c.data, r) }
func (c *colDynArr) EncodeState(b *proto.Buffer)       { encodeColState(c.data, b) }
func (c *colDynArr) Prepare() error                    { return prepareCol(c.data) }
func (c *colDynArr) Reset()                            { c.offsets.Reset(); c.data.Reset() }
func (c *colDynArr) EncodeColumn(b *proto.Buffer) {
	if c.Rows() == 0 {
		return
	}
	c.offsets.EncodeColumn(b)
	c.data.EncodeColumn(b)
}
func (c *colDynArr) WriteColumn(w *proto.Writer) {
	if c.Rows() == 0 {
		return
	}
	c.offsets.WriteColumn(w)
	c.data.WriteColumn(w)
}
func (c *colDynArr) DecodeColumn(r *proto.Reader, rows int) error {
	if rows == 0 {
		return nil
	}
	if err := c.offsets.DecodeColumn(r, rows); err != nil {
		return err
	}
	count := int(c.offsets[rows-1])
	if count == 0 {
		return nil
	}
	return c.data.DecodeColumn(r, count)
}
func (c *colDynArr) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	if rows == 0 {
		return &ckexec.MemColumn{ColInfo: info, Slice: make([]any, 0)}, nil
	}
	total := int(c.offsets[rows-1])
	inner, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name, Type: c.elemSQL}, c.data, total)
	if err != nil {
		return nil, err
	}
	rv := reflect.ValueOf(inner.Slice)
	out := reflect.MakeSlice(reflect.SliceOf(rv.Type()), rows, rows)
	var prev int
	for i := range rows {
		end := int(c.offsets[i])
		if end == prev {
			out.Index(i).Set(reflect.MakeSlice(rv.Type(), 0, 0))
		} else {
			out.Index(i).Set(rv.Slice3(prev, end, end))
		}
		prev = end
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: out.Interface()}, nil
}

type colDynMap struct {
	offsets proto.ColUInt64
	keys    proto.Column
	values  proto.Column
	keySQL  string
	valSQL  string
	rawType proto.ColumnType
}

func (c *colDynMap) Type() proto.ColumnType { return c.rawType }
func (c *colDynMap) Rows() int              { return c.offsets.Rows() }
func (c *colDynMap) DecodeState(r *proto.Reader) error {
	if err := decodeColState(c.keys, r); err != nil {
		return err
	}
	return decodeColState(c.values, r)
}
func (c *colDynMap) EncodeState(b *proto.Buffer) {
	encodeColState(c.keys, b)
	encodeColState(c.values, b)
}
func (c *colDynMap) Prepare() error {
	if err := prepareCol(c.keys); err != nil {
		return err
	}
	return prepareCol(c.values)
}
func (c *colDynMap) Reset() {
	c.offsets.Reset()
	c.keys.Reset()
	c.values.Reset()
}
func (c *colDynMap) EncodeColumn(b *proto.Buffer) {
	if c.Rows() == 0 {
		return
	}
	c.offsets.EncodeColumn(b)
	c.keys.EncodeColumn(b)
	c.values.EncodeColumn(b)
}
func (c *colDynMap) WriteColumn(w *proto.Writer) {
	if c.Rows() == 0 {
		return
	}
	c.offsets.WriteColumn(w)
	c.keys.WriteColumn(w)
	c.values.WriteColumn(w)
}
func (c *colDynMap) DecodeColumn(r *proto.Reader, rows int) error {
	if rows == 0 {
		return nil
	}
	if err := c.offsets.DecodeColumn(r, rows); err != nil {
		return err
	}
	count := int(c.offsets[rows-1])
	if count == 0 {
		return nil
	}
	if err := c.keys.DecodeColumn(r, count); err != nil {
		return err
	}
	return c.values.DecodeColumn(r, count)
}
func (c *colDynMap) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	if rows == 0 {
		return &ckexec.MemColumn{ColInfo: info, Slice: make([]any, 0)}, nil
	}
	total := int(c.offsets[rows-1])
	kCol, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name + ".keys", Type: c.keySQL}, c.keys, total)
	if err != nil {
		return nil, err
	}
	vCol, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name + ".values", Type: c.valSQL}, c.values, total)
	if err != nil {
		return nil, err
	}
	krv, vrv := reflect.ValueOf(kCol.Slice), reflect.ValueOf(vCol.Slice)
	kt, vt := krv.Type().Elem(), vrv.Type().Elem()
	if !kt.Comparable() {
		kt = reflect.TypeFor[any]()
	}
	mt := reflect.MapOf(kt, vt)
	out := reflect.MakeSlice(reflect.SliceOf(mt), rows, rows)
	var prev int
	for i := range rows {
		end := int(c.offsets[i])
		m := reflect.MakeMapWithSize(mt, end-prev)
		for idx := prev; idx < end; idx++ {
			kv := krv.Index(idx)
			vv := vrv.Index(idx)
			if !kv.IsValid() {
				kv = reflect.Zero(kt)
			}
			if !vv.IsValid() {
				vv = reflect.Zero(vt)
			}
			m.SetMapIndex(kv, vv)
		}
		out.Index(i).Set(m)
		prev = end
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: out.Interface()}, nil
}

type colDynTuple struct {
	cols       []proto.Column
	colSQLs    []string
	fieldNames []string
	isNamed    bool
	rawType    proto.ColumnType
}

func (c *colDynTuple) Type() proto.ColumnType { return c.rawType }
func (c *colDynTuple) Rows() int {
	if len(c.cols) == 0 {
		return 0
	}
	return c.cols[0].Rows()
}
func (c *colDynTuple) DecodeState(r *proto.Reader) error {
	for _, col := range c.cols {
		if err := decodeColState(col, r); err != nil {
			return err
		}
	}
	return nil
}
func (c *colDynTuple) EncodeState(b *proto.Buffer) {
	for _, col := range c.cols {
		encodeColState(col, b)
	}
}
func (c *colDynTuple) Prepare() error {
	for _, col := range c.cols {
		if err := prepareCol(col); err != nil {
			return err
		}
	}
	return nil
}
func (c *colDynTuple) Reset() {
	for _, col := range c.cols {
		col.Reset()
	}
}
func (c *colDynTuple) EncodeColumn(b *proto.Buffer) {
	if c.Rows() == 0 {
		return
	}
	for _, col := range c.cols {
		col.EncodeColumn(b)
	}
}
func (c *colDynTuple) WriteColumn(w *proto.Writer) {
	if c.Rows() == 0 {
		return
	}
	for _, col := range c.cols {
		col.WriteColumn(w)
	}
}
func (c *colDynTuple) DecodeColumn(r *proto.Reader, rows int) error {
	for _, col := range c.cols {
		if err := col.DecodeColumn(r, rows); err != nil {
			return err
		}
	}
	return nil
}
func (c *colDynTuple) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	elemCols := make([]reflect.Value, len(c.cols))
	for j, col := range c.cols {
		mc, err := extractProtoColumn(ckexec.ColumnInfo{Name: info.Name, Type: c.colSQLs[j]}, col, rows)
		if err != nil {
			return nil, err
		}
		elemCols[j] = reflect.ValueOf(mc.Slice)
	}
	if c.isNamed {
		out := make([]map[string]any, rows)
		for i := range rows {
			m := make(map[string]any, len(elemCols))
			for j, rv := range elemCols {
				m[c.fieldNames[j]] = rv.Index(i).Interface()
			}
			out[i] = m
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	}
	out := make([][]any, rows)
	for i := range rows {
		tup := make([]any, len(elemCols))
		for j, rv := range elemCols {
			tup[j] = rv.Index(i).Interface()
		}
		out[i] = tup
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
}

// colQBit implements bit-exact Native protocol serialization for QBit(T, N)
// across BFloat16 (16-bit), Float32 (32-bit), and Float64 (64-bit), avoiding
// upstream ch-go's proto.ColQBit float32 downcasting of Float64 vectors.
type colQBit struct {
	elemType    proto.ColumnType
	dimension   int
	bitWidth    int
	bytesPerRow int
	bitPlanes   [][]byte
	rows        int
}

func newColQBit(t proto.ColumnType) (*colQBit, error) {
	c := &colQBit{}
	if err := c.Infer(t); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *colQBit) Infer(t proto.ColumnType) error {
	if t.Base() != proto.ColumnTypeQBit {
		return fmt.Errorf("chgo: not a QBit type: %q", t)
	}
	parts := splitTopLevelTypeArgs(string(t.Elem()))
	if len(parts) != 2 {
		return fmt.Errorf("chgo: invalid QBit type %q", t)
	}
	elem := proto.ColumnType(parts[0])
	var width int
	switch elem {
	case proto.ColumnTypeBFloat16:
		width = 16
	case proto.ColumnTypeFloat32:
		width = 32
	case proto.ColumnTypeFloat64:
		width = 64
	default:
		return fmt.Errorf("chgo: unsupported QBit element type %q in %q", elem, t)
	}
	dim, err := strconv.Atoi(parts[1])
	if err != nil || dim <= 0 {
		return fmt.Errorf("chgo: invalid QBit dimension in %q", t)
	}
	c.elemType = elem
	c.dimension = dim
	c.bitWidth = width
	c.bytesPerRow = (dim + 7) / 8
	c.bitPlanes = make([][]byte, width)
	c.rows = 0
	return nil
}

func (c *colQBit) Type() proto.ColumnType {
	return proto.ColumnType(fmt.Sprintf("QBit(%s, %d)", c.elemType, c.dimension))
}
func (c *colQBit) Rows() int { return c.rows }
func (c *colQBit) Reset() {
	for i := range c.bitPlanes {
		c.bitPlanes[i] = c.bitPlanes[i][:0]
	}
	c.rows = 0
}
func (c *colQBit) EncodeColumn(b *proto.Buffer) {
	if c.rows == 0 {
		return
	}
	for planeIdx := range c.bitWidth {
		b.Buf = append(b.Buf, c.bitPlanes[planeIdx]...)
	}
}
func (c *colQBit) WriteColumn(w *proto.Writer) {
	if c.rows == 0 {
		return
	}
	w.ChainBuffer(c.EncodeColumn)
}
func (c *colQBit) DecodeColumn(r *proto.Reader, rows int) error {
	if rows == 0 {
		return nil
	}
	planeBytes := rows * c.bytesPerRow
	for planeIdx := range c.bitWidth {
		data, err := r.ReadRaw(planeBytes)
		if err != nil {
			return fmt.Errorf("chgo: decode QBit bit plane %d: %w", planeIdx, err)
		}
		c.bitPlanes[planeIdx] = append(c.bitPlanes[planeIdx], data...)
	}
	c.rows += rows
	return nil
}
func (c *colQBit) appendBits(bits []uint64) {
	for planeIdx := range c.bitWidth {
		start := len(c.bitPlanes[planeIdx])
		c.bitPlanes[planeIdx] = slices.Grow(c.bitPlanes[planeIdx], c.bytesPerRow)[:start+c.bytesPerRow]
		clear(c.bitPlanes[planeIdx][start:])
		mask := uint64(1) << uint(c.bitWidth-1-planeIdx)
		for elemIdx, b := range bits {
			if b&mask != 0 {
				byteIdx := c.bytesPerRow - 1 - elemIdx/8
				bitIdx := uint(elemIdx % 8)
				c.bitPlanes[planeIdx][start+byteIdx] |= 1 << bitIdx
			}
		}
	}
	c.rows++
}
func (c *colQBit) appendValue(v any) error {
	bits := make([]uint64, c.dimension)
	if v == nil {
		c.appendBits(bits)
		return nil
	}
	switch c.elemType {
	case proto.ColumnTypeBFloat16:
		var vals []cktype.BFloat16
		switch x := v.(type) {
		case cktype.QBit[cktype.BFloat16]:
			vals = x.Values()
		case []cktype.BFloat16:
			vals = x
		default:
			return fmt.Errorf("chgo: cannot append %T into %s", v, c.Type())
		}
		if len(vals) != c.dimension {
			return fmt.Errorf("chgo: QBit length %d != %d for %s", len(vals), c.dimension, c.Type())
		}
		for i, item := range vals {
			bits[i] = uint64(item.Bits())
		}
	case proto.ColumnTypeFloat32:
		var vals []float32
		switch x := v.(type) {
		case cktype.QBit[float32]:
			vals = x.Values()
		case []float32:
			vals = x
		default:
			return fmt.Errorf("chgo: cannot append %T into %s", v, c.Type())
		}
		if len(vals) != c.dimension {
			return fmt.Errorf("chgo: QBit length %d != %d for %s", len(vals), c.dimension, c.Type())
		}
		for i, item := range vals {
			bits[i] = uint64(math.Float32bits(item))
		}
	case proto.ColumnTypeFloat64:
		var vals []float64
		switch x := v.(type) {
		case cktype.QBit[float64]:
			vals = x.Values()
		case []float64:
			vals = x
		default:
			return fmt.Errorf("chgo: cannot append %T into %s", v, c.Type())
		}
		if len(vals) != c.dimension {
			return fmt.Errorf("chgo: QBit length %d != %d for %s", len(vals), c.dimension, c.Type())
		}
		for i, item := range vals {
			bits[i] = math.Float64bits(item)
		}
	}
	c.appendBits(bits)
	return nil
}
func (c *colQBit) rowBits(row int) []uint64 {
	bits := make([]uint64, c.dimension)
	for elemIdx := range c.dimension {
		byteIdx := c.bytesPerRow - 1 - elemIdx/8
		bitIdx := uint(elemIdx % 8)
		var v uint64
		for planeIdx := range c.bitWidth {
			off := row*c.bytesPerRow + byteIdx
			if off < len(c.bitPlanes[planeIdx]) {
				bit := (c.bitPlanes[planeIdx][off] >> bitIdx) & 1
				v |= uint64(bit) << uint(c.bitWidth-1-planeIdx)
			}
		}
		bits[elemIdx] = v
	}
	return bits
}
func (c *colQBit) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	switch c.elemType {
	case proto.ColumnTypeBFloat16:
		out := make([]cktype.QBit[cktype.BFloat16], rows)
		for i := range rows {
			bits := c.rowBits(i)
			vals := make([]cktype.BFloat16, c.dimension)
			for j, b := range bits {
				vals[j] = cktype.BFloat16FromBits(uint16(b))
			}
			q, err := cktype.NewQBit(vals)
			if err != nil {
				return nil, err
			}
			out[i] = q
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case proto.ColumnTypeFloat32:
		out := make([]cktype.QBit[float32], rows)
		for i := range rows {
			bits := c.rowBits(i)
			vals := make([]float32, c.dimension)
			for j, b := range bits {
				vals[j] = math.Float32frombits(uint32(b))
			}
			q, err := cktype.NewQBit(vals)
			if err != nil {
				return nil, err
			}
			out[i] = q
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	case proto.ColumnTypeFloat64:
		out := make([]cktype.QBit[float64], rows)
		for i := range rows {
			bits := c.rowBits(i)
			vals := make([]float64, c.dimension)
			for j, b := range bits {
				vals[j] = math.Float64frombits(b)
			}
			q, err := cktype.NewQBit(vals)
			if err != nil {
				return nil, err
			}
			out[i] = q
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: out}, nil
	}
	return nil, fmt.Errorf("chgo: unsupported QBit element type %q", c.elemType)
}

// colDynEnum implements quote- and escape-aware ClickHouse Enum8/Enum16 column
// parsing and serialization, fixing upstream ch-go's naive comma/equals splitting
// on labels containing quotes, commas, or equals signs.
type colDynEnum struct {
	rawType    proto.ColumnType
	is16       bool
	strToRaw   map[string]int
	rawToStr   map[int]string
	defaultRaw int
	raw8       proto.ColEnum8
	raw16      proto.ColEnum16
	values     []string
	isZeroSlot []bool
}

func newColDynEnum(t proto.ColumnType) (*colDynEnum, error) {
	c := &colDynEnum{}
	if err := c.Infer(t); err != nil {
		return nil, err
	}
	return c, nil
}

func parseEnumDef(t proto.ColumnType) (is16 bool, strToRaw map[string]int, rawToStr map[int]string, defaultRaw int, err error) {
	switch t.Base() {
	case proto.ColumnTypeEnum8:
		is16 = false
	case proto.ColumnTypeEnum16:
		is16 = true
	default:
		return false, nil, nil, 0, fmt.Errorf("chgo: invalid enum type %q", t)
	}
	s := string(t.Elem())
	strToRaw, rawToStr = make(map[string]int), make(map[int]string)
	hasDefault := false
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] != '\'' {
			return false, nil, nil, 0, fmt.Errorf("chgo: bad enum label in %q", t)
		}
		i++
		var lbl strings.Builder
		closed := false
		for i < len(s) {
			c := s[i]
			i++
			if c == '\'' {
				if i < len(s) && s[i] == '\'' {
					lbl.WriteByte('\'')
					i++
					continue
				}
				closed = true
				break
			}
			if c == '\\' && i < len(s) {
				esc := s[i]
				i++
				switch esc {
				case 'a':
					lbl.WriteByte('\a')
				case 'b':
					lbl.WriteByte('\b')
				case 'e':
					lbl.WriteByte(27)
				case 'f':
					lbl.WriteByte('\f')
				case 'n':
					lbl.WriteByte('\n')
				case 'r':
					lbl.WriteByte('\r')
				case 't':
					lbl.WriteByte('\t')
				case 'v':
					lbl.WriteByte('\v')
				case '0':
					lbl.WriteByte(0)
				case 'x':
					if i+2 <= len(s) {
						if n, pErr := strconv.ParseUint(s[i:i+2], 16, 8); pErr == nil {
							lbl.WriteByte(byte(n))
							i += 2
							continue
						}
					}
					lbl.WriteString(`\x`)
				default:
					lbl.WriteByte(esc)
				}
				continue
			}
			lbl.WriteByte(c)
		}
		if !closed {
			return false, nil, nil, 0, fmt.Errorf("chgo: unterminated enum label in %q", t)
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			return false, nil, nil, 0, fmt.Errorf("chgo: missing '=' in enum %q", t)
		}
		i++
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		numStart := i
		for i < len(s) && (s[i] == '-' || s[i] == '+' || (s[i] >= '0' && s[i] <= '9')) {
			i++
		}
		val, pErr := strconv.Atoi(s[numStart:i])
		if pErr != nil {
			return false, nil, nil, 0, fmt.Errorf("chgo: bad enum number in %q: %w", t, pErr)
		}
		label := lbl.String()
		strToRaw[label] = val
		rawToStr[val] = label
		if !hasDefault {
			defaultRaw, hasDefault = val, true
		}
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		if i < len(s) {
			if s[i] != ',' {
				return false, nil, nil, 0, fmt.Errorf("chgo: expected ',' in enum %q", t)
			}
			i++
		}
	}
	if !hasDefault {
		return false, nil, nil, 0, fmt.Errorf("chgo: empty enum %q", t)
	}
	return is16, strToRaw, rawToStr, defaultRaw, nil
}

func (c *colDynEnum) Infer(t proto.ColumnType) error {
	is16, s2r, r2s, defRaw, err := parseEnumDef(t)
	if err != nil {
		return err
	}
	c.rawType, c.is16, c.strToRaw, c.rawToStr, c.defaultRaw = t, is16, s2r, r2s, defRaw
	c.Reset()
	return nil
}
func (c *colDynEnum) Type() proto.ColumnType { return c.rawType }
func (c *colDynEnum) Rows() int              { return len(c.values) }
func (c *colDynEnum) Reset() {
	c.raw8 = c.raw8[:0]
	c.raw16 = c.raw16[:0]
	c.values = c.values[:0]
	c.isZeroSlot = c.isZeroSlot[:0]
}
func (c *colDynEnum) Prepare() error {
	c.raw8 = c.raw8[:0]
	c.raw16 = c.raw16[:0]
	for i, s := range c.values {
		var code int
		if i < len(c.isZeroSlot) && c.isZeroSlot[i] {
			code = c.defaultRaw
		} else {
			var ok bool
			code, ok = c.strToRaw[s]
			if !ok {
				return fmt.Errorf("chgo: unknown enum value %q for %s", s, c.rawType)
			}
		}
		if c.is16 {
			c.raw16.Append(proto.Enum16(code))
		} else {
			c.raw8.Append(proto.Enum8(code))
		}
	}
	return nil
}
func (c *colDynEnum) EncodeColumn(b *proto.Buffer) {
	if c.is16 {
		c.raw16.EncodeColumn(b)
	} else {
		c.raw8.EncodeColumn(b)
	}
}
func (c *colDynEnum) WriteColumn(w *proto.Writer) {
	if c.is16 {
		c.raw16.WriteColumn(w)
	} else {
		c.raw8.WriteColumn(w)
	}
}
func (c *colDynEnum) DecodeColumn(r *proto.Reader, rows int) error {
	c.values = slices.Grow(c.values[:0], rows)[:rows]
	c.isZeroSlot = c.isZeroSlot[:0]
	if c.is16 {
		if err := c.raw16.DecodeColumn(r, rows); err != nil {
			return err
		}
		for i := range rows {
			s, ok := c.rawToStr[int(c.raw16[i])]
			if !ok {
				return fmt.Errorf("chgo: unknown enum16 code %d for %s", c.raw16[i], c.rawType)
			}
			c.values[i] = s
		}
		return nil
	}
	if err := c.raw8.DecodeColumn(r, rows); err != nil {
		return err
	}
	for i := range rows {
		s, ok := c.rawToStr[int(c.raw8[i])]
		if !ok {
			return fmt.Errorf("chgo: unknown enum8 code %d for %s", c.raw8[i], c.rawType)
		}
		c.values[i] = s
	}
	return nil
}
func (c *colDynEnum) appendValue(v any) error {
	if v == nil {
		c.values = append(c.values, "")
		c.isZeroSlot = append(c.isZeroSlot, true)
		return nil
	}
	switch x := v.(type) {
	case string:
		c.values = append(c.values, x)
		c.isZeroSlot = append(c.isZeroSlot, false)
		return nil
	default:
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.String {
			c.values = append(c.values, rv.String())
			c.isZeroSlot = append(c.isZeroSlot, false)
			return nil
		}
	}
	return fmt.Errorf("chgo: cannot append %T into %s", v, c.rawType)
}
func (c *colDynEnum) extract(info ckexec.ColumnInfo, rows int) (*ckexec.MemColumn, error) {
	return &ckexec.MemColumn{ColInfo: info, Slice: slices.Clone(c.values[:rows])}, nil
}

func appendCompositeProtoRow(col proto.ColInput, v any) (bool, error) {
	switch c := col.(type) {
	case *colDynEnum:
		return true, c.appendValue(v)
	case *colQBit:
		return true, c.appendValue(v)
	case *colDynNull:
		if a, ok := v.(interface{ AnyValue() (any, bool) }); ok {
			var valid bool
			v, valid = a.AnyValue()
			if !valid {
				v = nil
			}
		} else if v != nil {
			if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer {
				if rv.IsNil() {
					v = nil
				} else {
					v = rv.Elem().Interface()
				}
			}
		}
		if v == nil {
			c.nulls.Append(1)
			return true, appendProtoRow(c.values, c.innerSQL, nil)
		}
		c.nulls.Append(0)
		return true, appendProtoRow(c.values, c.innerSQL, v)
	case *colDynArr:
		if v != nil {
			rv := reflect.ValueOf(v)
			if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
				return true, fmt.Errorf("chgo: cannot append %T into %s", v, c.rawType)
			}
			for i := range rv.Len() {
				if err := appendProtoRow(c.data, c.elemSQL, rv.Index(i).Interface()); err != nil {
					return true, err
				}
			}
		}
		c.offsets.Append(uint64(c.data.Rows()))
		return true, nil
	case *colDynMap:
		if v != nil {
			rv := reflect.ValueOf(v)
			if rv.Kind() != reflect.Map {
				return true, fmt.Errorf("chgo: cannot append %T into %s", v, c.rawType)
			}
			for it := rv.MapRange(); it.Next(); {
				if err := appendProtoRow(c.keys, c.keySQL, it.Key().Interface()); err != nil {
					return true, err
				}
				if err := appendProtoRow(c.values, c.valSQL, it.Value().Interface()); err != nil {
					return true, err
				}
			}
		}
		c.offsets.Append(uint64(c.keys.Rows()))
		return true, nil
	case *colDynTuple:
		if v == nil {
			for j, sub := range c.cols {
				if err := appendProtoRow(sub, c.colSQLs[j], nil); err != nil {
					return true, err
				}
			}
			return true, nil
		}
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Slice, reflect.Array:
			if rv.Len() != len(c.cols) {
				return true, fmt.Errorf("chgo: tuple length %d != %d for %s", rv.Len(), len(c.cols), c.rawType)
			}
			for j, sub := range c.cols {
				if err := appendProtoRow(sub, c.colSQLs[j], rv.Index(j).Interface()); err != nil {
					return true, err
				}
			}
			return true, nil
		case reflect.Map:
			if !c.isNamed || rv.Type().Key().Kind() != reflect.String {
				return true, fmt.Errorf("chgo: cannot append %T into %s", v, c.rawType)
			}
			for j, sub := range c.cols {
				mv := rv.MapIndex(reflect.ValueOf(c.fieldNames[j]).Convert(rv.Type().Key()))
				if !mv.IsValid() {
					return true, fmt.Errorf("chgo: named tuple missing field %q for %s", c.fieldNames[j], c.rawType)
				}
				if err := appendProtoRow(sub, c.colSQLs[j], mv.Interface()); err != nil {
					return true, err
				}
			}
			return true, nil
		case reflect.Struct:
			if c.isNamed {
				byName := make(map[string]any, rv.NumField())
				rt := rv.Type()
				for i := range rt.NumField() {
					f := rt.Field(i)
					if !f.IsExported() {
						continue
					}
					val := rv.Field(i).Interface()
					byName[f.Name] = val
					if tag, _, _ := strings.Cut(f.Tag.Get("ch"), ","); tag != "" && tag != "-" {
						byName[tag] = val
					} else if tag, _, _ := strings.Cut(f.Tag.Get("db"), ","); tag != "" && tag != "-" {
						byName[tag] = val
					}
				}
				for j, sub := range c.cols {
					fv, ok := byName[c.fieldNames[j]]
					if !ok {
						return true, fmt.Errorf("chgo: struct %T missing tuple field %q for %s", v, c.fieldNames[j], c.rawType)
					}
					if err := appendProtoRow(sub, c.colSQLs[j], fv); err != nil {
						return true, err
					}
				}
				return true, nil
			}
			var vals []any
			rt := rv.Type()
			for i := range rt.NumField() {
				if rt.Field(i).IsExported() {
					vals = append(vals, rv.Field(i).Interface())
				}
			}
			if len(vals) != len(c.cols) {
				return true, fmt.Errorf("chgo: struct %T field count %d != %d for %s", v, len(vals), len(c.cols), c.rawType)
			}
			for j, sub := range c.cols {
				if err := appendProtoRow(sub, c.colSQLs[j], vals[j]); err != nil {
					return true, err
				}
			}
			return true, nil
		}
		return true, fmt.Errorf("chgo: cannot append %T into %s", v, c.rawType)
	}
	return false, nil
}
