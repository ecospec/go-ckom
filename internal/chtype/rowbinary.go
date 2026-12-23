package chtype

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/wire"
)

const maxHeaderColumns = 1 << 16

type ColumnSchema struct {
	Name string
	Type TypeDesc
}

func WriteRowBinaryHeader(w *wire.Writer, cols []ColumnSchema) error {
	if len(cols) > maxHeaderColumns {
		return wire.ErrSizeLimitExceeded
	}
	for _, col := range cols {
		if col.Type.Kind() == Invalid {
			return fmt.Errorf("chtype: invalid type for column %q", col.Name)
		}
	}
	if err := w.WriteLen(len(cols)); err != nil {
		return err
	}
	for _, col := range cols {
		if err := w.WriteString(col.Name); err != nil {
			return err
		}
	}
	for _, col := range cols {
		if err := w.WriteString(col.Type.Format()); err != nil {
			return err
		}
	}
	return nil
}

func ReadRowBinaryHeader(r *wire.Reader) ([]ColumnSchema, error) {
	n, err := r.ReadLen()
	if err != nil {
		return nil, err
	}
	if n > maxHeaderColumns {
		return nil, wire.ErrSizeLimitExceeded
	}
	cols := make([]ColumnSchema, 0, min(n, 64))
	remaining := wire.DefaultMaxBufferLen
	for range n {
		name, err := readBoundedString(r, &remaining)
		if err != nil {
			return nil, err
		}
		cols = append(cols, ColumnSchema{Name: name})
	}
	for i := range cols {
		typ, err := readBoundedString(r, &remaining)
		if err != nil {
			return nil, err
		}
		cols[i].Type, err = Parse(typ)
		if err != nil {
			return nil, fmt.Errorf("chtype: type for column %q: %w", cols[i].Name, err)
		}
	}
	return cols, nil
}

// AppendRowBinaryValue appends one field, returning dst unchanged in length on
// validation failure.
func AppendRowBinaryValue(dst []byte, desc TypeDesc, val any) ([]byte, error) {
	b := rowBuffer{data: dst, limit: wire.DefaultMaxBufferLen, base: len(dst)}
	budget := maxCollectionItems
	if err := b.encode(desc, val, &budget); err != nil {
		return dst, err
	}
	return b.data, nil
}

// WriteRowBinaryValue validates the entire field before writing to w.
func WriteRowBinaryValue(w *wire.Writer, desc TypeDesc, val any) error {
	if err := w.Err(); err != nil {
		return err
	}
	b := rowBuffer{limit: wire.DefaultMaxBufferLen, trackStrings: true}
	budget := maxCollectionItems
	if err := b.encode(desc, val, &budget); err != nil {
		return err
	}
	start := 0
	for _, field := range b.strings {
		if start < field.start {
			if err := w.WriteRaw(b.data[start:field.start]); err != nil {
				return err
			}
		}
		if err := w.WriteString(field.text); err != nil {
			return err
		}
		start = field.end
	}
	return w.WriteRaw(b.data[start:])
}

type stringField struct {
	start, end int
	text       string
}

type rowBuffer struct {
	data         []byte
	strings      []stringField
	limit, base  int
	trackStrings bool
}

func (b *rowBuffer) remaining() int { return b.limit - (len(b.data) - b.base) }

func (b *rowBuffer) raw(p []byte) error {
	if len(p) > b.remaining() {
		return wire.ErrBufferLimitExceeded
	}
	b.data = append(b.data, p...)
	return nil
}

func (b *rowBuffer) length(n int) error {
	var scratch [binary.MaxVarintLen64]byte
	return b.raw(wire.AppendUVarInt(scratch[:0], uint64(n)))
}

func (b *rowBuffer) text(d TypeDesc, s string) error {
	if d.Kind() == FixedString {
		n := d.FixedLen()
		if n > wire.DefaultMaxStringLen {
			return wire.ErrSizeLimitExceeded
		}
		if n > b.remaining() {
			return wire.ErrBufferLimitExceeded
		}
		b.data = slices.Grow(b.data, n)
		b.data = append(b.data, s...)
		oldLen := len(b.data)
		b.data = b.data[:oldLen+n-len(s)]
		clear(b.data[oldLen:])
		return nil
	}
	if len(s) > wire.DefaultMaxStringLen {
		return wire.ErrSizeLimitExceeded
	}
	start := len(b.data)
	if err := b.length(len(s)); err != nil {
		return err
	}
	if len(s) > b.remaining() {
		return wire.ErrBufferLimitExceeded
	}
	b.data = append(b.data, s...)
	if b.trackStrings {
		b.strings = append(b.strings, stringField{start: start, end: len(b.data), text: s})
	}
	return nil
}

func spend(budget *int, n int) error {
	if n > *budget {
		return wire.ErrSizeLimitExceeded
	}
	*budget -= n
	return nil
}

func (b *rowBuffer) encode(d TypeDesc, val any, budget *int) error {
	v, err := unwrapValue(val)
	if err != nil {
		return err
	}
	for {
		d = storageCore(d)
		if d.Kind() != Nullable {
			break
		}
		if v == nil {
			return b.raw([]byte{1})
		}
		if err := b.raw([]byte{0}); err != nil {
			return err
		}
		d = d.Elem()
	}
	if d.Kind() == Nothing || d.Kind() == Null {
		// A synthetic Nothing/Null value carries no payload. In particular,
		// Nullable(Nothing) emits only the null marker.
		if v != nil {
			return valueError(d, v)
		}
		return nil
	}
	if v == nil {
		if d.Kind() == Geometry || d.Kind() == Variant {
			return b.raw([]byte{0xFF})
		}
		return valueError(d, v)
	}
	if d.Kind() == Geometry {
		if g, ok := v.(cktype.Geometry); ok && g.IsNull() {
			return b.raw([]byte{0xFF})
		}
	}
	switch d.Kind() {
	case Array, Tuple, QBit, Nested:
		items, err := sequence(d, v)
		if err != nil {
			return err
		}
		if err := spend(budget, items.Len()); err != nil {
			return err
		}
		if d.Kind() != Tuple {
			if err := b.length(items.Len()); err != nil {
				return err
			}
		}
		for i := range items.Len() {
			elem := d.item(i)
			if err := b.encode(elem, items.Index(i).Interface(), budget); err != nil {
				return fmt.Errorf("chtype: %s item %d: %w", d.Kind(), i, err)
			}
		}
		return nil
	case Variant:
		return b.encodeVariant(d, v, budget)
	case Map:
		return b.encodeMap(d, v, budget)
	default:
		return b.scalar(d, v)
	}
}

func (b *rowBuffer) encodeVariant(d TypeDesc, v any, budget *int) error {
	xv, ok := v.(cktype.Variant)
	if !ok {
		return valueError(d, v)
	}
	if xv.IsNull() {
		return b.raw([]byte{0xFF})
	}
	if len(d.args) >= 0xFF {
		return fmt.Errorf("chtype: Variant member count %d exceeds 254", len(d.args))
	}
	memberDesc, err := Parse(xv.Type())
	if err != nil {
		return fmt.Errorf("chtype: Variant member type %q: %w", xv.Type(), err)
	}
	for i, candidate := range d.args {
		if candidate.Equal(memberDesc) {
			if err := b.raw([]byte{byte(i)}); err != nil {
				return err
			}
			payload, err := taggedPayload(candidate, xv.Value())
			if err != nil {
				return err
			}
			return b.encode(candidate, payload, budget)
		}
	}
	return fmt.Errorf("chtype: %q is not a member of %s", xv.Type(), d.Format())
}

func (b *rowBuffer) encodeMap(d TypeDesc, v any, budget *int) error {
	entries, unordered, err := mapEntries(d, v)
	if err != nil {
		return err
	}
	if err := spend(budget, len(entries)); err != nil {
		return err
	}
	if err := b.length(len(entries)); err != nil {
		return err
	}
	if !unordered {
		for _, entry := range entries {
			if err := b.encodeEntry(d, entry, budget); err != nil {
				return err
			}
		}
		return nil
	}
	// Sorting the complete wire pair also orders colliding converted keys
	// and non-reflexive Go keys such as NaN without losing any entries.
	pairs := make([]rowBuffer, 0, len(entries))
	remaining := b.remaining()
	for _, entry := range entries {
		pair := rowBuffer{limit: remaining, trackStrings: b.trackStrings}
		if err := pair.encodeEntry(d, entry, budget); err != nil {
			return err
		}
		remaining -= len(pair.data)
		pairs = append(pairs, pair)
	}
	slices.SortFunc(pairs, func(a, b rowBuffer) int { return bytes.Compare(a.data, b.data) })
	for _, pair := range pairs {
		start := len(b.data)
		b.data = append(b.data, pair.data...)
		for _, field := range pair.strings {
			field.start += start
			field.end += start
			b.strings = append(b.strings, field)
		}
	}
	return nil
}

func (b *rowBuffer) encodeEntry(d TypeDesc, e cktype.MapEntry[any, any], budget *int) error {
	if err := b.encode(d.Key(), e.Key, budget); err != nil {
		return fmt.Errorf("chtype: Map key: %w", err)
	}
	if err := b.encode(d.Value(), e.Value, budget); err != nil {
		return fmt.Errorf("chtype: Map value: %w", err)
	}
	return nil
}

func (b *rowBuffer) scalar(d TypeDesc, v any) error {
	var scratch [32]byte
	buf := scratch[:0]
	if d.Kind().has(instant) {
		data, err := appendDatetime(buf, d, v)
		if err != nil {
			return err
		}
		return b.raw(data)
	}
	x, err := scalarValue(d, v)
	if err != nil {
		return err
	}
	switch v := x.(type) {
	case string:
		return b.text(d, v)
	case bool:
		buf = wire.AppendBool(buf, v)
	case int64:
		buf = appendUInt(buf, uint64(v), typeSpecs[d.Kind()].bits)
	case uint64:
		buf = appendUInt(buf, v, typeSpecs[d.Kind()].bits)
	case float32:
		buf = wire.AppendFloat32(buf, v)
	case float64:
		buf = wire.AppendFloat64(buf, v)
	case cktype.BFloat16:
		buf = wire.AppendUInt16(buf, v.Bits())
	case cktype.Decimal:
		buf, err = d.DecimalSpec().AppendBinary(buf, v)
	case cktype.UUID:
		buf = v.AppendClickHouseBinary(buf)
	case netip.Addr:
		if d.Kind() == IPv4 {
			ip := v.As4()
			buf = wire.AppendUInt32(buf, binary.BigEndian.Uint32(ip[:]))
		} else {
			ip := v.As16()
			buf = append(buf, ip[:]...)
		}
	case cktype.Time64:
		buf = wire.AppendInt64(buf, v.Ticks())
	case cktype.Interval:
		buf = wire.AppendInt64(buf, v.Int64())
	case cktype.Point, cktype.Ring, cktype.LineString, cktype.MultiPoint, cktype.MultiLineString, cktype.Polygon, cktype.MultiPolygon:
		return b.encodeGeo(v)
	case cktype.Geometry:
		return b.encodeGeometry(v)
	case EnumMember:
		buf = appendUInt(buf, uint64(v.Value), typeSpecs[d.Kind()].bits)
	case interface{ AppendBinary([]byte) ([]byte, error) }:
		buf, err = v.AppendBinary(buf)
	default:
		return fmt.Errorf("chtype: unsupported RowBinary type %s", d.Kind())
	}
	if err != nil {
		return err
	}
	return b.raw(buf)
}

func appendUInt(dst []byte, n uint64, bits int) []byte {
	switch bits {
	case 8:
		return wire.AppendUInt8(dst, uint8(n))
	case 16:
		return wire.AppendUInt16(dst, uint16(n))
	case 32:
		return wire.AppendUInt32(dst, uint32(n))
	default:
		return wire.AppendUInt64(dst, n)
	}
}

func appendDatetime(dst []byte, d TypeDesc, val any) ([]byte, error) {
	spec, err := d.DateTime64Spec()
	if err != nil {
		return dst, err
	}
	var dt cktype.DateTime64
	switch v := val.(type) {
	case cktype.DateTime64:
		dt = v
	case time.Time:
		if d.Kind() == DateTime || d.Kind() == DateTime32 {
			return appendUnixSeconds(dst, v.Unix())
		}
		dt, err = cktype.NewDateTime64(v, spec.Precision, cktype.WithExactSubseconds())
	case string:
		opts := []cktype.DateTime64Option{cktype.WithLocation(spec.Location)}
		if d.Kind() == DateTime64 {
			opts = append(opts, cktype.WithExactSubseconds())
		}
		dt, err = cktype.ParseDateTime64(v, spec.Precision, opts...)
	default:
		return dst, valueError(d, val)
	}
	if err != nil {
		return dst, err
	}
	if d.Kind() == DateTime || d.Kind() == DateTime32 {
		return appendUnixSeconds(dst, dt.Time().Unix())
	}
	return spec.AppendBinary(dst, dt)
}

func appendUnixSeconds(dst []byte, n int64) ([]byte, error) {
	if n < 0 || n > math.MaxUint32 {
		return dst, fmt.Errorf("chtype: DateTime Unix seconds out of range: %d", n)
	}
	return wire.AppendUInt32(dst, uint32(n)), nil
}

func (b *rowBuffer) encodeGeoPoint(p cktype.Point) error {
	var buf [16]byte
	raw, err := p.AppendBinary(buf[:0])
	if err != nil {
		return err
	}
	return b.raw(raw)
}

func (b *rowBuffer) encodeGeoPoints(pts []cktype.Point) error {
	if err := b.length(len(pts)); err != nil {
		return err
	}
	for _, p := range pts {
		if err := b.encodeGeoPoint(p); err != nil {
			return err
		}
	}
	return nil
}

func (b *rowBuffer) encodeGeo(v any) error {
	switch x := v.(type) {
	case cktype.Point:
		return b.encodeGeoPoint(x)
	case cktype.Ring:
		return b.encodeGeoPoints(x)
	case cktype.LineString:
		return b.encodeGeoPoints(x)
	case cktype.MultiPoint:
		return b.encodeGeoPoints(x)
	case cktype.MultiLineString:
		if err := b.length(len(x)); err != nil {
			return err
		}
		for _, ls := range x {
			if err := b.encodeGeoPoints(ls); err != nil {
				return err
			}
		}
		return nil
	case cktype.Polygon:
		if err := b.length(len(x)); err != nil {
			return err
		}
		for _, r := range x {
			if err := b.encodeGeoPoints(r); err != nil {
				return err
			}
		}
		return nil
	case cktype.MultiPolygon:
		if err := b.length(len(x)); err != nil {
			return err
		}
		for _, poly := range x {
			if err := b.encodeGeo(poly); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("chtype: unsupported RowBinary geometry %T", v)
	}
}

func (b *rowBuffer) encodeGeometry(g cktype.Geometry) error {
	if g.IsNull() {
		return b.raw([]byte{0xFF})
	}
	var tag byte
	switch g.Type() {
	case "LineString":
		tag = 0
	case "MultiLineString":
		tag = 1
	case "MultiPolygon":
		tag = 2
	case "Point":
		tag = 3
	case "Polygon":
		tag = 4
	case "Ring":
		tag = 5
	case "MultiPoint":
		tag = 6
	default:
		return fmt.Errorf("chtype: unsupported Geometry member %q", g.Type())
	}
	if err := b.raw([]byte{tag}); err != nil {
		return err
	}
	return b.encodeGeo(g.Value())
}

// ReadRowBinaryValue decodes one field. Arrays, tuples, and Nested return []any,
// QBit returns a typed cktype.QBit[T], Variant returns cktype.Variant, maps return
// ordered []cktype.MapEntry[any, any], and enums return their labels.
func ReadRowBinaryValue(r *wire.Reader, desc TypeDesc) (any, error) {
	budget := rowReadBudget{items: maxCollectionItems, bytes: wire.DefaultMaxBufferLen}
	v, err := readValue(r, desc, &budget)
	if err != nil {
		return nil, err
	}
	return v, nil
}

type rowReadBudget struct {
	items, bytes int
}

func readValue(r *wire.Reader, d TypeDesc, budget *rowReadBudget) (any, error) {
	for {
		d = storageCore(d)
		if d.Kind() != Nullable {
			break
		}
		null, err := r.ReadBool()
		if err != nil || null {
			return nil, err
		}
		d = d.Elem()
		switch storageCore(d).Kind() {
		case Nothing, Null:
			return nil, fmt.Errorf("chtype: present Nullable(%s) has no value", d.Kind())
		}
	}
	switch d.Kind() {
	case Nothing, Null:
		return nil, nil
	case Array, Tuple, Nested:
		n := len(d.fields)
		if d.Kind() != Tuple {
			var err error
			n, err = r.ReadLen()
			if err != nil {
				return nil, err
			}
		}
		if err := spend(&budget.items, n); err != nil {
			return nil, err
		}
		out := make([]any, 0, min(n, 64))
		for i := range n {
			elem := d.item(i)
			v, err := readValue(r, elem, budget)
			if err != nil {
				return nil, fmt.Errorf("chtype: %s item %d: %w", d.Kind(), i, err)
			}
			out = append(out, v)
		}
		return out, nil
	case QBit:
		n, err := r.ReadLen()
		if err != nil {
			return nil, err
		}
		if n != d.QBitDim() {
			return nil, fmt.Errorf("chtype: QBit expects %d items, got %d", d.QBitDim(), n)
		}
		if err := spend(&budget.items, n); err != nil {
			return nil, err
		}
		elem := d.Elem()
		switch elem.Kind() {
		case BFloat16:
			return readQBitSlice[cktype.BFloat16](r, elem, n, budget)
		case Float32:
			return readQBitSlice[float32](r, elem, n, budget)
		case Float64:
			return readQBitSlice[float64](r, elem, n, budget)
		default:
			return nil, fmt.Errorf("chtype: unsupported QBit element %s", elem.Kind())
		}
	case Variant:
		tag, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		if tag == 0xFF {
			return cktype.NullVariant(), nil
		}
		if int(tag) >= len(d.args) {
			return nil, fmt.Errorf("chtype: Variant discriminator %d exceeds member count %d", tag, len(d.args))
		}
		member := d.args[tag]
		val, err := readValue(r, member, budget)
		if err != nil {
			return nil, fmt.Errorf("chtype: Variant(%s): %w", member.Format(), err)
		}
		return cktype.NewVariant(member.Format(), val)
	case Map:
		n, err := r.ReadLen()
		if err != nil {
			return nil, err
		}
		if err := spend(&budget.items, n); err != nil {
			return nil, err
		}
		out := make([]cktype.MapEntry[any, any], 0, min(n, 64))
		for range n {
			key, err := readValue(r, d.Key(), budget)
			if err != nil {
				return nil, fmt.Errorf("chtype: Map key: %w", err)
			}
			v, err := readValue(r, d.Value(), budget)
			if err != nil {
				return nil, fmt.Errorf("chtype: Map value: %w", err)
			}
			out = append(out, cktype.MapEntry[any, any]{Key: key, Value: v})
		}
		return out, nil
	default:
		return readScalar(r, d, &budget.bytes)
	}
}

func readQBitSlice[T cktype.QBitElement](r *wire.Reader, elem TypeDesc, n int, budget *rowReadBudget) (cktype.QBit[T], error) {
	vals := make([]T, 0, min(n, 64))
	for i := range n {
		v, err := readValue(r, elem, budget)
		if err != nil {
			return cktype.QBit[T]{}, fmt.Errorf("chtype: QBit item %d: %w", i, err)
		}
		vals = append(vals, v.(T))
	}
	return cktype.NewQBit(vals)
}

func readBoundedString(r *wire.Reader, remaining *int) (string, error) {
	s, err := r.ReadString()
	if err != nil {
		return "", err
	}
	if err := spend(remaining, len(s)); err != nil {
		return "", err
	}
	return s, nil
}

func readPrimitive[T any](read func(*wire.Reader) (T, error)) func(*wire.Reader, int) (any, error) {
	return func(r *wire.Reader, _ int) (any, error) { return read(r) }
}

func fixedRead[T any](decode func([]byte) (T, int, error)) func(*wire.Reader, int) (any, error) {
	return func(r *wire.Reader, width int) (any, error) { return readBinary(r, width, decode) }
}

func readDate32(b []byte) (cktype.Date32, int, error) { return cktype.ReadDate32Binary(b) }

func readInterval(unit cktype.IntervalUnit) func(*wire.Reader, int) (any, error) {
	return func(r *wire.Reader, _ int) (any, error) {
		n, err := r.ReadInt64()
		if err != nil {
			return nil, err
		}
		return cktype.NewInterval(n, unit)
	}
}

func readGeoPoint(r *wire.Reader, remaining *int) (cktype.Point, error) {
	if err := spend(remaining, 16); err != nil {
		return cktype.Point{}, err
	}
	b, err := r.ReadRaw(16)
	if err != nil {
		return cktype.Point{}, err
	}
	var p cktype.Point
	_, err = p.ReadBinary(b)
	return p, err
}

func readGeoPoints[S ~[]cktype.Point](r *wire.Reader, remaining *int) (S, error) {
	n, err := r.ReadLen()
	if err != nil {
		return nil, err
	}
	if n > maxCollectionItems {
		return nil, wire.ErrSizeLimitExceeded
	}
	out := make(S, 0, min(n, 64))
	for range n {
		p, err := readGeoPoint(r, remaining)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func readGeoNested[S ~[]E, E any](r *wire.Reader, remaining *int, elem func(*wire.Reader, *int) (E, error)) (S, error) {
	n, err := r.ReadLen()
	if err != nil {
		return nil, err
	}
	if n > maxCollectionItems {
		return nil, wire.ErrSizeLimitExceeded
	}
	out := make(S, 0, min(n, 64))
	for range n {
		item, err := elem(r, remaining)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func readGeometry(r *wire.Reader, remaining *int) (cktype.Geometry, error) {
	tag, err := r.ReadByte()
	if err != nil {
		return cktype.Geometry{}, err
	}
	if tag == 0xFF {
		return cktype.NullGeometry(), nil
	}
	var val any
	switch tag {
	case 0:
		val, err = readGeoPoints[cktype.LineString](r, remaining)
	case 1:
		val, err = readGeoNested[cktype.MultiLineString](r, remaining, readGeoPoints[cktype.LineString])
	case 2:
		val, err = readGeoNested[cktype.MultiPolygon](r, remaining, func(r *wire.Reader, rem *int) (cktype.Polygon, error) {
			return readGeoNested[cktype.Polygon](r, rem, readGeoPoints[cktype.Ring])
		})
	case 3:
		val, err = readGeoPoint(r, remaining)
	case 4:
		val, err = readGeoNested[cktype.Polygon](r, remaining, readGeoPoints[cktype.Ring])
	case 5:
		val, err = readGeoPoints[cktype.Ring](r, remaining)
	case 6:
		val, err = readGeoPoints[cktype.MultiPoint](r, remaining)
	default:
		return cktype.Geometry{}, fmt.Errorf("chtype: invalid Geometry RowBinary tag %d", tag)
	}
	if err != nil {
		return cktype.Geometry{}, err
	}
	return cktype.NewGeometry(val)
}

func readScalar(r *wire.Reader, d TypeDesc, remaining *int) (any, error) {
	k := d.Kind()
	if spec := typeSpecs[k]; spec.read != nil {
		return spec.read(r, spec.bits/8)
	}
	switch k {
	case BFloat16:
		b, err := r.ReadUInt16()
		return cktype.BFloat16FromBits(b), err
	case String:
		return readBoundedString(r, remaining)
	case FixedString:
		if d.FixedLen() > wire.DefaultMaxStringLen {
			return nil, wire.ErrSizeLimitExceeded
		}
		if err := spend(remaining, d.FixedLen()); err != nil {
			return nil, err
		}
		b, err := r.ReadRaw(d.FixedLen())
		return string(b), err
	case Enum8, Enum16:
		var code int16
		var err error
		if d.Kind() == Enum8 {
			var small int8
			small, err = r.ReadInt8()
			code = int16(small)
		} else {
			code, err = r.ReadInt16()
		}
		if err != nil {
			return nil, err
		}
		m, err := enumValue(d, code)
		return m.Name, err
	case Decimal:
		spec := d.DecimalSpec()
		n, err := spec.ByteWidth()
		if err != nil {
			return nil, err
		}
		return readBinary(r, n, spec.ReadBinary)
	case IPv4:
		ip, err := r.ReadUInt32()
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], ip)
		return netip.AddrFrom4(b), err
	case IPv6:
		b, err := r.ReadRaw(16)
		if err != nil {
			return nil, err
		}
		return netip.AddrFrom16([16]byte(b)), nil
	case Date:
		days, err := r.ReadUInt16()
		return cktype.Date(days), err
	case DateTime, DateTime32:
		loc, err := d.Location()
		if err != nil {
			return nil, err
		}
		secs, err := r.ReadUInt32()
		return time.Unix(int64(secs), 0).In(loc), err
	case Point:
		return readGeoPoint(r, remaining)
	case Ring:
		return readGeoPoints[cktype.Ring](r, remaining)
	case LineString:
		return readGeoPoints[cktype.LineString](r, remaining)
	case MultiPoint:
		return readGeoPoints[cktype.MultiPoint](r, remaining)
	case MultiLineString:
		return readGeoNested[cktype.MultiLineString](r, remaining, readGeoPoints[cktype.LineString])
	case Polygon:
		return readGeoNested[cktype.Polygon](r, remaining, readGeoPoints[cktype.Ring])
	case MultiPolygon:
		return readGeoNested[cktype.MultiPolygon](r, remaining, func(r *wire.Reader, rem *int) (cktype.Polygon, error) {
			return readGeoNested[cktype.Polygon](r, rem, readGeoPoints[cktype.Ring])
		})
	case Geometry:
		return readGeometry(r, remaining)
	case DateTime64:
		spec, err := d.DateTime64Spec()
		if err != nil {
			return nil, err
		}
		return readBinary(r, 8, spec.ReadBinary)
	case Time:
		secs, err := r.ReadInt32()
		if err != nil {
			return nil, err
		}
		return cktype.NewTime(secs)
	case Time64:
		spec := cktype.Time64Spec{Precision: d.precision}
		return readBinary(r, 8, spec.ReadBinary)
	}
	return nil, fmt.Errorf("chtype: unsupported RowBinary type %s", d.Kind())
}

func readBinary[T any](r *wire.Reader, n int, decode func([]byte) (T, int, error)) (any, error) {
	b, err := r.ReadRaw(n)
	if err != nil {
		return nil, err
	}
	v, _, err := decode(b)
	return v, err
}
