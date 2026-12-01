package nativeblock

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type scalarCodec[T any] interface {
	name() string
	read(*wire.Reader) (T, error)
	write(output, T) error
}

type scalar[T any, C scalarCodec[T]] struct{ values[T] }

func (*scalar[T, C]) Type() string {
	var codec C
	return codec.name()
}
func (c *scalar[T, C]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *scalar[T, C]) encode(w output) error {
	var codec C
	return encodeValues(w, c.Data, codec.write)
}
func (c *scalar[T, C]) DecodeColumn(r *wire.Reader, rows int) error {
	var codec C
	return decodeValues(&c.values, r, rows, codec.read)
}

func binaryWrite[T any](w output, v T, add func(T, []byte) ([]byte, error)) error {
	var buf [32]byte
	b, err := add(v, buf[:0])
	if err != nil {
		return err
	}
	return w.raw(b)
}

func binaryRead[T any](r *wire.Reader, n int, read func([]byte) (T, int, error)) (T, error) {
	b, err := r.ReadRaw(n)
	if err != nil {
		var zero T
		return zero, err
	}
	v, _, err := read(b)
	return v, err
}

type ColString struct{ scalar[string, stringCodec] }
type stringCodec struct{}

func (stringCodec) name() string                        { return "String" }
func (stringCodec) read(r *wire.Reader) (string, error) { return r.ReadString() }
func (stringCodec) write(w output, v string) error      { return w.str(v) }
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
		if w.validating {
			return w.Err()
		}
		// Strings are split by the streaming writer without retaining a whole column.
		for len(s) > 0 {
			n := min(len(s), flushSize)
			if err := w.raw([]byte(s[:n])); err != nil {
				return err
			}
			s = s[n:]
		}
		return nil
	})
}
func (c *ColFixedString) DecodeColumn(r *wire.Reader, rows int) error {
	if err := c.size(); err != nil {
		return err
	}
	if rows > wire.DefaultMaxBufferLen/c.Size {
		return wire.ErrSizeLimitExceeded
	}
	return decodeValues(&c.values, r, rows, func(r *wire.Reader) (string, error) {
		b, err := r.ReadRaw(c.Size)
		return string(b), err
	})
}

type ColUUID struct{ scalar[cktype.UUID, uuidCodec] }
type uuidCodec struct{}

func (uuidCodec) name() string { return "UUID" }
func (uuidCodec) read(r *wire.Reader) (cktype.UUID, error) {
	return binaryRead(r, 16, cktype.ReadUUIDClickHouseBinary)
}
func (uuidCodec) write(w output, v cktype.UUID) error {
	var b [16]byte
	return w.raw(v.AppendClickHouseBinary(b[:0]))
}

type ColIPv4 struct{ scalar[netip.Addr, ipv4Codec] }
type ColIPv6 struct{ scalar[netip.Addr, ipv6Codec] }
type ipv4Codec struct{}
type ipv6Codec struct{}

func (ipv4Codec) name() string { return "IPv4" }
func (ipv6Codec) name() string { return "IPv6" }
func (ipv4Codec) read(r *wire.Reader) (netip.Addr, error) {
	v, err := r.ReadUInt32()
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b), err
}
func (ipv4Codec) write(w output, v netip.Addr) error {
	if !v.Is4() {
		return fmt.Errorf("nativeblock: IPv4 requires a native IPv4 address")
	}
	b := v.As4()
	return w.WriteUInt32(binary.BigEndian.Uint32(b[:]))
}
func (ipv6Codec) read(r *wire.Reader) (netip.Addr, error) {
	var b [16]byte
	err := r.ReadFull(b[:])
	return netip.AddrFrom16(b), err
}
func (ipv6Codec) write(w output, v netip.Addr) error {
	if !v.Is6() || v.Zone() != "" {
		return fmt.Errorf("nativeblock: IPv6 requires an unzoned IPv6 address")
	}
	b := v.As16()
	return w.raw(b[:])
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
	if !ok || t.Unix() < 0 || t.Unix() > math.MaxUint32 {
		return badValue(c.Type(), v)
	}
	c.Data = append(c.Data, time.Unix(t.Unix(), 0).In(location(c.Location)))
	return nil
}
func (c *ColDateTime) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColDateTime) encode(w output) error {
	return encodeValues(w, c.Data, func(w output, t time.Time) error {
		if n := t.Unix(); n >= 0 && n <= math.MaxUint32 {
			return w.WriteUInt32(uint32(n))
		}
		return badValue(c.Type(), t)
	})
}
func (c *ColDateTime) DecodeColumn(r *wire.Reader, rows int) error {
	return decodeValues(&c.values, r, rows, func(r *wire.Reader) (time.Time, error) {
		n, err := r.ReadUInt32()
		return time.Unix(int64(n), 0).In(location(c.Location)), err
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
		d, err := cktype.NewDateTime64(t, c.Precision, cktype.WithWideRange(), cktype.WithExactSubseconds(), cktype.WithLocation(c.Location))
		if err != nil {
			return err
		}
		return c.values.AppendAny(d)
	default:
		return badValue(c.Type(), v)
	}
}
func (c *ColDateTime64) appendDefault() error              { return c.AppendAny(cktype.DateTime64{}) }
func (c *ColDateTime64) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *ColDateTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, c.spec().AppendBinary)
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
	return encodeBinaryValues(w, c.Data, c.spec().AppendBinary)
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
func encodeBinaryValues[T any](w output, data []T, encode func([]byte, T) ([]byte, error)) error {
	return encodeValues(w, data, func(w output, v T) error {
		var buf [32]byte
		b, err := encode(buf[:0], v)
		if err != nil {
			return err
		}
		return w.raw(b)
	})
}
func decodeBinaryValues[T any](v *values[T], r *wire.Reader, rows, size int, decode func([]byte) (T, int, error)) error {
	return decodeValues(v, r, rows, func(r *wire.Reader) (T, error) { return binaryRead(r, size, decode) })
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
