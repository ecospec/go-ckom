package fn

import (
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// DateUnit is a ClickHouse dateDiff or INTERVAL unit.
type DateUnit string

const (
	UnitNanosecond  DateUnit = "nanosecond"
	UnitMicrosecond DateUnit = "microsecond"
	UnitMillisecond DateUnit = "millisecond"
	UnitSecond      DateUnit = "second"
	UnitMinute      DateUnit = "minute"
	UnitHour        DateUnit = "hour"
	UnitDay         DateUnit = "day"
	UnitWeek        DateUnit = "week"
	UnitMonth       DateUnit = "month"
	UnitQuarter     DateUnit = "quarter"
	UnitYear        DateUnit = "year"
)

// Interval specifies a positive number of whole units.
type Interval struct {
	Value uint64
	Unit  DateUnit
}

// NewInterval creates an interval. The consuming function validates it.
func NewInterval(value uint64, unit DateUnit) Interval { return Interval{value, unit} }

func (unit DateUnit) valid() bool {
	switch unit {
	case UnitNanosecond, UnitMicrosecond, UnitMillisecond, UnitSecond, UnitMinute, UnitHour,
		UnitDay, UnitWeek, UnitMonth, UnitQuarter, UnitYear:
		return true
	}
	return false
}

func timezone(tz []string) (ckom.AnyExpr, error) {
	switch len(tz) {
	case 0:
		return nil, nil
	case 1:
		if tz[0] == "" {
			return nil, fmt.Errorf("timezone must be nonempty")
		}
		if _, err := time.LoadLocation(tz[0]); err != nil {
			return nil, fmt.Errorf("invalid timezone %q: %w", tz[0], err)
		}
		return ckom.Literal(ckom.String(), tz[0]), nil
	default:
		return nil, fmt.Errorf("expected at most one timezone")
	}
}

func dateCall[T any](name string, typ ckom.DataType[T], tz []string, args ...ckom.AnyExpr) ckom.Expr[T] {
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[T](name + ": " + err.Error())
	}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.TypedFuncExpr[T](name, typ.TypeInfo(), args...)
}

func instantKind[T any]() string {
	switch reflect.TypeFor[T]() {
	case reflect.TypeFor[time.Time]():
		return "DateTime"
	case reflect.TypeFor[cktype.DateTime64]():
		return "DateTime64"
	case reflect.TypeFor[cktype.Date]():
		return "Date"
	case reflect.TypeFor[cktype.Date32]():
		return "Date32"
	}
	return ""
}

// ToStartOfMinute rounds down to the start of the minute in the optional timezone.
func ToStartOfMinute[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfMinute", ckom.DateTime(tz...), tz, x)
}

// ToStartOfFiveMinutes rounds down to the start of a five-minute bucket in the optional timezone.
func ToStartOfFiveMinutes[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfFiveMinutes", ckom.DateTime(tz...), tz, x)
}

// ToStartOfFifteenMinutes rounds down to the start of a fifteen-minute bucket in the optional timezone.
func ToStartOfFifteenMinutes[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfFifteenMinutes", ckom.DateTime(tz...), tz, x)
}

// ToStartOfHour rounds down to the start of the hour in the optional timezone.
func ToStartOfHour[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfHour", ckom.DateTime(tz...), tz, x)
}

// ToStartOfDay rounds down to the start of the day in the optional timezone.
func ToStartOfDay[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfDay", ckom.DateTime(tz...), tz, x)
}

// ToStartOfWeek returns the week's start date with an optional week mode and timezone.
func ToStartOfWeek[T ckom.Instant](x ckom.Expr[T], opts ...any) ckom.Expr[cktype.Date] {
	args := []ckom.AnyExpr{x}
	var tz []string
	mode := 0
	switch len(opts) {
	case 0:
		return dateCall("toStartOfWeek", ckom.Date(), nil, args...)
	case 1:
		switch value := opts[0].(type) {
		case int:
			mode = value
		case string:
			tz = []string{value}
		default:
			return invalidExpr[cktype.Date]("toStartOfWeek requires an integer mode or a timezone string")
		}
	case 2:
		value, modeOK := opts[0].(int)
		zone, zoneOK := opts[1].(string)
		if !modeOK || !zoneOK {
			return invalidExpr[cktype.Date]("toStartOfWeek requires an integer mode and a timezone string")
		}
		mode, tz = value, []string{zone}
	default:
		return invalidExpr[cktype.Date]("toStartOfWeek accepts at most a mode and a timezone")
	}
	if mode < 0 || mode > 9 {
		return invalidExpr[cktype.Date]("toStartOfWeek mode must be in [0, 9]")
	}
	args = append(args, ckom.Literal(ckom.UInt8(), uint8(mode)))
	return dateCall("toStartOfWeek", ckom.Date(), tz, args...)
}

// ToStartOfMonth returns the first date of the month.
func ToStartOfMonth[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toStartOfMonth", ckom.Date().TypeInfo(), x)
}

// ToStartOfInterval rounds x down to the start of the given interval.
func ToStartOfInterval[T ckom.Instant](x ckom.Expr[T], interval Interval, tz ...string) ckom.Expr[time.Time] {
	return ToStartOfIntervalAs[time.Time](x, interval, tz...)
}

// ToStartOfIntervalAs lets callers select the result representation for the
// ClickHouse overload and settings they use.
func ToStartOfIntervalAs[R, T ckom.Instant](x ckom.Expr[T], interval Interval, tz ...string) ckom.Expr[R] {
	if interval.Value == 0 || !interval.Unit.valid() {
		return invalidExpr[R]("toStartOfInterval requires a positive interval and a valid unit")
	}
	var info ckom.TypeInfo
	switch instantKind[R]() {
	case "Date":
		info = ckom.Date().TypeInfo()
	case "Date32":
		info = ckom.Date32().TypeInfo()
	case "DateTime":
		info = ckom.DateTime(tz...).TypeInfo()
	case "DateTime64":
		input := storageType(x).UnwrapValue()
		precision := input.Precision()
		switch interval.Unit {
		case UnitNanosecond:
			precision = 9
		case UnitMicrosecond:
			precision = max(precision, 6)
		case UnitMillisecond:
			precision = max(precision, 3)
		}
		zone := tz
		if len(zone) == 0 && input.Timezone() != "" {
			zone = []string{input.Timezone()}
		}
		info = ckom.DateTime64(precision, zone...).TypeInfo()
	}
	typ, _ := ckom.DataTypeFromInfo[R](info)
	literal := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", interval.Value, strings.ToUpper(string(interval.Unit))))
	return dateCall("toStartOfInterval", typ, tz, x, literal)
}

// ToDate converts x to a Date, optionally using a timezone.
func ToDate(x ckom.AnyExpr, tz ...string) ckom.Expr[cktype.Date] {
	return dateCall("toDate", ckom.Date(), tz, x)
}

// ToDateTime converts x to a DateTime, optionally using a timezone.
func ToDateTime(x ckom.AnyExpr, tz ...string) ckom.Expr[time.Time] {
	return dateCall("toDateTime", ckom.DateTime(tz...), tz, x)
}

// ToUnixTimestamp converts x to seconds since the Unix epoch, optionally using a timezone.
func ToUnixTimestamp(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toUnixTimestamp", ckom.UInt32(), tz, x)
}

// ToYYYYMM encodes the year and month as an integer in YYYYMM form.
func ToYYYYMM(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toYYYYMM", ckom.UInt32(), tz, x)
}

// ToYYYYMMDD encodes the date as an integer in YYYYMMDD form.
func ToYYYYMMDD(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toYYYYMMDD", ckom.UInt32(), tz, x)
}

// DateDiff counts unit boundaries crossed from start to end.
func DateDiff[A, B ckom.Instant](unit DateUnit, start ckom.Expr[A], end ckom.Expr[B], tz ...string) ckom.Expr[int64] {
	if !unit.valid() {
		return invalidExpr[int64]("dateDiff requires a valid date unit")
	}
	return dateCall("dateDiff", ckom.Int64(), tz, ckom.Literal(ckom.String(), string(unit)), start, end)
}

// Now returns the current time at query analysis, optionally in a given timezone.
func Now(tz ...string) ckom.Expr[time.Time] { return dateCall("now", ckom.DateTime(tz...), tz) }
