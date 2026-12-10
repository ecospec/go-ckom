package cktype

import (
	"database/sql/driver"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
)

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
	Nanosecond:  "Nanosecond",
	Microsecond: "Microsecond",
	Millisecond: "Millisecond",
	Second:      "Second",
	Minute:      "Minute",
	Hour:        "Hour",
	Day:         "Day",
	Week:        "Week",
	Month:       "Month",
	Quarter:     "Quarter",
	Year:        "Year",
}

// Valid reports whether u is a supported ClickHouse interval unit.
func (u IntervalUnit) Valid() bool { return u >= Nanosecond && u <= Year }

// String returns the canonical unit name (for example, "Day"), or an empty string when invalid.
func (u IntervalUnit) String() string {
	if !u.Valid() {
		return ""
	}
	return intervalUnitNames[u]
}

// ClickHouseType returns the ClickHouse Interval* type name (for example, "IntervalDay"),
// or an empty string when invalid.
func (u IntervalUnit) ClickHouseType() string {
	if !u.Valid() {
		return ""
	}
	return "Interval" + intervalUnitNames[u]
}

// SQLUnit returns the uppercase SQL unit keyword (for example, "DAY"), or an empty string when invalid.
func (u IntervalUnit) SQLUnit() string {
	if !u.Valid() {
		return ""
	}
	return strings.ToUpper(intervalUnitNames[u])
}

// ParseIntervalUnit parses a unit name (such as "Day" or "IntervalDay") case-insensitively.
func ParseIntervalUnit(s string) (IntervalUnit, error) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > len("Interval") && strings.EqualFold(trimmed[:len("Interval")], "Interval") {
		trimmed = trimmed[len("Interval"):]
	}
	for u := Nanosecond; u <= Year; u++ {
		if strings.EqualFold(trimmed, intervalUnitNames[u]) {
			return u, nil
		}
	}
	return 0, fmt.Errorf("cktype: invalid interval unit %q", s)
}

// Interval represents a ClickHouse Interval* value paired with its unit.
// Its zero value has an unset unit.
type Interval struct {
	value int64
	unit  IntervalUnit
}

// NewInterval constructs a validated Interval.
func NewInterval(value int64, unit IntervalUnit) (Interval, error) {
	if !unit.Valid() {
		return Interval{}, fmt.Errorf("cktype: invalid interval unit %d", unit)
	}
	return Interval{value: value, unit: unit}, nil
}

// MustNewInterval constructs a validated Interval and panics on error.
func MustNewInterval(value int64, unit IntervalUnit) Interval {
	return must(NewInterval(value, unit))
}

// Int64 returns the signed 64-bit count of interval units.
func (i Interval) Int64() int64 { return i.value }

// Unit returns the interval unit.
func (i Interval) Unit() IntervalUnit { return i.unit }

// Validate checks that the interval carries a valid unit.
func (i Interval) Validate() error {
	if !i.unit.Valid() {
		return fmt.Errorf("cktype: invalid interval unit %d", i.unit)
	}
	return nil
}

// IsZero reports whether the interval has zero value and unset unit.
func (i Interval) IsZero() bool { return i.value == 0 && i.unit == 0 }

// String returns "<value> <unit>", or an empty string when the unit is invalid.
func (i Interval) String() string {
	if !i.unit.Valid() {
		return ""
	}
	return strconv.FormatInt(i.value, 10) + " " + i.unit.String()
}

// AppendText appends "<value> <unit>".
func (i Interval) AppendText(dst []byte) ([]byte, error) {
	if err := i.Validate(); err != nil {
		return dst, err
	}
	dst = strconv.AppendInt(dst, i.value, 10)
	dst = append(dst, ' ')
	return append(dst, i.unit.String()...), nil
}

// MarshalText returns "<value> <unit>".
func (i Interval) MarshalText() ([]byte, error) { return i.AppendText(nil) }

// UnmarshalText parses "<value> <unit>" (with optional leading "INTERVAL ").
// When the receiver already holds a valid Unit, a bare signed integer is also accepted.
func (i *Interval) UnmarshalText(data []byte) error {
	v, err := parseIntervalText(string(data), i.unit)
	return setDecoded(i, v, err)
}

func parseIntervalText(s string, defaultUnit IntervalUnit) (Interval, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return Interval{}, fmt.Errorf("cktype: empty interval text")
	}
	if strings.EqualFold(fields[0], "INTERVAL") {
		fields = fields[1:]
	}
	switch len(fields) {
	case 1:
		if !defaultUnit.Valid() {
			return Interval{}, fmt.Errorf("cktype: interval %q requires a unit", s)
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return Interval{}, fmt.Errorf("cktype: invalid interval value %q: %w", fields[0], err)
		}
		return Interval{value: n, unit: defaultUnit}, nil
	case 2:
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return Interval{}, fmt.Errorf("cktype: invalid interval value %q: %w", fields[0], err)
		}
		unit, err := ParseIntervalUnit(fields[1])
		if err != nil {
			return Interval{}, err
		}
		return Interval{value: n, unit: unit}, nil
	default:
		return Interval{}, fmt.Errorf("cktype: invalid interval %q", s)
	}
}

type intervalJSON struct {
	Value int64  `json:"value"`
	Unit  string `json:"unit"`
}

// MarshalJSON encodes "<value> <unit>" as a JSON string.
func (i Interval) MarshalJSON() ([]byte, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	return marshalString(i.String())
}

// UnmarshalJSON decodes "<value> <unit>" or {"value": ..., "unit": "..."}.
// When the receiver already holds a valid Unit, a JSON integer or numeric string is also accepted.
func (i *Interval) UnmarshalJSON(data []byte) error {
	v := jsontext.Value(data)
	switch v.Kind() {
	case '"':
		s, err := jsonString(data)
		if err != nil {
			return err
		}
		out, err := parseIntervalText(s, i.unit)
		return setDecoded(i, out, err)
	case '{':
		var in intervalJSON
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

// AppendBinary appends the signed 64-bit little-endian interval count.
func (i Interval) AppendBinary(dst []byte) ([]byte, error) {
	if err := i.Validate(); err != nil {
		return dst, err
	}
	return binary.LittleEndian.AppendUint64(dst, uint64(i.value)), nil
}

// ReadBinary reads a signed 64-bit little-endian count into i, preserving i.Unit().
func (i *Interval) ReadBinary(src []byte) (int, error) {
	if err := i.Validate(); err != nil {
		return 0, err
	}
	v, n, err := readFixed(src, 8, func(b []byte) (Interval, error) {
		return Interval{value: int64(binary.LittleEndian.Uint64(b)), unit: i.unit}, nil
	})
	return n, setDecoded(i, v, err)
}

// Value supplies "<value> <unit>" to database/sql.
func (i Interval) Value() (driver.Value, error) {
	if err := i.Validate(); err != nil {
		return nil, err
	}
	return i.String(), nil
}

// Scan accepts an Interval, *Interval, text ("<value> <unit>"), or (when Unit is set) an integer.
func (i *Interval) Scan(src any) error {
	if i.unit.Valid() {
		if text, ok := integerText(src); ok {
			n, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return err
			}
			*i = Interval{value: n, unit: i.unit}
			return nil
		}
	}
	return scanWith(i, src,
		func(s string) error { return i.UnmarshalText([]byte(s)) },
		nil,
		Interval.Validate,
	)
}
