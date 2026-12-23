package cktype

import (
	"cmp"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"sync"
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
	maxTimeSeconds    = 3599999
)

// DateRangeMode determines the accepted Date32 day range.
type DateRangeMode uint8

const (
	PortableDateRange DateRangeMode = iota
	WideDateRange
)

// DateOption configures a Date32 constructor or reader.
type DateOption func(*DateRangeMode)

func WithWideDateRange() DateOption { return func(mode *DateRangeMode) { *mode = WideDateRange } }

func civilDays(year int64, month time.Month, day int) (int64, error) {
	if year < -300_000_000_000 || year > 300_000_000_000 {
		return 0, fmt.Errorf("cktype: year out of range: %d", year)
	}
	if month < time.January || month > time.December || day < 1 || day > 31 {
		return 0, fmt.Errorf("cktype: invalid civil date")
	}
	cycle, rep := year/yearsPerCycle, 2000+int(year%yearsPerCycle)
	t := time.Date(rep, month, day, 0, 0, 0, 0, time.UTC)
	if y, m, d := t.Date(); y != rep || m != month || d != day {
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
func parseDays(s string) (int64, error) {
	if len(s) >= 10 && len(s) <= 19 {
		if i := len(s) - 6; s[i] == '-' && s[i+3] == '-' {
			year := s[:i]
			sign := year[0] == '-' || year[0] == '+'
			y, err := strconv.ParseInt(year, 10, 64)
			m, mOK := fixedDigits(s[i+1 : i+3])
			d, dOK := fixedDigits(s[i+4:])
			if mOK && dOK && err == nil && (!sign && len(year) == 4 || sign && len(year)-1 >= 4) {
				return civilDays(y, time.Month(m), d)
			}
		}
	}
	return 0, fmt.Errorf("cktype: expected YYYY-MM-DD civil date")
}
func midnightUTC(days int64) time.Time { return time.Unix(days*secondsPerDay, 0).UTC() }
func appendCivil(dst []byte, t time.Time) []byte {
	if t.Year() > 9999 {
		dst = append(dst, '+')
	}
	return t.AppendFormat(dst, dateLayout)
}
func civilString(t time.Time) string {
	var buf [48]byte
	return string(appendCivil(buf[:0], t))
}
func scanDate[T any](dst *T, src any, parse func(string) error, fromTime func(time.Time) (T, error), check func(T) error) error {
	if t, ok := src.(time.Time); ok {
		v, err := fromTime(t)
		return setDecoded(dst, v, err)
	}
	return scanWith(dst, src, parse, nil, check)
}

// Date counts unsigned days since 1970-01-01.
type Date uint16

func dateFromDays(n int64) (Date, error) {
	if n < 0 || n > math.MaxUint16 {
		return 0, fmt.Errorf("cktype: Date day count out of range: %d", n)
	}
	return Date(n), nil
}
func NewDate(year int, month time.Month, day int) (Date, error) {
	n, err := civilDays(int64(year), month, day)
	if err != nil {
		return 0, err
	}
	return dateFromDays(n)
}
func DateFromTime(t time.Time) (Date, error) { return NewDate(t.Date()) }
func ParseDate(s string) (Date, error) {
	if len(s) != len(dateLayout) {
		return 0, fmt.Errorf("cktype: expected YYYY-MM-DD civil date")
	}
	n, err := parseDays(s)
	if err != nil {
		return 0, err
	}
	return dateFromDays(n)
}
func MustParseDate(s string) Date                    { return must(ParseDate(s)) }
func (d Date) Days() uint16                          { return uint16(d) }
func (d Date) Time() time.Time                       { return midnightUTC(int64(d)) }
func (d Date) String() string                        { return civilString(d.Time()) }
func (d Date) AppendText(dst []byte) ([]byte, error) { return appendCivil(dst, d.Time()), nil }
func (d Date) MarshalText() ([]byte, error)          { return d.AppendText(nil) }
func (d *Date) UnmarshalText(src []byte) error       { return d.parse(string(src)) }
func (d *Date) parse(s string) error                 { return parseInto(d, s, ParseDate) }
func (d Date) MarshalJSON() ([]byte, error)          { return marshalString(d.String()) }
func (d *Date) UnmarshalJSON(data []byte) error      { return unmarshalString(data, d.parse) }
func (d Date) SQLValue() (any, error)                { return d.String(), nil }
func (d *Date) Scan(src any) error                   { return scanDate(d, src, d.parse, DateFromTime, nil) }
func (d Date) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint16(dst, uint16(d)), nil
}
func (d *Date) ReadBinary(src []byte) (int, error) { return readUint16(d, src) }

// Date32 counts signed days since 1970-01-01.
type Date32 int32

func date32FromDays(n int64, opts []DateOption) (Date32, error) {
	mode := PortableDateRange
	for _, opt := range opts {
		opt(&mode)
	}
	if n < math.MinInt32 || n > math.MaxInt32 || mode != WideDateRange && (n < portableMinDay || n > portableMaxDay) {
		return 0, fmt.Errorf("cktype: Date32 day count out of range: %d", n)
	}
	return Date32(n), nil
}
func NewDate32(year int, month time.Month, day int, opts ...DateOption) (Date32, error) {
	n, err := civilDays(int64(year), month, day)
	if err != nil {
		return 0, err
	}
	return date32FromDays(n, opts)
}
func Date32FromTime(t time.Time, opts ...DateOption) (Date32, error) {
	y, m, d := t.Date()
	return NewDate32(y, m, d, opts...)
}
func ParseDate32(s string, opts ...DateOption) (Date32, error) {
	n, err := parseDays(s)
	if err != nil {
		return 0, err
	}
	return date32FromDays(n, opts)
}
func MustParseDate32(s string, opts ...DateOption) Date32 { return must(ParseDate32(s, opts...)) }
func ReadDate32Binary(src []byte, opts ...DateOption) (Date32, int, error) {
	return readFixed(src, 4, func(b []byte) (Date32, error) {
		return date32FromDays(int64(int32(binary.LittleEndian.Uint32(b))), opts)
	})
}
func (d Date32) Days() int32                           { return int32(d) }
func (d Date32) Time() time.Time                       { return midnightUTC(int64(d)) }
func (d Date32) String() string                        { return civilString(d.Time()) }
func (d Date32) AppendText(dst []byte) ([]byte, error) { return appendCivil(dst, d.Time()), nil }
func (d Date32) MarshalText() ([]byte, error)          { return d.AppendText(nil) }
func (d *Date32) UnmarshalText(src []byte) error       { return d.parse(string(src)) }
func (d *Date32) parse(s string) error                 { v, err := ParseDate32(s); return setDecoded(d, v, err) }
func (d Date32) MarshalJSON() ([]byte, error)          { return marshalString(d.String()) }
func (d *Date32) UnmarshalJSON(data []byte) error      { return unmarshalString(data, d.parse) }
func (d Date32) SQLValue() (any, error)                { return d.String(), nil }
func (d Date32) AppendBinary(dst []byte) ([]byte, error) {
	return binary.LittleEndian.AppendUint32(dst, uint32(d)), nil
}
func (d *Date32) ReadBinary(src []byte) (int, error) {
	return consumeBinary(d, src, func(data []byte) (Date32, int, error) { return ReadDate32Binary(data) })
}
func (d *Date32) Scan(src any) error {
	return scanDate(d, src, d.parse, func(t time.Time) (Date32, error) { return Date32FromTime(t) }, func(v Date32) error {
		_, err := date32FromDays(int64(v), nil)
		return err
	})
}

type dateTime64Options struct {
	loc         *time.Location
	wide, exact bool
}

// DateTime64Option configures conversion into a DateTime64.
type DateTime64Option func(*dateTime64Options)

func WithLocation(loc *time.Location) DateTime64Option {
	return func(cfg *dateTime64Options) { cfg.loc = loc }
}
func WithWideRange() DateTime64Option       { return func(cfg *dateTime64Options) { cfg.wide = true } }
func WithExactSubseconds() DateTime64Option { return func(cfg *dateTime64Options) { cfg.exact = true } }
func dateTimeOptions(opts []DateTime64Option) (cfg dateTime64Options) {
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// DateTime64 holds an instant as signed Unix ticks at a precision of 0 to 9.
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
func splitTicks(ticks int64, prec uint8) (seconds, nanos int64) {
	units := smallPowers[prec]
	seconds, rem := ticks/units, ticks%units
	if rem < 0 {
		seconds, rem = seconds-1, rem+units
	}
	return seconds, rem * smallPowers[9-prec]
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
		days, seconds = days-1, seconds+secondsPerDay
	}
	return scaleTime(days, uint64(seconds), secondsPerDay)
}
func NewDateTime64(t time.Time, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return dateTimeFromUnix(t.Unix(), int64(t.Nanosecond()), precision, dateTimeOptions(opts))
}
func DateTime64FromTicks(ticks int64, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return dateTimeFromTicks(ticks, precision, dateTimeOptions(opts))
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
func dateTimeFromTicks(ticks int64, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	if err := checkPrecision(precision); err != nil {
		return DateTime64{}, err
	}
	d := DateTime64{ticks: ticks, precision: precision, loc: cfg.loc}
	if s, _ := d.splitTicks(); !cfg.wide && (s < portableMinSecond || s >= portableEndSecond) {
		return DateTime64{}, fmt.Errorf("cktype: DateTime64 outside portable UTC range")
	}
	return d, nil
}
func (d DateTime64) splitTicks() (int64, int64)       { return splitTicks(d.ticks, d.precision) }
func (d DateTime64) Ticks() int64                     { return d.ticks }
func (d DateTime64) Precision() uint8                 { return d.precision }
func (d DateTime64) Location() *time.Location         { return cmp.Or(d.loc, time.UTC) }
func (d DateTime64) In(loc *time.Location) DateTime64 { d.loc = loc; return d }
func (d DateTime64) Time() time.Time                  { s, n := d.splitTicks(); return time.Unix(s, n).In(d.Location()) }
func (d DateTime64) Equal(other DateTime64) bool {
	s, n := d.splitTicks()
	rs, rn := other.splitTicks()
	return s == rs && n == rn
}
func ParseDateTime64(s string, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	return parseDateTime64(s, precision, dateTimeOptions(opts))
}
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
	if n := i - 1; n == 0 || n > 9 {
		return 0, 0, "", fmt.Errorf("cktype: expected 1 to 9 fractional digits")
	} else {
		value, _ := fixedDigits(s[1:i])
		return int64(value) * smallPowers[9-n], uint8(n), s[i:], nil
	}
}
func resolvePrecision(p uint8, infer bool, s string) (uint8, error) {
	if !infer {
		return p, nil
	}
	p = 0
	if _, frac, ok := strings.Cut(s, "."); ok {
		for i := range len(frac) {
			if !digit(frac[i]) {
				break
			}
			if i == 9 {
				return 0, fmt.Errorf("cktype: too many fractional digits")
			}
			p++
		}
	}
	return p, nil
}
func utcOffset(s string) (int, error) {
	if s == "Z" {
		return 0, nil
	}
	if len(s) >= 3 && (s[0] == '+' || s[0] == '-') {
		sign, r, h, m, sc := 1, s[1:], "", "00", "00"
		if s[0] == '-' {
			sign = -1
		}
		switch len(r) {
		case 2:
			h = r
		case 4:
			h, m = r[:2], r[2:]
		case 5:
			if r[2] == ':' {
				h, m = r[:2], r[3:]
			}
		case 8:
			if r[2] == ':' && r[5] == ':' {
				h, m, sc = r[:2], r[3:5], r[6:]
			}
		}
		if secs, ok := clockSeconds(h, m, sc); h != "" && ok && secs < secondsPerDay {
			return sign * int(secs), nil
		}
		s = r
	}
	return 0, fmt.Errorf("cktype: invalid UTC offset %q", s)
}
func parseDateTime64(s string, precision uint8, cfg dateTime64Options) (DateTime64, error) {
	sep := strings.IndexAny(s, "T ")
	if sep < 10 || len(s)-sep < 9 {
		return DateTime64{}, fmt.Errorf("cktype: expected ISO date and time")
	}
	days, err := parseDays(s[:sep])
	if err != nil {
		return DateTime64{}, err
	}
	clock := s[sep+1:]
	secondOfDay, ok := clockSeconds(clock[:2], clock[3:5], clock[6:8])
	if clock[2] != ':' || clock[5] != ':' || !ok || secondOfDay >= secondsPerDay {
		return DateTime64{}, fmt.Errorf("cktype: invalid wall-clock time")
	}
	nano, _, zone, err := splitFraction(clock[8:])
	if err != nil {
		return DateTime64{}, err
	}
	var offset int
	if zone != "" {
		if offset, err = utcOffset(zone); err != nil {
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
	const window = 2 * secondsPerDay
	wall, ok := civilSeconds(days, secondOfDay)
	if !ok {
		wall = math.MaxInt64
		if days < 0 {
			wall = math.MinInt64
		}
	}
	lo, hi := max(wall, math.MinInt64+window)-window, min(wall, math.MaxInt64-window)+window
	var found int64
	hasMatch := false
	for second := lo; ; {
		t := time.Unix(second, 0).In(loc)
		_, offset := t.Zone()
		if candidate, ok := civilSeconds(days, secondOfDay-int64(offset)); ok {
			if _, actual := time.Unix(candidate, 0).In(loc).Zone(); offset == actual {
				if hasMatch && candidate != found {
					return 0, fmt.Errorf("cktype: ambiguous local time in %s; supply an explicit offset", loc)
				}
				found, hasMatch = candidate, true
			}
		}
		_, end := t.ZoneBounds()
		if next := end.Unix(); end.IsZero() || next <= second || next > hi {
			break
		} else {
			second = next
		}
	}
	if !hasMatch {
		return 0, fmt.Errorf("cktype: nonexistent local time in %s", loc)
	}
	return found, nil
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
func (d DateTime64) String() string {
	var buf [48]byte
	out, _ := d.AppendText(buf[:0])
	return string(out)
}
func (d DateTime64) AppendText(dst []byte) ([]byte, error) {
	seconds, nanos := d.splitTicks()
	t := time.Unix(seconds, nanos).In(d.Location())
	_, offset := t.Zone()
	cycle, rem := seconds/secondsPerCycle, seconds%secondsPerCycle
	wall := time.Unix(rem+int64(offset), nanos).UTC()
	year := cycle*yearsPerCycle + int64(wall.Year())
	if year < 0 {
		dst, year = append(dst, '-'), -year
	} else if year > 9999 {
		dst = append(dst, '+')
	}
	for _, place := range [3]int64{1000, 100, 10} {
		if year < place {
			dst = append(dst, '0')
		}
	}
	dst = appendFraction(wall.AppendFormat(strconv.AppendInt(dst, year, 10), dateTimeLayout), nanos/smallPowers[9-d.precision], d.precision)
	if offset%60 != 0 {
		return t.AppendFormat(dst, "Z07:00:00"), nil
	}
	return t.AppendFormat(dst, "Z07:00"), nil
}
func (d DateTime64) MarshalText() ([]byte, error)     { return d.AppendText(nil) }
func (d *DateTime64) UnmarshalText(data []byte) error { return d.parse(string(data)) }
func (d DateTime64) MarshalJSON() ([]byte, error)     { return marshalString(d.String()) }
func (d *DateTime64) UnmarshalJSON(data []byte) error { return unmarshalString(data, d.parse) }
func (d DateTime64) SQLValue() (any, error)           { return d.String(), nil }
func (d *DateTime64) parse(s string) error {
	p, err := resolvePrecision(d.precision, *d == (DateTime64{}), s)
	if err != nil {
		return err
	}
	v, err := ParseDateTime64(s, p, WithLocation(d.loc))
	return setDecoded(d, v, err)
}
func (d *DateTime64) Scan(src any) error {
	return scanDate(d, src, d.parse, func(t time.Time) (DateTime64, error) {
		return dateTimeFromUnix(t.Unix(), int64(t.Nanosecond()), d.precision, dateTime64Options{loc: d.loc})
	}, nil)
}

// DateTime64Spec is the precision, zone and range policy for a binary column.
type DateTime64Spec struct {
	Precision uint8
	Location  *time.Location
	WideRange bool
}

func (s DateTime64Spec) AppendBinary(dst []byte, v DateTime64) ([]byte, error) {
	seconds, nanos := v.splitTicks()
	t, err := dateTimeFromUnix(seconds, nanos, s.Precision, dateTime64Options{loc: s.Location, wide: s.WideRange, exact: true})
	if err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint64(dst, uint64(t.ticks)), nil
}
func (s DateTime64Spec) ReadBinary(src []byte) (DateTime64, int, error) {
	return readFixed(src, 8, func(b []byte) (DateTime64, error) {
		return dateTimeFromTicks(int64(binary.LittleEndian.Uint64(b)), s.Precision, dateTime64Options{loc: s.Location, wide: s.WideRange})
	})
}

func clockSeconds(hour, minute, second string) (int64, bool) {
	h, hOK := fixedDigits(hour)
	m, mOK := fixedDigits(minute)
	s, sOK := fixedDigits(second)
	return int64(3600*h + 60*m + s), hOK && mOK && sOK && m < 60 && s < 60
}
func parseClock(s string) (seconds int64, negative bool, tail string, err error) {
	s, _ = strings.CutSuffix(s, "Z")
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		negative, s = s[0] == '-', s[1:]
	}
	hour, rest, ok := strings.Cut(s, ":")
	if !ok || len(hour) < 2 || len(hour) > 3 || len(rest) < 5 || rest[2] != ':' {
		return 0, false, "", fmt.Errorf("cktype: expected HH:MM:SS")
	}
	if seconds, ok = clockSeconds(hour, rest[:2], rest[3:5]); !ok {
		return 0, false, "", fmt.Errorf("cktype: invalid clock time")
	}
	return seconds, negative, rest[5:], nil
}
func appendClock(dst []byte, ticks int64, precision uint8) []byte {
	if ticks < 0 {
		dst, ticks = append(dst, '-'), -ticks
	}
	units := smallPowers[precision]
	seconds := ticks / units
	if seconds < 36000 {
		dst = append(dst, '0')
	}
	dst = strconv.AppendInt(dst, seconds/3600, 10)
	m, s := byte(seconds/60%60), byte(seconds%60)
	return appendFraction(append(dst, ':', '0'+m/10, '0'+m%10, ':', '0'+s/10, '0'+s%10), ticks%units, precision)
}

// Time holds a whole-second clock value or duration up to ±999:59:59.
type Time int32

func NewTime(seconds int32) (Time, error) {
	if seconds < -maxTimeSeconds || seconds > maxTimeSeconds {
		return 0, fmt.Errorf("cktype: Time seconds out of range: %d", seconds)
	}
	return Time(seconds), nil
}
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
func MustParseTime(s string) Time               { return must(ParseTime(s)) }
func (t Time) Seconds() int32                   { return int32(t) }
func (t Time) String() string                   { return string(appendClock(nil, int64(t), 0)) }
func (t Time) check() error                     { _, err := NewTime(t.Seconds()); return err }
func (t Time) MarshalText() ([]byte, error)     { return t.AppendText(nil) }
func (t *Time) UnmarshalText(data []byte) error { return t.parse(string(data)) }
func (t *Time) parse(s string) error            { return parseInto(t, s, ParseTime) }
func (t *Time) UnmarshalJSON(data []byte) error { return unmarshalString(data, t.parse) }
func (t *Time) Scan(src any) error              { return scanWith(t, src, t.parse, nil, Time.check) }
func (t Time) AppendText(dst []byte) ([]byte, error) {
	if err := t.check(); err != nil {
		return dst, err
	}
	return appendClock(dst, int64(t), 0), nil
}
func (t Time) MarshalJSON() ([]byte, error) {
	if err := t.check(); err != nil {
		return nil, err
	}
	return marshalString(t.String())
}
func (t Time) SQLValue() (any, error) {
	if err := t.check(); err != nil {
		return nil, err
	}
	return t.String(), nil
}
func (t Time) AppendBinary(dst []byte) ([]byte, error) {
	if err := t.check(); err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint32(dst, uint32(t)), nil
}
func (t *Time) ReadBinary(src []byte) (int, error) {
	v, n, err := readFixed(src, 4, func(b []byte) (Time, error) { return NewTime(int32(binary.LittleEndian.Uint32(b))) })
	return n, setDecoded(t, v, err)
}

// Time64 holds a signed clock value or duration with up to nine fractional digits.
type Time64 struct {
	ticks     int64
	precision uint8
}

func NewTime64(ticks int64, precision uint8) (Time64, error) {
	if err := checkPrecision(precision); err != nil {
		return Time64{}, err
	}
	if limit := (maxTimeSeconds+1)*smallPowers[precision] - 1; ticks < -limit || ticks > limit {
		return Time64{}, fmt.Errorf("cktype: Time64 ticks out of range: %d", ticks)
	}
	return Time64{ticks: ticks, precision: precision}, nil
}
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
func MustParseTime64(s string, precision uint8) Time64 { return must(ParseTime64(s, precision)) }
func (t Time64) Ticks() int64                          { return t.ticks }
func (t Time64) Precision() uint8                      { return t.precision }
func (t Time64) IsZero() bool                          { return t.ticks == 0 }
func (t Time64) String() string                        { return string(appendClock(nil, t.ticks, t.precision)) }
func (t Time64) AppendText(dst []byte) ([]byte, error) {
	return appendClock(dst, t.ticks, t.precision), nil
}
func (t Time64) MarshalText() ([]byte, error)     { return t.AppendText(nil) }
func (t *Time64) UnmarshalText(data []byte) error { return t.parse(string(data)) }
func (t Time64) MarshalJSON() ([]byte, error)     { return marshalString(t.String()) }
func (t *Time64) UnmarshalJSON(data []byte) error { return unmarshalString(data, t.parse) }
func (t Time64) SQLValue() (any, error)           { return t.String(), nil }
func (t *Time64) Scan(src any) error              { return scanText(t, src, t.parse) }
func (t *Time64) parse(s string) error {
	p, err := resolvePrecision(t.precision, *t == (Time64{}), s)
	if err != nil {
		return err
	}
	v, err := ParseTime64(s, p)
	return setDecoded(t, v, err)
}

// Time64Spec declares the precision of a binary Time64 column.
type Time64Spec struct{ Precision uint8 }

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
func (s Time64Spec) ReadBinary(src []byte) (Time64, int, error) {
	return readFixed(src, 8, func(b []byte) (Time64, error) {
		return NewTime64(int64(binary.LittleEndian.Uint64(b)), s.Precision)
	})
}

var (
	minDateTime64Time = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	maxDateTime64Time = time.Date(2299, 12, 31, 23, 59, 59, 999_999_999, time.UTC)
	tzCache           sync.Map
)

// Ticks64 represents raw signed 64-bit ClickHouse DateTime64 ticks without a *time.Location pointer.
type Ticks64 struct {
	Ticks     int64
	Precision uint8
	TZ        string
}

func ValidateDateTime64Time(t time.Time) error {
	if t.IsZero() || t.Before(minDateTime64Time) || t.After(maxDateTime64Time) {
		return fmt.Errorf("cktype: timestamp %s is outside ClickHouse DateTime64 range [1900..2299]", t.UTC().Format(time.RFC3339Nano))
	}
	return nil
}
func Ticks64FromTime(t time.Time, prec uint8, tz ...string) (Ticks64, error) {
	if err := checkPrecision(prec); err != nil {
		return Ticks64{}, err
	}
	if err := ValidateDateTime64Time(t); err != nil {
		return Ticks64{}, err
	}
	ticks, ok := scaleTime(t.Unix(), uint64(int64(t.Nanosecond())/smallPowers[9-prec]), uint64(smallPowers[prec]))
	if !ok {
		return Ticks64{}, fmt.Errorf("cktype: timestamp overflows int64 DateTime64(%d) ticks", prec)
	}
	zone := ""
	if len(tz) > 0 {
		zone = tz[0]
	}
	return Ticks64{Ticks: ticks, Precision: prec, TZ: zone}, nil
}
func (t Ticks64) Time() (time.Time, error) {
	if err := checkPrecision(t.Precision); err != nil {
		return time.Time{}, err
	}
	loc, err := loadCachedLocation(t.TZ)
	if err != nil {
		return time.Time{}, err
	}
	sec, nanos := splitTicks(t.Ticks, t.Precision)
	return time.Unix(sec, nanos).In(loc), nil
}
func FormatTime64Param(t time.Time, prec uint8, tz string) (string, error) {
	if err := checkPrecision(prec); err != nil {
		return "", err
	}
	if err := ValidateDateTime64Time(t); err != nil {
		return "", err
	}
	loc, err := loadCachedLocation(tz)
	if err != nil {
		return "", err
	}
	inLoc := t.In(loc)
	var buf [32]byte
	return string(appendFraction(inLoc.AppendFormat(buf[:0], "2006-01-02 15:04:05"), int64(inLoc.Nanosecond())/smallPowers[9-prec], prec)), nil
}
func (t Ticks64) SQLValue() (any, error) {
	tm, err := t.Time()
	if err != nil {
		return nil, err
	}
	return FormatTime64Param(tm, t.Precision, t.TZ)
}
func scanNilOr[T any](p *T, dst *Ticks64, fn func(T) error) error {
	if p == nil {
		*dst = Ticks64{}
		return nil
	}
	return fn(*p)
}
func (t *Ticks64) Scan(src any) error {
	assignDT := func(v DateTime64) error {
		*t = Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: cachedZoneName(v.loc)}
		return nil
	}
	switch v := src.(type) {
	case nil:
		*t = Ticks64{}
		return nil
	case Ticks64:
		return t.assign(v)
	case *Ticks64:
		return scanNilOr(v, t, t.assign)
	case DateTime64:
		return assignDT(v)
	case *DateTime64:
		return scanNilOr(v, t, assignDT)
	case time.Time:
		return t.scanTime(v)
	case *time.Time:
		return scanNilOr(v, t, t.scanTime)
	case string:
		return t.scanText(v)
	case []byte:
		return t.scanText(string(v))
	default:
		return fmt.Errorf("cktype: cannot scan %T into *Ticks64", src)
	}
}
func (t *Ticks64) assign(v Ticks64) error {
	if err := checkPrecision(v.Precision); err != nil {
		return err
	}
	if _, err := loadCachedLocation(v.TZ); err != nil {
		return err
	}
	*t = v
	return nil
}
func cachedZoneName(loc *time.Location) string {
	if loc != nil && loc != time.UTC && loc != time.Local {
		if _, err := loadCachedLocation(loc.String()); err == nil {
			return loc.String()
		}
	}
	return ""
}
func (t *Ticks64) scanTime(v time.Time) error {
	prec := t.Precision
	if prec > 9 || *t == (Ticks64{}) {
		prec = 6
		if v.Nanosecond()%1000 != 0 {
			prec = 9
		}
	}
	out, err := Ticks64FromTime(v, prec, cmp.Or(t.TZ, cachedZoneName(v.Location())))
	return setDecoded(t, out, err)
}
func (t *Ticks64) scanText(s string) error {
	p, err := resolvePrecision(t.Precision, t.Precision > 9 || *t == (Ticks64{}), s)
	if err != nil {
		return err
	}
	loc, err := loadCachedLocation(t.TZ)
	if err != nil {
		return err
	}
	dt, err := ParseDateTime64(s, p, WithLocation(loc))
	if err == nil {
		*t = Ticks64{Ticks: dt.Ticks(), Precision: dt.Precision(), TZ: t.TZ}
	}
	return err
}
func loadCachedLocation(name string) (*time.Location, error) {
	if name == "" || name == "UTC" {
		return time.UTC, nil
	}
	if v, ok := tzCache.Load(name); ok {
		return v.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("cktype: invalid timezone %q: %w", name, err)
	}
	tzCache.Store(name, loc)
	return loc, nil
}

// IntervalUnit identifies the unit of a ClickHouse Interval value.
type IntervalUnit uint8

const (
	Nanosecond IntervalUnit = iota + 1
	Microsecond
	Millisecond
	Second
	Minute
	Hour
	Day
	Week
	Month
	Quarter
	Year
)

var intervalUnitNames = [...]string{
	Nanosecond: "Nanosecond", Microsecond: "Microsecond", Millisecond: "Millisecond",
	Second: "Second", Minute: "Minute", Hour: "Hour",
	Day: "Day", Week: "Week", Month: "Month", Quarter: "Quarter", Year: "Year",
}

func (u IntervalUnit) Valid() bool     { return u >= Nanosecond && u <= Year }
func (u IntervalUnit) SQLUnit() string { return strings.ToUpper(u.String()) }
func (u IntervalUnit) String() string {
	if !u.Valid() {
		return ""
	}
	return intervalUnitNames[u]
}
func (u IntervalUnit) ClickHouseType() string {
	if !u.Valid() {
		return ""
	}
	return "Interval" + intervalUnitNames[u]
}

// ParseIntervalUnit parses a unit name (such as "Day" or "IntervalDay") case-insensitively.
func ParseIntervalUnit(s string) (IntervalUnit, error) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 8 && strings.EqualFold(trimmed[:8], "Interval") {
		trimmed = trimmed[8:]
	}
	for u := Nanosecond; u <= Year; u++ {
		if strings.EqualFold(trimmed, intervalUnitNames[u]) {
			return u, nil
		}
	}
	return 0, fmt.Errorf("cktype: invalid interval unit %q", s)
}

// Interval represents a ClickHouse Interval* value paired with its unit.
type Interval struct {
	value int64
	unit  IntervalUnit
}

func NewInterval(value int64, unit IntervalUnit) (Interval, error) {
	if !unit.Valid() {
		return Interval{}, fmt.Errorf("cktype: invalid interval unit %d", unit)
	}
	return Interval{value: value, unit: unit}, nil
}
func MustNewInterval(value int64, unit IntervalUnit) Interval { return must(NewInterval(value, unit)) }
func (i Interval) Int64() int64                               { return i.value }
func (i Interval) Unit() IntervalUnit                         { return i.unit }
func (i Interval) IsZero() bool                               { return i.value == 0 && i.unit == 0 }
func (i Interval) MarshalText() ([]byte, error)               { return i.AppendText(nil) }
func (i Interval) Validate() error {
	if !i.unit.Valid() {
		return fmt.Errorf("cktype: invalid interval unit %d", i.unit)
	}
	return nil
}
func (i Interval) String() string {
	if !i.unit.Valid() {
		return ""
	}
	return strconv.FormatInt(i.value, 10) + " " + i.unit.String()
}
func (i Interval) AppendText(dst []byte) ([]byte, error) {
	if err := i.Validate(); err != nil {
		return dst, err
	}
	return append(append(strconv.AppendInt(dst, i.value, 10), ' '), i.unit.String()...), nil
}
func (i *Interval) UnmarshalText(data []byte) error {
	v, err := parseIntervalText(string(data), i.unit)
	return setDecoded(i, v, err)
}
func parseIntervalText(s string, defaultUnit IntervalUnit) (Interval, error) {
	fields := strings.Fields(s)
	if len(fields) > 0 && strings.EqualFold(fields[0], "INTERVAL") {
		fields = fields[1:]
	}
	if len(fields) < 1 || len(fields) > 2 {
		return Interval{}, fmt.Errorf("cktype: invalid interval %q", s)
	}
	unit := defaultUnit
	if len(fields) == 1 && !unit.Valid() {
		return Interval{}, fmt.Errorf("cktype: interval %q requires a unit", s)
	}
	n, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return Interval{}, fmt.Errorf("cktype: invalid interval value %q: %w", fields[0], err)
	}
	if len(fields) == 2 {
		if unit, err = ParseIntervalUnit(fields[1]); err != nil {
			return Interval{}, err
		}
	}
	return Interval{value: n, unit: unit}, nil
}
func (i Interval) MarshalJSON() ([]byte, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	return marshalString(i.String())
}
func (i *Interval) UnmarshalJSON(data []byte) error {
	switch jsontext.Value(data).Kind() {
	case '"':
		return unmarshalString(data, func(s string) error {
			out, err := parseIntervalText(s, i.unit)
			return setDecoded(i, out, err)
		})
	case '{':
		var in struct {
			Value int64  `json:"value"`
			Unit  string `json:"unit"`
		}
		if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
			return err
		}
		unit, err := ParseIntervalUnit(in.Unit)
		if err != nil {
			return err
		}
		out, err := NewInterval(in.Value, unit)
		return setDecoded(i, out, err)
	case '0':
		if i.unit.Valid() && jsonNumber(data) {
			var n int64
			if err := jsonv2.Unmarshal(data, &n); err != nil {
				return err
			}
			*i = Interval{value: n, unit: i.unit}
			return nil
		}
		return fmt.Errorf("cktype: numeric JSON interval requires a preset unit")
	default:
		return fmt.Errorf("cktype: expected JSON string or object for Interval")
	}
}
func (i Interval) AppendBinary(dst []byte) ([]byte, error) {
	if err := i.Validate(); err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint64(dst, uint64(i.value)), nil
}
func (i *Interval) ReadBinary(src []byte) (int, error) {
	if err := i.Validate(); err != nil {
		return 0, err
	}
	v, n, err := readFixed(src, 8, func(b []byte) (Interval, error) {
		return Interval{value: int64(binary.LittleEndian.Uint64(b)), unit: i.unit}, nil
	})
	return n, setDecoded(i, v, err)
}
func (i Interval) SQLValue() (any, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	return i.String(), nil
}
func (i *Interval) Scan(src any) error {
	if i.unit.Valid() {
		if text, ok := integerText(src); ok {
			n, err := strconv.ParseInt(text, 10, 64)
			return setDecoded(i, Interval{value: n, unit: i.unit}, err)
		}
	}
	return scanWith(i, src, func(s string) error { return i.UnmarshalText([]byte(s)) }, nil, Interval.Validate)
}
