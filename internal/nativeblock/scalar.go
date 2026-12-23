package nativeblock

import (
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	"fmt"
	"math"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

type (
	ColInt8     = primitiveColumn[int8]
	ColInt16    = primitiveColumn[int16]
	ColInt32    = primitiveColumn[int32]
	ColInt64    = primitiveColumn[int64]
	ColUInt8    = primitiveColumn[uint8]
	ColUInt16   = primitiveColumn[uint16]
	ColUInt32   = primitiveColumn[uint32]
	ColUInt64   = primitiveColumn[uint64]
	ColFloat32  = primitiveColumn[float32]
	ColFloat64  = primitiveColumn[float64]
	ColInt128   = primitiveColumn[cktype.Int128]
	ColInt256   = primitiveColumn[cktype.Int256]
	ColUInt128  = primitiveColumn[cktype.UInt128]
	ColUInt256  = primitiveColumn[cktype.UInt256]
	ColBFloat16 = primitiveColumn[cktype.BFloat16]
)

type primitiveColumn[T fixedValue] struct{ fixed[T] }

func (*primitiveColumn[T]) Type() string { return chtype.GoScalarKind[T]().String() }

type ColDate struct{ fixed[cktype.Date] }
type ColDate32 struct{ fixed[cktype.Date32] }

func (*ColDate) Type() string   { return "Date" }
func (*ColDate32) Type() string { return "Date32" }
func (c *ColDate) AppendTimes(times []time.Time) error {
	return appendDates(&c.values, times, cktype.DateFromTime)
}
func (c *ColDate32) AppendTimes(times []time.Time) error {
	return appendDates(&c.values, times, func(t time.Time) (cktype.Date32, error) {
		return cktype.Date32FromTime(t, cktype.WithWideDateRange())
	})
}
func appendDates[T any](dst *values[T], times []time.Time, fromTime func(time.Time) (T, error)) error {
	start := dst.Rows()
	dst.Data = slices.Grow(dst.Data, len(times))
	for _, t := range times {
		date, err := fromTime(t)
		if err != nil {
			dst.truncate(start)
			return err
		}
		dst.Data = append(dst.Data, date)
	}
	return nil
}

type fieldSpec[T any] struct {
	name  string
	width int
	check func(T) error
	write func([]byte, T) ([]byte, error)
	read  func([]byte) (T, int, error)
}
type fieldCodec[T any] interface{ spec() fieldSpec[T] }
type fieldColumn[T any, C fieldCodec[T]] struct{ values[T] }

func (*fieldColumn[T, C]) field() fieldSpec[T] { var c C; return c.spec() }
func (c *fieldColumn[T, C]) Type() string      { return c.field().name }
func (c *fieldColumn[T, C]) AppendAny(v any) error {
	s := c.field()
	x, ok := v.(T)
	if !ok {
		return badValue(s.name, v)
	}
	if s.check != nil {
		if err := s.check(x); err != nil {
			return err
		}
	}
	c.Data = append(c.Data, x)
	return nil
}
func (c *fieldColumn[T, C]) validateEncode() error {
	if check := c.field().check; check != nil {
		for _, v := range c.Data {
			if err := check(v); err != nil {
				return err
			}
		}
	}
	return nil
}
func (c *fieldColumn[T, C]) encode(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	s := c.field()
	return encodeBinaryValues(w, c.Data, s.width, s.write)
}
func (c *fieldColumn[T, C]) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *fieldColumn[T, C]) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	s := c.field()
	return decodeFixedFieldsMasked(&c.values, r, rows, s.width, nulls, s.read)
}

type (
	ColBool struct{ fieldColumn[bool, boolCodec] }
	ColTime struct {
		fieldColumn[cktype.Time, timeCodec]
	}
	ColUUID struct {
		fieldColumn[cktype.UUID, uuidCodec]
	}
	ColIPv4 struct {
		fieldColumn[netip.Addr, ipv4Codec]
	}
	ColIPv6 struct {
		fieldColumn[netip.Addr, ipv6Codec]
	}

	boolCodec struct{}
	timeCodec struct{}
	uuidCodec struct{}
	ipv4Codec struct{}
	ipv6Codec struct{}
)

var (
	_ fieldCodec[bool]        = boolCodec{}
	_ fieldCodec[cktype.Time] = timeCodec{}
	_ fieldCodec[cktype.UUID] = uuidCodec{}
	_ fieldCodec[netip.Addr]  = ipv4Codec{}
	_ fieldCodec[netip.Addr]  = ipv6Codec{}
)

func (c *ColBool) AppendSlice(src []bool)        { c.Data = append(c.Data, src...) }
func (c *ColUUID) AppendSlice(src []cktype.UUID) { c.Data = append(c.Data, src...) }
func (c *ColIPv4) appendDefault() error          { return c.AppendAny(netip.IPv4Unspecified()) }
func (c *ColIPv6) appendDefault() error          { return c.AppendAny(netip.IPv6Unspecified()) }

func (boolCodec) spec() fieldSpec[bool] {
	return fieldSpec[bool]{
		name: "Bool", width: 1,
		write: func(b []byte, v bool) ([]byte, error) { return wire.AppendBool(b, v), nil },
		read: func(b []byte) (bool, int, error) {
			if b[0] > 1 {
				return false, 0, wire.ErrInvalidBool
			}
			return b[0] == 1, 1, nil
		},
	}
}
func (timeCodec) spec() fieldSpec[cktype.Time] {
	return fieldSpec[cktype.Time]{
		name: "Time", width: 4,
		check: func(v cktype.Time) error { _, err := cktype.NewTime(v.Seconds()); return err },
		write: func(b []byte, v cktype.Time) ([]byte, error) { return v.AppendBinary(b) },
		read: func(b []byte) (cktype.Time, int, error) {
			v, err := cktype.NewTime(int32(binary.LittleEndian.Uint32(b)))
			return v, 4, err
		},
	}
}
func (uuidCodec) spec() fieldSpec[cktype.UUID] {
	return fieldSpec[cktype.UUID]{
		name: "UUID", width: 16,
		write: func(b []byte, v cktype.UUID) ([]byte, error) { return v.AppendClickHouseBinary(b), nil },
		read:  cktype.ReadUUIDClickHouseBinary,
	}
}
func (ipv4Codec) spec() fieldSpec[netip.Addr] {
	return fieldSpec[netip.Addr]{
		name: "IPv4", width: 4,
		check: func(v netip.Addr) error {
			if !v.Is4() {
				return fmt.Errorf("nativeblock: IPv4 requires a native IPv4 address")
			}
			return nil
		},
		write: func(b []byte, v netip.Addr) ([]byte, error) {
			a := v.As4()
			return binary.LittleEndian.AppendUint32(b, binary.BigEndian.Uint32(a[:])), nil
		},
		read: func(b []byte) (netip.Addr, int, error) {
			var a [4]byte
			binary.BigEndian.PutUint32(a[:], binary.LittleEndian.Uint32(b))
			return netip.AddrFrom4(a), 4, nil
		},
	}
}
func (ipv6Codec) spec() fieldSpec[netip.Addr] {
	return fieldSpec[netip.Addr]{
		name: "IPv6", width: 16,
		check: func(v netip.Addr) error {
			if !v.Is6() || v.Zone() != "" {
				return fmt.Errorf("nativeblock: IPv6 requires an unzoned IPv6 address")
			}
			return nil
		},
		write: func(b []byte, v netip.Addr) ([]byte, error) { a := v.As16(); return append(b, a[:]...), nil },
		read:  func(b []byte) (netip.Addr, int, error) { return netip.AddrFrom16([16]byte(b)), 16, nil },
	}
}

type fixedValue interface {
	~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64 | ~[2]uint64 | ~[4]uint64 | ~[16]byte
}
type fixed[T fixedValue] struct{ values[T] }

func (c *fixed[T]) Reset()                { c.Data = c.Data[:0] }
func (c *fixed[T]) truncate(n int)        { c.Data = c.Data[:n] }
func (c *fixed[T]) AppendSlice(src []T)   { c.Data = append(c.Data, src...) }
func (c *fixed[T]) encode(w output) error { return writeFixed(w, c.Data) }
func (c *fixed[T]) DecodeColumn(r *wire.Reader, rows int) error {
	if width := fixedWidth[T](); width > 8 && rows > 0 && !r.AllowsAllocation(width) {
		return wire.ErrSizeLimitExceeded
	}
	return readFixed(&c.values, r, rows, nil)
}

func writeFixed[T fixedValue](w output, data []T) error {
	if len(data) == 0 {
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
	chunk := (32 << 10) / fixedWidth[T]()
	for i := 0; i < rows; i += chunk {
		n := min(rows-i, chunk)
		v.Data = slices.Grow(v.Data, n)
		part := v.Data[i : i+n]
		if littleEndian {
			if err := r.ReadFull(fixedBytes(part)); err != nil {
				return err
			}
		} else if err := binary.Read(r, binary.LittleEndian, part); err != nil {
			return err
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
func readFixedMasked[T fixedValue](v *values[T], r *wire.Reader, rows int, nulls []byte) error {
	if nulls == nil {
		return readFixed(v, r, rows, nil)
	}
	idx := 0
	return readFixed(v, r, rows, func(part []T) error {
		var zero T
		for i := range part {
			if nulls[idx+i] != 0 {
				part[i] = zero
			}
		}
		idx += len(part)
		return nil
	})
}

func asString(v any) (string, bool) {
	if b, ok := v.([]byte); ok {
		return string(b), true
	}
	s, ok := v.(string)
	return s, ok
}
func checkStringLens(src []string) error {
	for _, s := range src {
		if len(s) > wire.DefaultMaxStringLen {
			return wire.ErrSizeLimitExceeded
		}
	}
	return nil
}

type ColString struct{ values[string] }

func (*ColString) Type() string            { return "String" }
func (c *ColString) validateEncode() error { return checkStringLens(c.Data) }
func (c *ColString) AppendAny(v any) error {
	s, ok := asString(v)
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
	if err := checkStringLens(src); err != nil {
		return err
	}
	c.Data = append(c.Data, src...)
	return nil
}

// AppendPackedBytes appends packed string bytes and cumulative end-offsets with a single arena copy.
func (c *ColString) AppendPackedBytes(data []byte, offsets []uint32) error {
	if len(offsets) == 0 {
		return nil
	}
	var prev uint32
	for _, end := range offsets {
		if end < prev || int(end) > len(data) {
			return fmt.Errorf("nativeblock: invalid packed string offset %d", end)
		}
		if int(end-prev) > wire.DefaultMaxStringLen {
			return wire.ErrSizeLimitExceeded
		}
		prev = end
	}
	arena := make([]byte, prev)
	copy(arena, data[:prev])
	c.Data, prev = slices.Grow(c.Data, len(offsets)), 0
	for _, end := range offsets {
		c.Data, prev = append(c.Data, arenaString(arena[prev:end])), end
	}
	return nil
}
func (c *ColString) encode(w output) error {
	if !w.stream {
		return w.WriteStrings(c.Data)
	}
	for _, s := range c.Data {
		write := w.WriteString
		if len(s) > flushSize {
			write = w.str
		}
		if err := write(s); err != nil {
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
	capHint := min(rows, 4096)
	arena, ends := make([]byte, 0, capHint*16), make([]int, 0, capHint)
	var err error
	for range rows {
		var next []byte
		if next, err = r.ReadStringAppend(arena); err != nil {
			break
		}
		arena, ends = next, append(ends, len(next))
	}
	c.Data = slices.Grow(c.Data, len(ends))
	start := 0
	for _, end := range ends {
		c.Data, start = append(c.Data, arenaString(arena[start:end])), end
	}
	return err
}

type ColFixedString struct {
	values[string]
	Size int
}

func (c *ColFixedString) Type() string         { return fmt.Sprintf("FixedString(%d)", c.Size) }
func (c *ColFixedString) appendDefault() error { return c.AppendAny("") }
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
	s, ok := asString(v)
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
func (c *ColFixedString) validateEncode() error {
	if err := c.size(); err != nil {
		return err
	}
	for _, s := range c.Data {
		if len(s) != c.Size {
			return fmt.Errorf("nativeblock: FixedString(%d) buffer contains %d bytes", c.Size, len(s))
		}
	}
	return nil
}
func (c *ColFixedString) encode(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	return encodeValues(w, c.Data, output.rawString)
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

type ColInterval struct {
	ticks fixed[int64]
	Unit  cktype.IntervalUnit
}

func (c *ColInterval) checkUnit() error {
	if !c.Unit.Valid() {
		return fmt.Errorf("nativeblock: invalid Interval unit %d", c.Unit)
	}
	return nil
}
func (c *ColInterval) Type() string          { return c.Unit.ClickHouseType() }
func (c *ColInterval) Rows() int             { return c.ticks.Rows() }
func (c *ColInterval) Reset()                { c.ticks.Reset() }
func (c *ColInterval) truncate(n int)        { c.ticks.truncate(n) }
func (c *ColInterval) RowAny(row int) any    { return c.At(row) }
func (c *ColInterval) validateEncode() error { return c.checkUnit() }
func (c *ColInterval) At(row int) cktype.Interval {
	iv, _ := cktype.NewInterval(c.ticks.At(row), c.Unit)
	return iv
}
func (c *ColInterval) appendDefault() error {
	if err := c.checkUnit(); err != nil {
		return err
	}
	c.ticks.Data = append(c.ticks.Data, 0)
	return nil
}
func (c *ColInterval) AppendAny(v any) error {
	if err := c.checkUnit(); err != nil {
		return err
	}
	iv, ok := v.(cktype.Interval)
	if !ok {
		return badValue(c.Type(), v)
	}
	if iv.Unit() != c.Unit {
		return fmt.Errorf("nativeblock: %s cannot append %s", c.Type(), iv.Unit().ClickHouseType())
	}
	c.ticks.Data = append(c.ticks.Data, iv.Int64())
	return nil
}
func (c *ColInterval) encode(w output) error {
	if err := c.checkUnit(); err != nil {
		return err
	}
	return c.ticks.encode(w)
}
func (c *ColInterval) DecodeColumn(r *wire.Reader, rows int) error {
	if err := c.checkUnit(); err != nil {
		return err
	}
	return c.ticks.DecodeColumn(r, rows)
}
func (c *ColInterval) jsonValue(raw jsontext.Value) (any, error) {
	if err := c.checkUnit(); err != nil {
		return nil, err
	}
	s, err := jsonScalarText(raw)
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, err
	}
	return cktype.NewInterval(n, c.Unit)
}

type ColDateTime struct {
	ticks    fixed[uint32]
	Location *time.Location
	decl     string
}

func (c *ColDateTime) Type() string {
	return cmp.Or(c.decl, temporalType("DateTime", "", "", c.Location))
}
func (c *ColDateTime) Rows() int        { return c.ticks.Rows() }
func (c *ColDateTime) Reset()           { c.ticks.Reset() }
func (c *ColDateTime) truncate(n int)   { c.ticks.truncate(n) }
func (c *ColDateTime) RowAny(i int) any { return c.At(i) }
func (c *ColDateTime) At(i int) time.Time {
	return time.Unix(int64(c.ticks.At(i)), 0).In(location(c.Location))
}
func (c *ColDateTime) appendDefault() error                     { c.ticks.Data = append(c.ticks.Data, 0); return nil }
func (c *ColDateTime) encode(w output) error                    { return c.ticks.encode(w) }
func (c *ColDateTime) DecodeColumn(r *wire.Reader, n int) error { return c.ticks.DecodeColumn(r, n) }
func (c *ColDateTime) Times() []time.Time {
	loc, out := location(c.Location), make([]time.Time, len(c.ticks.Data))
	for i, tk := range c.ticks.Data {
		out[i] = time.Unix(int64(tk), 0).In(loc)
	}
	return out
}
func (c *ColDateTime) AppendAny(v any) error {
	if t, ok := v.(time.Time); ok {
		return c.AppendTimes([]time.Time{t})
	}
	return badValue(c.Type(), v)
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

func location(loc *time.Location) *time.Location { return cmp.Or(loc, time.UTC) }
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
func checkPrec(kind string, p uint8) error {
	if p > 9 {
		return fmt.Errorf("nativeblock: invalid %s precision %d", kind, p)
	}
	return nil
}

var dt64Pow10 = [10]int64{1, 10, 100, 1_000, 10_000, 100_000, 1_000_000, 10_000_000, 100_000_000, 1_000_000_000}

type ColDateTime64 struct {
	ticks     fixed[int64]
	Precision uint8
	Location  *time.Location
	zone      string
	decl      string
}

func (c *ColDateTime64) Type() string {
	return cmp.Or(c.decl, temporalType("DateTime64", strconv.Itoa(int(c.Precision)), c.zone, c.Location))
}
func (c *ColDateTime64) Rows() int             { return c.ticks.Rows() }
func (c *ColDateTime64) Reset()                { c.ticks.Reset() }
func (c *ColDateTime64) truncate(n int)        { c.ticks.truncate(n) }
func (c *ColDateTime64) Ticks() []int64        { return c.ticks.Data }
func (c *ColDateTime64) RowAny(i int) any      { return c.At(i) }
func (c *ColDateTime64) validateEncode() error { return checkPrec("DateTime64", c.Precision) }
func (c *ColDateTime64) appendDefault() error  { return c.AppendTicks([]int64{0}) }
func (c *ColDateTime64) spec() cktype.DateTime64Spec {
	return cktype.DateTime64Spec{Precision: c.Precision, Location: c.Location, WideRange: true}
}
func (c *ColDateTime64) At(i int) cktype.DateTime64 {
	d, _ := cktype.DateTime64FromTicks(c.ticks.Data[i], c.Precision, cktype.WithWideRange(), cktype.WithLocation(c.Location))
	return d
}
func (c *ColDateTime64) Values() []cktype.DateTime64 {
	out := make([]cktype.DateTime64, len(c.ticks.Data))
	if c.Precision <= 9 {
		for i := range out {
			out[i] = c.At(i)
		}
	}
	return out
}
func (c *ColDateTime64) Times() []time.Time {
	out := make([]time.Time, len(c.ticks.Data))
	if c.Precision > 9 {
		return out
	}
	units, nsPerTick, loc := dt64Pow10[c.Precision], dt64Pow10[9-c.Precision], location(c.Location)
	for i, tk := range c.ticks.Data {
		sec, rem := tk/units, tk%units
		if rem < 0 {
			sec, rem = sec-1, rem+units
		}
		out[i] = time.Unix(sec, rem*nsPerTick).In(loc)
	}
	return out
}
func (c *ColDateTime64) AppendTicks(src []int64) error {
	if err := checkPrec("DateTime64", c.Precision); err != nil {
		return err
	}
	c.ticks.Data = append(c.ticks.Data, src...)
	return nil
}
func timeToDT64Ticks(t time.Time, prec uint8) (int64, error) {
	nsPerTick, nanos := dt64Pow10[9-prec], int64(t.Nanosecond())
	if nanos%nsPerTick != 0 {
		return 0, fmt.Errorf("cktype: inexact subsecond conversion to precision %d", prec)
	}
	sec, units, frac := t.Unix(), uint64(dt64Pow10[prec]), uint64(nanos/nsPerTick)
	mag := uint64(sec)
	if sec < 0 {
		mag = uint64(-sec)
	}
	hi, lo := bits.Mul64(mag, units)
	if sec < 0 {
		var borrow uint64
		lo, borrow = bits.Sub64(lo, frac, 0)
		hi, _ = bits.Sub64(hi, 0, borrow)
		if hi != 0 || lo > 1<<63 {
			return 0, fmt.Errorf("cktype: DateTime64 tick count overflows int64")
		}
		return -int64(lo), nil
	}
	lo, carry := bits.Add64(lo, frac, 0)
	if hi != 0 || carry != 0 || lo > math.MaxInt64 {
		return 0, fmt.Errorf("cktype: DateTime64 tick count overflows int64")
	}
	return int64(lo), nil
}
func (c *ColDateTime64) AppendAny(v any) error {
	if err := checkPrec("DateTime64", c.Precision); err != nil {
		return err
	}
	switch t := v.(type) {
	case cktype.DateTime64:
		if t.Precision() == c.Precision {
			c.ticks.Data = append(c.ticks.Data, t.Ticks())
			return nil
		}
		var buf [8]byte
		b, err := c.spec().AppendBinary(buf[:0], t)
		if err == nil {
			c.ticks.Data = append(c.ticks.Data, int64(binary.LittleEndian.Uint64(b)))
		}
		return err
	case time.Time:
		tk, err := timeToDT64Ticks(t, c.Precision)
		if err == nil {
			c.ticks.Data = append(c.ticks.Data, tk)
		}
		return err
	}
	return badValue(c.Type(), v)
}
func (c *ColDateTime64) AppendTimes(times []time.Time) error {
	if err := checkPrec("DateTime64", c.Precision); err != nil {
		return err
	}
	start := c.Rows()
	c.ticks.Data = slices.Grow(c.ticks.Data, len(times))
	for _, t := range times {
		tk, err := timeToDT64Ticks(t, c.Precision)
		if err != nil {
			c.ticks.Data = c.ticks.Data[:start]
			return err
		}
		c.ticks.Data = append(c.ticks.Data, tk)
	}
	return nil
}
func (c *ColDateTime64) encode(w output) error {
	if err := checkPrec("DateTime64", c.Precision); err != nil {
		return err
	}
	return c.ticks.encode(w)
}
func (c *ColDateTime64) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *ColDateTime64) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if err := checkPrec("DateTime64", c.Precision); err != nil {
		return err
	}
	return readFixedMasked(&c.ticks.values, r, rows, nulls)
}

type ColTime64 struct {
	values[cktype.Time64]
	Precision uint8
}

func (c *ColTime64) Type() string            { return fmt.Sprintf("Time64(%d)", c.Precision) }
func (c *ColTime64) spec() cktype.Time64Spec { return cktype.Time64Spec{Precision: c.Precision} }
func (c *ColTime64) appendDefault() error    { return c.AppendAny(cktype.Time64{}) }
func (c *ColTime64) encode(w output) error {
	return encodeBinaryValues(w, c.Data, 8, c.spec().AppendBinary)
}
func (c *ColTime64) DecodeColumn(r *wire.Reader, n int) error { return c.decodeColumnMasked(r, n, nil) }
func (c *ColTime64) AppendAny(v any) error {
	t, ok := v.(cktype.Time64)
	if !ok {
		return badValue(c.Type(), v)
	}
	var buf [8]byte
	b, err := c.spec().AppendBinary(buf[:0], t)
	if err == nil {
		if t, _, err = c.spec().ReadBinary(b); err == nil {
			c.Data = append(c.Data, t)
		}
	}
	return err
}
func (c *ColTime64) validateEncode() error {
	if err := checkPrec("Time64", c.Precision); err != nil {
		return err
	}
	spec := c.spec()
	var buf [8]byte
	for _, v := range c.Data {
		if _, err := spec.AppendBinary(buf[:0], v); err != nil {
			return err
		}
	}
	return nil
}
func (c *ColTime64) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	if err := checkPrec("Time64", c.Precision); err != nil {
		return err
	}
	return decodeFixedFieldsMasked(&c.values, r, rows, 8, nulls, c.spec().ReadBinary)
}

func encodeBinaryValues[T any](w output, data []T, size int, encode func([]byte, T) ([]byte, error)) error {
	var buf [4096]byte
	raw := buf[:0]
	for _, v := range data {
		var err error
		if raw, err = encode(raw, v); err != nil {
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
func decodeFixedFieldsMasked[T any](v *values[T], r *wire.Reader, rows, size int, nulls []byte, decode func([]byte) (T, int, error)) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	if rows > 0 && size >= 8 && !r.AllowsAllocation(size) {
		return wire.ErrSizeLimitExceeded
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
			var x T
			if nulls == nil || nulls[idx] == 0 {
				var err error
				if x, _, err = decode(field); err != nil {
					return err
				}
			}
			v.Data, idx = append(v.Data, x), idx+1
		}
		left -= n
	}
	return nil
}

func writeZeros(w output, n int) error {
	var buf [4096]byte
	for left := n; left > 0; left -= len(buf) {
		if err := w.raw(buf[:min(left, len(buf))]); err != nil {
			return err
		}
	}
	return w.Err()
}

type ColNothing struct{ rows int }

func (*ColNothing) Type() string            { return "Nothing" }
func (c *ColNothing) Rows() int             { return c.rows }
func (c *ColNothing) Reset()                { c.rows = 0 }
func (*ColNothing) RowAny(int) any          { return nil }
func (c *ColNothing) truncate(rows int)     { c.rows = rows }
func (c *ColNothing) appendDefault() error  { c.rows++; return nil }
func (c *ColNothing) encode(w output) error { return writeZeros(w, c.rows) }
func (c *ColNothing) AppendAny(v any) error {
	if v != nil {
		return badValue(c.Type(), v)
	}
	c.rows++
	return nil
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
