package cktype

import (
	"cmp"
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
	portableMinDay    = -25567 // 1900-01-01
	portableMaxDay    = 120529 // 2299-12-31
	portableMinSecond = portableMinDay * secondsPerDay
	portableEndSecond = (portableMaxDay + 1) * secondsPerDay
	dateLayout        = "2006-01-02"
)

type (
	Date    uint16
	Date32  int32
	dt64Cfg struct {
		loc  *time.Location
		wide bool
	}
	DateTime64Option func(*dt64Cfg)
	DateTime64       struct {
		ticks     int64
		precision uint8
		loc       *time.Location
	}
	Ticks64 struct {
		Ticks     int64
		Precision uint8
		TZ        string
	}
	IntervalUnit uint8
	Interval     struct {
		value int64
		unit  IntervalUnit
	}
)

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

var (
	dtLayouts         = [...]string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"}
	tzCache           sync.Map
	intervalUnitNames = [...]string{Nanosecond: "Nanosecond", Microsecond: "Microsecond", Millisecond: "Millisecond", Second: "Second", Minute: "Minute", Hour: "Hour", Day: "Day", Week: "Week", Month: "Month", Quarter: "Quarter", Year: "Year"}
)

func dateRange[T ~uint16 | ~int32](n, lo, hi int64, err error) (T, error) {
	if err != nil || n < lo || n > hi {
		return 0, cmp.Or(err, fmt.Errorf("cktype: date out of range"))
	}
	return T(n), nil
}
func timeToDays(t time.Time) int64 {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / secondsPerDay
}
func parseDays(s string) (int64, error) {
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		return 0, fmt.Errorf("cktype: expected YYYY-MM-DD")
	}
	return t.Unix() / secondsPerDay, nil
}
func scanDate[T ~uint16 | ~int32](dst *T, src any, fromTime func(time.Time) (T, error), parse func(string) (T, error)) error {
	if t, ok := src.(time.Time); ok {
		v, err := fromTime(t)
		return setDecoded(dst, v, err)
	}
	return scanWith(dst, src, func(s string) error { return parseInto(dst, s, parse) }, nil)
}

func DateFromTime(t time.Time) (Date, error) {
	return dateRange[Date](timeToDays(t), 0, math.MaxUint16, nil)
}
func ParseDate(s string) (Date, error) {
	n, e := parseDays(s)
	return dateRange[Date](n, 0, math.MaxUint16, e)
}
func MustParseDate(s string) Date { return must(ParseDate(s)) }
func (d Date) Time() time.Time    { return time.Unix(int64(d)*secondsPerDay, 0).UTC() }
func (d Date) String() string     { return d.Time().Format(dateLayout) }
func (d Date) AppendText(dst []byte) ([]byte, error) {
	return d.Time().AppendFormat(dst, dateLayout), nil
}
func (d Date) SQLValue() (any, error) { return d.String(), nil }
func (d *Date) Scan(src any) error    { return scanDate(d, src, DateFromTime, ParseDate) }

func Date32FromTime(t time.Time) (Date32, error) {
	return dateRange[Date32](timeToDays(t), portableMinDay, portableMaxDay, nil)
}
func ParseDate32(s string) (Date32, error) {
	n, e := parseDays(s)
	return dateRange[Date32](n, portableMinDay, portableMaxDay, e)
}
func MustParseDate32(s string) Date32 { return must(ParseDate32(s)) }
func (d Date32) Time() time.Time      { return time.Unix(int64(d)*secondsPerDay, 0).UTC() }
func (d Date32) String() string       { return d.Time().Format(dateLayout) }
func (d Date32) AppendText(dst []byte) ([]byte, error) {
	return d.Time().AppendFormat(dst, dateLayout), nil
}
func (d Date32) SQLValue() (any, error) { return d.String(), nil }
func (d *Date32) Scan(src any) error    { return scanDate(d, src, Date32FromTime, ParseDate32) }

func WithLocation(loc *time.Location) DateTime64Option { return func(c *dt64Cfg) { c.loc = loc } }
func WithWideRange() DateTime64Option                  { return func(c *dt64Cfg) { c.wide = true } }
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
func dtFromUnix(sec, nanos int64, p uint8, cfg dt64Cfg) (DateTime64, error) {
	if err := checkPrecision(p); err != nil {
		return DateTime64{}, err
	}
	hi, lo := bits.Mul64(magnitude(sec), uint64(smallPowers[p]))
	frac := uint64(nanos / smallPowers[9-p])
	var ticks int64
	var ok bool
	if sec < 0 {
		var c uint64
		lo, c = bits.Sub64(lo, frac, 0)
		hi, _ = bits.Sub64(hi, 0, c)
		ticks, ok = -int64(lo), hi == 0 && lo <= 1<<63
	} else {
		var c uint64
		lo, c = bits.Add64(lo, frac, 0)
		ticks, ok = int64(lo), hi == 0 && c == 0 && lo <= math.MaxInt64
	}
	if !ok || (!cfg.wide && (sec < portableMinSecond || sec >= portableEndSecond)) {
		return DateTime64{}, fmt.Errorf("cktype: DateTime64 out of range")
	}
	return DateTime64{ticks, p, cfg.loc}, nil
}
func resolveDT64Cfg(opts []DateTime64Option) (cfg dt64Cfg) {
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	return cfg
}
func DateTime64FromTicks(ticks int64, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	if err := checkPrecision(precision); err != nil {
		return DateTime64{}, err
	}
	cfg := resolveDT64Cfg(opts)
	if s, _ := splitTicks(ticks, precision); !cfg.wide && (s < portableMinSecond || s >= portableEndSecond) {
		return DateTime64{}, fmt.Errorf("cktype: DateTime64 out of range")
	}
	return DateTime64{ticks, precision, cfg.loc}, nil
}
func ParseDateTime64(s string, precision uint8, opts ...DateTime64Option) (DateTime64, error) {
	cfg := resolveDT64Cfg(opts)
	loc := cmp.Or(cfg.loc, time.UTC)
	for _, layout := range dtLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return dtFromUnix(t.Unix(), int64(t.Nanosecond()), precision, cfg)
		}
	}
	return DateTime64{}, fmt.Errorf("cktype: invalid DateTime64 %q", s)
}
func (d DateTime64) Ticks() int64             { return d.ticks }
func (d DateTime64) Precision() uint8         { return d.precision }
func (d DateTime64) Location() *time.Location { return cmp.Or(d.loc, time.UTC) }
func (d DateTime64) Time() time.Time {
	s, n := splitTicks(d.ticks, d.precision)
	return time.Unix(s, n).In(d.Location())
}
func (d DateTime64) String() string {
	s, _ := FormatTime64Param(d.Time(), d.precision, d.Location().String())
	return s
}

func Ticks64FromTime(t time.Time, prec uint8, tz ...string) (Ticks64, error) {
	if t.IsZero() {
		return Ticks64{}, fmt.Errorf("cktype: zero timestamp")
	}
	dt, err := dtFromUnix(t.Unix(), int64(t.Nanosecond()), prec, dt64Cfg{})
	zone := ""
	if len(tz) > 0 {
		zone = tz[0]
	}
	return Ticks64{dt.ticks, prec, zone}, err
}
func (t Ticks64) Time() (time.Time, error) {
	if err := checkPrecision(t.Precision); err != nil {
		return time.Time{}, err
	}
	loc, err := loadCachedLocation(t.TZ)
	if err != nil {
		return time.Time{}, err
	}
	s, n := splitTicks(t.Ticks, t.Precision)
	return time.Unix(s, n).In(loc), nil
}
func FormatTime64Param(t time.Time, prec uint8, tz string) (string, error) {
	if t.IsZero() || t.Unix() < portableMinSecond || t.Unix() >= portableEndSecond {
		return "", fmt.Errorf("cktype: timestamp outside DateTime64 range")
	}
	if err := checkPrecision(prec); err != nil {
		return "", err
	}
	loc, err := loadCachedLocation(tz)
	if err != nil {
		return "", err
	}
	inLoc := t.In(loc)
	var buf [32]byte
	dst := inLoc.AppendFormat(buf[:0], "2006-01-02 15:04:05")
	if prec > 0 {
		frac := int64(inLoc.Nanosecond()) / smallPowers[9-prec]
		dst = append(dst, '.')
		for place := int(prec) - 1; place >= 0; place-- {
			dst = append(dst, '0'+byte(frac/smallPowers[place]%10))
		}
	}
	return string(dst), nil
}
func (t Ticks64) SQLValue() (any, error) {
	tm, err := t.Time()
	if err != nil {
		return nil, err
	}
	return FormatTime64Param(tm, t.Precision, t.TZ)
}
func (t *Ticks64) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*t = Ticks64{}
		return nil
	case Ticks64:
		*t = v
		return checkPrecision(v.Precision)
	case DateTime64:
		tz := ""
		if v.loc != nil {
			tz = v.loc.String()
		}
		*t = Ticks64{v.ticks, v.precision, tz}
		return nil
	case time.Time:
		p, tz := t.Precision, t.TZ
		if *t == (Ticks64{}) {
			p = 6
			if v.Nanosecond()%1000 != 0 {
				p = 9
			}
		}
		if tz == "" && v.Location() != nil {
			tz = v.Location().String()
		}
		out, err := Ticks64FromTime(v, p, tz)
		return setDecoded(t, out, err)
	case string, []byte:
		s, ok := v.(string)
		if !ok {
			s = string(v.([]byte))
		}
		p := t.Precision
		if *t == (Ticks64{}) {
			if _, frac, ok := strings.Cut(s, "."); ok {
				for i := 0; i < len(frac) && digit(frac[i]) && p < 9; i++ {
					p++
				}
			}
		}
		loc, err := loadCachedLocation(t.TZ)
		if err != nil {
			return err
		}
		dt, err := ParseDateTime64(s, p, WithLocation(loc))
		if err == nil {
			*t = Ticks64{dt.ticks, dt.precision, t.TZ}
		}
		return err
	}
	return fmt.Errorf("cktype: cannot scan %T into *Ticks64", src)
}
func loadCachedLocation(name string) (*time.Location, error) {
	if name == "" || name == "UTC" {
		return time.UTC, nil
	}
	if v, ok := tzCache.Load(name); ok {
		return v.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err == nil {
		tzCache.Store(name, loc)
	}
	return loc, err
}

func (u IntervalUnit) Valid() bool            { return u >= Nanosecond && u <= Year }
func (u IntervalUnit) SQLUnit() string        { return strings.ToUpper(u.String()) }
func (u IntervalUnit) ClickHouseType() string { return "Interval" + u.String() }
func (u IntervalUnit) String() string {
	if !u.Valid() {
		return ""
	}
	return intervalUnitNames[u]
}
func NewInterval(value int64, unit IntervalUnit) (Interval, error) {
	if !unit.Valid() {
		return Interval{}, fmt.Errorf("cktype: invalid interval unit %d", unit)
	}
	return Interval{value, unit}, nil
}
func MustNewInterval(value int64, unit IntervalUnit) Interval { return must(NewInterval(value, unit)) }
func (i Interval) Int64() int64                               { return i.value }
func (i Interval) Unit() IntervalUnit                         { return i.unit }
func (i Interval) String() string                             { return strconv.FormatInt(i.value, 10) + " " + i.unit.String() }
func (i Interval) SQLValue() (any, error) {
	if !i.unit.Valid() {
		return nil, fmt.Errorf("cktype: invalid interval unit")
	}
	return i.String(), nil
}
