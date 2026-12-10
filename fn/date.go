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

// Today returns the current date at query analysis.
func Today() ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("today", ckom.Date().TypeInfo())
}

// Yesterday returns yesterday's date.
func Yesterday() ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("yesterday", ckom.Date().TypeInfo())
}

// Now64 returns the current sub-second timestamp with precision (0..9) and optional timezone.
func Now64(precision uint8, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("now64", ckom.DateTime64(precision, tz...), tz, ckom.Literal(ckom.UInt8(), precision))
}

// UTCTimestamp returns the current UTC timestamp.
func UTCTimestamp() ckom.Expr[time.Time] {
	return ckom.TypedFuncExpr[time.Time]("UTCTimestamp", ckom.DateTime().TypeInfo())
}

// TimeZone returns the session timezone name.
func TimeZone() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("timezone", ckom.String().TypeInfo())
}

// ToTimeZone converts an instant expression to the target timezone.
func ToTimeZone[T ckom.Instant](x ckom.Expr[T], tz string) ckom.Expr[T] {
	zone, err := timezone([]string{tz})
	if err != nil {
		return invalidExpr[T]("toTimeZone: " + err.Error())
	}
	return ckom.FuncExpr[T]("toTimeZone", x, zone)
}

// Calendar component extraction functions.

func ToYear(x ckom.AnyExpr, tz ...string) ckom.Expr[uint16] {
	return dateCall("toYear", ckom.UInt16(), tz, x)
}
func ToQuarter(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toQuarter", ckom.UInt8(), tz, x)
}
func ToMonth(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toMonth", ckom.UInt8(), tz, x)
}
func ToDayOfYear(x ckom.AnyExpr, tz ...string) ckom.Expr[uint16] {
	return dateCall("toDayOfYear", ckom.UInt16(), tz, x)
}
func ToDayOfMonth(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toDayOfMonth", ckom.UInt8(), tz, x)
}
func ToDayOfWeek(x ckom.AnyExpr, mode ...any) ckom.Expr[uint8] {
	if len(mode) > 1 {
		return invalidExpr[uint8]("toDayOfWeek accepts at most one mode")
	}
	args := []ckom.AnyExpr{x}
	if len(mode) == 1 {
		m := integerExpr(mode[0], true)
		if m == nil {
			return invalidExpr[uint8]("toDayOfWeek mode must be a nonnegative integer or expression")
		}
		args = append(args, m)
	}
	return ckom.TypedFuncExpr[uint8]("toDayOfWeek", ckom.UInt8().TypeInfo(), args...)
}
func ToHour(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toHour", ckom.UInt8(), tz, x)
}
func ToMinute(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toMinute", ckom.UInt8(), tz, x)
}
func ToSecond(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toSecond", ckom.UInt8(), tz, x)
}
func ToISOYear(x ckom.AnyExpr, tz ...string) ckom.Expr[uint16] {
	return dateCall("toISOYear", ckom.UInt16(), tz, x)
}
func ToISOWeek(x ckom.AnyExpr, tz ...string) ckom.Expr[uint8] {
	return dateCall("toISOWeek", ckom.UInt8(), tz, x)
}

// Start/end truncation functions.

func ToStartOfQuarter[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toStartOfQuarter", ckom.Date().TypeInfo(), x)
}
func ToStartOfYear[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toStartOfYear", ckom.Date().TypeInfo(), x)
}
func ToStartOfISOYear[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toStartOfISOYear", ckom.Date().TypeInfo(), x)
}
func ToStartOfTenMinutes[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[time.Time] {
	return dateCall("toStartOfTenMinutes", ckom.DateTime(tz...), tz, x)
}
func ToStartOfSecond[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("toStartOfSecond", ckom.DateTime64(0, tz...), tz, x)
}
func ToStartOfMillisecond[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("toStartOfMillisecond", ckom.DateTime64(3, tz...), tz, x)
}
func ToStartOfMicrosecond[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("toStartOfMicrosecond", ckom.DateTime64(6, tz...), tz, x)
}
func ToStartOfNanosecond[T ckom.Instant](x ckom.Expr[T], tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("toStartOfNanosecond", ckom.DateTime64(9, tz...), tz, x)
}
func ToLastDayOfMonth[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toLastDayOfMonth", ckom.Date().TypeInfo(), x)
}
func ToMonday[T ckom.Instant](x ckom.Expr[T]) ckom.Expr[cktype.Date] {
	return ckom.TypedFuncExpr[cktype.Date]("toMonday", ckom.Date().TypeInfo(), x)
}

// Relative bucket numbers.

func ToRelativeYearNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint16] {
	return dateCall("toRelativeYearNum", ckom.UInt16(), tz, x)
}
func ToRelativeQuarterNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeQuarterNum", ckom.UInt32(), tz, x)
}
func ToRelativeMonthNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeMonthNum", ckom.UInt32(), tz, x)
}
func ToRelativeWeekNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeWeekNum", ckom.UInt32(), tz, x)
}
func ToRelativeDayNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeDayNum", ckom.UInt32(), tz, x)
}
func ToRelativeHourNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeHourNum", ckom.UInt32(), tz, x)
}
func ToRelativeMinuteNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeMinuteNum", ckom.UInt32(), tz, x)
}
func ToRelativeSecondNum(x ckom.AnyExpr, tz ...string) ckom.Expr[uint32] {
	return dateCall("toRelativeSecondNum", ckom.UInt32(), tz, x)
}

// Date arithmetic and interval constructors.

func AddDate[R any](x ckom.AnyExpr, interval ckom.Expr[cktype.Interval]) ckom.Expr[R] {
	return ckom.FuncExpr[R]("addDate", x, interval)
}
func SubDate[R any](x ckom.AnyExpr, interval ckom.Expr[cktype.Interval]) ckom.Expr[R] {
	return ckom.FuncExpr[R]("subDate", x, interval)
}
func TimeDiff[A, B ckom.Instant](a ckom.Expr[A], b ckom.Expr[B]) ckom.Expr[int64] {
	return ckom.TypedFuncExpr[int64]("timeDiff", ckom.Int64().TypeInfo(), a, b)
}
func Age[A, B ckom.Instant](unit DateUnit, start ckom.Expr[A], end ckom.Expr[B], tz ...string) ckom.Expr[int64] {
	if !unit.valid() {
		return invalidExpr[int64]("age requires a valid date unit")
	}
	return dateCall("age", ckom.Int64(), tz, ckom.Literal(ckom.String(), string(unit)), start, end)
}

func dateArith[R any](name string, x, n ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R](name, x, n)
}

func AddYears[R any](x, n ckom.AnyExpr) ckom.Expr[R]    { return dateArith[R]("addYears", x, n) }
func AddQuarters[R any](x, n ckom.AnyExpr) ckom.Expr[R] { return dateArith[R]("addQuarters", x, n) }
func AddMonths[R any](x, n ckom.AnyExpr) ckom.Expr[R]   { return dateArith[R]("addMonths", x, n) }
func AddWeeks[R any](x, n ckom.AnyExpr) ckom.Expr[R]    { return dateArith[R]("addWeeks", x, n) }
func AddDays[R any](x, n ckom.AnyExpr) ckom.Expr[R]     { return dateArith[R]("addDays", x, n) }
func AddHours[R any](x, n ckom.AnyExpr) ckom.Expr[R]    { return dateArith[R]("addHours", x, n) }
func AddMinutes[R any](x, n ckom.AnyExpr) ckom.Expr[R]  { return dateArith[R]("addMinutes", x, n) }
func AddSeconds[R any](x, n ckom.AnyExpr) ckom.Expr[R]  { return dateArith[R]("addSeconds", x, n) }
func AddMilliseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("addMilliseconds", x, n)
}
func AddMicroseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("addMicroseconds", x, n)
}
func AddNanoseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("addNanoseconds", x, n)
}

func SubtractYears[R any](x, n ckom.AnyExpr) ckom.Expr[R] { return dateArith[R]("subtractYears", x, n) }
func SubtractQuarters[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractQuarters", x, n)
}
func SubtractMonths[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractMonths", x, n)
}
func SubtractWeeks[R any](x, n ckom.AnyExpr) ckom.Expr[R] { return dateArith[R]("subtractWeeks", x, n) }
func SubtractDays[R any](x, n ckom.AnyExpr) ckom.Expr[R]  { return dateArith[R]("subtractDays", x, n) }
func SubtractHours[R any](x, n ckom.AnyExpr) ckom.Expr[R] { return dateArith[R]("subtractHours", x, n) }
func SubtractMinutes[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractMinutes", x, n)
}
func SubtractSeconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractSeconds", x, n)
}
func SubtractMilliseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractMilliseconds", x, n)
}
func SubtractMicroseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractMicroseconds", x, n)
}
func SubtractNanoseconds[R any](x, n ckom.AnyExpr) ckom.Expr[R] {
	return dateArith[R]("subtractNanoseconds", x, n)
}

func toIntervalExpr(name string, dt ckom.DataType[cktype.Interval], n any) ckom.Expr[cktype.Interval] {
	expr := integerExpr(n, false)
	if expr == nil {
		return invalidExpr[cktype.Interval](name + " requires an integer or expression")
	}
	return ckom.TypedFuncExpr[cktype.Interval](name, dt.TypeInfo(), expr)
}

func ToIntervalYear(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalYear", ckom.IntervalYear(), n)
}
func ToIntervalQuarter(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalQuarter", ckom.IntervalQuarter(), n)
}
func ToIntervalMonth(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalMonth", ckom.IntervalMonth(), n)
}
func ToIntervalWeek(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalWeek", ckom.IntervalWeek(), n)
}
func ToIntervalDay(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalDay", ckom.IntervalDay(), n)
}
func ToIntervalHour(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalHour", ckom.IntervalHour(), n)
}
func ToIntervalMinute(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalMinute", ckom.IntervalMinute(), n)
}
func ToIntervalSecond(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalSecond", ckom.IntervalSecond(), n)
}
func ToIntervalMillisecond(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalMillisecond", ckom.IntervalMillisecond(), n)
}
func ToIntervalMicrosecond(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalMicrosecond", ckom.IntervalMicrosecond(), n)
}
func ToIntervalNanosecond(n any) ckom.Expr[cktype.Interval] {
	return toIntervalExpr("toIntervalNanosecond", ckom.IntervalNanosecond(), n)
}

// Date formatting, parsing, conversion, and time windows.

func FormatDateTime(x ckom.AnyExpr, format any, tz ...string) ckom.Expr[string] {
	return dateCall("formatDateTime", ckom.String(), tz, x, stringArg(format))
}
func FormatDateTimeInJodaSyntax(x ckom.AnyExpr, format any, tz ...string) ckom.Expr[string] {
	return dateCall("formatDateTimeInJodaSyntax", ckom.String(), tz, x, stringArg(format))
}
func ParseDateTimeBestEffort(s any, tz ...string) ckom.Expr[time.Time] {
	return dateCall("parseDateTimeBestEffort", ckom.DateTime(tz...), tz, stringArg(s))
}
func ParseDateTimeBestEffortOrNull(s any, tz ...string) ckom.NullableExpr[time.Time] {
	return dateCall("parseDateTimeBestEffortOrNull", ckom.Nullable(ckom.DateTime(tz...)), tz, stringArg(s))
}
func ParseDateTime64BestEffort(s any, precision uint8, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("parseDateTime64BestEffort", ckom.DateTime64(precision, tz...), tz, stringArg(s), ckom.Literal(ckom.UInt8(), precision))
}
func FromUnixTimestamp(ts ckom.AnyExpr, tz ...string) ckom.Expr[time.Time] {
	return dateCall("fromUnixTimestamp", ckom.DateTime(tz...), tz, ts)
}
func FromUnixTimestamp64Milli(ts ckom.AnyExpr, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("fromUnixTimestamp64Milli", ckom.DateTime64(3, tz...), tz, ts)
}
func FromUnixTimestamp64Micro(ts ckom.AnyExpr, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("fromUnixTimestamp64Micro", ckom.DateTime64(6, tz...), tz, ts)
}
func FromUnixTimestamp64Nano(ts ckom.AnyExpr, tz ...string) ckom.Expr[cktype.DateTime64] {
	return dateCall("fromUnixTimestamp64Nano", ckom.DateTime64(9, tz...), tz, ts)
}
func ToDate32(x ckom.AnyExpr, tz ...string) ckom.Expr[cktype.Date32] {
	return dateCall("toDate32", ckom.Date32(), tz, x)
}
func ToDateTime64(x ckom.AnyExpr, precision uint8, tz ...string) ckom.Expr[cktype.DateTime64] {
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[cktype.DateTime64]("toDateTime64: " + err.Error())
	}
	args := []ckom.AnyExpr{x, ckom.Literal(ckom.UInt8(), precision)}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.TypedFuncExpr[cktype.DateTime64]("toDateTime64", ckom.DateTime64(precision, tz...).TypeInfo(), args...)
}
func Tumble[T ckom.Instant](timeAttr ckom.Expr[T], interval Interval, tz ...string) ckom.Expr[ckom.Pair[T, T]] {
	if interval.Value == 0 || !interval.Unit.valid() {
		return invalidExpr[ckom.Pair[T, T]]("tumble requires a positive interval and a valid unit")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[ckom.Pair[T, T]]("tumble: " + err.Error())
	}
	lit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", interval.Value, strings.ToUpper(string(interval.Unit))))
	args := []ckom.AnyExpr{timeAttr, lit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[ckom.Pair[T, T]]("tumble", args...)
}
func TumbleStart[T ckom.Instant](timeAttr ckom.Expr[T], interval Interval, tz ...string) ckom.Expr[T] {
	if interval.Value == 0 || !interval.Unit.valid() {
		return invalidExpr[T]("tumbleStart requires a positive interval and a valid unit")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[T]("tumbleStart: " + err.Error())
	}
	lit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", interval.Value, strings.ToUpper(string(interval.Unit))))
	args := []ckom.AnyExpr{timeAttr, lit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[T]("tumbleStart", args...)
}
func TumbleEnd[T ckom.Instant](timeAttr ckom.Expr[T], interval Interval, tz ...string) ckom.Expr[T] {
	if interval.Value == 0 || !interval.Unit.valid() {
		return invalidExpr[T]("tumbleEnd requires a positive interval and a valid unit")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[T]("tumbleEnd: " + err.Error())
	}
	lit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", interval.Value, strings.ToUpper(string(interval.Unit))))
	args := []ckom.AnyExpr{timeAttr, lit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[T]("tumbleEnd", args...)
}
func Hop[T ckom.Instant](timeAttr ckom.Expr[T], hopInterval, windowInterval Interval, tz ...string) ckom.Expr[ckom.Pair[T, T]] {
	if hopInterval.Value == 0 || !hopInterval.Unit.valid() || windowInterval.Value == 0 || !windowInterval.Unit.valid() {
		return invalidExpr[ckom.Pair[T, T]]("hop requires positive intervals and valid units")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[ckom.Pair[T, T]]("hop: " + err.Error())
	}
	hopLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", hopInterval.Value, strings.ToUpper(string(hopInterval.Unit))))
	winLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", windowInterval.Value, strings.ToUpper(string(windowInterval.Unit))))
	args := []ckom.AnyExpr{timeAttr, hopLit, winLit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[ckom.Pair[T, T]]("hop", args...)
}
func HopStart[T ckom.Instant](timeAttr ckom.Expr[T], hopInterval, windowInterval Interval, tz ...string) ckom.Expr[T] {
	if hopInterval.Value == 0 || !hopInterval.Unit.valid() || windowInterval.Value == 0 || !windowInterval.Unit.valid() {
		return invalidExpr[T]("hopStart requires positive intervals and valid units")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[T]("hopStart: " + err.Error())
	}
	hopLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", hopInterval.Value, strings.ToUpper(string(hopInterval.Unit))))
	winLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", windowInterval.Value, strings.ToUpper(string(windowInterval.Unit))))
	args := []ckom.AnyExpr{timeAttr, hopLit, winLit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[T]("hopStart", args...)
}
func HopEnd[T ckom.Instant](timeAttr ckom.Expr[T], hopInterval, windowInterval Interval, tz ...string) ckom.Expr[T] {
	if hopInterval.Value == 0 || !hopInterval.Unit.valid() || windowInterval.Value == 0 || !windowInterval.Unit.valid() {
		return invalidExpr[T]("hopEnd requires positive intervals and valid units")
	}
	zone, err := timezone(tz)
	if err != nil {
		return invalidExpr[T]("hopEnd: " + err.Error())
	}
	hopLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", hopInterval.Value, strings.ToUpper(string(hopInterval.Unit))))
	winLit := ckom.RawFragment(fmt.Sprintf("INTERVAL %d %s", windowInterval.Value, strings.ToUpper(string(windowInterval.Unit))))
	args := []ckom.AnyExpr{timeAttr, hopLit, winLit}
	if zone != nil {
		args = append(args, zone)
	}
	return ckom.FuncExpr[T]("hopEnd", args...)
}
