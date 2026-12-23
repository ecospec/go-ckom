package cktype

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

// ClickHouse DateTime64 valid year bounds: [1900-01-01 00:00:00 UTC, 2299-12-31 23:59:59.999999999 UTC].
var (
	minDateTime64Time = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	maxDateTime64Time = time.Date(2299, 12, 31, 23, 59, 59, 999_999_999, time.UTC)
	pow10Int64        = [10]int64{1, 10, 100, 1_000, 10_000, 100_000, 1_000_000, 10_000_000, 100_000_000, 1_000_000_000}
	tzCache           sync.Map
)

// Ticks64 represents raw signed 64-bit ClickHouse DateTime64 ticks without a
// *time.Location GC pointer, suitable for zero-alloc high-throughput paths.
type Ticks64 struct {
	Ticks     int64
	Precision uint8
	TZ        string
}

// ValidateDateTime64Time verifies that t falls inside ClickHouse's DateTime64
// representable range [1900-01-01, 2299-12-31] without calling time.Time.UnixNano.
func ValidateDateTime64Time(t time.Time) error {
	if t.IsZero() {
		return fmt.Errorf("cktype: zero time.Time is outside ClickHouse DateTime64 range [1900..2299]")
	}
	if t.Before(minDateTime64Time) || t.After(maxDateTime64Time) {
		return fmt.Errorf("cktype: timestamp %s is outside ClickHouse DateTime64 range [1900..2299]", t.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

// Ticks64FromTime converts t into exact ClickHouse DateTime64 ticks at prec (0..9)
// using Unix() + Nanosecond() arithmetic (never UnixNano(), so post-2262 dates work
// cleanly for prec <= 8, and overflow is explicitly checked for prec == 9).
func Ticks64FromTime(t time.Time, prec uint8, tz ...string) (Ticks64, error) {
	if prec > 9 {
		return Ticks64{}, fmt.Errorf("cktype: invalid DateTime64 precision %d", prec)
	}
	if err := ValidateDateTime64Time(t); err != nil {
		return Ticks64{}, err
	}
	scale := pow10Int64[prec]
	sec := t.Unix()
	frac := int64(t.Nanosecond()) / pow10Int64[9-prec]
	if sec > math.MaxInt64/scale || sec < math.MinInt64/scale {
		return Ticks64{}, fmt.Errorf("cktype: timestamp %s overflows int64 DateTime64(%d) ticks", t.UTC().Format(time.RFC3339Nano), prec)
	}
	base := sec * scale
	if (frac > 0 && base > math.MaxInt64-frac) || (frac < 0 && base < math.MinInt64-frac) {
		return Ticks64{}, fmt.Errorf("cktype: timestamp %s overflows int64 DateTime64(%d) ticks", t.UTC().Format(time.RFC3339Nano), prec)
	}
	var zone string
	if len(tz) > 0 {
		zone = tz[0]
	}
	return Ticks64{Ticks: base + frac, Precision: prec, TZ: zone}, nil
}

// Time converts Ticks64 back into a Go time.Time using Unix() + Nanosecond() arithmetic.
func (t Ticks64) Time() (time.Time, error) {
	if t.Precision > 9 {
		return time.Time{}, fmt.Errorf("cktype: invalid DateTime64 precision %d", t.Precision)
	}
	scale := pow10Int64[t.Precision]
	sec := t.Ticks / scale
	rem := t.Ticks % scale
	if rem < 0 {
		rem += scale
		sec--
	}
	nsec := rem * pow10Int64[9-t.Precision]
	loc := time.UTC
	if t.TZ != "" {
		loaded, err := loadCachedLocation(t.TZ)
		if err != nil {
			return time.Time{}, err
		}
		loc = loaded
	}
	return time.Unix(sec, nsec).In(loc), nil
}

// FormatTime64Param formats a Go time.Time for ClickHouse DateTime64(prec, tz)
// wire query parameters without calling UnixNano(). When tz is specified, it
// converts into that IANA timezone; when empty, it formats in UTC so ClickHouse
// DateTime64 parsing stays independent of client local timezone.
func FormatTime64Param(t time.Time, prec uint8, tz string) (string, error) {
	if prec > 9 {
		return "", fmt.Errorf("cktype: invalid DateTime64 precision %d", prec)
	}
	if err := ValidateDateTime64Time(t); err != nil {
		return "", err
	}
	loc := time.UTC
	if tz != "" {
		loaded, err := loadCachedLocation(tz)
		if err != nil {
			return "", err
		}
		loc = loaded
	}
	inLoc := t.In(loc)
	if prec == 0 {
		return inLoc.Format("2006-01-02 15:04:05"), nil
	}
	frac := inLoc.Nanosecond() / int(pow10Int64[9-prec])
	return fmt.Sprintf("%s.%0*d", inLoc.Format("2006-01-02 15:04:05"), prec, frac), nil
}

// SQLValue formats Ticks64 for SQL adapters without importing database/sql.
func (t Ticks64) SQLValue() (any, error) {
	tm, err := t.Time()
	if err != nil {
		return nil, err
	}
	return FormatTime64Param(tm, t.Precision, t.TZ)
}

// Scan accepts nil, Ticks64, DateTime64, time.Time, or canonical ClickHouse
// datetime text (string or []byte).
func (t *Ticks64) Scan(src any) error {
	if src == nil {
		*t = Ticks64{}
		return nil
	}
	switch v := src.(type) {
	case Ticks64:
		return t.assignTicks64(v)
	case *Ticks64:
		if v == nil {
			*t = Ticks64{}
			return nil
		}
		return t.assignTicks64(*v)
	case DateTime64:
		return t.assignDateTime64(v)
	case *DateTime64:
		if v == nil {
			*t = Ticks64{}
			return nil
		}
		return t.assignDateTime64(*v)
	case time.Time:
		return t.scanTime(v)
	case *time.Time:
		if v == nil {
			*t = Ticks64{}
			return nil
		}
		return t.scanTime(*v)
	case string:
		return t.scanText(v)
	case []byte:
		return t.scanText(string(v))
	default:
		return fmt.Errorf("cktype: cannot scan %T into *Ticks64", src)
	}
}

func (t *Ticks64) assignTicks64(v Ticks64) error {
	if v.Precision > 9 {
		return fmt.Errorf("cktype: invalid DateTime64 precision %d", v.Precision)
	}
	if v.TZ != "" {
		if _, err := loadCachedLocation(v.TZ); err != nil {
			return err
		}
	}
	*t = v
	return nil
}

func (t *Ticks64) assignDateTime64(v DateTime64) error {
	tz := ""
	if v.loc != nil && v.loc != time.UTC {
		if _, err := loadCachedLocation(v.loc.String()); err == nil {
			tz = v.loc.String()
		}
	}
	*t = Ticks64{Ticks: v.Ticks(), Precision: v.Precision(), TZ: tz}
	return nil
}

func (t *Ticks64) scanTime(v time.Time) error {
	prec := t.Precision
	if prec > 9 || *t == (Ticks64{}) {
		if v.Nanosecond()%1000 != 0 {
			prec = 9
		} else {
			prec = 6
		}
	}
	tz := t.TZ
	if tz == "" {
		if loc := v.Location(); loc != nil && loc != time.UTC && loc != time.Local {
			if _, err := loadCachedLocation(loc.String()); err == nil {
				tz = loc.String()
			}
		}
	}
	out, err := Ticks64FromTime(v, prec, tz)
	return setDecoded(t, out, err)
}

func (t *Ticks64) scanText(s string) error {
	p := t.Precision
	if p > 9 || *t == (Ticks64{}) {
		p = 0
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
	var loc *time.Location
	if t.TZ != "" {
		loaded, err := loadCachedLocation(t.TZ)
		if err != nil {
			return err
		}
		loc = loaded
	}
	dt, err := ParseDateTime64(s, p, WithLocation(loc))
	if err != nil {
		return err
	}
	*t = Ticks64{Ticks: dt.Ticks(), Precision: dt.Precision(), TZ: t.TZ}
	return nil
}

func loadCachedLocation(name string) (*time.Location, error) {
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
