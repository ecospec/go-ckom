package cktype

import (
	"database/sql"
	"database/sql/driver"
	"encoding"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
	"time"
)

type temporalValue interface {
	encoding.TextAppender
	encoding.TextMarshaler
	driver.Valuer
	String() string
	MarshalJSON() ([]byte, error)
}

type temporalDestination interface {
	encoding.TextUnmarshaler
	sql.Scanner
	UnmarshalJSON([]byte) error
}

func checkTemporalText[T temporalValue](t *testing.T, v T, spelling string) {
	t.Helper()
	equalTo(t, v.String(), spelling)
	raw, err := v.AppendText([]byte{'x'})
	requireOK(t, err)
	equalTo(t, string(raw), "x"+spelling)
	raw, err = v.MarshalText()
	requireOK(t, err)
	equalTo(t, string(raw), spelling)
	raw, err = v.MarshalJSON()
	requireOK(t, err)
	equalTo(t, string(raw), `"`+spelling+`"`)
	sqlValue, err := v.Value()
	requireOK(t, err)
	equalTo(t, sqlValue, any(spelling))
	var got T
	d := any(&got).(temporalDestination)
	requireOK(t, d.UnmarshalText([]byte(spelling)))
	equalTo(t, got.String(), spelling)
	requireOK(t, d.UnmarshalJSON(raw))
	equalTo(t, got.String(), spelling)
	for _, src := range []any{sqlValue, []byte(spelling), v, &v} {
		requireOK(t, d.Scan(src))
		equalTo(t, got.String(), spelling)
	}
	for _, bad := range []string{"null", "1", "[]", `"bad"`, `"`, `"bad" []`} {
		requireError(t, d.UnmarshalJSON([]byte(bad)))
		equalTo(t, got.String(), spelling)
	}
	for _, bad := range []any{"invalid", []byte("invalid"), nil, (*T)(nil), true} {
		requireError(t, d.Scan(bad))
		equalTo(t, got.String(), spelling)
	}
}

func TestDateAndDate32(t *testing.T) {
	checkTemporalText(t, MustParseDate("2024-02-29"), "2024-02-29")
	checkTemporalText(t, MustParseDate32("1900-01-01"), "1900-01-01")
	for _, s := range []string{"2024-02-30", "2023-02-29", "2024-00-10", "2024-04-00", "2024-13-01", "2024-04-99", "2024-2-01", "2024-02-1", "2024-0x-12", "2024/02/01", " 2024-02-01", "2024-02-01Z", "-123-02-01", "０２４-02-01"} {
		requireError(t, errOnly(ParseDate(s)))
		requireError(t, errOnly(ParseDate32(s, WithWideDateRange())))
	}
	requireError(t, errOnly(NewDate(math.MaxInt, time.January, 1)))
	requireError(t, errOnly(NewDate32(math.MinInt, time.January, 1, WithWideDateRange())))
	for _, s := range []string{"1969-12-31", "2150-01-01"} {
		requireError(t, errOnly(ParseDate(s)))
	}
	for _, s := range []string{"1899-12-31", "2300-01-01", "0000-01-01", "9999-12-31"} {
		requireError(t, errOnly(ParseDate32(s)))
		d := MustParseDate32(s, WithWideDateRange())
		equalTo(t, d.String(), s)
	}
	panics(t, func() { MustParseDate("invalid") })
	panics(t, func() { MustParseDate32("invalid") })
	equalTo(t, (Date(0)).String(), "1970-01-01")
	equalTo(t, (Date32(0)).String(), "1970-01-01")
	equalTo(t, MustParseDate32("1900-01-01").Days(), int32(-25567))
	equalTo(t, MustParseDate32("2299-12-31").Days(), int32(120529))
	local := time.Date(2024, time.February, 29, 1, 0, 0, 0, time.FixedZone("Test", 5*3600))
	var d Date
	var d32 Date32
	requireOK(t, d.Scan(local))
	requireOK(t, d32.Scan(local))
	equalTo(t, d.String(), "2024-02-29")
	equalTo(t, d32.String(), "2024-02-29")
	equalTo(t, d.Days(), uint16(d32.Days()))
	equalTo(t, d.Time().Location(), time.UTC)
	equalTo(t, d32.Time().Location(), time.UTC)
	requireError(t, d.Scan(time.Date(1900, time.January, 1, 0, 0, 0, 0, time.UTC)))
	requireError(t, d32.Scan(Date32(math.MaxInt32)))
	for _, v := range []Date{0, d, math.MaxUint16} {
		equalTo(t, MustParseDate(v.String()), v)
		wire, err := v.AppendBinary([]byte{0x12})
		requireOK(t, err)
		equalTo(t, binary.LittleEndian.Uint16(wire[1:]), v.Days())
		n, err := d.ReadBinary(append(wire[1:], 0xaa))
		requireOK(t, err)
		equalTo(t, n, 2)
		equalTo(t, d, v)
		n, err = d.ReadBinary(wire[:1])
		equalTo(t, n, 0)
		equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
		equalTo(t, d, v)
	}
	for _, v := range []Date32{0, -1, d32, portableMinDay, portableMaxDay, math.MinInt32, math.MaxInt32} {
		equalTo(t, MustParseDate32(v.String(), WithWideDateRange()), v)
		wire, err := v.AppendBinary([]byte{0x12})
		requireOK(t, err)
		equalTo(t, int32(binary.LittleEndian.Uint32(wire[1:])), v.Days())
		out, n, err := ReadDate32Binary(append(wire[1:], 0xaa), WithWideDateRange())
		requireOK(t, err)
		equalTo(t, n, 4)
		equalTo(t, out, v)
		n, err = d32.ReadBinary(wire[1:])
		if v < portableMinDay || v > portableMaxDay {
			equalTo(t, n, 0)
			requireError(t, err)
		} else {
			requireOK(t, err)
			equalTo(t, d32, v)
		}
		n, err = d32.ReadBinary(wire[:3])
		equalTo(t, n, 0)
		equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
	}
	requireError(t, errOnly(NewDate32(5999999, time.January, 1, WithWideDateRange())))
}

func TestDateTime64PrecisionAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		text  string
		p     uint8
		ticks int64
		want  string
	}{
		{"1970-01-01T00:00:00Z", 0, 0, "1970-01-01T00:00:00Z"},
		{"1970-01-01 00:00:00.123456789", 9, 123456789, "1970-01-01T00:00:00.123456789Z"},
		{"1969-12-31T23:59:59.999999999Z", 9, -1, "1969-12-31T23:59:59.999999999Z"},
		{"1969-12-31T23:59:59.999999999", 6, -1, "1969-12-31T23:59:59.999999Z"},
		{"1970-01-01T01:30:00.020+01:30", 3, 20, "1970-01-01T00:00:00.020Z"},
		{"1969-12-31T22:30:00.020-0130", 3, 20, "1970-01-01T00:00:00.020Z"},
		{"1969-12-31T23:00:00.000-01", 3, 0, "1970-01-01T00:00:00.000Z"},
		{"1970-01-01T00:00:15.1+00:00:15", 3, 100, "1970-01-01T00:00:00.100Z"},
		{"1900-01-01T00:00:00.000000000Z", 9, -2208988800000000000, "1900-01-01T00:00:00.000000000Z"},
		{"2262-04-11T23:47:16.854775807Z", 9, math.MaxInt64, "2262-04-11T23:47:16.854775807Z"},
		{"2299-12-31T23:59:59.999999Z", 6, (int64(portableEndSecond)-1)*1000000 + 999999, "2299-12-31T23:59:59.999999Z"},
	} {
		v := MustParseDateTime64(tc.text, tc.p)
		equalTo(t, v.String(), tc.want)
		equalTo(t, v.Ticks(), tc.ticks)
		equalTo(t, v.Precision(), tc.p)
		equalTo(t, v.Location(), time.UTC)
		checkTemporalText(t, v, tc.want)
		copy, err := NewDateTime64(v.Time(), tc.p, WithExactSubseconds())
		requireOK(t, err)
		equalTo(t, v.Equal(copy), true)
	}
	for _, s := range []string{
		"", "1970-01-01", "1970-01-01T", "1970/01/01T00:00:00", "1970-02-30T00:00:00",
		"1970-01-01T0x:00:00", "1970-01-01T00:00:60", "1970-01-01T24:00:00",
		"1970-01-01T00:00:00.", "1970-01-01T00:00:00.0123456789", "1970-01-01T00:00:00,1",
		"1970-01-01T00:00:00+24:00", "1970-01-01T00:00:00+00:60", "1970-01-01T00:00:00+00:00:60",
		"1970-01-01T00:00:00+00.00", "1970-01-01T00:00:00ZZ", "1970-01-01T00:00:00+0",
		"1899-12-31T23:59:59Z", "2300-01-01T00:00:00", "2262-04-11T23:47:16.854775808Z",
	} {
		requireError(t, errOnly(ParseDateTime64(s, 9)))
	}
	panics(t, func() { MustParseDateTime64("invalid", 4) })
	requireError(t, errOnly(NewDateTime64(time.Unix(0, 1), 0, WithExactSubseconds())))
	requireError(t, errOnly(NewDateTime64(time.Unix(0, 1), 10)))
	requireError(t, errOnly(DateTime64FromTicks(0, 255)))
	requireError(t, errOnly(DateTime64FromTicks(math.MinInt64, 9)))
	requireError(t, errOnly(NewDateTime64(time.Unix(math.MaxInt64, 0), 9, WithWideRange())))
	requireError(t, errOnly(NewDateTime64(time.Unix(math.MinInt64, 0), 9, WithWideRange())))
	for _, ticks := range []int64{math.MinInt64, math.MinInt64 + 1, -1, 0, math.MaxInt64} {
		v, err := DateTime64FromTicks(ticks, 9, WithWideRange())
		requireOK(t, err)
		out, err := NewDateTime64(v.Time(), 9, WithWideRange())
		requireOK(t, err)
		equalTo(t, out.Ticks(), ticks)
		equalTo(t, out.Equal(v), true)
	}
	min := MustParseDateTime64("1677-09-21T00:12:43.145224192Z", 9, WithWideRange())
	equalTo(t, min.Ticks(), int64(math.MinInt64))
	requireError(t, errOnly(ParseDateTime64("1677-09-21T00:12:43.145224191Z", 9, WithWideRange())))
	equalTo(t, MustParseDateTime64("2300-01-01T00:00:00Z", 0, WithWideRange()).Ticks(), int64(portableEndSecond))
	equalTo(t, MustParseDateTime64("0000-01-01T00:00:00Z", 0, WithWideRange()).String(), "0000-01-01T00:00:00Z")
	equalTo(t, MustParseDateTime64("+10000-01-01T00:00:00Z", 0, WithWideRange()).String(), "+10000-01-01T00:00:00Z")
	equalTo(t, (DateTime64{}).String(), "1970-01-01T00:00:00Z")
	var zero DateTime64
	requireError(t, zero.UnmarshalText([]byte("1970-01-01T00:00:00.1234567890Z")))
	requireOK(t, zero.UnmarshalJSON([]byte(`"2024-01-01T00:00:00.123456789Z"`)))
	equalTo(t, zero.Precision(), uint8(9))
	equalTo(t, zero.String(), "2024-01-01T00:00:00.123456789Z")
	requireOK(t, zero.Scan(time.Unix(-1, 999999999)))
	equalTo(t, zero.Ticks(), int64(-1))
	equalTo(t, zero.Equal(MustParseDateTime64("1970-01-01T00:00:00Z", 9)), false)
	equalTo(t, MustParseDateTime64("1970-01-01T00:00:00.010Z", 3).Equal(MustParseDateTime64("1970-01-01T00:00:00.01Z", 2)), true)
}

func TestDateTime64ZonesAndBinary(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	requireOK(t, err)
	for _, s := range []string{"2024-03-10T02:00:00", "2024-03-10T02:59:59.999", "2024-11-03T01:00:00", "2024-11-03 01:59:59"} {
		requireError(t, errOnly(ParseDateTime64(s, 3, WithLocation(ny))))
	}
	lordHowe, err := time.LoadLocation("Australia/Lord_Howe")
	requireOK(t, err)
	requireError(t, errOnly(ParseDateTime64("2024-04-07T01:45:00", 3, WithLocation(lordHowe))))
	requireError(t, errOnly(ParseDateTime64("2024-10-06T02:15:00", 3, WithLocation(lordHowe))))
	earlier := MustParseDateTime64("2024-11-03T01:30:00.001-04:00", 3, WithLocation(ny))
	later := MustParseDateTime64("2024-11-03T01:30:00.001-05:00", 3, WithLocation(ny))
	equalTo(t, later.Ticks()-earlier.Ticks(), int64(3600000))
	equalTo(t, earlier.Location(), ny)
	equalTo(t, earlier.String(), "2024-11-03T01:30:00.001-04:00")
	equalTo(t, earlier.In(nil).String(), "2024-11-03T05:30:00.001Z")
	equalTo(t, earlier.In(nil).Equal(earlier), true)
	equalTo(t, MustParseDateTime64("2024-03-10T03:00:00", 0, WithLocation(ny)).String(), "2024-03-10T03:00:00-04:00")
	equalTo(t, MustParseDateTime64("2024-03-10T01:59:59", 0, WithLocation(ny)).String(), "2024-03-10T01:59:59-05:00")
	offset := time.FixedZone("historical", 15)
	equalTo(t, MustParseDateTime64("1970-01-01T00:00:15", 0, WithLocation(offset)).String(), "1970-01-01T00:00:15+00:00:15")
	utcBoundary := MustParseDateTime64("1899-12-31T19:00:00-05:00", 3, WithLocation(ny))
	equalTo(t, utcBoundary.Time().UTC().Year(), 1900)
	requireError(t, errOnly(ParseDateTime64("1900-01-01T00:00:00+00:01", 0)))
	spec := DateTime64Spec{Precision: 6, Location: ny}
	wire, err := spec.AppendBinary([]byte{0x01}, earlier)
	requireOK(t, err)
	equalTo(t, int64(binary.LittleEndian.Uint64(wire[1:])), earlier.Ticks()*1000)
	got, n, err := spec.ReadBinary(append(wire[1:], 0xaa))
	requireOK(t, err)
	equalTo(t, n, 8)
	equalTo(t, got.Location(), ny)
	equalTo(t, got.Precision(), uint8(6))
	equalTo(t, got.Equal(earlier), true)
	_, n, err = spec.ReadBinary(wire[:7])
	equalTo(t, n, 0)
	equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
	wire, err = (DateTime64Spec{Precision: 0}).AppendBinary([]byte{0x12}, earlier)
	requireError(t, err)
	equalTo(t, string(wire), "\x12")
	_, n, err = (DateTime64Spec{Precision: 10}).ReadBinary(make([]byte, 8))
	equalTo(t, n, 0)
	requireError(t, err)
	wide := MustParseDateTime64("2300-01-01T00:00:00Z", 3, WithWideRange())
	wire, err = (DateTime64Spec{Precision: 3, WideRange: true}).AppendBinary(nil, wide)
	requireOK(t, err)
	_, n, err = (DateTime64Spec{Precision: 3}).ReadBinary(wire)
	equalTo(t, n, 0)
	requireError(t, err)
	got, n, err = (DateTime64Spec{Precision: 3, WideRange: true}).ReadBinary(wire)
	requireOK(t, err)
	equalTo(t, n, 8)
	equalTo(t, got.Equal(wide), true)
}

func TestTimeAndTime64(t *testing.T) {
	checkTemporalText(t, MustParseTime("-999:59:59"), "-999:59:59")
	checkTemporalText(t, MustParseTime("12:34:56Z"), "12:34:56")
	checkTemporalText(t, MustParseTime64("-999:59:59.999999999Z", 9), "-999:59:59.999999999")
	checkTemporalText(t, MustParseTime64("+00:00:00.01Z", 3), "00:00:00.010")
	checkTemporalText(t, MustParseTime64("00:00:00", 0), "00:00:00")
	equalTo(t, MustParseTime("+999:59:59").Seconds(), int32(maxTimeSeconds))
	equalTo(t, MustParseTime("-00:00:00").String(), "00:00:00")
	equalTo(t, MustParseTime64("-00:00:00.000", 3).IsZero(), true)
	equalTo(t, MustParseTime64("-00:00:00.001", 3).Ticks(), int64(-1))
	equalTo(t, MustParseTime64("-00:00:00.001", 3).Precision(), uint8(3))
	for _, s := range []string{"00:00:00ZZ", "", "00:00", "1000:00:00", "11:60:29", "11:00:60", "x0:00:00", "11:00:0x", "11:01:01z", " +11:00:00", "00-01:00:00", "11:00:00."} {
		requireError(t, errOnly(ParseTime(s)))
		requireError(t, errOnly(ParseTime64(s, 3)))
	}
	requireError(t, errOnly(ParseTime("01:00:00.1")))
	requireError(t, errOnly(ParseTime64("01:00:00.1", 0)))
	requireError(t, errOnly(ParseTime64("01:00:00.0000000000", 9)))
	requireError(t, errOnly(ParseTime64("01:00:00", 10)))
	requireError(t, errOnly(NewTime64(0, 10)))
	requireError(t, errOnly(NewTime64(math.MinInt64, 9)))
	requireError(t, errOnly(NewTime64(3600000000, 3)))
	panics(t, func() { MustParseTime("invalid") })
	panics(t, func() { MustParseTime64("invalid", 1) })
	var d Time
	requireOK(t, d.UnmarshalJSON([]byte(`"12:30:00Z"`)))
	requireOK(t, d.UnmarshalText([]byte("12:30:00Z")))
	requireOK(t, d.Scan("12:30:00Z"))
	equalTo(t, d.Seconds(), int32(45000))
	_, err := d.MarshalJSON()
	requireOK(t, err)
	_, err = d.Value()
	requireOK(t, err)
	var t64 Time64
	requireOK(t, t64.UnmarshalJSON([]byte(`"12:30:00.321Z"`)))
	requireOK(t, t64.UnmarshalText([]byte("12:30:00.321Z")))
	requireOK(t, t64.Scan([]byte("12:30:00.321Z")))
	equalTo(t, t64.Ticks(), int64(45000321))
	equalTo(t, t64.Precision(), uint8(3))
	var zero Time64
	requireError(t, zero.UnmarshalText([]byte("12:30:00.Z")))
	for _, v := range []Time{-maxTimeSeconds, 0, maxTimeSeconds} {
		wire, err := v.AppendBinary([]byte{0x01})
		requireOK(t, err)
		equalTo(t, Time(int32(binary.LittleEndian.Uint32(wire[1:]))), v)
		n, err := d.ReadBinary(append(wire[1:], 0xaa))
		requireOK(t, err)
		equalTo(t, n, 4)
		equalTo(t, d, v)
	}
	prior := d
	invalid := Time(maxTimeSeconds + 1)
	requireError(t, errOnly(invalid.AppendBinary(nil)))
	requireError(t, errOnly(invalid.MarshalText()))
	requireError(t, errOnly(invalid.MarshalJSON()))
	requireError(t, errOnly(invalid.Value()))
	requireError(t, d.Scan(invalid))
	requireError(t, d.Scan(&invalid))
	_, err = d.ReadBinary(binary.LittleEndian.AppendUint32(nil, uint32(invalid)))
	requireError(t, err)
	_, err = d.ReadBinary(nil)
	requireError(t, err)
	equalTo(t, d, prior)

	for _, tc := range []struct {
		p     uint8
		ticks int64
	}{{3, 45000321}, {6, 45000321000}} {
		spec := Time64Spec{tc.p}
		wire, err := spec.AppendBinary(nil, t64)
		requireOK(t, err)
		equalTo(t, int64(binary.LittleEndian.Uint64(wire)), tc.ticks)
		out, n, err := spec.ReadBinary(append(wire, 0xaa))
		requireOK(t, err)
		equalTo(t, out.Ticks(), tc.ticks)
		equalTo(t, out.Precision(), tc.p)
		equalTo(t, n, 8)
		_, n, err = spec.ReadBinary(wire[:7])
		equalTo(t, n, 0)
		equalTo(t, errors.Is(err, io.ErrUnexpectedEOF), true)
	}
	_, err = (Time64Spec{2}).AppendBinary(nil, t64)
	requireError(t, err)
	wire, err := (Time64Spec{3}).AppendBinary(nil, MustParseTime64("-00:00:33.333000", 6))
	requireOK(t, err)
	equalTo(t, int64(binary.LittleEndian.Uint64(wire)), int64(-33333))
	requireError(t, errOnly((Time64Spec{10}).AppendBinary(nil, t64)))
	_, n, err := (Time64Spec{10}).ReadBinary(wire)
	equalTo(t, n, 0)
	requireError(t, err)
}

func TestDateTime64FullWideRange(t *testing.T) {
	for _, tc := range []struct {
		ticks          int64
		text, adjacent string
	}{
		{math.MinInt64, "-292277022657-01-27T08:29:52Z", "-292277022657-01-27T08:29:51Z"},
		{math.MaxInt64, "+292277026596-12-04T15:30:07Z", "+292277026596-12-04T15:30:08Z"},
	} {
		v, err := DateTime64FromTicks(tc.ticks, 0, WithWideRange())
		requireOK(t, err)
		equalTo(t, v.String(), tc.text)
		d, err := ParseDateTime64(tc.text, 0, WithWideRange())
		requireOK(t, err)
		equalTo(t, d.Ticks(), tc.ticks)
		requireError(t, errOnly(ParseDateTime64(tc.adjacent, 0, WithWideRange())))
		requireError(t, errOnly(ParseDateTime64(tc.text, 0)))
		spec := DateTime64Spec{WideRange: true}
		raw, err := spec.AppendBinary(nil, v)
		requireOK(t, err)
		equalTo(t, int64(binary.LittleEndian.Uint64(raw)), tc.ticks)
		d, n, err := spec.ReadBinary(raw)
		requireOK(t, err)
		equalTo(t, n, 8)
		equalTo(t, d.Equal(v), true)
	}
	for _, tc := range []struct {
		text   string
		offset int
		ticks  int64
	}{
		{"+292277026596-12-04T16:30:07", 3600, math.MaxInt64},
		{"-292277022657-01-27T07:29:52", -3600, math.MinInt64},
	} {
		loc := time.FixedZone("Test", tc.offset)
		d, err := ParseDateTime64(tc.text, 0, WithWideRange(), WithLocation(loc))
		requireOK(t, err)
		equalTo(t, d.Ticks(), tc.ticks)
		d, err = ParseDateTime64(d.String(), 0, WithWideRange(), WithLocation(loc))
		requireOK(t, err)
		equalTo(t, d.Ticks(), tc.ticks)
	}
	equalTo(t, MustParseDateTime64("-0001-01-01T00:00:00Z", 3, WithWideRange()).String(), "-0001-01-01T00:00:00.000Z")
	requireError(t, errOnly(ParseDateTime64("+300000000001-01-01T00:00:00Z", 0, WithWideRange())))
}
