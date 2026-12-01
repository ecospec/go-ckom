package cktype

import (
	"database/sql/driver"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

const (
	secondsPerDay     = 86400
	portableMinDay    = -25567
	portableMaxDay    = 120529
	portableMinSecond = portableMinDay * secondsPerDay
	portableEndSecond = (portableMaxDay + 1) * secondsPerDay
	dateLayout        = "2006-01-02"
	dateTimeLayout    = "-01-02T15:04:05"
	yearsPerCycle     = 400
	daysPerCycle      = 146097
	secondsPerCycle   = daysPerCycle * secondsPerDay
)

// DateRangeMode determines the accepted Date32 day range.
type DateRangeMode uint8

const (
	// PortableDateRange permits civil dates from 1900 through 2299.
	PortableDateRange DateRangeMode = iota
	// WideDateRange permits the full signed 32-bit day count.
	WideDateRange
)

// DateOption configures a Date32 constructor or reader.
type DateOption func(*DateRangeMode)

// WithWideDateRange enables the full signed 32-bit day count for Date32.
func WithWideDateRange() DateOption {
	return func(mode *DateRangeMode) { *mode = WideDateRange }
}

func civilDays(year int64, month time.Month, day int) (int64, error) {
	// A wider year could not fit in the full signed Unix-second range.
	if year < -300_000_000_000 || year > 300_000_000_000 {
		return 0, fmt.Errorf("cktype: year out of range: %d", year)
	}
	if month < time.January || month > time.December || day < 1 || day > 31 {
		return 0, fmt.Errorf("cktype: invalid civil date")
	}
	// Gregorian dates repeat every 400 years. Validate in a representative
	// cycle so time.Date never wraps around the ends of its Unix range.
	cycle, representative := year/yearsPerCycle, 2000+int(year%yearsPerCycle)
	t := time.Date(representative, month, day, 0, 0, 0, 0, time.UTC)
	y, m, d := t.Date()
	if y != representative || m != month || d != day {
		return 0, fmt.Errorf("cktype: invalid civil date")
	}
	return t.Unix()/secondsPerDay + (cycle-5)*daysPerCycle, nil
}

func fixedDigits(s string) (int, bool) {
	n := 0
	for i := range len(s) {
		if !digit(s[i]) {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func parseCivil(s string) (int64, time.Month, int, error) {
	if len(s) >= 10 && len(s) <= 19 {
		i := len(s) - 6
		if s[i] == '-' && s[i+3] == '-' {
			year := s[:i]
			sign := year[0] == '-' || year[0] == '+'
			y, err := strconv.ParseInt(year, 10, 64)
			m, monthOK := fixedDigits(s[i+1 : i+3])
			d, dayOK := fixedDigits(s[i+4:])
			if monthOK && dayOK && err == nil && (!sign && len(year) == 4 || sign && len(year)-1 >= 4) {
				return y, time.Month(m), d, nil
			}
		}
	}
	return 0, 0, 0, fmt.Errorf("cktype: expected YYYY-MM-DD civil date")
}

// Date counts unsigned days since 1970-01-01.
type Date uint16

// NewDate constructs a Date from a valid civil date.
func NewDate(year int, month time.Month, day int) (Date, error) {
	n, err := civilDays(int64(year), month, day)
	if err != nil {
		return 0, err
	}
	if n < 0 || n > math.MaxUint16 {
		return 0, fmt.Errorf("cktype: Date day count out of range: %d", n)
	}
	return Date(n), nil
}

// DateFromTime extracts t's civil date in its current location.
func DateFromTime(t time.Time) (Date, error) { return NewDate(t.Date()) }

// ParseDate parses a YYYY-MM-DD date.
func ParseDate(s string) (Date, error) {
	if len(s) != len(dateLayout) {
		return 0, fmt.Errorf("cktype: expected YYYY-MM-DD civil date")
	}
	y, m, d, err := parseCivil(s)
	if err != nil {
		return 0, err
	}
	return NewDate(int(y), m, d)
}

// MustParseDate parses s and panics on error.
func MustParseDate(s string) Date { return must(ParseDate(s)) }

// Days returns the unsigned day count.
func (d Date) Days() uint16 { return uint16(d) }

// Time returns midnight UTC on d.
func (d Date) Time() time.Time { return time.Unix(int64(d)*secondsPerDay, 0).UTC() }

// AppendBinary appends a little-endian day count.
func (d Date) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint16(dst, uint16(d)), nil
}

// ReadBinary consumes an unsigned little-endian day count.
func (d *Date) ReadBinary(src []byte) (int, error) {
	if len(src) < 2 {
		return 0, io.ErrUnexpectedEOF
	}
	*d = Date(binary.LittleEndian.Uint16(src))
	return 2, nil
}

// Date32 counts signed days since 1970-01-01.
type Date32 int32

func date32FromDays(n int64, opts []DateOption) (Date32, error) {
	mode := PortableDateRange
	for _, opt := range opts {
		opt(&mode)
	}
	if n < math.MinInt32 || n > math.MaxInt32 ||
		mode != WideDateRange && (n < portableMinDay || n > portableMaxDay) {
		return 0, fmt.Errorf("cktype: Date32 day count out of range: %d", n)
	}
	return Date32(n), nil
}

// NewDate32 constructs a Date32 from a valid civil date.
func NewDate32(year int, month time.Month, day int, opts ...DateOption) (Date32, error) {
	n, err := civilDays(int64(year), month, day)
	if err != nil {
		return 0, err
	}
	return date32FromDays(n, opts)
}

// Date32FromTime extracts t's civil date in its current location.
func Date32FromTime(t time.Time, opts ...DateOption) (Date32, error) {
	y, m, d := t.Date()
	return NewDate32(y, m, d, opts...)
}

// ParseDate32 parses a civil date. Expanded years use a leading sign.
func ParseDate32(s string, opts ...DateOption) (Date32, error) {
	y, m, d, err := parseCivil(s)
	if err != nil {
		return 0, err
	}
	n, err := civilDays(y, m, d)
	if err != nil {
		return 0, err
	}
	return date32FromDays(n, opts)
}

// MustParseDate32 parses s and panics on error.
func MustParseDate32(s string, opts ...DateOption) Date32 { return must(ParseDate32(s, opts...)) }

// Days returns the signed day count.
func (d Date32) Days() int32 { return int32(d) }

// Time returns midnight UTC on d.
func (d Date32) Time() time.Time { return time.Unix(int64(d)*secondsPerDay, 0).UTC() }

// AppendBinary appends the signed little-endian day count.
func (d Date32) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint32(dst, uint32(d)), nil
}

// ReadBinary consumes one Date32 in the portable range.
func (d *Date32) ReadBinary(src []byte) (int, error) {
	v, n, err := ReadDate32Binary(src)
	return n, setDecoded(d, v, err)
}

// ReadDate32Binary consumes one Date32 with the given range policy.
func ReadDate32Binary(src []byte, opts ...DateOption) (Date32, int, error) {
	if len(src) < 4 {
		return 0, 0, io.ErrUnexpectedEOF
	}
	d, err := date32FromDays(int64(int32(binary.LittleEndian.Uint32(src))), opts)
	if err != nil {
		return 0, 0, err
	}
	return d, 4, nil
}

// String returns the civil date.
func (d Date) String() string {
	out, _ := d.AppendText(nil)
	return string(out)
}

// AppendText appends the civil date using ISO year-month-day order.
func (d Date) AppendText(dst []byte) ([]byte, error) {
	t := d.Time()

	return t.AppendFormat(dst, dateLayout), nil
}

// MarshalText returns the civil date.
func (d Date) MarshalText() ([]byte, error) { return d.AppendText(nil) }

// UnmarshalText parses a civil date in the default range.
func (d *Date) UnmarshalText(src []byte) error { return d.parse(string(src)) }

func (d *Date) parse(s string) error {
	v, err := ParseDate(s)
	return setDecoded(d, v, err)
}

// MarshalJSON encodes the civil date as a JSON string.
func (d Date) MarshalJSON() ([]byte, error) { return marshalString(d.String()) }

// UnmarshalJSON parses a civil date in a JSON string.
func (d *Date) UnmarshalJSON(data []byte) error { return unmarshalString(data, d.parse) }

// Value supplies civil date text to database/sql.
func (d Date) Value() (driver.Value, error) { return d.String(), nil }

// Scan accepts civil date text, time.Time, or a Date value in the default range.
func (d *Date) Scan(src any) error {

	if t, ok := src.(time.Time); ok {
		v, err := DateFromTime(t)
		return setDecoded(d, v, err)
	}
	return scanText(d, src, d.parse)
}

// String returns the civil date.
func (d Date32) String() string {
	out, _ := d.AppendText(nil)
	return string(out)
}

// AppendText appends the civil date using ISO year-month-day order.
func (d Date32) AppendText(dst []byte) ([]byte, error) {
	t := d.Time()

	if t.Year() > 9999 {
		dst = append(dst, '+')
	}

	return t.AppendFormat(dst, dateLayout), nil
}

// MarshalText returns the civil date.
func (d Date32) MarshalText() ([]byte, error) { return d.AppendText(nil) }

// UnmarshalText parses a civil date in the default range.
func (d *Date32) UnmarshalText(src []byte) error { return d.parse(string(src)) }

func (d *Date32) parse(s string) error {
	v, err := ParseDate32(s)
	return setDecoded(d, v, err)
}

// MarshalJSON encodes the civil date as a JSON string.
func (d Date32) MarshalJSON() ([]byte, error) { return marshalString(d.String()) }

// UnmarshalJSON parses a civil date in a JSON string.
func (d *Date32) UnmarshalJSON(data []byte) error { return unmarshalString(data, d.parse) }

// Value supplies civil date text to database/sql.
func (d Date32) Value() (driver.Value, error) { return d.String(), nil }

// Scan accepts civil date text, time.Time, or a Date32 value in the default range.
func (d *Date32) Scan(src any) error {

	switch v := src.(type) {
	case Date32:
		out, err := date32FromDays(int64(v), nil)
		return setDecoded(d, out, err)
	case *Date32:
		if v != nil {
			return d.Scan(*v)
		}
	}

	if t, ok := src.(time.Time); ok {
		v, err := Date32FromTime(t)
		return setDecoded(d, v, err)
	}
	return scanText(d, src, d.parse)
}

type dateTime64Options struct {
	loc   *time.Location
	wide  bool
	exact bool
}

// DateTime64Option configures conversion into a DateTime64.
type DateTime64Option func(*dateTime64Options)

// WithLocation sets the display location and the location for wall-clock input.
// A nil location uses UTC.
func WithLocation(loc *time.Location) DateTime64Option {
	return func(cfg *dateTime64Options) { cfg.loc = loc }
}

// WithWideRange uses the full signed tick range at the specified precision.
func WithWideRange() DateTime64Option {
	return func(cfg *dateTime64Options) { cfg.wide = true }
}

// WithExactSubseconds rejects input with subsecond digits beyond the target precision.
func WithExactSubseconds() DateTime64Option {
	return func(cfg *dateTime64Options) { cfg.exact = true }
}

func dateTimeOptions(opts []DateTime64Option) dateTime64Options {
	var cfg dateTime64Options
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// DateTime64 holds an instant as signed Unix ticks at a precision of 0 to 9.
// The zero value represents the Unix epoch in UTC at precision zero.
type DateTime64 struct {
	ticks     int64
	precision uint8
	loc       *time.Location
}

func checkPrecision(p uint8) error {
	if p > 9 {
		return fmt.Errorf("cktype: precision %d outside [0,9]", p)
	}
	return nil
}

// NewDateTime64 quantizes t to precision. By default, sub-tick digits are
// dropped toward the earlier instant and the portable UTC time range applies.
func NewDateTime64(t time.Time, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return dateTimeFromTime(t, precision, dateTimeOptions(opts))
}

func dateTimeFromTime(t time.Time, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	return dateTimeFromUnix(t.Unix(), int64(t.Nanosecond()), precision, cfg)
}

func dateTimeFromUnix(seconds, nanos int64, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	if err := checkPrecision(precision); err != nil {
		return DateTime64{}, err
	}
	nanosPerTick := smallPowers[9-precision]
	if cfg.exact && nanos%nanosPerTick != 0 {
		return DateTime64{}, fmt.Errorf("cktype: inexact subsecond conversion to precision %d", precision)
	}
	ticks, ok := scaleTime(seconds, uint64(nanos/nanosPerTick), uint64(smallPowers[precision]))
	if !ok {
		return DateTime64{}, fmt.Errorf("cktype: DateTime64 tick count overflows int64")
	}
	return dateTimeFromTicks(ticks, precision, cfg)
}

// scaleTime computes whole*units + fraction, where fraction is in [0, units).
func scaleTime(whole int64, fraction, units uint64) (int64, bool) {
	hi, lo := bits.Mul64(magnitude(whole), units)
	var carry uint64
	if whole < 0 {
		lo, carry = bits.Sub64(lo, fraction, 0)
		hi, _ = bits.Sub64(hi, 0, carry)
		return -int64(lo), hi == 0 && lo <= 1<<63
	}
	lo, carry = bits.Add64(lo, fraction, 0)
	return int64(lo), hi == 0 && carry == 0 && lo <= math.MaxInt64
}

func civilSeconds(days, secondOfDay int64) (int64, bool) {
	days += secondOfDay / secondsPerDay
	seconds := secondOfDay % secondsPerDay
	if seconds < 0 {
		days--
		seconds += secondsPerDay
	}
	return scaleTime(days, uint64(seconds), secondsPerDay)
}

// DateTime64FromTicks constructs an instant from an exact signed tick count.
func DateTime64FromTicks(ticks int64, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return dateTimeFromTicks(ticks, precision, dateTimeOptions(opts))
}

func dateTimeFromTicks(ticks int64, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	if err := checkPrecision(precision); err != nil {
		return DateTime64{}, err
	}
	d := DateTime64{ticks: ticks, precision: precision, loc: cfg.loc}
	s, _ := d.splitTicks()
	if !cfg.wide && (s < portableMinSecond || s >= portableEndSecond) {
		return DateTime64{}, fmt.Errorf("cktype: DateTime64 outside portable UTC range")
	}
	return d, nil
}

func (d DateTime64) splitTicks() (seconds, nanos int64) {
	units := smallPowers[d.precision]
	seconds, rem := d.ticks/units, d.ticks%units
	if rem < 0 {
		seconds--
		rem += units
	}
	return seconds, rem * smallPowers[9-d.precision]
}

// Ticks returns the signed epoch-relative tick count.
func (d DateTime64) Ticks() int64 { return d.ticks }

// Precision returns the number of fractional digits.
func (d DateTime64) Precision() uint8 { return d.precision }

// Location returns the display location, which defaults to UTC.
func (d DateTime64) Location() *time.Location {
	if d.loc == nil {
		return time.UTC
	}
	return d.loc
}

// In returns the same instant with a different display location.
func (d DateTime64) In(loc *time.Location) DateTime64 {
	d.loc = loc
	return d
}

// Time returns the instant in the configured location via time.Unix. At the
// extremes of the wide precision-zero range, use Ticks or AppendText for
// calendar conversions beyond the range of time.Time.
func (d DateTime64) Time() time.Time {
	s, n := d.splitTicks()
	return time.Unix(s, n).In(d.Location())
}

// Equal compares instants independently of precision and display location.
func (d DateTime64) Equal(other DateTime64) bool {
	s, n := d.splitTicks()
	rs, rn := other.splitTicks()
	return s == rs && n == rn
}

// ParseDateTime64 parses ISO date and time separated by T or a space. An
// explicit offset selects an instant. Otherwise the configured location
// must map the wall-clock time to exactly one instant.
func ParseDateTime64(s string, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return parseDateTime64(s, precision, dateTimeOptions(opts))
}

// MustParseDateTime64 parses s and panics on error.
func MustParseDateTime64(s string, precision uint8, opts ...DateTime64Option) DateTime64 {
	return must(ParseDateTime64(s, precision, opts...))
}

func splitFraction(s string) (nanos int64, p uint8, tail string, err error) {
	if s == "" || s[0] != '.' {
		return 0, 0, s, nil
	}
	i := 1
	for i < len(s) && digit(s[i]) {
		i++
	}
	n := i - 1
	if n == 0 || n > 9 {
		return 0, 0, "", fmt.Errorf("cktype: expected 1 to 9 fractional digits")
	}
	value, _ := fixedDigits(s[1:i])
	return int64(value) * smallPowers[9-n], uint8(n), s[i:], nil
}

func utcOffset(s string) (int, error) {
	if s == "Z" {
		return 0, nil
	}
	if len(s) >= 3 && (s[0] == '+' || s[0] == '-') {
		sign := 1
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
		hour, min, sec := "", "00", "00"
		switch len(s) {
		case 2:
			hour = s
		case 4:
			hour, min = s[:2], s[2:]
		case 5, 8:
			if s[2] == ':' && (len(s) == 5 || s[5] == ':') {
				hour, min = s[:2], s[3:5]
				if len(s) == 8 {
					sec = s[6:]
				}
			}
		}
		h, hourOK := fixedDigits(hour)
		m, minOK := fixedDigits(min)
		n, secOK := fixedDigits(sec)
		if hour != "" && hourOK && minOK && secOK && h < 24 && m < 60 && n < 60 {
			return sign * (3600*h + 60*m + n), nil
		}
	}
	return 0, fmt.Errorf("cktype: invalid UTC offset %q", s)
}

func parseDateTime64(s string, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	sep := strings.IndexAny(s, "T ")
	if sep < 10 || len(s)-sep < 9 {
		return DateTime64{}, fmt.Errorf("cktype: expected ISO date and time")
	}
	y, m, d, err := parseCivil(s[:sep])
	if err != nil {
		return DateTime64{}, err
	}
	days, err := civilDays(y, m, d)
	if err != nil {
		return DateTime64{}, err
	}
	clock := s[sep+1:]
	hour, hourOK := fixedDigits(clock[:2])
	minute, minuteOK := fixedDigits(clock[3:5])
	second, secondOK := fixedDigits(clock[6:8])
	if clock[2] != ':' || clock[5] != ':' || !hourOK || !minuteOK || !secondOK ||
		hour >= 24 || minute >= 60 || second >= 60 {
		return DateTime64{}, fmt.Errorf("cktype: invalid wall-clock time")
	}
	nano, _, zone, err := splitFraction(clock[8:])
	if err != nil {
		return DateTime64{}, err
	}
	secondOfDay := int64(hour*3600 + minute*60 + second)
	var offset int
	if zone != "" {
		offset, err = utcOffset(zone)
		if err != nil {
			return DateTime64{}, err
		}
	} else if cfg.loc != nil && cfg.loc != time.UTC {
		seconds, err := resolveWallTime(days, secondOfDay, cfg.loc)
		if err != nil {
			return DateTime64{}, err
		}
		return dateTimeFromUnix(seconds, nano, precision, cfg)
	}
	seconds, ok := civilSeconds(days, secondOfDay-int64(offset))
	if !ok {
		return DateTime64{}, fmt.Errorf("cktype: timestamp outside signed Unix-second range")
	}
	return dateTimeFromUnix(seconds, nano, precision, cfg)
}

func resolveWallTime(days, secondOfDay int64, loc *time.Location) (int64, error) {
	// IANA UTC offsets fit within 24 hours. Visit each zone in a wider
	// window to catch non-hour shifts and transitions near midnight.
	const window = 2 * secondsPerDay
	wall, ok := civilSeconds(days, secondOfDay)
	if !ok {
		wall = math.MaxInt64
		if days < 0 {
			wall = math.MinInt64
		}
	}
	lo := max(wall, math.MinInt64+window) - window
	hi := min(wall, math.MaxInt64-window) + window
	var found int64
	hasMatch := false
	for second := lo; ; {
		t := time.Unix(second, 0).In(loc)
		_, offset := t.Zone()
		candidate, ok := civilSeconds(days, secondOfDay-int64(offset))
		if ok {
			_, actual := time.Unix(candidate, 0).In(loc).Zone()
			if offset == actual {
				if hasMatch && candidate != found {
					return 0, fmt.Errorf("cktype: ambiguous local time in %s; supply an explicit offset", loc)
				}
				found, hasMatch = candidate, true
			}
		}
		_, end := t.ZoneBounds()
		next := end.Unix()
		if end.IsZero() || next <= second || next > hi {
			break
		}
		second = next
	}
	if !hasMatch {
		return 0, fmt.Errorf("cktype: nonexistent local time in %s", loc)
	}
	return found, nil
}

// String returns an offset-bearing ISO timestamp at exactly Precision digits.
func (d DateTime64) String() string {
	out, _ := d.AppendText(nil)
	return string(out)
}

// AppendText appends an offset-bearing ISO timestamp.
func (d DateTime64) AppendText(dst []byte) ([]byte, error) {
	seconds, nanos := d.splitTicks()
	t := time.Unix(seconds, nanos).In(d.Location())
	_, offset := t.Zone()
	// The representative cycle avoids time.Time calendar wraparound at the
	// edges of the signed Unix-second range.
	cycle, rem := seconds/secondsPerCycle, seconds%secondsPerCycle
	wall := time.Unix(rem+int64(offset), nanos).UTC()
	year := cycle*yearsPerCycle + int64(wall.Year())
	switch {
	case year < 0:
		dst = append(dst, '-')
		year = -year
	case year > 9999:
		dst = append(dst, '+')
	}
	for _, place := range []int64{1000, 100, 10} {
		if year < place {
			dst = append(dst, '0')
		}
	}
	dst = strconv.AppendInt(dst, year, 10)
	dst = wall.AppendFormat(dst, dateTimeLayout)
	dst = appendFraction(dst, nanos/smallPowers[9-d.precision], d.precision)
	if offset%60 != 0 {
		return t.AppendFormat(dst, "Z07:00:00"), nil
	}
	return t.AppendFormat(dst, "Z07:00"), nil
}

func appendFraction(dst []byte, fraction int64, p uint8) []byte {
	if p == 0 {
		return dst
	}
	dst = append(dst, '.')
	for place := int(p) - 1; place >= 0; place-- {
		dst = append(dst, '0'+byte(fraction/smallPowers[place]%10))
	}
	return dst
}

// MarshalText returns an offset-bearing ISO timestamp.
func (d DateTime64) MarshalText() ([]byte, error) { return d.AppendText(nil) }

// UnmarshalText parses a timestamp using the receiver's precision and location.
// Text decoding uses the portable range. A zero receiver infers precision
// from the input's fractional digits.
func (d *DateTime64) UnmarshalText(data []byte) error { return d.parse(string(data)) }

func (d *DateTime64) parse(s string) error {
	p := d.precision
	if *d == (DateTime64{}) {
		if _, fraction, ok := strings.Cut(s, "."); ok {
			for i := range len(fraction) {
				if !digit(fraction[i]) {
					break
				}
				if i == 9 {
					return fmt.Errorf("cktype: too many fractional digits")
				}
				p++
			}
		}
	}
	v, err := ParseDateTime64(s, p, WithLocation(d.loc))
	return setDecoded(d, v, err)
}

// MarshalJSON encodes the timestamp as a JSON string.
func (d DateTime64) MarshalJSON() ([]byte, error) { return marshalString(d.String()) }

// UnmarshalJSON decodes a timestamp held in a JSON string.
func (d *DateTime64) UnmarshalJSON(data []byte) error { return unmarshalString(data, d.parse) }

// Value supplies timestamp text to database/sql.
func (d DateTime64) Value() (driver.Value, error) { return d.String(), nil }

// Scan accepts timestamp text, a time.Time, or a DateTime64.
func (d *DateTime64) Scan(src any) error {
	if t, ok := src.(time.Time); ok {
		v, err := NewDateTime64(t, d.precision, WithLocation(d.loc))
		return setDecoded(d, v, err)
	}
	return scanText(d, src, d.parse)
}

// DateTime64Spec is the precision, zone and range policy for a binary column.
type DateTime64Spec struct {
	Precision uint8
	Location  *time.Location
	WideRange bool
}

// AppendBinary appends a little-endian signed tick count at the column precision.
// Values requiring subsecond rounding return an error.
func (s DateTime64Spec) AppendBinary(dst []byte, v DateTime64) ([]byte, error) {
	cfg := dateTime64Options{loc: s.Location, wide: s.WideRange, exact: true}
	seconds, nanos := v.splitTicks()
	t, err := dateTimeFromUnix(seconds, nanos, s.Precision, cfg)
	if err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint64(dst, uint64(t.ticks)), nil
}

// ReadBinary reads one signed tick count with the column's precision and location.
func (s DateTime64Spec) ReadBinary(src []byte) (DateTime64, int, error) {
	if len(src) < 8 {
		return DateTime64{}, 0, io.ErrUnexpectedEOF
	}
	d, err := dateTimeFromTicks(int64(binary.LittleEndian.Uint64(src)), s.Precision, dateTime64Options{loc: s.Location, wide: s.WideRange})
	if err != nil {
		return DateTime64{}, 0, err
	}
	return d, 8, nil
}

const maxTimeSeconds = 3599999

// Time holds a whole-second clock value or duration up to ±999:59:59.
type Time int32

// NewTime constructs a Time from a signed count of seconds.
func NewTime(seconds int32) (Time, error) {
	if seconds < -maxTimeSeconds || seconds > maxTimeSeconds {
		return 0, fmt.Errorf("cktype: Time seconds out of range: %d", seconds)
	}
	return Time(seconds), nil
}

// ParseTime parses signed HH:MM:SS text, optionally followed by Z.
func ParseTime(s string) (Time, error) {
	seconds, neg, tail, err := parseClock(s)
	if err != nil {
		return 0, err
	}
	if tail != "" {
		return 0, fmt.Errorf("cktype: unexpected suffix in Time")
	}
	if neg {
		seconds = -seconds
	}
	return NewTime(int32(seconds))
}

// MustParseTime parses s and panics on error.
func MustParseTime(s string) Time { return must(ParseTime(s)) }

// Seconds returns the signed seconds count.
func (t Time) Seconds() int32 { return int32(t) }

// AppendBinary appends the little-endian signed seconds count.
func (t Time) AppendBinary(dst []byte) ([]byte, error) {
	if _, err := NewTime(t.Seconds()); err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint32(dst, uint32(t)), nil
}

// ReadBinary consumes one signed seconds count.
func (t *Time) ReadBinary(src []byte) (int, error) {
	if len(src) < 4 {
		return 0, io.ErrUnexpectedEOF
	}
	v, err := NewTime(int32(binary.LittleEndian.Uint32(src)))
	if err != nil {
		return 0, err
	}
	*t = v
	return 4, nil
}

// Time64 holds a signed clock value or duration with up to nine fractional digits.
type Time64 struct {
	ticks     int64
	precision uint8
}

// NewTime64 constructs a Time64 from signed ticks at the specified precision.
func NewTime64(ticks int64, precision uint8) (Time64, error) {
	if err := checkPrecision(precision); err != nil {
		return Time64{}, err
	}
	limit := (maxTimeSeconds+1)*smallPowers[precision] - 1
	if ticks < -limit || ticks > limit {
		return Time64{}, fmt.Errorf("cktype: Time64 ticks out of range: %d", ticks)
	}
	return Time64{ticks: ticks, precision: precision}, nil
}

func parseClock(s string) (seconds int64, negative bool, tail string, err error) {
	s, _ = strings.CutSuffix(s, "Z")
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		negative = s[0] == '-'
		s = s[1:]
	}
	hour, rest, ok := strings.Cut(s, ":")
	if !ok || len(hour) < 2 || len(hour) > 3 || len(rest) < 5 || rest[2] != ':' {
		return 0, false, "", fmt.Errorf("cktype: expected HH:MM:SS")
	}
	h, hourOK := fixedDigits(hour)
	m, minuteOK := fixedDigits(rest[:2])
	n, secondOK := fixedDigits(rest[3:5])
	if !hourOK || !minuteOK || !secondOK || m >= 60 || n >= 60 {
		return 0, false, "", fmt.Errorf("cktype: invalid clock time")
	}
	tail = rest[5:]
	return int64(3600*h + 60*m + n), negative, tail, nil
}

// ParseTime64 parses signed HH:MM:SS[.fraction], optionally followed by Z.
// It requires any digits beyond the specified precision to be zero.
func ParseTime64(s string, precision uint8) (Time64, error) {
	if err := checkPrecision(precision); err != nil {
		return Time64{}, err
	}
	seconds, neg, tail, err := parseClock(s)
	if err != nil {
		return Time64{}, err
	}
	nanos, _, tail, err := splitFraction(tail)
	if err != nil {
		return Time64{}, err
	}
	if tail != "" {
		return Time64{}, fmt.Errorf("cktype: unexpected suffix in Time64")
	}
	div := smallPowers[9-precision]
	if nanos%div != 0 {
		return Time64{}, fmt.Errorf("cktype: inexact Time64 at precision %d", precision)
	}
	ticks := seconds*smallPowers[precision] + nanos/div
	if neg {
		ticks = -ticks
	}
	return NewTime64(ticks, precision)
}

// MustParseTime64 parses s and panics on error.
func MustParseTime64(s string, precision uint8) Time64 { return must(ParseTime64(s, precision)) }

// Ticks returns the signed tick count.
func (t Time64) Ticks() int64 { return t.ticks }

// Precision returns the number of fractional digits.
func (t Time64) Precision() uint8 { return t.precision }

// IsZero reports whether the time is zero at any precision.
func (t Time64) IsZero() bool { return t.ticks == 0 }

func appendClock(dst []byte, ticks int64, precision uint8) []byte {
	if ticks < 0 {
		dst = append(dst, '-')
		ticks = -ticks
	}
	units := smallPowers[precision]
	seconds := ticks / units
	dst = fmt.Appendf(dst, "%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	return appendFraction(dst, ticks%units, precision)
}

// AppendText appends signed HH:MM:SS text.
func (t Time) AppendText(dst []byte) ([]byte, error) {
	if _, err := NewTime(t.Seconds()); err != nil {
		return dst, err
	}
	return appendClock(dst, int64(t), 0), nil
}

// AppendText appends signed HH:MM:SS text with exactly Precision fractional digits.
func (t Time64) AppendText(dst []byte) ([]byte, error) {
	return appendClock(dst, t.ticks, t.precision), nil
}

func (t *Time) parse(s string) error {
	v, err := ParseTime(s)
	return setDecoded(t, v, err)
}

func (t *Time64) parse(s string) error {
	p := t.precision
	if *t == (Time64{}) {
		if _, fraction, ok := strings.Cut(s, "."); ok {
			_, inferred, _, err := splitFraction("." + fraction)
			if err != nil {
				return err
			}
			p = inferred
		}
	}
	v, err := ParseTime64(s, p)
	return setDecoded(t, v, err)
}

// Scan accepts signed clock text or a valid Time.
func (t *Time) Scan(src any) error {
	switch v := src.(type) {
	case Time:
		val, err := NewTime(v.Seconds())
		return setDecoded(t, val, err)
	case *Time:
		if v != nil {
			return t.Scan(*v)
		}
	}
	return scanText(t, src, t.parse)
}

// Scan accepts signed clock text or a Time64.
func (t *Time64) Scan(src any) error { return scanText(t, src, t.parse) }

// String returns the signed clock spelling.
func (t Time) String() string {
	return string(appendClock(nil, int64(t), 0))
}

// MarshalText returns the signed clock spelling.
func (t Time) MarshalText() ([]byte, error) { return t.AppendText(nil) }

// UnmarshalText parses a signed clock value. A single trailing Z is optional.
func (t *Time) UnmarshalText(data []byte) error { return t.parse(string(data)) }

// MarshalJSON encodes the signed clock value as a JSON string.
func (t Time) MarshalJSON() ([]byte, error) {
	text, err := t.AppendText(nil)
	if err != nil {
		return nil, err
	}
	return marshalString(string(text))
}

// UnmarshalJSON parses a signed clock value in a JSON string.
func (t *Time) UnmarshalJSON(data []byte) error { return unmarshalString(data, t.parse) }

// Value supplies signed clock text to database/sql.
func (t Time) Value() (driver.Value, error) {
	text, err := t.AppendText(nil)
	if err != nil {
		return nil, err
	}
	return string(text), nil
}

// String returns the signed clock spelling.
func (t Time64) String() string {
	return string(appendClock(nil, t.ticks, t.precision))
}

// MarshalText returns the signed clock spelling.
func (t Time64) MarshalText() ([]byte, error) { return t.AppendText(nil) }

// UnmarshalText parses a signed clock value. A single trailing Z is optional.
func (t *Time64) UnmarshalText(data []byte) error { return t.parse(string(data)) }

// MarshalJSON encodes the signed clock value as a JSON string.
func (t Time64) MarshalJSON() ([]byte, error) { return marshalString(t.String()) }

// UnmarshalJSON parses a signed clock value in a JSON string.
func (t *Time64) UnmarshalJSON(data []byte) error { return unmarshalString(data, t.parse) }

// Value supplies signed clock text to database/sql.
func (t Time64) Value() (driver.Value, error) { return t.String(), nil }

// Time64Spec declares the precision of a binary Time64 column.
type Time64Spec struct {
	Precision uint8
}

// AppendBinary appends signed little-endian ticks at the column precision.
// Rescaling requires an exact result.
func (s Time64Spec) AppendBinary(dst []byte, v Time64) ([]byte, error) {
	if err := checkPrecision(s.Precision); err != nil {
		return dst, err
	}
	ticks := v.ticks
	if s.Precision > v.precision {
		ticks *= smallPowers[s.Precision-v.precision]
	} else if s.Precision < v.precision {
		divisor := smallPowers[v.precision-s.Precision]
		if ticks%divisor != 0 {
			return dst, fmt.Errorf("cktype: inexact Time64 at precision %d", s.Precision)
		}
		ticks /= divisor
	}
	return binary.LittleEndian.AppendUint64(dst, uint64(ticks)), nil
}

// ReadBinary reads one Time64 at the column precision.
func (s Time64Spec) ReadBinary(src []byte) (Time64, int, error) {
	if len(src) < 8 {
		return Time64{}, 0, io.ErrUnexpectedEOF
	}
	t, err := NewTime64(int64(binary.LittleEndian.Uint64(src)), s.Precision)
	if err != nil {
		return Time64{}, 0, err
	}
	return t, 8, nil
}
