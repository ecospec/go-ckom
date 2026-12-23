package nativeblock

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

type fieldCodec[T any] interface {
	name() string
	width() int
	appendField([]byte, T) ([]byte, error)
	readField([]byte) (T, int, error)
}

type fieldColumn[T any, C fieldCodec[T]] struct{ values[T] }

func (*fieldColumn[T, C]) Type() string {
	var codec C
	return codec.name()
}
func (c *fieldColumn[T, C]) encode(w output) error {
	var codec C
	return encodeBinaryValues(w, c.Data, codec.width(), codec.appendField)
}
func (c *fieldColumn[T, C]) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *fieldColumn[T, C]) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	var codec C
	return decodeFixedFieldsMasked(&c.values, r, rows, codec.width(), nulls, codec.readField)
}

type fixedValue interface {
	~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64 | ~[2]uint64 | ~[4]uint64 | ~[16]byte
}

type fixed[T fixedValue] struct{ values[T] }

func (c *fixed[T]) Reset() { c.Data = c.Data[:0] }

func (c *fixed[T]) AppendSlice(src []T) { c.Data = append(c.Data, src...) }

func (c *fixed[T]) encode(w output) error { return writeFixed(w, c.Data) }
func (c *fixed[T]) DecodeColumn(r *wire.Reader, rows int) error {
	if width := fixedWidth[T](); width > 8 && !r.AllowsAllocation(width) && rows > 0 {
		return wire.ErrSizeLimitExceeded
	}
	return readFixed(&c.values, r, rows, nil)
}

func writeFixed[T fixedValue](w output, data []T) error {
	if w.validating || len(data) == 0 {
		return w.Err()
	}
	if littleEndian {
		return w.raw(fixedBytes(data))
	}
	var buf [4096]byte
	width := fixedWidth[T]()
	for len(data) > 0 {
		n := min(len(data), len(buf)/width)
		part := buf[:n*width]
		if _, err := binary.Encode(part, binary.LittleEndian, data[:n]); err != nil {
			return err
		}
		if err := w.raw(part); err != nil {
			return err
		}
		data = data[n:]
	}
	return w.Err()
}

func readFixed[T fixedValue](v *values[T], r *wire.Reader, rows int, check func([]T) error) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	v.Reset()
	// Grow incrementally so a truncated block cannot allocate for every declared row.
	width := fixedWidth[T]()
	const chunkSize = 32 << 10
	chunk := chunkSize / width
	for i := 0; i < rows; i += chunk {
		n := min(rows-i, chunk)
		v.Data = slices.Grow(v.Data, n)
		part := v.Data[i : i+n]
		if littleEndian {
			if err := r.ReadFull(fixedBytes(part)); err != nil {
				return err
			}
		} else {
			if err := binary.Read(r, binary.LittleEndian, part); err != nil {
				return err
			}
		}
		if check != nil {
			if err := check(part); err != nil {
				return err
			}
		}
		v.Data = v.Data[:i+n]
	}
	return nil
}

type ColString struct{ values[string] }

func (*ColString) Type() string { return "String" }
func (c *ColString) AppendAny(v any) error {
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	s, ok := v.(string)
	if !ok {
		return badValue(c.Type(), v)
	}
	if len(s) > wire.DefaultMaxStringLen {
		return wire.ErrSizeLimitExceeded
	}
	c.Data = append(c.Data, s)
	return nil
}

func (c *ColString) AppendStrings(src []string) error {
	for _, s := range src {
		if len(s) > wire.DefaultMaxStringLen {
			return wire.ErrSizeLimitExceeded
		}
	}
	c.Data = append(c.Data, src...)
	return nil
}

func (c *ColString) encode(w output) error {
	if w.validating {
		for _, s := range c.Data {
			if len(s) > wire.DefaultMaxStringLen {
				return wire.ErrSizeLimitExceeded
			}
		}
		return w.Err()
	}
	if !w.stream {
		return w.WriteStrings(c.Data)
	}
	for _, s := range c.Data {
		if len(s) > flushSize {
			if err := w.str(s); err != nil {
				return err
			}
		} else if err := w.WriteString(s); err != nil {
			return err
		}
		if err := w.progress(); err != nil {
			return err
		}
	}
	return w.Err()
}
func (c *ColString) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	c.Reset()
	capacity := min(rows, 4096)
	arena := make([]byte, 0, capacity*16)
	ends := make([]int, 0, capacity)
	for range rows {
		next, err := r.ReadStringAppend(arena)
		if err != nil {
			c.setArena(arena, ends)
			return err
		}
		arena = next
		ends = append(ends, len(arena))
	}
	c.setArena(arena, ends)
	return nil
}

func (c *ColString) setArena(arena []byte, ends []int) {
	c.Data = slices.Grow(c.Data, len(ends))
	start := 0
	for _, end := range ends {
		c.Data = append(c.Data, arenaString(arena[start:end]))
		start = end
	}
}

type ColFixedString struct {
	values[string]
	Size int
}

func (c *ColFixedString) Type() string { return fmt.Sprintf("FixedString(%d)", c.Size) }
func (c *ColFixedString) size() error {
	if c.Size <= 0 || c.Size > wire.DefaultMaxStringLen {
		return fmt.Errorf("nativeblock: invalid FixedString size %d: %w", c.Size, wire.ErrSizeLimitExceeded)
	}
	return nil
}
func (c *ColFixedString) AppendAny(v any) error {
	if err := c.size(); err != nil {
		return err
	}
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	s, ok := v.(string)
	if !ok || len(s) > c.Size {
		return badValue(c.Type(), v)
	}
	if len(s) < c.Size {
		padded := make([]byte, c.Size)
		copy(padded, s)
		s = string(padded)
	}
	c.Data = append(c.Data, s)
	return nil
}
func (c *ColFixedString) appendDefault() error { return c.AppendAny("") }
func (c *ColFixedString) encode(w output) error {
	if err := c.size(); err != nil {
		return err
	}
	return encodeValues(w, c.Data, func(w output, s string) error {
		if len(s) != c.Size {
			return fmt.Errorf("nativeblock: FixedString(%d) buffer contains %d bytes", c.Size, len(s))
		}
		return w.rawString(s)
	})
}
func (c *ColFixedString) DecodeColumn(r *wire.Reader, rows int) error {
	if err := c.size(); err != nil {
		return err
	}
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	if rows > wire.DefaultMaxBufferLen/c.Size || rows > 0 && !r.AllowsAllocation(c.Size) {
		return wire.ErrSizeLimitExceeded
	}
	c.Reset()
	for left := rows; left > 0; {
		n := min(left, max(1, flushSize/c.Size))
		arena := make([]byte, n*c.Size)
		if err := r.ReadFull(arena); err != nil {
			return err
		}
		for field := range slices.Chunk(arena, c.Size) {
			c.Data = append(c.Data, arenaString(field))
		}
		left -= n
	}
	return nil
}

type ColUUID struct {
	fieldColumn[cktype.UUID, uuidCodec]
}

func (c *ColUUID) AppendSlice(src []cktype.UUID) { c.Data = append(c.Data, src...) }

type uuidCodec struct{}

var _ fieldCodec[cktype.UUID] = uuidCodec{}

func (uuidCodec) name() string { return "UUID" }
func (uuidCodec) width() int   { return 16 }
func (uuidCodec) appendField(b []byte, v cktype.UUID) ([]byte, error) {
	return v.AppendClickHouseBinary(b), nil
}
func (uuidCodec) readField(b []byte) (cktype.UUID, int, error) {
	return cktype.ReadUUIDClickHouseBinary(b)
}
func (c *ColUUID) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *ColUUID) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if rows > 0 && !r.AllowsAllocation(16) {
		return wire.ErrSizeLimitExceeded
	}
	return c.fieldColumn.decodeColumnMasked(r, rows, nulls)
}

type ColIPv4 struct {
	fieldColumn[netip.Addr, ipv4Codec]
}
type ColIPv6 struct {
	fieldColumn[netip.Addr, ipv6Codec]
}
type ipv4Codec struct{}
type ipv6Codec struct{}

var (
	_ fieldCodec[netip.Addr] = ipv4Codec{}
	_ fieldCodec[netip.Addr] = ipv6Codec{}
)

func (ipv4Codec) name() string { return "IPv4" }
func (ipv6Codec) name() string { return "IPv6" }
func (ipv4Codec) width() int   { return 4 }
func (ipv6Codec) width() int   { return 16 }
func (ipv4Codec) readField(b []byte) (netip.Addr, int, error) {
	var a [4]byte
	binary.BigEndian.PutUint32(a[:], binary.LittleEndian.Uint32(b))
	return netip.AddrFrom4(a), 4, nil
}
func (ipv4Codec) appendField(b []byte, v netip.Addr) ([]byte, error) {
	if !v.Is4() {
		return b, fmt.Errorf("nativeblock: IPv4 requires a native IPv4 address")
	}
	a := v.As4()
	return binary.LittleEndian.AppendUint32(b, binary.BigEndian.Uint32(a[:])), nil
}
func (ipv6Codec) readField(b []byte) (netip.Addr, int, error) {
	return netip.AddrFrom16([16]byte(b)), 16, nil
}
func (ipv6Codec) appendField(b []byte, v netip.Addr) ([]byte, error) {
	if !v.Is6() || v.Zone() != "" {
		return b, fmt.Errorf("nativeblock: IPv6 requires an unzoned IPv6 address")
	}
	a := v.As16()
	return append(b, a[:]...), nil
}
func (c *ColIPv4) AppendAny(v any) error {
	ip, ok := v.(netip.Addr)
	if !ok || !ip.Is4() {
		return badValue(c.Type(), v)
	}
	return c.values.AppendAny(ip)
}
func (c *ColIPv6) AppendAny(v any) error {
	ip, ok := v.(netip.Addr)
	if !ok || !ip.Is6() || ip.Zone() != "" {
		return badValue(c.Type(), v)
	}
	return c.values.AppendAny(ip)
}
func (c *ColIPv4) appendDefault() error { return c.AppendAny(netip.IPv4Unspecified()) }
func (c *ColIPv6) appendDefault() error { return c.AppendAny(netip.IPv6Unspecified()) }

type ColDateTime struct {
	ticks    fixed[uint32]
	Location *time.Location
	decl     string
}

func (c *ColDateTime) Type() string {
	if c.decl != "" {
		return c.decl
	}
	return temporalType("DateTime", "", "", c.Location)
}
func (c *ColDateTime) Rows() int        { return c.ticks.Rows() }
func (c *ColDateTime) capacity() int    { return c.ticks.capacity() }
func (c *ColDateTime) Reset()           { c.ticks.Reset() }
func (c *ColDateTime) truncate(n int)   { c.ticks.Data = c.ticks.Data[:n] }
func (c *ColDateTime) RowAny(i int) any { return c.At(i) }
func (c *ColDateTime) At(i int) time.Time {
	return time.Unix(int64(c.ticks.At(i)), 0).In(location(c.Location))
}
func (c *ColDateTime) appendDefault() error {
	c.ticks.Data = append(c.ticks.Data, 0)
	return nil
}
func (c *ColDateTime) AppendAny(v any) error {
	t, ok := v.(time.Time)
	if !ok {
		return badValue(c.Type(), v)
	}
	return c.AppendTimes([]time.Time{t})
}
func (c *ColDateTime) AppendTimes(times []time.Time) error {
	start := c.Rows()
	data := slices.Grow(c.ticks.Data, len(times))[:start+len(times)]
	for i, t := range times {
		n := t.Unix()
		if n < 0 || n > math.MaxUint32 {
			return badValue(c.Type(), t)
		}
		data[start+i] = uint32(n)
	}
	c.ticks.Data = data
	return nil
}
func (c *ColDateTime) encode(w output) error { return c.ticks.encode(w) }
func (c *ColDateTime) DecodeColumn(r *wire.Reader, rows int) error {
	return c.ticks.DecodeColumn(r, rows)
}

func location(loc *time.Location) *time.Location {
	if loc == nil {
		return time.UTC
	}
	return loc
}

// A location supplied by inference may be nil only when the type omits a zone.
func temporalType(kind, arg, zone string, loc *time.Location) string {
	if zone == "" && loc != nil {
		zone = loc.String()
	}
	if zone != "" {
		if arg != "" {
			arg += ", "
		}
		arg += chtype.QuoteTypeLiteral(zone)
	}
	if arg == "" {
		return kind
	}
	return kind + "(" + arg + ")"
}

type ColDateTime64 struct {
	values[cktype.DateTime64]
	Precision uint8
	Location  *time.Location
	zone      string
}

func (c *ColDateTime64) Type() string {
	return temporalType("DateTime64", strconv.Itoa(int(c.Precision)), c.zone, c.Location)
}
func (c *ColDateTime64) spec() cktype.DateTime64Spec {
	return cktype.DateTime64Spec{Precision: c.Precision, Location: c.Location, WideRange: true}
}
func (c *ColDateTime64) AppendAny(v any) error {
	switch t := v.(type) {
	case cktype.DateTime64:
		return appendConverted(&c.values, t, c.spec().AppendBinary, c.spec().ReadBinary)
	case time.Time:
		return c.appendTime(t)
	default:
		return badValue(c.Type(), v)
	}
}
func (c *ColDateTime64) appendTime(t time.Time) error {
	d, err := cktype.NewDateTime64(t, c.Precision, cktype.WithWideRange(), cktype.WithExactSubseconds(), cktype.WithLocation(c.Location))
	if err == nil {
		c.Data = append(c.Data, d)
	}
	return err
}
func (c *ColDateTime64) AppendTimes(times []time.Time) error {
	return appendTimes(&c.values, times, c.appendTime)
}
func appendTimes[T any](dst *values[T], times []time.Time, appendTime func(time.Time) error) error {
	start := dst.Rows()
	dst.Data = slices.Grow(dst.Data, len(times))
	for _, t := range times {
		if err := appendTime(t); err != nil {
			dst.truncate(start)
			return err
		}
	}
	return nil
}

func (c *ColDateTime64) appendDefault() error { return c.AppendAny(cktype.DateTime64{}) }
func (c *ColDateTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 8, c.spec().AppendBinary)
}
func (c *ColDateTime64) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *ColDateTime64) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if c.Precision > 9 {
		return fmt.Errorf("nativeblock: invalid DateTime64 precision %d", c.Precision)
	}
	return decodeBinaryValuesMasked(&c.values, r, rows, 8, nulls, c.spec().ReadBinary)
}

type ColTime64 struct {
	values[cktype.Time64]
	Precision uint8
}

func (c *ColTime64) Type() string            { return fmt.Sprintf("Time64(%d)", c.Precision) }
func (c *ColTime64) spec() cktype.Time64Spec { return cktype.Time64Spec{Precision: c.Precision} }
func (c *ColTime64) AppendAny(v any) error {
	t, ok := v.(cktype.Time64)
	if !ok {
		return badValue(c.Type(), v)
	}
	return appendConverted(&c.values, t, c.spec().AppendBinary, c.spec().ReadBinary)
}
func (c *ColTime64) appendDefault() error { return c.AppendAny(cktype.Time64{}) }
func (c *ColTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 8, c.spec().AppendBinary)
}
func (c *ColTime64) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *ColTime64) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if c.Precision > 9 {
		return fmt.Errorf("nativeblock: invalid Time64 precision %d", c.Precision)
	}
	return decodeBinaryValuesMasked(&c.values, r, rows, 8, nulls, c.spec().ReadBinary)
}

func appendConverted[T any](dst *values[T], v T, encode func([]byte, T) ([]byte, error), decode func([]byte) (T, int, error)) error {
	var buf [32]byte
	b, err := encode(buf[:0], v)
	if err != nil {
		return err
	}
	v, _, err = decode(b)
	if err == nil {
		dst.Data = append(dst.Data, v)
	}
	return err
}
func encodeBinaryValues[T any](w output, data []T, size int, encode func([]byte, T) ([]byte, error)) error {
	var buf [4096]byte
	raw := buf[:0]
	for _, v := range data {
		var err error
		raw, err = encode(raw, v)
		if err != nil {
			return err
		}
		if len(raw)+size > len(buf) {
			if err := w.raw(raw); err != nil {
				return err
			}
			raw = raw[:0]
		}
	}
	return w.raw(raw)
}

func decodeBinaryValuesMasked[T any](v *values[T], r *wire.Reader, rows, size int, nulls []byte, decode func([]byte) (T, int, error)) error {
	if rows > 0 && !r.AllowsAllocation(size) {
		return wire.ErrSizeLimitExceeded
	}
	return decodeFixedFieldsMasked(v, r, rows, size, nulls, decode)
}

func decodeFixedFieldsMasked[T any](v *values[T], r *wire.Reader, rows, size int, nulls []byte, decode func([]byte) (T, int, error)) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	v.Reset()
	var buf [4096]byte
	idx := 0
	for left := rows; left > 0; {
		n := min(left, len(buf)/size)
		raw := buf[:n*size]
		if err := r.ReadFull(raw); err != nil {
			return err
		}
		v.Data = slices.Grow(v.Data, n)
		for field := range slices.Chunk(raw, size) {
			if nulls != nil && nulls[idx] != 0 {
				var zero T
				v.Data = append(v.Data, zero)
			} else {
				x, _, err := decode(field)
				if err != nil {
					return err
				}
				v.Data = append(v.Data, x)
			}
			idx++
		}
		left -= n
	}
	return nil
}

type ColNothing struct{ rows int }

func (*ColNothing) Type() string           { return "Nothing" }
func (c *ColNothing) Rows() int            { return c.rows }
func (c *ColNothing) Reset()               { c.rows = 0 }
func (*ColNothing) RowAny(int) any         { return nil }
func (c *ColNothing) truncate(rows int)    { c.rows = rows }
func (c *ColNothing) appendDefault() error { c.rows++; return nil }
func (c *ColNothing) AppendAny(v any) error {
	if v != nil {
		return badValue(c.Type(), v)
	}
	return c.appendDefault()
}
func (c *ColNothing) encode(w output) error {
	var buf [4096]byte
	for left := c.rows; left > 0; left -= len(buf) {
		if err := w.raw(buf[:min(left, len(buf))]); err != nil {
			return err
		}
	}
	return w.Err()
}
func (c *ColNothing) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	var b [4096]byte
	for left := rows; left > 0; left -= len(b) {
		if err := r.ReadFull(b[:min(left, len(b))]); err != nil {
			return err
		}
	}
	c.rows = rows
	return nil
}

func descriptorLocation(d chtype.TypeDesc) (*time.Location, error) {
	if d.Timezone() == "" {
		return nil, nil
	}
	return d.Location()
}
