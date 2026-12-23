package chtype

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"reflect"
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
	_ = w.WriteLen(len(cols))
	for _, col := range cols {
		_ = w.WriteString(col.Name)
	}
	for _, col := range cols {
		_ = w.WriteString(col.Type.Format())
	}
	return w.Err()
}

func ReadRowBinaryHeader(r *wire.Reader) ([]ColumnSchema, error) {
	n, err := r.ReadLen()
	if err != nil {
		return nil, err
	}
	if n > maxHeaderColumns {
		return nil, wire.ErrSizeLimitExceeded
	}
	cols, remaining := make([]ColumnSchema, 0, min(n, 64)), wire.DefaultMaxBufferLen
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
		if cols[i].Type, err = Parse(typ); err != nil {
			return nil, fmt.Errorf("chtype: type for column %q: %w", cols[i].Name, err)
		}
	}
	return cols, nil
}

// WriteRowBinaryValue validates the entire field before writing to w.
func WriteRowBinaryValue(w *wire.Writer, desc TypeDesc, val any) error {
	if err := w.Err(); err != nil {
		return err
	}
	b, budget := rowBuffer{limit: wire.DefaultMaxBufferLen, trackStrings: true}, maxCollectionItems
	if err := b.encode(desc, val, &budget); err != nil {
		return err
	}
	start := 0
	for _, field := range b.strings {
		if start < field.start {
			_ = w.WriteRaw(b.data[start:field.start])
		}
		_ = w.WriteString(field.text)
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
func (b *rowBuffer) putByte(v byte) error { return b.raw([]byte{v}) }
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
		b.data = append(slices.Grow(b.data, n), s...)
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
	for d = storageCore(d); d.Kind() == Nullable; d = storageCore(d.Elem()) {
		if v == nil {
			return b.putByte(1)
		}
		if err := b.putByte(0); err != nil {
			return err
		}
	}
	if d.Kind() == Nothing || d.Kind() == Null {
		if v != nil {
			return valueError(d, v)
		}
		return nil
	}
	if v == nil || isNullTagged(d.Kind(), v) {
		if d.Kind() == Geometry || d.Kind() == Variant {
			return b.putByte(0xFF)
		}
		return valueError(d, v)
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
			if err := b.encode(d.item(i), items.Index(i).Interface(), budget); err != nil {
				return fmt.Errorf("chtype: %s item %d: %w", d.Kind(), i, err)
			}
		}
		return nil
	case Variant:
		xv, ok := v.(cktype.Variant)
		if !ok {
			return valueError(d, v)
		}
		if len(d.args) >= 0xFF {
			return fmt.Errorf("chtype: Variant member count %d exceeds 254", len(d.args))
		}
		idx, member, payload, err := resolveTaggedMember(d, xv.Type(), xv.Value())
		if err != nil {
			return err
		}
		if err := b.putByte(byte(idx)); err != nil {
			return err
		}
		return b.encode(member, payload, budget)
	case Map:
		return b.encodeMap(d, v, budget)
	default:
		return b.scalar(d, v)
	}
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
	encodeEntry := func(dst *rowBuffer, e cktype.MapEntry[any, any]) error {
		if err := dst.encode(d.Key(), e.Key, budget); err != nil {
			return fmt.Errorf("chtype: Map key: %w", err)
		}
		if err := dst.encode(d.Value(), e.Value, budget); err != nil {
			return fmt.Errorf("chtype: Map value: %w", err)
		}
		return nil
	}
	if !unordered {
		for _, entry := range entries {
			if err := encodeEntry(b, entry); err != nil {
				return err
			}
		}
		return nil
	}
	pairs, remaining := make([]rowBuffer, 0, len(entries)), b.remaining()
	for _, entry := range entries {
		pair := rowBuffer{limit: remaining, trackStrings: b.trackStrings}
		if err := encodeEntry(&pair, entry); err != nil {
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
		tag := slices.IndexFunc(geoTagKinds[:], func(k Kind) bool { return k.String() == v.Type() })
		if tag < 0 {
			return fmt.Errorf("chtype: unsupported Geometry member %q", v.Type())
		}
		if err := b.putByte(byte(tag)); err != nil {
			return err
		}
		return b.encodeGeo(v.Value())
	case EnumMember:
		buf = appendUInt(buf, uint64(v.Value), typeSpecs[d.Kind()].bits)
	case interface{ AppendBinary([]byte) ([]byte, error) }:
		buf, err = v.AppendBinary(buf)
	default:
		err = fmt.Errorf("chtype: unsupported RowBinary type %s", d.Kind())
	}
	if err != nil {
		return err
	}
	return b.raw(buf)
}

func appendUInt(dst []byte, n uint64, bits int) []byte {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	return append(dst, b[:bits/8]...)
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

var geoTagKinds = [...]Kind{LineString, MultiLineString, MultiPolygon, Point, Polygon, Ring, MultiPoint}

func (b *rowBuffer) encodeGeo(v any) error {
	if p, ok := v.(cktype.Point); ok {
		var buf [16]byte
		raw, err := p.AppendBinary(buf[:0])
		if err != nil {
			return err
		}
		return b.raw(raw)
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice {
		return fmt.Errorf("chtype: unsupported RowBinary geometry %T", v)
	}
	if err := b.length(rv.Len()); err != nil {
		return err
	}
	for i := range rv.Len() {
		if err := b.encodeGeo(rv.Index(i).Interface()); err != nil {
			return err
		}
	}
	return nil
}

// ReadRowBinaryValue decodes one field.
func ReadRowBinaryValue(r *wire.Reader, desc TypeDesc) (any, error) {
	budget := rowReadBudget{items: maxCollectionItems, bytes: wire.DefaultMaxBufferLen}
	return readValue(r, desc, &budget)
}

type rowReadBudget struct{ items, bytes int }

func readValue(r *wire.Reader, d TypeDesc, budget *rowReadBudget) (any, error) {
	for d = storageCore(d); d.Kind() == Nullable; d = storageCore(d.Elem()) {
		if null, err := r.ReadBool(); err != nil || null {
			return nil, err
		}
		if k := storageCore(d.Elem()).Kind(); k == Nothing || k == Null {
			return nil, fmt.Errorf("chtype: present Nullable(%s) has no value", d.Elem().Kind())
		}
	}
	switch d.Kind() {
	case Nothing, Null:
		return nil, nil
	case Array, Tuple, Nested:
		n := len(d.fields)
		if d.Kind() != Tuple {
			var err error
			if n, err = r.ReadLen(); err != nil {
				return nil, err
			}
		}
		if err := spend(&budget.items, n); err != nil {
			return nil, err
		}
		out := make([]any, 0, min(n, 64))
		for i := range n {
			v, err := readValue(r, d.item(i), budget)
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
		switch elem := d.Elem(); elem.Kind() {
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

func readGeoType(r *wire.Reader, t reflect.Type, rem *int) (any, error) {
	if t == reflect.TypeFor[cktype.Point]() {
		if err := spend(rem, 16); err != nil {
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
	n, err := r.ReadLen()
	if err != nil {
		return nil, err
	}
	if n > maxCollectionItems {
		return nil, wire.ErrSizeLimitExceeded
	}
	out := reflect.MakeSlice(t, 0, min(n, 64))
	for range n {
		item, err := readGeoType(r, t.Elem(), rem)
		if err != nil {
			return nil, err
		}
		out = reflect.Append(out, reflect.ValueOf(item))
	}
	return out.Interface(), nil
}

func readScalar(r *wire.Reader, d TypeDesc, remaining *int) (any, error) {
	k := d.Kind()
	if spec := typeSpecs[k]; spec.read != nil {
		return spec.read(r, spec.bits/8)
	}
	if unit, ok := k.IntervalUnit(); ok {
		n, err := r.ReadInt64()
		if err != nil {
			return nil, err
		}
		return cktype.NewInterval(n, unit)
	}
	switch k {
	case BFloat16:
		b, err := r.ReadUInt16()
		return cktype.BFloat16FromBits(b), err
	case Date:
		days, err := r.ReadUInt16()
		return cktype.Date(days), err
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
	case Time:
		secs, err := r.ReadInt32()
		if err != nil {
			return nil, err
		}
		return cktype.NewTime(secs)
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
		if k == Enum8 {
			v, e := r.ReadInt8()
			code, err = int16(v), e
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
	case DateTime, DateTime32:
		loc, err := d.Location()
		if err != nil {
			return nil, err
		}
		secs, err := r.ReadUInt32()
		return time.Unix(int64(secs), 0).In(loc), err
	case Point, Ring, LineString, MultiPoint, MultiLineString, Polygon, MultiPolygon:
		return readGeoType(r, geoReflectTypes[k], remaining)
	case Geometry:
		tag, err := r.ReadByte()
		if err != nil {
			return cktype.Geometry{}, err
		}
		if tag == 0xFF {
			return cktype.NullGeometry(), nil
		}
		if int(tag) >= len(geoTagKinds) {
			return cktype.Geometry{}, fmt.Errorf("chtype: invalid Geometry RowBinary tag %d", tag)
		}
		val, err := readGeoType(r, geoReflectTypes[geoTagKinds[tag]], remaining)
		if err != nil {
			return cktype.Geometry{}, err
		}
		return cktype.NewGeometry(val)
	case DateTime64:
		spec, err := d.DateTime64Spec()
		if err != nil {
			return nil, err
		}
		return readBinary(r, 8, spec.ReadBinary)
	case Time64:
		return readBinary(r, 8, (cktype.Time64Spec{Precision: d.precision}).ReadBinary)
	}
	return nil, fmt.Errorf("chtype: unsupported RowBinary type %s", k)
}

func readBinary[T any](r *wire.Reader, n int, decode func([]byte) (T, int, error)) (any, error) {
	b, err := r.ReadRaw(n)
	if err != nil {
		return nil, err
	}
	v, _, err := decode(b)
	return v, err
}
