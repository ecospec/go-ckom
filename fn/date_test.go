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
