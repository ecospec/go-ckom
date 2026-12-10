package fn

import (
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestDateFunctions(t *testing.T) {
	ts := raw("ts", ckom.DateTime())
	day := raw("d", ckom.Date())
	datetime := raw("dt", ckom.DateTime64(4, "Asia/Singapore"))
	checkExprs(t,
		expressionCase{ToStartOfMinute(ts), "toStartOfMinute(ts)", "DateTime"},
		expressionCase{ToStartOfFiveMinutes(ts, "UTC"), "toStartOfFiveMinutes(ts, 'UTC')", datetimeType("UTC")},
		expressionCase{ToStartOfFifteenMinutes(datetime, "Asia/Singapore"), "toStartOfFifteenMinutes(dt, 'Asia/Singapore')", datetimeType("Asia/Singapore")},
		expressionCase{ToStartOfHour(ts), "toStartOfHour(ts)", "DateTime"},
		expressionCase{ToStartOfDay(ts, "UTC"), "toStartOfDay(ts, 'UTC')", datetimeType("UTC")},
		expressionCase{ToStartOfWeek(ts), "toStartOfWeek(ts)", "Date"},
		expressionCase{ToStartOfWeek(ts, 9), "toStartOfWeek(ts, 9)", "Date"},
		expressionCase{ToStartOfWeek(ts, 1, "Asia/Singapore"), "toStartOfWeek(ts, 1, 'Asia/Singapore')", "Date"},
		expressionCase{ToStartOfWeek(ts, "UTC"), "toStartOfWeek(ts, 0, 'UTC')", "Date"},
		expressionCase{ToStartOfMonth(day), "toStartOfMonth(d)", "Date"},
		expressionCase{ToStartOfInterval(ts, NewInterval(15, UnitMinute), "UTC"), "toStartOfInterval(ts, INTERVAL 15 MINUTE, 'UTC')", datetimeType("UTC")},
		expressionCase{ToStartOfIntervalAs[cktype.Date](day, NewInterval(2, UnitMonth)), "toStartOfInterval(d, INTERVAL 2 MONTH)", "Date"},
		expressionCase{ToStartOfIntervalAs[cktype.Date32](day, NewInterval(2, UnitYear)), "toStartOfInterval(d, INTERVAL 2 YEAR)", "Date32"},
		expressionCase{ToStartOfIntervalAs[cktype.DateTime64](datetime, NewInterval(1, UnitSecond)), "toStartOfInterval(dt, INTERVAL 1 SECOND)", ckom.DateTime64(4, "Asia/Singapore").String()},
		expressionCase{ToStartOfIntervalAs[cktype.DateTime64](datetime, NewInterval(1, UnitNanosecond)), "toStartOfInterval(dt, INTERVAL 1 NANOSECOND)", ckom.DateTime64(9, "Asia/Singapore").String()},
		expressionCase{ToStartOfIntervalAs[cktype.DateTime64](ts, NewInterval(1, UnitMicrosecond), "UTC"), "toStartOfInterval(ts, INTERVAL 1 MICROSECOND, 'UTC')", ckom.DateTime64(6, "UTC").String()},
		expressionCase{ToStartOfIntervalAs[cktype.DateTime64](ts, NewInterval(1, UnitMillisecond)), "toStartOfInterval(ts, INTERVAL 1 MILLISECOND)", ckom.DateTime64(3).String()},
		expressionCase{ToDate(datetime, "UTC"), "toDate(dt, 'UTC')", "Date"},
		expressionCase{ToDateTime(day, "UTC"), "toDateTime(d, 'UTC')", datetimeType("UTC")},
		expressionCase{ToUnixTimestamp(ts, "UTC"), "toUnixTimestamp(ts, 'UTC')", "UInt32"},
		expressionCase{ToYYYYMM(ts), "toYYYYMM(ts)", "UInt32"},
		expressionCase{ToYYYYMMDD(ts, "UTC"), "toYYYYMMDD(ts, 'UTC')", "UInt32"},
		expressionCase{DateDiff(UnitWeek, day, ts, "UTC"), "dateDiff('week', d, ts, 'UTC')", "Int64"},
		expressionCase{Now(), "now()", "DateTime"},
		expressionCase{Now("Asia/Singapore"), "now('Asia/Singapore')", datetimeType("Asia/Singapore")},
	)
	units := []DateUnit{UnitNanosecond, UnitMicrosecond, UnitMillisecond, UnitSecond, UnitMinute, UnitHour, UnitDay, UnitWeek, UnitMonth, UnitQuarter, UnitYear}
	for _, unit := range units {
		checkExprs(t,
			expressionCase{ToStartOfInterval(ts, NewInterval(1, unit)), "toStartOfInterval(ts, INTERVAL 1 " + strings.ToUpper(string(unit)) + ")", "DateTime"},
			expressionCase{DateDiff(unit, ts, datetime), "dateDiff('" + string(unit) + "', ts, dt)", "Int64"},
		)
	}
}

func TestDateValidation(t *testing.T) {
	ts := raw[time.Time]("ts")
	for _, tc := range []struct {
		expr ckom.AnyExpr
		want string
	}{
		{ToStartOfWeek(ts, false), "integer mode or a timezone"},
		{ToStartOfWeek(ts, -1), "mode must"},
		{ToStartOfWeek(ts, 10, "UTC"), "mode must"},
		{ToStartOfWeek(ts, "UTC", 1), "integer mode and a timezone"},
		{ToStartOfWeek(ts, 0, "UTC", 3), "at most a mode"},
		{ToStartOfWeek(ts, 0, "Bad/Zone"), "invalid timezone"},
		{ToStartOfInterval(ts, NewInterval(0, UnitMinute)), "positive interval"},
		{ToStartOfInterval(ts, NewInterval(1, "MINUTE) DROP")), "valid unit"},
		{ToStartOfInterval(ts, NewInterval(1, UnitWeek), "Bad/Zone"), "invalid timezone"},
		{ToStartOfInterval(ts, NewInterval(1, UnitWeek), "UTC", "UTC"), "at most one timezone"},
		{DateDiff(DateUnit(""), ts, ts), "valid date unit"},
		{DateDiff(UnitDay, ts, ts, "UTC", "UTC"), "at most one timezone"},
		{Now(""), "nonempty"},
		{Now("UTC'; DROP TABLE t"), "invalid timezone"},
		{ToStartOfMinute(ts, "UTC", "Asia/Singapore"), "at most one timezone"},
		{ToStartOfFiveMinutes(ts, "Bad/Zone"), "invalid timezone"},
		{ToStartOfFifteenMinutes(ts, "Bad/Zone"), "invalid timezone"},
		{ToStartOfHour(ts, "Bad/Zone"), "invalid timezone"},
		{ToStartOfDay(ts, "Bad/Zone"), "invalid timezone"},
		{ToDate(ts, "Bad/Zone"), "invalid timezone"},
		{ToDateTime(ts, "Bad/Zone"), "invalid timezone"},
		{ToUnixTimestamp(ts, "Bad/Zone"), "invalid timezone"},
		{ToYYYYMM(ts, "Bad/Zone"), "invalid timezone"},
		{ToYYYYMMDD(ts, "Bad/Zone"), "invalid timezone"},
	} {
		invalid(t, tc.expr, tc.want)
	}
}

func TestExtendedDateFunctions(t *testing.T) {
	ts := raw("ts", ckom.DateTime("UTC"))
	day := raw("d", ckom.Date())
	iv := ckom.IntervalLit(3, cktype.Day)
	one := ckom.Literal(ckom.Int64(), 1)
	checkExprs(t,
		expressionCase{Today(), "today()", "Date"},
		expressionCase{Yesterday(), "yesterday()", "Date"},
		expressionCase{Now64(3, "UTC"), "now64(3, 'UTC')", ckom.DateTime64(3, "UTC").String()},
		expressionCase{UTCTimestamp(), "UTCTimestamp()", "DateTime"},
		expressionCase{TimeZone(), "timezone()", "String"},
		expressionCase{ToTimeZone(ts, "Asia/Singapore"), "toTimeZone(ts, 'Asia/Singapore')", ""},
		expressionCase{ToYear(ts, "UTC"), "toYear(ts, 'UTC')", "UInt16"},
		expressionCase{ToQuarter(ts), "toQuarter(ts)", "UInt8"},
		expressionCase{ToMonth(ts), "toMonth(ts)", "UInt8"},
		expressionCase{ToDayOfYear(ts), "toDayOfYear(ts)", "UInt16"},
		expressionCase{ToDayOfMonth(ts), "toDayOfMonth(ts)", "UInt8"},
		expressionCase{ToDayOfWeek(ts, 1), "toDayOfWeek(ts, 1)", "UInt8"},
		expressionCase{ToHour(ts), "toHour(ts)", "UInt8"},
		expressionCase{ToMinute(ts), "toMinute(ts)", "UInt8"},
		expressionCase{ToSecond(ts), "toSecond(ts)", "UInt8"},
		expressionCase{ToISOYear(ts), "toISOYear(ts)", "UInt16"},
		expressionCase{ToISOWeek(ts), "toISOWeek(ts)", "UInt8"},
		expressionCase{ToStartOfQuarter(day), "toStartOfQuarter(d)", "Date"},
		expressionCase{ToStartOfYear(day), "toStartOfYear(d)", "Date"},
		expressionCase{ToStartOfISOYear(day), "toStartOfISOYear(d)", "Date"},
		expressionCase{ToStartOfTenMinutes(ts), "toStartOfTenMinutes(ts)", "DateTime"},
		expressionCase{ToStartOfSecond(ts), "toStartOfSecond(ts)", ckom.DateTime64(0).String()},
		expressionCase{ToStartOfMillisecond(ts), "toStartOfMillisecond(ts)", ckom.DateTime64(3).String()},
		expressionCase{ToStartOfMicrosecond(ts), "toStartOfMicrosecond(ts)", ckom.DateTime64(6).String()},
		expressionCase{ToStartOfNanosecond(ts), "toStartOfNanosecond(ts)", ckom.DateTime64(9).String()},
		expressionCase{ToLastDayOfMonth(day), "toLastDayOfMonth(d)", "Date"},
		expressionCase{ToMonday(day), "toMonday(d)", "Date"},
		expressionCase{ToRelativeYearNum(ts), "toRelativeYearNum(ts)", "UInt16"},
		expressionCase{ToRelativeQuarterNum(ts), "toRelativeQuarterNum(ts)", "UInt32"},
		expressionCase{ToRelativeMonthNum(ts), "toRelativeMonthNum(ts)", "UInt32"},
		expressionCase{ToRelativeWeekNum(ts), "toRelativeWeekNum(ts)", "UInt32"},
		expressionCase{ToRelativeDayNum(ts), "toRelativeDayNum(ts)", "UInt32"},
		expressionCase{ToRelativeHourNum(ts), "toRelativeHourNum(ts)", "UInt32"},
		expressionCase{ToRelativeMinuteNum(ts), "toRelativeMinuteNum(ts)", "UInt32"},
		expressionCase{ToRelativeSecondNum(ts), "toRelativeSecondNum(ts)", "UInt32"},
		expressionCase{AddDate[time.Time](ts, iv), "addDate(ts, INTERVAL 3 DAY)", ""},
		expressionCase{SubDate[time.Time](ts, iv), "subDate(ts, INTERVAL 3 DAY)", ""},
		expressionCase{TimeDiff(ts, ts), "timeDiff(ts, ts)", "Int64"},
		expressionCase{Age(UnitDay, day, ts), "age('day', d, ts)", "Int64"},
		expressionCase{AddYears[time.Time](ts, one), "addYears(ts, 1)", ""},
		expressionCase{AddDays[cktype.Date](day, one), "addDays(d, 1)", ""},
		expressionCase{SubtractHours[time.Time](ts, one), "subtractHours(ts, 1)", ""},
		expressionCase{ToIntervalYear(1), "toIntervalYear(1)", "IntervalYear"},
		expressionCase{ToIntervalQuarter(1), "toIntervalQuarter(1)", "IntervalQuarter"},
		expressionCase{ToIntervalMonth(1), "toIntervalMonth(1)", "IntervalMonth"},
		expressionCase{ToIntervalWeek(1), "toIntervalWeek(1)", "IntervalWeek"},
		expressionCase{ToIntervalDay(1), "toIntervalDay(1)", "IntervalDay"},
		expressionCase{ToIntervalHour(1), "toIntervalHour(1)", "IntervalHour"},
		expressionCase{ToIntervalMinute(1), "toIntervalMinute(1)", "IntervalMinute"},
		expressionCase{ToIntervalSecond(1), "toIntervalSecond(1)", "IntervalSecond"},
		expressionCase{ToIntervalMillisecond(1), "toIntervalMillisecond(1)", "IntervalMillisecond"},
		expressionCase{ToIntervalMicrosecond(1), "toIntervalMicrosecond(1)", "IntervalMicrosecond"},
		expressionCase{ToIntervalNanosecond(1), "toIntervalNanosecond(1)", "IntervalNanosecond"},
		expressionCase{FormatDateTime(ts, "%Y-%m-%d", "UTC"), "formatDateTime(ts, {orm_param1:String}, 'UTC')", "String"},
		expressionCase{FormatDateTimeInJodaSyntax(ts, "yyyy-MM-dd"), "formatDateTimeInJodaSyntax(ts, {orm_param1:String})", "String"},
		expressionCase{ParseDateTimeBestEffort("2024-01-01"), "parseDateTimeBestEffort({orm_param1:String})", "DateTime"},
		expressionCase{ParseDateTimeBestEffortOrNull("bad"), "parseDateTimeBestEffortOrNull({orm_param1:String})", "Nullable(DateTime)"},
		expressionCase{ParseDateTime64BestEffort("2024-01-01", 3), "parseDateTime64BestEffort({orm_param1:String}, 3)", ckom.DateTime64(3).String()},
		expressionCase{FromUnixTimestamp(one), "fromUnixTimestamp(1)", "DateTime"},
		expressionCase{FromUnixTimestamp64Milli(one), "fromUnixTimestamp64Milli(1)", ckom.DateTime64(3).String()},
		expressionCase{FromUnixTimestamp64Micro(one), "fromUnixTimestamp64Micro(1)", ckom.DateTime64(6).String()},
		expressionCase{FromUnixTimestamp64Nano(one), "fromUnixTimestamp64Nano(1)", ckom.DateTime64(9).String()},
		expressionCase{ToDate32(ts), "toDate32(ts)", "Date32"},
		expressionCase{ToDateTime64(ts, 3, "UTC"), "toDateTime64(ts, 3, 'UTC')", ckom.DateTime64(3, "UTC").String()},
		expressionCase{Tumble(ts, NewInterval(5, UnitMinute)), "tumble(ts, INTERVAL 5 MINUTE)", ""},
		expressionCase{TumbleStart(ts, NewInterval(5, UnitMinute)), "tumbleStart(ts, INTERVAL 5 MINUTE)", ""},
		expressionCase{TumbleEnd(ts, NewInterval(5, UnitMinute)), "tumbleEnd(ts, INTERVAL 5 MINUTE)", ""},
		expressionCase{Hop(ts, NewInterval(1, UnitMinute), NewInterval(5, UnitMinute)), "hop(ts, INTERVAL 1 MINUTE, INTERVAL 5 MINUTE)", ""},
		expressionCase{HopStart(ts, NewInterval(1, UnitMinute), NewInterval(5, UnitMinute)), "hopStart(ts, INTERVAL 1 MINUTE, INTERVAL 5 MINUTE)", ""},
		expressionCase{HopEnd(ts, NewInterval(1, UnitMinute), NewInterval(5, UnitMinute)), "hopEnd(ts, INTERVAL 1 MINUTE, INTERVAL 5 MINUTE)", ""},
	)
}
