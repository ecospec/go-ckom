package nativeblock

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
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
func (c *fieldColumn[T, C]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *fieldColumn[T, C]) encode(w output) error {
	var codec C
	return encodeBinaryValues(w, c.Data, codec.width(), codec.appendField)
}
func (c *fieldColumn[T, C]) DecodeColumn(r *wire.Reader, rows int) error {
	var codec C
	return decodeFixedFields(&c.values, r, rows, codec.width(), codec.readField)
}

type fixedValue interface {
	~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64 | ~[2]uint64 | ~[4]uint64 | ~[16]byte
}

type fixed[T fixedValue] struct{ values[T] }

func (c *fixed[T]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *fixed[T]) encode(w output) error             { return writeFixed(w, c.Data) }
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

func (c *ColString) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColString) encode(w output) error             { return encodeValues(w, c.Data, output.str) }
func (c *ColString) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	c.Reset()
	var arena []byte
	ends := make([]int, 0, min(rows, 256))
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
func (c *ColFixedString) appendDefault() error              { return c.AppendAny("") }
func (c *ColFixedString) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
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
type uuidCodec struct{}

func (uuidCodec) name() string { return "UUID" }
func (uuidCodec) width() int   { return 16 }
func (uuidCodec) appendField(b []byte, v cktype.UUID) ([]byte, error) {
	return v.AppendClickHouseBinary(b), nil
}
func (uuidCodec) readField(b []byte) (cktype.UUID, int, error) {
	return cktype.ReadUUIDClickHouseBinary(b)
}
func (c *ColUUID) DecodeColumn(r *wire.Reader, rows int) error {
	if rows > 0 && !r.AllowsAllocation(16) {
		return wire.ErrSizeLimitExceeded
	}
	return c.fieldColumn.DecodeColumn(r, rows)
}

type ColIPv4 struct {
	fieldColumn[netip.Addr, ipv4Codec]
}
type ColIPv6 struct {
	fieldColumn[netip.Addr, ipv6Codec]
}
type ipv4Codec struct{}
type ipv6Codec struct{}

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
	values[time.Time]
	Location *time.Location
	zone     string
}

func (c *ColDateTime) Type() string {
	return temporalType("DateTime", "", c.zone, c.Location)
}
func (c *ColDateTime) appendDefault() error { return c.AppendAny(time.Unix(0, 0).UTC()) }
func (c *ColDateTime) AppendAny(v any) error {
	t, ok := v.(time.Time)
	if !ok {
		return badValue(c.Type(), v)
	}
	return c.appendTime(t)
}
func (c *ColDateTime) appendTime(t time.Time) error {
	if n := t.Unix(); n < 0 || n > math.MaxUint32 {
		return badValue(c.Type(), t)
	}
	c.Data = append(c.Data, time.Unix(t.Unix(), 0).In(location(c.Location)))
	return nil
}
func (c *ColDateTime) AppendTimes(times []time.Time) error {
	return appendTimes(&c.values, times, c.appendTime)
}
func (c *ColDateTime) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColDateTime) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 4, func(b []byte, t time.Time) ([]byte, error) {
		if n := t.Unix(); n >= 0 && n <= math.MaxUint32 {
			return binary.LittleEndian.AppendUint32(b, uint32(n)), nil
		}
		return b, badValue(c.Type(), t)
	})
}
func (c *ColDateTime) DecodeColumn(r *wire.Reader, rows int) error {
	loc := location(c.Location)
	return decodeFixedFields(&c.values, r, rows, 4, func(b []byte) (time.Time, int, error) {
		return time.Unix(int64(binary.LittleEndian.Uint32(b)), 0).In(loc), 4, nil
	})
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
		arg += quoteType(zone)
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

func (c *ColDateTime64) appendDefault() error              { return c.AppendAny(cktype.DateTime64{}) }
func (c *ColDateTime64) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColDateTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 8, c.spec().AppendBinary)
}
func (c *ColDateTime64) DecodeColumn(r *wire.Reader, rows int) error {
	return decodeBinaryValues(&c.values, r, rows, 8, c.spec().ReadBinary)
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
func (c *ColTime64) appendDefault() error              { return c.AppendAny(cktype.Time64{}) }
func (c *ColTime64) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 8, c.spec().AppendBinary)
}
func (c *ColTime64) DecodeColumn(r *wire.Reader, rows int) error {
	return decodeBinaryValues(&c.values, r, rows, 8, c.spec().ReadBinary)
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

func decodeBinaryValues[T any](v *values[T], r *wire.Reader, rows, size int, decode func([]byte) (T, int, error)) error {
	if rows > 0 && !r.AllowsAllocation(size) {
		return wire.ErrSizeLimitExceeded
	}
	return decodeFixedFields(v, r, rows, size, decode)
}

func decodeFixedFields[T any](v *values[T], r *wire.Reader, rows, size int, decode func([]byte) (T, int, error)) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	v.Reset()
	var buf [4096]byte
	for left := rows; left > 0; {
		n := min(left, len(buf)/size)
		raw := buf[:n*size]
		if err := r.ReadFull(raw); err != nil {
			return err
		}
		v.Data = slices.Grow(v.Data, n)
		for field := range slices.Chunk(raw, size) {
			x, _, err := decode(field)
			if err != nil {
				return err
			}
			v.Data = append(v.Data, x)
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
func (c *ColNothing) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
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

func quoteType(s string) string {
	out := []byte{39}
	for i := range len(s) {
		b := s[i]
		switch {
		case b == 39 || b == 92:
			out = append(out, 92, b)
		case b < 32 || b == 127:
			out = fmt.Appendf(out, "\\x%02X", b)
		default:
			out = append(out, b)
		}
	}
	return string(append(out, 39))
}

func descriptorLocation(d chtype.TypeDesc) (*time.Location, error) {
	if d.Timezone() == "" {
		return nil, nil
	}
	return d.Location()
}
