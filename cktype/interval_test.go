package cktype

import (
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"testing"
)

func TestIntervalUnits(t *testing.T) {
	want := []struct {
		unit IntervalUnit
		name string
		ch   string
		sql  string
	}{
		{Nanosecond, "Nanosecond", "IntervalNanosecond", "NANOSECOND"},
		{Microsecond, "Microsecond", "IntervalMicrosecond", "MICROSECOND"},
		{Millisecond, "Millisecond", "IntervalMillisecond", "MILLISECOND"},
		{Second, "Second", "IntervalSecond", "SECOND"},
		{Minute, "Minute", "IntervalMinute", "MINUTE"},
		{Hour, "Hour", "IntervalHour", "HOUR"},
		{Day, "Day", "IntervalDay", "DAY"},
		{Week, "Week", "IntervalWeek", "WEEK"},
		{Month, "Month", "IntervalMonth", "MONTH"},
		{Quarter, "Quarter", "IntervalQuarter", "QUARTER"},
		{Year, "Year", "IntervalYear", "YEAR"},
	}
	for _, tc := range want {
		equalTo(t, tc.unit.Valid(), true)
		equalTo(t, tc.unit.String(), tc.name)
		equalTo(t, tc.unit.ClickHouseType(), tc.ch)
		equalTo(t, tc.unit.SQLUnit(), tc.sql)
		u1, err := ParseIntervalUnit(tc.name)
		requireOK(t, err)
		equalTo(t, u1, tc.unit)
		u2, err := ParseIntervalUnit(tc.ch)
		requireOK(t, err)
		equalTo(t, u2, tc.unit)
		u3, err := ParseIntervalUnit("  " + tc.sql + " ")
		requireOK(t, err)
		equalTo(t, u3, tc.unit)
	}
	for _, bad := range []IntervalUnit{0, 12, 255} {
		equalTo(t, bad.Valid(), false)
		equalTo(t, bad.String(), "")
		equalTo(t, bad.ClickHouseType(), "")
		equalTo(t, bad.SQLUnit(), "")
	}
	for _, s := range []string{"", "Interval", "Days", "Century"} {
		requireError(t, errOnly(ParseIntervalUnit(s)))
	}
}

func TestIntervalCodecs(t *testing.T) {
	iv, err := NewInterval(-42, Hour)
	requireOK(t, err)
	equalTo(t, iv.Int64(), int64(-42))
	equalTo(t, iv.Unit(), Hour)
	equalTo(t, iv.IsZero(), false)
	equalTo(t, iv.String(), "-42 Hour")
	requireOK(t, iv.Validate())

	equalTo(t, (Interval{}).IsZero(), true)
	equalTo(t, (Interval{}).String(), "")
	requireError(t, (Interval{}).Validate())
	requireError(t, errOnly(NewInterval(1, 0)))
	panics(t, func() { MustNewInterval(1, 99) })

	// Text round-trip
	txt, err := iv.MarshalText()
	requireOK(t, err)
	equalTo(t, string(txt), "-42 Hour")
	appended, err := iv.AppendText([]byte("x:"))
	requireOK(t, err)
	equalTo(t, string(appended), "x:-42 Hour")

	var out Interval
	requireOK(t, out.UnmarshalText(txt))
	equalTo(t, out, iv)
	requireOK(t, out.UnmarshalText([]byte("INTERVAL 9007199254740993 intervalday")))
	equalTo(t, out, MustNewInterval(9007199254740993, Day))

	// JSON round-trip (string and object)
	raw, err := json.Marshal(iv)
	requireOK(t, err)
	equalTo(t, string(raw), `"-42 Hour"`)
	var fromJSON Interval
	requireOK(t, json.Unmarshal(raw, &fromJSON))
	equalTo(t, fromJSON, iv)
	requireOK(t, fromJSON.UnmarshalJSON([]byte(`{"value":7,"unit":"Week"}`)))
	equalTo(t, fromJSON, MustNewInterval(7, Week))

	// Preset unit accepts bare integer / quoted integer in JSON and Scan
	seeded := Interval{unit: Second}
	requireOK(t, seeded.UnmarshalJSON([]byte(`"9007199254740993"`)))
	equalTo(t, seeded, MustNewInterval(9007199254740993, Second))
	requireOK(t, seeded.UnmarshalJSON([]byte(`-15`)))
	equalTo(t, seeded, MustNewInterval(-15, Second))
	requireOK(t, seeded.Scan(int64(99)))
	equalTo(t, seeded, MustNewInterval(99, Second))

	// Binary round-trip
	bin, err := iv.AppendBinary([]byte{0xaa})
	requireOK(t, err)
	equalTo(t, len(bin), 9)
	equalTo(t, int64(binary.LittleEndian.Uint64(bin[1:])), int64(-42))
	binOut := Interval{unit: Hour}
	n, err := binOut.ReadBinary(append(bin[1:], 0xbb))
	requireOK(t, err)
	equalTo(t, n, 8)
	equalTo(t, binOut, iv)
	n, err = binOut.ReadBinary(bin[1:7])
	equalTo(t, n, 0)
	equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)

	// SQL Valuer & Scanner
	sqlVal, err := iv.SQLValue()
	requireOK(t, err)
	equalTo(t, sqlVal, any("-42 Hour"))
	var scanned Interval
	for _, src := range []any{iv, &iv, "-42 Hour", []byte("-42 Hour")} {
		requireOK(t, scanned.Scan(src))
		equalTo(t, scanned, iv)
	}

	// Rejections preserve receiver
	before := MustNewInterval(12, Minute)
	for _, bad := range []string{"", "5", "abc Day", "5 BadUnit", "5 Day Extra", "9223372036854775808 Day"} {
		var zero Interval
		requireError(t, zero.UnmarshalText([]byte(bad)))
		equalTo(t, zero, Interval{})
	}
	for _, bad := range []string{`"5"`, `5`} {
		var zero Interval
		requireError(t, zero.UnmarshalJSON([]byte(bad)))
		equalTo(t, zero, Interval{})
	}
	for _, bad := range []string{`""`, `true`, `null`, `{}`, `{"value":1,"unit":"Day","extra":1}`, `{"value":1,"unit":"Bad"}`} {
		got := before
		requireError(t, got.UnmarshalJSON([]byte(bad)))
		equalTo(t, got, before)
	}
	for _, src := range []any{nil, (*Interval)(nil), Interval{}, &Interval{}, math.Pi, "bad", []byte("5")} {
		got := Interval{}
		requireError(t, got.Scan(src))
		equalTo(t, got, Interval{})
	}
	var zero Interval
	requireError(t, errOnly(zero.MarshalText()))
	requireError(t, errOnly(zero.MarshalJSON()))
	requireError(t, errOnly(zero.SQLValue()))
	requireError(t, errOnly(zero.AppendBinary(nil)))
	requireError(t, errOnly(zero.ReadBinary(make([]byte, 8))))
}
