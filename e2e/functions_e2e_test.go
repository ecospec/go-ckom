//go:build e2e

package e2e_test

import (
	"context"
	"math"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func fnTestEqual[T any](t *testing.T, got, want T) {
	t.Helper()
	equal := reflect.DeepEqual(got, want)
	if reflect.TypeOf(got) == reflect.TypeOf(want) {
		switch v := any(want).(type) {
		case time.Time:
			equal = any(got).(time.Time).Equal(v)
		case cktype.DateTime64:
			actual := any(got).(cktype.DateTime64)
			equal = actual.Time().Equal(v.Time()) && actual.Precision() == v.Precision()
		case cktype.Decimal:
			actual := any(got).(cktype.Decimal)
			equal = actual.Equal(v) && actual.Scale() == v.Scale()
		}
	}
	if !equal {
		t.Fatalf("got %+v (%T), want %+v (%T)", got, got, want, want)
	}
}

func fnTestGet[T any](t *testing.T, client *ckom.Client, query ckom.QueryRows[T]) T {
	t.Helper()
	got, err := query.One(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func fnTestOne[T any](t *testing.T, client *ckom.Client, query ckom.QueryRows[T], want T) {
	t.Helper()
	fnTestEqual(t, fnTestGet(t, client, query), want)
}

func fnTestRows[T any](t *testing.T, client *ckom.Client, query ckom.QueryRows[T]) []T {
	t.Helper()
	got, err := query.All(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func fnTestCase[T any](name string, query ckom.QueryRows[T], want T) func(*testing.T, *ckom.Client) {
	return func(t *testing.T, client *ckom.Client) {
		t.Run(name, func(t *testing.T) { fnTestOne(t, client, query, want) })
	}
}

func fnTestScalar[T any](name string, expr ckom.Expr[T], want T) func(*testing.T, *ckom.Client) {
	return fnTestCase(name, ckom.Select().Select1(expr), want)
}

func fnTestType(t *testing.T, expr ckom.AnyExpr, want string) {
	t.Helper()
	typ, ok := ckom.ExprTypeInfo(expr)
	if ok != (want != "") || ok && typ.String() != want {
		t.Fatalf("expression metadata = (%v, %t), want %q", typ, ok, want)
	}
}

func fnTestServerError(t *testing.T, err error, code int, name string) {
	t.Helper()
	got, ok := ckom.AsClickHouseError(err)
	if !ok || got.Kind != ckom.ErrorKindRequestFailed || got.ExecutionState != ckom.ExecutionStateRejected ||
		got.ClickHouseCode != code || got.ClickHouseName != name {
		t.Fatalf("got %+v, want rejected ClickHouse error %d (%s)", err, code, name)
	}
}

func fnTestCreate(t *testing.T, client *ckom.Client, table ckom.AnyTable) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.DropTable(ctx, table, ckom.DropOptions{IfExists: true}); err != nil {
			t.Errorf("drop function fixture: %v", err)
		}
	})
	if err := client.CreateTable(t.Context(), table); err != nil {
		t.Fatal(err)
	}
}

func TestFunctionsGenericAndUnixConversions(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u := usersTable
		q := ckom.From(u.Table).Where(ckom.Eq(u.ID, 1))
		s := ckom.String()
		utc := ckom.Literal(s, "UTC")
		created := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		unix := fn.ToUnixTimestamp(u.CreatedAt, "UTC")
		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestCase("toString", q.Select1(fn.Call[string]("toString", u.ID)), "1"),
			fnTestCase("upper", q.Select1(fn.Call[string]("upper", u.Name)), "ALICE"),
			fnTestCase("toDate", q.Select1(fn.ToDate(u.CreatedAt)), cktype.MustParseDate("2026-01-01")),
			fnTestCase("toDate32", q.Select1(fn.Call[cktype.Date32]("toDate32", u.CreatedAt)), cktype.MustParseDate32("2026-01-01")),
			fnTestCase("toDateTime", q.Select1(fn.ToDateTime(u.CreatedAt)), created),
			fnTestCase("toDateTime32", q.Select1(fn.Call[time.Time]("toDateTime32", u.CreatedAt, utc)), created),
			fnTestCase("toDateTime64", q.Select1(fn.Call[cktype.DateTime64]("toDateTime64", u.CreatedAt, ckom.LiteralAny(3), utc)),
				cktype.MustParseDateTime64("2026-01-01 00:00:00.000", 3)),
			fnTestCase("unix", q.Select1(unix), uint32(1767225600)),
			fnTestCase("fromUnix", q.Select1(fn.Call[time.Time]("fromUnixTimestamp", unix)), created),
			fnTestCase("formattedUnix", q.Select1(fn.Call[string]("fromUnixTimestamp", unix, ckom.Literal(s, "%Y-%m-%d"), utc)), "2026-01-01"),
		} {
			check(t, client)
		}
		for _, unit := range []struct {
			name      string
			precision uint8
			ticks     int64
		}{
			{"Second", 0, 1767225600},
			{"Milli", 3, 1767225600000},
			{"Micro", 6, 1767225600000000},
			{"Nano", 9, 1767225600000000000},
		} {
			t.Run(unit.name, func(t *testing.T) {
				timestamp := fn.Call[int64]("toUnixTimestamp64"+unit.name, u.CreatedAt)
				back := fn.Call[cktype.DateTime64]("fromUnixTimestamp64"+unit.name, timestamp, utc)
				row := fnTestGet(t, client, q.Select2(timestamp, back))
				fnTestEqual(t, row.V1, unit.ticks)
				fnTestEqual(t, row.V2.Time(), created)
				fnTestEqual(t, row.V2.Precision(), unit.precision)
			})
		}
		median := fn.ParametricCall[float64]("quantile", []ckom.AnyExpr{ckom.LiteralAny(0.5)}, u.ID)
		if got := fnTestGet(t, client, ckom.From(u.Table).Select1(median)); !(got > 2000 && got < 3000) {
			t.Fatalf("median user ID = %v, want between 2000 and 3000", got)
		}
	})
}

func TestFunctionsReplaceRegexpAll(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		type regexRow struct {
			haystack, pattern, replacement cktype.Option[string]
			want                           cktype.Option[string]
		}
		some, null := cktype.Some[string], cktype.Null[string]()
		cases := []regexRow{
			{some("a   b"), some("[[:space:]]+"), some("-"), some("a-b")},
			{some("abc123"), some("([a-z]+)([0-9]+)"), some(`\2-\1`), some("123-abc")},
			{some("abc"), some("^|$"), some("_"), some("_abc_")},
			{null, some("a"), some("b"), null},
			{some("abc"), null, some("x"), null},
			{some("abc"), some("a"), null, null},
			{some("abc"), some("z+"), some("x"), some("abc")},
		}
		t.Run("literals", func(t *testing.T) {
			for _, tc := range cases {
				want, ok := tc.want.Get()
				if !ok {
					continue
				}
				h, _ := tc.haystack.Get()
				p, _ := tc.pattern.Get()
				r, _ := tc.replacement.Get()
				fnTestOne(t, client, ckom.Select().Select1(fn.Call[string]("replaceRegexpAll",
					ckom.LiteralAny(h), ckom.LiteralAny(p), ckom.LiteralAny(r))), want)
			}
		})
		t.Run("dynamic_and_nullable", func(t *testing.T) {
			b := ckom.NewTableBuilder(uniqueTempName("replace_regexp_all"), ckom.NewMemory())
			id := addColumn(b, "id", ckom.Int32())
			nullable := ckom.Nullable(ckom.String())
			haystack := addColumn(b, "haystack", nullable)
			pattern := addColumn(b, "pattern", nullable)
			replacement := addColumn(b, "replacement", nullable)
			table := b.Build()
			fnTestCreate(t, client, table)
			insert := ckom.Insert(table)
			want := make([]ckom.Row2[int32, cktype.Option[string]], 0, len(cases))
			for i, tc := range cases {
				n := int32(i + 1)
				insert = insert.Values(ckom.Value(id, n), ckom.Value(haystack, tc.haystack),
					ckom.Value(pattern, tc.pattern), ckom.Value(replacement, tc.replacement))
				want = append(want, ckom.Row2[int32, cktype.Option[string]]{V1: n, V2: tc.want})
			}
			if err := insert.Exec(t.Context(), client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				t.Fatal(err)
			}
			result := fn.Call[cktype.Option[string]]("replaceRegexpAll", haystack, pattern, replacement)
			got := fnTestRows(t, client, ckom.From(table).OrderBy(ckom.Asc(id)).Select2(id, result))
			fnTestEqual(t, got, want)
		})
		t.Run("invalid_pattern", func(t *testing.T) {
			result := fn.Call[string]("replaceRegexpAll", ckom.ParamAny("abc"), ckom.ParamAny("("), ckom.ParamAny("x"))
			_, err := ckom.Select().Select1(result).One(t.Context(), client)
			fnTestServerError(t, err, 36, "BAD_ARGUMENTS")
		})
	})
}

func TestFunctionsAggregateStateDDL(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("agg_quantile_scope"), ckom.NewMemory())
		state := addColumn(b, "state", ckom.AggregateFunction[float64]("quantile(0.5)", ckom.Float64()))
		table := b.Build()
		fnTestCreate(t, client, table)
		numbers := fn.Numbers(3).As("n")
		number := ckom.DerivedColByName(numbers, "number", ckom.UInt64())
		value := ckom.Cast(number, ckom.Float64())
		query := ckom.FromTableFn(numbers).Select(ckom.As(fn.QuantileState[float64](0.5, value), state.Name()))
		if err := ckom.InsertFromSelect(table, query, state).Exec(t.Context(), client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			t.Fatal(err)
		}
		fnTestOne(t, client, ckom.From(table).Select1(fn.QuantileMerge(0.5, state)), 1)
	})
}

func TestFunctionsConversions(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		bad := ckom.ParamAny("bad")
		utc := ckom.LiteralAny("UTC")
		date := fn.ToDate(ckom.ParamAny("2026-01-10"))
		dateTime := fn.ToDateTime(ckom.ParamAny("2026-01-12 01:02:03"), "UTC")
		dateTime64 := fn.Call[cktype.DateTime64]("toDateTime64", ckom.ParamAny("2026-01-12 01:02:03.456"), ckom.LiteralAny(3), utc)
		dtWant := time.Date(2026, time.January, 12, 1, 2, 3, 0, time.UTC)
		day := fn.ToDate(ckom.ParamAny("2026-01-01"))
		format := ckom.LiteralAny("%Y-%m-%d %H:%i:%s")
		const stamp = "2026-01-12 01:02:03"
		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestScalar("cast", ckom.Cast(ckom.ParamAny("32"), ckom.UInt32()), uint32(32)),
			fnTestScalar("date", fn.Call[cktype.Date]("date", ckom.ParamAny("2026-01-10")), cktype.MustParseDate("2026-01-10")),
			fnTestScalar("accurateCast", fn.Call[uint8]("accurateCast", ckom.ParamAny("8"), ckom.LiteralAny("UInt8")), uint8(8)),
			fnTestScalar("accurateCastOrDefault", fn.Call[uint8]("accurateCastOrDefault", bad, ckom.LiteralAny("UInt8"),
				ckom.Param(ckom.UInt8(), 7)), uint8(7)),
			fnTestScalar("accurateCastOrNull", fn.Call[cktype.Option[uint8]]("accurateCastOrNull", bad, ckom.LiteralAny("UInt8")), cktype.Null[uint8]()),
			fnTestScalar("reinterpretAsUInt8", fn.Call[uint8]("reinterpretAsUInt8",
				fn.Call[string]("toFixedString", ckom.ParamAny("A"), ckom.LiteralAny(1))), uint8(65)),
			fnTestScalar("toBool", fn.Call[bool]("toBool", ckom.LiteralAny(1)), true),
			fnTestScalar("toInt32", fn.Call[int32]("toInt32", ckom.ParamAny("42")), int32(42)),
			fnTestScalar("toInt32OrDefault", fn.Call[int32]("toInt32OrDefault", bad, ckom.Param(ckom.Int32(), 7)), int32(7)),
			fnTestScalar("toInt32OrNull", fn.Call[cktype.Option[int32]]("toInt32OrNull", bad), cktype.Null[int32]()),
			fnTestScalar("toUInt64", fn.Call[uint64]("toUInt64", ckom.ParamAny("18446744073709551615")), math.MaxUint64),
			fnTestScalar("toFloat32", fn.Call[float32]("toFloat32", ckom.ParamAny("1.5")), float32(1.5)),
			fnTestScalar("toFloat32OrDefault", fn.Call[float32]("toFloat32OrDefault", bad, ckom.Param(ckom.Float32(), 2.5)), float32(2.5)),
			fnTestScalar("toBFloat16", fn.Call[cktype.BFloat16]("toBFloat16", ckom.ParamAny("1.75")), cktype.BFloat16FromFloat32(1.75)),
			fnTestScalar("toDecimal32", fn.Call[cktype.Decimal]("toDecimal32", ckom.ParamAny("12.34"), ckom.LiteralAny(2)), cktype.MustParseDecimal("12.34")),
			fnTestScalar("toDecimal32OrDefault", fn.Call[cktype.Decimal]("toDecimal32OrDefault", bad, ckom.LiteralAny(2),
				ckom.Cast(ckom.ParamAny("1.23"), ckom.Decimal32(2))), cktype.MustParseDecimal("1.23")),
			fnTestScalar("toDecimal32OrNull", fn.Call[cktype.Option[cktype.Decimal]]("toDecimal32OrNull", bad, ckom.LiteralAny(2)), cktype.Null[cktype.Decimal]()),
			fnTestScalar("toDecimal32OrZero", fn.Call[cktype.Decimal]("toDecimal32OrZero", bad, ckom.LiteralAny(2)), cktype.MustParseDecimal("0.00")),
			fnTestScalar("toDecimalString", fn.Call[string]("toDecimalString",
				ckom.Cast(ckom.ParamAny("12.345"), ckom.Decimal(9, 3)), ckom.LiteralAny(2)), "12.35"),
			fnTestScalar("toFixedString", fn.Call[string]("toFixedString", ckom.ParamAny("ABCD"), ckom.LiteralAny(4)), "ABCD"),
			fnTestScalar("toDateOrNull", fn.Call[cktype.Option[cktype.Date]]("toDateOrNull", bad), cktype.Null[cktype.Date]()),
			fnTestScalar("toDateOrDefault", fn.Call[cktype.Date]("toDateOrDefault", bad, date), cktype.MustParseDate("2026-01-10")),
			fnTestScalar("toDateTimeOrNull", fn.Call[cktype.Option[time.Time]]("toDateTimeOrNull", bad, utc), cktype.Null[time.Time]()),
			fnTestScalar("toDateTimeOrDefault", fn.Call[time.Time]("toDateTimeOrDefault", bad, utc, dateTime), dtWant),
			fnTestScalar("toDateTime64OrNull", fn.Call[cktype.Option[cktype.DateTime64]]("toDateTime64OrNull", bad, ckom.LiteralAny(3), utc),
				cktype.Null[cktype.DateTime64]()),
			fnTestScalar("toDateTime64OrDefault", fn.Call[cktype.DateTime64]("toDateTime64OrDefault", bad, ckom.LiteralAny(3), utc, dateTime64),
				cktype.MustParseDateTime64(stamp+".456", 3)),
			fnTestScalar("parseDateTime", fn.Call[time.Time]("parseDateTime", ckom.ParamAny(stamp), format, utc), dtWant),
			fnTestScalar("parseDateTimeOrNull", fn.Call[cktype.Option[time.Time]]("parseDateTimeOrNull", bad, format, utc), cktype.Null[time.Time]()),
			fnTestScalar("parseDateTime64", fn.Call[cktype.DateTime64]("parseDateTime64", ckom.ParamAny(stamp+".456000"),
				ckom.LiteralAny("%Y-%m-%d %H:%i:%s.%f"), utc), cktype.MustParseDateTime64(stamp+".456000", 6)),
			fnTestScalar("parseDateTime64BestEffort", fn.Call[cktype.DateTime64]("parseDateTime64BestEffort",
				ckom.ParamAny(stamp+".789"), ckom.LiteralAny(3), utc), cktype.MustParseDateTime64(stamp+".789", 3)),
			fnTestScalar("parseDateTimeInJodaSyntax", fn.Call[time.Time]("parseDateTimeInJodaSyntax", ckom.ParamAny(stamp),
				ckom.LiteralAny("yyyy-MM-dd HH:mm:ss"), utc), dtWant),
			fnTestScalar("parseDateTime64InJodaSyntaxOrNull", fn.Call[cktype.Option[cktype.DateTime64]]("parseDateTime64InJodaSyntaxOrNull",
				bad, ckom.LiteralAny("yyyy-MM-dd HH:mm:ss.SSS"), utc), cktype.Null[cktype.DateTime64]()),
			fnTestScalar("formatDateTime", fn.Call[string]("formatDateTime", dateTime, ckom.LiteralAny("%Y-%m-%d"), utc), "2026-01-12"),
			fnTestScalar("formatRow", fn.Call[string]("formatRow", ckom.LiteralAny("CSV"), ckom.ParamAny(7), ckom.ParamAny("good")), "7,\"good\"\n"),
			fnTestScalar("formatRowNoNewline", fn.Call[string]("formatRowNoNewline", ckom.LiteralAny("CSV"),
				ckom.ParamAny(7), ckom.ParamAny("good")), "7,\"good\""),
			fnTestScalar("toLowCardinality", fn.Call[string]("toLowCardinality", ckom.ParamAny("vip")), "vip"),
			fnTestScalar("toNullable", fn.Call[cktype.Option[string]]("toNullable", ckom.ParamAny("vip")), cktype.Some("vip")),
			fnTestScalar("toTimeOrNull", fn.Call[cktype.Option[cktype.Time]]("toTimeOrNull", bad), cktype.Null[cktype.Time]()),
			fnTestScalar("toIntervalDay", fn.ToDate(fn.Call[cktype.Date]("plus", day, fn.Call[any]("toIntervalDay", ckom.LiteralAny(1)))),
				cktype.MustParseDate("2026-01-02")),
			fnTestScalar("toInterval", fn.ToDate(fn.Call[cktype.Date]("plus", day, fn.Call[any]("toInterval", ckom.LiteralAny(1), ckom.LiteralAny("day")))),
				cktype.MustParseDate("2026-01-02")),
			fnTestScalar("toUUID", fn.Call[cktype.UUID]("toUUID", ckom.ParamAny("123e4567-e89b-12d3-a456-426614174000")),
				cktype.MustParseUUID("123e4567-e89b-12d3-a456-426614174000")),
			fnTestScalar("toUUIDOrZero", fn.Call[cktype.UUID]("toUUIDOrZero", bad), cktype.UUID{}),
			fnTestScalar("toStringCutToZero", fn.Call[string]("toStringCutToZero", cksql.Raw(`'abc\0def'`)), "abc"),
		} {
			check(t, client)
		}
		t.Run("toTime", func(t *testing.T) {
			dt := fn.ToDateTime(ckom.ParamAny("1970-01-01 12:34:56"), "UTC")
			if e2eCapabilities.DefaultSettings["enable_time_time64_type"] == "1" {
				fnTestScalar("toTime", fn.Call[cktype.Time]("toTime", dt), cktype.MustParseTime("12:34:56"))(t, client)
				fnTestScalar("toTimeWithFixedDate", fn.Call[time.Time]("toTimeWithFixedDate", dt), time.Unix(86400+45296, 0))(t, client)
				return
			}
			fnTestScalar("toTime", fn.Call[time.Time]("toTime", dt), time.Unix(86400+45296, 0))(t, client)
		})
		t.Run("bare_time64", func(t *testing.T) {
			if !e2eCapabilities.BareTime64JSON {
				t.Skip("server appends a timezone suffix to Time64 JSON or lacks Time64")
			}
			value := fn.Call[any]("toTime64", ckom.ParamAny("12:34:56.789123"), ckom.LiteralAny(6))
			zero := fn.Call[any]("toTime64OrZero", bad, ckom.LiteralAny(6))
			got := fnTestGet(t, client, ckom.Select().Select2(value, zero))
			if protocol == ckom.ProtocolHTTP {
				fnTestEqual(t, got.V1, any("12:34:56.789123"))
				fnTestEqual(t, got.V2, any("00:00:00.000000"))
			} else {
				fnTestEqual(t, got.V1, any(cktype.MustParseTime64("12:34:56.789123", 6)))
				fnTestEqual(t, got.V2, any(cktype.MustParseTime64("00:00:00.000000", 6)))
			}
		})
	})
}

func TestFunctionsAggregatesAndMonth(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		w := webEventsTable
		q := ckom.From(w.Table)
		us := ckom.Eq(w.Country, "US")
		count := fn.CountOf(w.EventID)
		countUS := fn.CountIf(us)
		unique := fn.UniqExact(w.UserID)
		t.Run("aggregates", func(t *testing.T) {
			row := fnTestGet(t, client, q.Select5(count, countUS, fn.SumDecimal(w.Revenue),
				fn.SumIfDecimal(w.Revenue, us), fn.Avg(w.EventID)))
			fnTestEqual(t, row.V1, uint64(100000))
			fnTestEqual(t, row.V2, uint64(25000))
			fnTestEqual(t, row.V3, cktype.MustParseDecimal("12495000.00"))
			fnTestEqual(t, row.V4, cktype.MustParseDecimal("3120000.00"))
			if !(row.V5 > 50000) {
				t.Fatalf("average event ID = %v, want above 50000", row.V5)
			}
			fnTestOne(t, client, q.Select3(fn.Min(w.EventID), fn.Max(w.EventID), unique),
				ckom.Row3[uint64, uint64, uint64]{V1: 1, V2: 100000, V3: 5000})
		})
		t.Run("month", func(t *testing.T) {
			month := fn.ToStartOfMonth(w.ViewedAt)
			row := fnTestGet(t, client, q.GroupBy(month).OrderBy(ckom.Asc(month)).Limit(1).
				Select3(fn.Min(w.ViewedAt), fn.Max(w.ViewedAt), ckom.As(month, "month")))
			fnTestEqual(t, row.V3, cktype.MustParseDate("2026-02-01"))
			if row.V1.Time().IsZero() || row.V2.Time().IsZero() || !row.V1.Time().Before(row.V2.Time()) {
				t.Fatalf("first month timestamps = %v through %v, want increasing instants", row.V1, row.V2)
			}
		})
		t.Run("count_modes", func(t *testing.T) {
			// Go's UInt64 count retains the full value used by upstream mixed mode.
			for _, test := range []struct {
				name string
				expr ckom.Expr[uint64]
				want uint64
			}{
				{"count", count, 100000},
				{"countIf", countUS, 25000},
				{"uniqExact", unique, 5000},
			} {
				t.Run(test.name, func(t *testing.T) {
					got := fnTestGet(t, client, q.Select3(test.expr, fn.Call[float64]("toFloat64", test.expr),
						fn.Call[string]("toString", test.expr)))
					fnTestEqual(t, got.V1, test.want)
					fnTestEqual(t, got.V2, float64(test.want))
					fnTestEqual(t, got.V3, strconv.FormatUint(test.want, 10))
				})
			}

			grouped := q.GroupBy(w.Country).Limit(3)
			byCount := fnTestRows(t, client, grouped.Having(ckom.Gt(count, 1)).
				OrderBy(ckom.Desc(count)).Select2(w.Country, count))
			if len(byCount) == 0 {
				t.Fatal("count HAVING returned no rows")
			}
			for _, row := range byCount {
				if row.V2 <= 1 {
					t.Errorf("%s count = %d, want above 1", row.V1, row.V2)
				}
			}
			fnTestOne(t, client, q.Where(us).Select2(fn.Call[string]("toString", count), count),
				ckom.Row2[string, uint64]{V1: "25000", V2: 25000})

			byUnique := fnTestRows(t, client, grouped.Having(ckom.Gt(unique, 1)).
				OrderBy(ckom.Desc(unique)).Select3(w.Country, unique, fn.Call[string]("toString", unique)))
			if len(byUnique) == 0 {
				t.Fatal("uniqExact HAVING returned no rows")
			}
			for _, row := range byUnique {
				if row.V2 <= 1 || row.V3 != strconv.FormatUint(row.V2, 10) {
					t.Errorf("%s uniqExact = %d / %q, want matching values above 1", row.V1, row.V2, row.V3)
				}
			}
		})
	})
}

func TestFunctionsWindowAndDecimal(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		w := webEventsTable
		q := ckom.From(w.Table)
		us := ckom.Eq(w.Country, "US")

		type rankRow struct {
			Country, RankText, VisibleType string
			Event, ExactRank, VisibleRank  uint64
			FloatRank                      float64
			Revenue                        cktype.Decimal
		}
		partition := fn.Window(fn.PartitionBy(w.Country))
		order := fn.Window(fn.PartitionBy(w.Country), fn.OrderBy(ckom.Asc(w.EventID)))
		rank := fn.Over(fn.RowNumber(), order)
		visible := fn.If(us, rank, ckom.Param(ckom.UInt64(), 6))
		fnTestType(t, visible, "UInt64")
		rows := fnTestRows(t, client, q.Where(ckom.Lte(w.EventID, 20)).OrderBy(ckom.Asc(w.Country), ckom.Asc(w.EventID)).
			ScanStructs[rankRow](
			ckom.As(w.Country, "Country"), ckom.As(w.EventID, "Event"), ckom.As(rank, "ExactRank"),
			ckom.As(fn.Call[string]("toString", rank), "RankText"),
			ckom.As(fn.Call[float64]("toFloat64", rank), "FloatRank"),
			ckom.As(visible, "VisibleRank"), ckom.As(fn.Call[string]("toTypeName", visible), "VisibleType"),
			ckom.As(fn.Over(fn.SumDecimal(w.Revenue), partition), "Revenue"),
		))
		fnTestEqual(t, len(rows), 20)
		rankByCountry := make(map[string]uint64)
		revenueByCountry := map[string]cktype.Decimal{
			"US": cktype.MustParseDecimal("4.00"), "SG": cktype.MustParseDecimal("4.50"),
			"AU": cktype.MustParseDecimal("5.00"), "GB": cktype.MustParseDecimal("5.50"),
		}
		for _, row := range rows {
			rankByCountry[row.Country]++
			want := rankByCountry[row.Country]
			fnTestEqual(t, row.ExactRank, want)
			fnTestEqual(t, row.RankText, strconv.FormatUint(want, 10))
			fnTestEqual(t, row.FloatRank, float64(want))
			fnTestEqual(t, row.VisibleType, "UInt64")
			if row.Country != "US" {
				want = 6
			}
			fnTestEqual(t, row.VisibleRank, want)
			fnTestEqual(t, row.Revenue, revenueByCountry[row.Country])
		}
		fnTestEqual(t, rankByCountry, map[string]uint64{"US": 5, "SG": 5, "AU": 5, "GB": 5})

		exact := fn.Call[uint64]("toUInt64", ckom.ParamAny("9007199254740993"))
		fnTestOne(t, client, q.Limit(1).Select3(fn.Call[float64]("toFloat64", exact), fn.Call[string]("toString", exact), exact),
			ckom.Row3[float64, string, uint64]{V1: 9007199254740992, V2: "9007199254740993", V3: 9007199254740993})
		fnTestOne(t, client, q.Select1(fn.Call[cktype.Decimal]("maxIf", w.Revenue, us)), cktype.MustParseDecimal("249.60"))
		ratio := fn.Call[cktype.Decimal]("divideDecimal",
			ckom.Param(ckom.Decimal64(2), cktype.MustParseDecimal("10.00")),
			ckom.Param(ckom.Decimal64(2), cktype.MustParseDecimal("4.00")), ckom.LiteralAny(4))
		fnTestOne(t, client, q.Limit(1).Select1(ratio), cktype.MustParseDecimal("2.5000"))
	})
}

func TestFunctionsCompositeAndNestedTuples(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u, w, p := usersTable, webEventsTable, schemaPrimitivesTable
		type tag = ckom.Pair[string, uint8]
		zipped := fn.Call[[]tag]("arrayZip", w.Tags, w.TagScores)
		q := ckom.From(u.Table).InnerJoin(w.Table, ckom.EqExpr(u.ID, w.UserID)).
			Where(ckom.Eq(u.ID, 1)).OrderBy(ckom.Asc(w.EventID)).Limit(1)
		row := fnTestGet(t, client, q.Select4(
			fn.Coalesce[string](u.Tier, ckom.ParamAny("missing")), fn.Tuple2(u.ID, u.Name),
			zipped, ckom.Not(ckom.Eq(u.Tier, "vip")),
		))
		fnTestEqual(t, row.V1, "vip")
		fnTestEqual(t, row.V2, ckom.Pair[int32, string]{V1: 1, V2: "alice"})
		fnTestEqual(t, row.V3, []tag{{V1: "tag_0", V2: 1}, {V1: "segment_0", V2: 4}})
		fnTestEqual(t, row.V4, false)

		type item = ckom.Quint[cktype.DateTime64, bool, cktype.Option[int64], int64, int64]
		tuple := fn.Call[item]("tuple", p.DateTime64Value, p.BoolValue,
			fn.Call[cktype.Option[int64]]("toInt64OrNull", ckom.ParamAny("bad")),
			p.Int64Value, ckom.Param(ckom.Int64(), 9007199254740993))
		grouped := fn.ParametricCall[[]item]("groupArray", []ckom.AnyExpr{ckom.LiteralAny(21)}, tuple)
		sorted := fn.Call[[]item]("arrayReverseSort", grouped)
		got := fnTestGet(t, client, ckom.From(p.Table).Where(ckom.Eq(p.ID, 1)).Select1(sorted))
		fnTestEqual(t, len(got), 1)
		fnTestEqual(t, got[0].V1, cktype.MustParseDateTime64("2026-01-12 01:02:03.456", 3))
		fnTestEqual(t, got[0].V2, true)
		fnTestEqual(t, got[0].V3, cktype.Null[int64]())
		fnTestEqual(t, got[0].V4, int64(-64))
		fnTestEqual(t, got[0].V5, int64(9007199254740993))
	})
}

func TestFunctionsConditionalServerTypes(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		strict := client.WithSettings(ckom.Settings{"use_variant_as_common_type": 0})
		yes := ckom.Literal(ckom.Bool(), true)
		no := ckom.Literal(ckom.Bool(), false)
		u64 := ckom.UInt64()
		i64 := ckom.Int64()
		t.Run("heterogeneous", func(t *testing.T) {
			u := ckom.Cast(ckom.LiteralAny(1), u64)
			conditional := fn.Call[any]("if", yes, u, ckom.Cast(ckom.LiteralAny(-1), i64))
			negative := fn.Call[any]("if", yes, u, ckom.Param(i64, -1))
			fnTestType(t, conditional, "")
			fnTestType(t, negative, "")
			for _, expr := range []ckom.Expr[any]{conditional, negative} {
				_, err := ckom.Select().Select1(expr).One(t.Context(), strict)
				fnTestServerError(t, err, 386, "NO_COMMON_TYPE")
			}

			variantClient := client.WithSettings(ckom.Settings{"use_variant_as_common_type": 1})
			row := fnTestGet(t, variantClient, ckom.Select().Select2(fn.Call[string]("toTypeName", conditional), conditional))
			fnTestEqual(t, row.V1, "Variant(Int64, UInt64)")
			if protocol == ckom.ProtocolHTTP {
				fnTestEqual(t, row.V2, any("1"))
			} else {
				value, ok := row.V2.(cktype.Variant)
				if !ok {
					t.Fatalf("Variant value = %#v (%T)", row.V2, row.V2)
				}
				payload, ok := cktype.VariantAs[uint64](value, "UInt64")
				if !ok || payload != 1 {
					t.Fatalf("Variant value = %v, want UInt64(1)", value)
				}
			}
		})
		t.Run("branch_types", func(t *testing.T) {
			incompatible := ckom.RawExpr[any](cksql.Raw("if(true, toUInt64(1), {fallback:Int64})"))
			_, err := ckom.Select().Select1(incompatible).One(t.Context(), strict,
				ckom.WithTypedExecParam("fallback", i64.TypeInfo(), int64(6)))
			fnTestServerError(t, err, 386, "NO_COMMON_TYPE")

			promoted := ckom.RawExpr[int64](cksql.Raw("if(false, toInt32(1), {fallback:Int64})"))
			got, err := ckom.Select().Select2(fn.Call[string]("toTypeName", promoted), promoted).One(t.Context(), strict,
				ckom.WithTypedExecParam("fallback", i64.TypeInfo(), int64(3000000000)))
			if err != nil {
				t.Fatal(err)
			}
			fnTestEqual(t, got, ckom.Row2[string, int64]{V1: "Int64", V2: 3000000000})

			b := ckom.NewTableBuilder(uniqueTempName("conditional_branch_types"), ckom.NewMemory())
			rank := addColumn(b, "rank", u64)
			ratio := addColumn(b, "ratio", ckom.Float64())
			table := b.Build()
			fnTestCreate(t, strict, table)
			if err := ckom.Insert(table).Values(ckom.Value(rank, 1), ckom.Value(ratio, 1.5)).
				Exec(t.Context(), strict, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				t.Fatal(err)
			}
			q := ckom.From(table)
			fallback := ckom.Param(u64, 6)
			rankChoice := fn.If(yes, rank, fallback)
			ratioChoice := fn.If(yes, ratio, ckom.Param(ckom.Float64(), 0))
			multiRank := fn.MultiIf[uint64](yes, rank, no, ckom.Param(u64, 5), fallback)
			fnTestOne(t, strict, q.Select3(fn.Call[string]("toTypeName", rankChoice), fn.Call[string]("toTypeName", ratioChoice),
				fn.Call[string]("toTypeName", multiRank)), ckom.Row3[string, string, string]{V1: "UInt64", V2: "Float64", V3: "UInt64"})

			rankOrFallback := ckom.As(fn.If(no, rank, fallback), "rank_or_fallback")
			cte := ckom.NewCTE("conditional_values", q.Select(rankOrFallback))
			col := ckom.DerivedCol(cte, rankOrFallback)
			fnTestEqual(t, fnTestRows(t, strict, ckom.FromCTE(cte).Where(ckom.Eq(col, 6)).Select1(col)), []uint64{6})

			lowA := fn.Call[string]("toLowCardinality", ckom.ParamAny("a"))
			lowB := fn.Call[string]("toLowCardinality", ckom.ParamAny("b"))
			low := fn.If(yes, lowA, lowB)
			fnTestType(t, low, "")
			fnTestOne(t, strict, ckom.Select().Select2(fn.Call[string]("toTypeName", low), low),
				ckom.Row2[string, string]{V1: "String", V2: "a"})
		})
	})
}

func TestFunctionsConditionalMetadata(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		client = client.WithSettings(ckom.Settings{"use_variant_as_common_type": 0})
		p := schemaPrimitivesTable
		q := ckom.From(p.Table).Where(ckom.Eq(p.ID, 1))
		yes := ckom.Literal(ckom.Bool(), true)
		no := ckom.Literal(ckom.Bool(), false)
		i64, u64, f64, str := ckom.Int64(), ckom.UInt64(), ckom.Float64(), ckom.String()

		t.Run("anchors", func(t *testing.T) {
			boolValue := fn.If(yes, ckom.Cast(yes, ckom.Bool()), no)
			intValue := fn.If(yes, ckom.Param(i64, 1), ckom.Param(i64, 0))
			stringValue := fn.If(yes, ckom.Param(str, "a"), ckom.Param(str, "b"))
			late := fn.MultiIf[uint64](no, ckom.Param(u64, 5), yes, ckom.Param(u64, 7), ckom.Param(u64, 6))

			for _, test := range []struct {
				expr ckom.AnyExpr
				want string
			}{{boolValue, "Bool"}, {intValue, "Int64"}, {stringValue, "String"}, {late, "UInt64"}} {
				fnTestType(t, test.expr, test.want)
			}
			selectQ := ckom.Select()
			fnTestOne(t, client, selectQ.Select4(boolValue, intValue, stringValue, late),
				ckom.Row4[bool, int64, string, uint64]{V1: true, V2: 1, V3: "a", V4: 7})
			fnTestOne(t, client, selectQ.Select4(fn.Call[string]("toTypeName", boolValue), fn.Call[string]("toTypeName", intValue),
				fn.Call[string]("toTypeName", stringValue), fn.Call[string]("toTypeName", late)),
				ckom.Row4[string, string, string, string]{V1: "Bool", V2: "Int64", V3: "String", V4: "UInt64"})
		})

		t.Run("nested_subquery", func(t *testing.T) {
			zero := ckom.Param(f64, 0)
			inner := fn.If(no, zero, p.Float64Value)
			outer := fn.MultiIf[float64](no, zero, yes, inner, ckom.Param(f64, 2))
			fnTestType(t, inner, "Float64")
			fnTestType(t, outer, "Float64")

			score := ckom.As(outer, "score")
			sub := ckom.AsSubquery(q.Select(score), "conditional_scores")
			col := ckom.DerivedCol(sub, score)
			fnTestType(t, col, "Float64")
			rows := fnTestRows(t, client, ckom.FromSubquery(sub).
				Where(ckom.Eq(col, 6.5)).GroupBy(col).OrderBy(ckom.Asc(col)).Select1(col))
			fnTestEqual(t, rows, []float64{6.5})
		})

		t.Run("transport_fallbacks", func(t *testing.T) {
			literal := fn.Call[int64]("if", yes, ckom.Param(i64, 1), ckom.Param(i64, 0))
			promoted := fn.Call[int64]("if", no, p.Int32Value, ckom.Param(i64, 3000000000))
			raw := fn.If(yes, ckom.Param(u64, 1), ckom.RawExpr[uint64](cksql.Raw("toUInt64(6)")))
			date := fn.If(no, p.DateTime64Value, fn.Call[cktype.DateTime64]("toDateTime64", p.DateTimeValue, ckom.LiteralAny(3)))
			zero := fn.Call[cktype.Decimal]("toDecimal64", ckom.ParamAny("0.00"), ckom.LiteralAny(2))
			decimal := fn.If(no, p.DecimalValue, zero)
			for _, expr := range []ckom.AnyExpr{literal, promoted, raw, date, decimal} {
				fnTestType(t, expr, "")
			}
			typeName := func(expr ckom.AnyExpr) ckom.Expr[string] { return fn.Call[string]("toTypeName", expr) }
			fnTestOne(t, client, q.Select5(typeName(literal), typeName(promoted), typeName(raw), typeName(date), typeName(decimal)),
				ckom.Row5[string, string, string, string, string]{
					V1: "Int64", V2: "Int64", V3: "UInt64", V4: "DateTime64(3)", V5: "Decimal(18, 2)",
				})
			fnTestOne(t, client, q.Select3(literal, promoted, raw),
				ckom.Row3[int64, int64, uint64]{V1: 1, V2: 3000000000, V3: 1})
			fnTestOne(t, client, q.Select1(decimal), cktype.MustParseDecimal("0.00"))
			wantDate := cktype.MustParseDateTime64("2026-01-12 01:02:03.000", 3)
			fnTestOne(t, client, q.Select1(date), wantDate)

			wire := func(expr ckom.AnyExpr) ckom.Expr[any] { return ckom.RawExpr[any](ckom.ExprFragment(expr)) }
			row := fnTestGet(t, client, q.Select5(wire(literal), wire(promoted), wire(raw), wire(date), wire(decimal)))
			if protocol == ckom.ProtocolHTTP {
				fnTestEqual(t, row, ckom.Row5[any, any, any, any, any]{
					V1: "1", V2: "3000000000", V3: "1", V4: "2026-01-12T01:02:03.000Z", V5: "0",
				})
			} else {
				fnTestEqual(t, row.V1, any(int64(1)))
				fnTestEqual(t, row.V2, any(int64(3000000000)))
				fnTestEqual(t, row.V3, any(uint64(1)))
				fnTestEqual(t, row.V4, any(wantDate))
				fnTestEqual(t, row.V5, any(cktype.MustParseDecimal("0.00")))
			}
		})
	})
}

func TestFunctionsCoalesceDefaults(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		client = client.WithSettings(ckom.Settings{"use_variant_as_common_type": 0})
		p := schemaPrimitivesTable
		q := ckom.From(p.Table)
		first := q.Where(ckom.Eq(p.ID, 1))

		t.Run("incompatible_fallbacks", func(t *testing.T) {
			zero := ckom.Param(ckom.Int64(), 0)
			for _, test := range []struct {
				name string
				expr ckom.Expr[any]
			}{
				{"Float32", fn.Coalesce[any](fn.NullIf(p.Float32Value, p.Float32Value), zero)},
				{"BFloat16", fn.Coalesce[any](fn.NullIf(p.BFloat16Value, p.BFloat16Value), zero)},
				{"Decimal", fn.Coalesce[any](fn.NullIf(p.DecimalValue, p.DecimalValue), ckom.Param(ckom.Float64(), 0.5))},
				{"UInt64", fn.Coalesce[any](fn.NullIf(p.UInt64Value, p.UInt64Value), zero)},
			} {
				t.Run(test.name, func(t *testing.T) {
					fnTestType(t, test.expr, "")
					_, err := first.Select1(test.expr).One(t.Context(), client)
					fnTestServerError(t, err, 386, "NO_COMMON_TYPE")
				})
			}
		})

		f64Zero := ckom.Param(ckom.Float64(), 0)
		u64Zero := ckom.Param(ckom.UInt64(), 0)
		decimalZero := cktype.MustParseDecimal("0.00")
		d64Zero := ckom.Param(ckom.Decimal64(2), decimalZero)
		t.Run("direct_and_aggregate", func(t *testing.T) {
			nullableF32 := ckom.TypedFuncExpr[cktype.Option[float32]]("toNullable", ckom.Nullable(ckom.Float32()).TypeInfo(), p.Float32Value)
			nullableBF := ckom.TypedFuncExpr[cktype.Option[cktype.BFloat16]]("toNullable", ckom.Nullable(ckom.BFloat16()).TypeInfo(), p.BFloat16Value)
			f32 := fn.Coalesce[float32](nullableF32, ckom.Param(ckom.Float32(), 0))
			bfZero := ckom.TypedFuncExpr[cktype.BFloat16]("toBFloat16", ckom.BFloat16().TypeInfo(), ckom.LiteralAny(0))
			bf := fn.Coalesce[cktype.BFloat16](nullableBF, bfZero)
			fnTestOne(t, client, first.Select4(f32, fn.Call[string]("toTypeName", f32), bf, fn.Call[string]("toTypeName", bf)),
				ckom.Row4[float32, string, cktype.BFloat16, string]{V1: 3.25, V2: "Float32", V3: cktype.BFloat16FromFloat32(1.75), V4: "BFloat16"})

			f64 := fn.Coalesce[float64](p.Float64Value, f64Zero)
			floatSum := fn.Coalesce[float64](fn.Sum[float64](p.Float64Value), f64Zero)
			fnTestType(t, f64, "Float64")
			fnTestType(t, floatSum, "Float64")
			row := fnTestGet(t, client, first.Select3(f64, fn.Coalesce[uint64](p.UInt64Value, u64Zero),
				fn.Coalesce[cktype.Decimal](p.DecimalValue, d64Zero)))
			fnTestEqual(t, row.V1, 6.5)
			fnTestEqual(t, row.V2, uint64(64))
			fnTestEqual(t, row.V3, cktype.MustParseDecimal("1234.56"))
			fnTestOne(t, client, q.Select1(floatSum), 6.5)
		})

		t.Run("left_join_defaults", func(t *testing.T) {
			price := ckom.As(p.Float64Value, "price")
			volume := ckom.As(p.UInt64Value, "volume")
			amount := ckom.As(p.DecimalValue, "amount")
			profit := ckom.As(fn.Sum[float64](p.Float64Value), "profit")
			rollup := ckom.AsSubquery(q.GroupBy(p.ID, p.Float64Value, p.UInt64Value, p.DecimalValue).
				Select(p.ID, price, volume, amount, profit), "numeric_rollup")
			rightID := ckom.DerivedCol(rollup, p.ID)
			joined, scope := first.LeftJoinScoped(rollup, ckom.And(ckom.EqExpr(p.ID, rightID), ckom.Eq(rightID, -1)))
			got := fnTestGet(t, client, joined.Select4(
				fn.Coalesce[float64](ckom.JoinedNullable(scope, ckom.DerivedCol(rollup, price)), f64Zero),
				fn.Coalesce[uint64](ckom.JoinedNullable(scope, ckom.DerivedCol(rollup, volume)), u64Zero),
				fn.Coalesce[cktype.Decimal](ckom.JoinedNullable(scope, ckom.DerivedCol(rollup, amount)), d64Zero),
				fn.Coalesce[float64](ckom.JoinedNullable(scope, ckom.DerivedCol(rollup, profit)), f64Zero),
			))
			fnTestEqual(t, got.V1, 0)
			fnTestEqual(t, got.V2, uint64(0))
			fnTestEqual(t, got.V3, decimalZero)
			fnTestEqual(t, got.V4, 0)
		})
	})
}

func TestFunctionsJSONAndArrayExpansion(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		s := ckom.String()
		stringsParam := func(values ...string) ckom.Expr[[]string] { return ckom.Param(ckom.Array(s), values) }
		q := ckom.Select()
		payload := ckom.Param(s, `{
			"account":{"audits":[{"region":"EU"},{"region":null}],"tags":["vip","pro"],"score":12.5},
			"orders":[{"ticket":10001},{"ticket":10002}]
		}`)
		jsonRow := fnTestGet(t, client, q.Select5(
			fn.JSONExtract(payload, ckom.Array(s), "account", "tags"),
			fn.JSONExtract(payload, ckom.Float64(), "account", "score"),
			fn.JSONExtract(payload, ckom.Int64(), "orders", 1, "ticket"),
			fn.JSONExtract(payload, ckom.Int64(), "orders", 2, "ticket"),
			fn.JSONExtract(payload, ckom.Nullable(s), "account", "audits", 2, "region"),
		))
		fnTestEqual(t, jsonRow.V1, []string{"vip", "pro"})
		fnTestEqual(t, jsonRow.V2, 12.5)
		fnTestEqual(t, jsonRow.V3, int64(10001))
		fnTestEqual(t, jsonRow.V4, int64(10002))
		fnTestEqual(t, jsonRow.V5, cktype.Null[string]())

		vip := stringsParam("vip")
		tags := stringsParam("vip", "pro")
		all := stringsParam("vip", "pro", "raw")
		pro := ckom.Param(s, "pro")
		nested := ckom.Param(ckom.Array(ckom.Array(s)), [][]string{{"vip"}, {"pro"}})
		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestScalar("arrayConcat", fn.ArrayConcat(vip, stringsParam("pro")), []string{"vip", "pro"}),
			fnTestScalar("arrayElement", fn.ArrayElement(fn.Call[[]string]("array", ckom.Param(s, "vip"), pro), 2), "pro"),
			fnTestScalar("arrayElementOrNull", fn.Call[cktype.Option[string]]("arrayElementOrNull", vip, ckom.LiteralAny(2)),
				cktype.Null[string]()),
			fnTestScalar("arraySlice", fn.ArraySlice(all, 2, 2), []string{"pro", "raw"}),
			fnTestScalar("open_ended_slice", fn.ArraySlice(all, 2), []string{"pro", "raw"}),
			fnTestScalar("arrayFlatten", fn.ArrayFlatten(nested), []string{"vip", "pro"}),
			fnTestScalar("arrayIntersect", fn.Call[[]string]("arrayIntersect", tags, stringsParam("pro", "raw")), []string{"pro"}),
			fnTestScalar("indexOf", fn.Call[uint64]("indexOf", tags, pro), uint64(2)),
			fnTestScalar("length", fn.Length(tags), uint64(2)),
			fnTestScalar("notEmpty", fn.NotEmpty(vip), true),
		} {
			check(t, client)
		}

		t.Run("array_join_tuple_cte", func(t *testing.T) {
			type target = ckom.Quad[int64, int64, string, int64]
			i64 := ckom.Int64()
			ints := ckom.Array(i64)
			targetArray := ckom.Array(ckom.Tuple4(i64, i64, s, i64))
			zipped := ckom.TypedFuncExpr[[]target]("arrayZip", targetArray.TypeInfo(),
				ckom.Param(ints, []int64{10001, 10002}), ckom.Param(ints, []int64{9001, 9002}),
				stringsParam("alpha", "beta"), ckom.Param(ints, []int64{1, 2}))
			projected := ckom.As(fn.ArrayJoin(zipped), "target_order")
			cte := ckom.NewCTE("target_order_tuples", ckom.Select(projected))
			col := ckom.DerivedCol(cte, projected)
			ticket := fn.TupleElement[int64](col, 1)
			got := fnTestRows(t, client, ckom.FromCTE(cte).OrderBy(ckom.Asc(ticket)).Select4(
				ticket, fn.TupleElement[int64](col, 2), fn.TupleElement[string](col, 3), fn.TupleElement[int64](col, 4),
			))
			fnTestEqual(t, got, []ckom.Row4[int64, int64, string, int64]{
				{V1: 10001, V2: 9001, V3: "alpha", V4: 1}, {V1: 10002, V2: 9002, V3: "beta", V4: 2},
			})
		})

		namedTuple := cksql.Raw("CAST(('alice', 7), 'Tuple(name String, score UInt8)')")
		named := fn.TupleElement[string](namedTuple, "name")
		defaulted := fn.TupleElement[string](fn.Call[any]("tuple", ckom.Param(s, "only")), 2, ckom.Param(s, "fallback"))
		fnTestOne(t, client, q.Select2(named, defaulted), ckom.Row2[string, string]{V1: "alice", V2: "fallback"})

		if rows := fnTestRows(t, client, q.Select1(fn.ArrayJoin(ckom.Param(ckom.Array(s), []string{})))); len(rows) != 0 {
			t.Fatalf("empty arrayJoin returned %v", rows)
		}
	})
}

func TestFunctionsArrayHelpers(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		i64, s := ckom.Int64(), ckom.String()
		ints := func(values ...int64) ckom.Expr[[]int64] { return ckom.Param(ckom.Array(i64), values) }
		text := func(values ...string) ckom.Expr[[]string] { return ckom.Param(ckom.Array(s), values) }
		n := func(value int64) ckom.Expr[int64] { return ckom.Param(i64, value) }
		ascending := ints(1, 2, 3)
		positive := cksql.Raw("x -> x > 0")
		aboveOne := cksql.Raw("x -> x > 1")
		missing := cksql.Raw("x -> x > 9")
		vip, pro := ckom.Param(s, "vip"), ckom.Param(s, "pro")
		tags := text("vip", "pro")
		empty := fn.Call[[]string]("emptyArrayString")

		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestScalar("arrayExists", fn.Call[bool]("arrayExists", cksql.Raw("x -> x > 2"), ascending), true),
			fnTestScalar("arrayAll", fn.Call[bool]("arrayAll", positive, ascending), true),
			fnTestScalar("arrayCount", fn.Call[uint64]("arrayCount", aboveOne, ascending), uint64(2)),
			fnTestScalar("arrayFilter", fn.ArrayFilter(aboveOne, ascending), []int64{2, 3}),
			fnTestScalar("arrayMap", fn.ArrayMap[int64](cksql.Raw("x -> x + 1"), ints(1, 2)), []int64{2, 3}),
			fnTestScalar("arrayFirst", fn.Call[int64]("arrayFirst", aboveOne, ascending), int64(2)),
			fnTestScalar("arrayFirstIndex", fn.Call[uint32]("arrayFirstIndex", aboveOne, ascending), uint32(2)),
			fnTestScalar("arrayFirstOrNull", fn.Call[cktype.Option[int64]]("arrayFirstOrNull", missing, ascending), cktype.Null[int64]()),
			fnTestScalar("arrayLast", fn.Call[int64]("arrayLast", aboveOne, ascending), int64(3)),
			fnTestScalar("arrayLastIndex", fn.Call[uint32]("arrayLastIndex", aboveOne, ascending), uint32(3)),
			fnTestScalar("arrayLastOrNull", fn.Call[cktype.Option[int64]]("arrayLastOrNull", missing, ascending), cktype.Null[int64]()),
			fnTestScalar("arraySort", fn.ArraySort(ints(3, 1, 2)), []int64{1, 2, 3}),
			fnTestScalar("arrayReverseSort", fn.Call[[]int64]("arrayReverseSort", ints(3, 1, 2)), []int64{3, 2, 1}),
			fnTestScalar("arrayCompact", fn.Call[[]int64]("arrayCompact", ints(1, 1, 2, 2, 3)), []int64{1, 2, 3}),
			fnTestScalar("arrayDistinct", fn.ArrayDistinct(ints(1, 1, 2)), []int64{1, 2}),
			fnTestScalar("arrayDifference", fn.Call[[]int64]("arrayDifference", ints(1, 3, 6)), []int64{0, 2, 3}),
			fnTestScalar("arrayCumSum", fn.Call[[]int64]("arrayCumSum", ascending), []int64{1, 3, 6}),
			fnTestScalar("arrayEnumerate", fn.Call[[]uint32]("arrayEnumerate", text("a", "b")), []uint32{1, 2}),
			fnTestScalar("arrayUniq", fn.Call[uint64]("arrayUniq", text("vip", "vip", "pro")), uint64(2)),
			fnTestScalar("countEqual", fn.Call[uint64]("countEqual", ints(1, 1, 2), n(1)), uint64(2)),
			fnTestScalar("empty", fn.Empty(ckom.Param(ckom.Array(s), []string{})), true),
			fnTestScalar("emptyArrayString", empty, []string{}),
			fnTestScalar("emptyArrayToSingle", fn.Call[[]string]("emptyArrayToSingle", empty), []string{""}),
			fnTestScalar("has", ckom.Has(tags, "vip"), true),
			fnTestScalar("hasAll", ckom.HasAll(tags, []string{"vip"}), true),
			fnTestScalar("hasAny", ckom.HasAny(tags, []string{"raw"}), false),
			fnTestScalar("hasSubstr", ckom.HasSubstr(text("vip", "pro", "raw"), []string{"vip", "pro"}), true),
			fnTestScalar("indexOfAssumeSorted", fn.Call[uint64]("indexOfAssumeSorted", ascending, n(2)), uint64(2)),
			fnTestScalar("range", fn.Call[[]int64]("range", n(1), n(4)), []int64{1, 2, 3}),
			fnTestScalar("replicate", fn.Call[[]string]("replicate", vip, ints(1, 2)), []string{"vip", "vip"}),
			fnTestScalar("reverse", fn.Call[[]int64]("reverse", ascending), []int64{3, 2, 1}),
			fnTestScalar("arrayResize", fn.Call[[]string]("arrayResize", text("vip"), n(2), pro), []string{"vip", "pro"}),
			fnTestScalar("arrayRotateLeft", fn.Call[[]int64]("arrayRotateLeft", ascending, n(1)), []int64{2, 3, 1}),
			fnTestScalar("arrayShiftLeft", fn.Call[[]int64]("arrayShiftLeft", ascending, n(1), n(0)), []int64{2, 3, 0}),
		} {
			check(t, client)
		}

		t.Run("kql_array_sort", func(t *testing.T) {
			if !e2eCapabilities.KQLArraySort {
				t.Skip("server lacks kql_array_sort_asc/desc")
			}
			for _, check := range []func(*testing.T, *ckom.Client){
				fnTestScalar("kql_array_sort_asc", fn.Call[[1][]int64]("kql_array_sort_asc", ints(3, 1, 2)), [1][]int64{{1, 2, 3}}),
				fnTestScalar("kql_array_sort_desc", fn.Call[[1][]int64]("kql_array_sort_desc", ints(3, 1, 2)), [1][]int64{{3, 2, 1}}),
			} {
				check(t, client)
			}
		})

		t.Run("arrayExcept", func(t *testing.T) {
			if !e2eCapabilities.ArrayExcept {
				t.Skip("server lacks arrayExcept")
			}
			fnTestOne(t, client, ckom.Select().Select1(fn.ArrayExcept(tags, text("pro"))), []string{"vip"})
		})
		t.Run("arrayRemove", func(t *testing.T) {
			if !e2eCapabilities.ArrayRemove {
				t.Skip("server lacks arrayRemove")
			}
			fnTestOne(t, client, ckom.Select().Select1(fn.ArrayRemove(tags, pro)), []string{"vip"})
		})

		t.Run("higher_order", func(t *testing.T) {
			fill := ints(1, 0, 2, 0)
			split := ints(1, 0, 2, 3, 0, 4)
			atZero := cksql.Raw("x -> x = 0")
			for _, check := range []func(*testing.T, *ckom.Client){
				fnTestScalar("multi_array_exists", fn.Call[bool]("arrayExists", cksql.Raw("(x, y) -> x = y"), ascending, ints(9, 2, 8)), true),
				fnTestScalar("arrayFill", fn.Call[[]int64]("arrayFill", positive, fill), []int64{1, 1, 2, 2}),
				fnTestScalar("arrayReverseFill", fn.Call[[]int64]("arrayReverseFill", positive, fill), []int64{1, 2, 2, 0}),
				fnTestScalar("arraySplit", fn.Call[[][]int64]("arraySplit", atZero, split), [][]int64{{1}, {0, 2, 3}, {0, 4}}),
				fnTestScalar("arrayReverseSplit", fn.Call[[][]int64]("arrayReverseSplit", atZero, split), [][]int64{{1, 0}, {2, 3, 0}, {4}}),
				fnTestScalar("arrayFold", fn.Call[int64]("arrayFold", cksql.Raw("(acc, x, y) -> acc + x * y"),
					ascending, ints(10, 20, 30), n(0)), int64(140)),
				fnTestScalar("lambda_sum", fn.Call[int64]("arraySum", cksql.Raw("(x, y) -> x + y"), ints(1, 2), ints(3, 4)), int64(10)),
				fnTestScalar("lambda_max", fn.Call[int64]("arrayMax", cksql.Raw("x -> -x"), ascending), int64(-1)),
			} {
				check(t, client)
			}
		})
	})
}

func TestFunctionsArrayShapeAndConstructors(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ints := func(values ...int64) ckom.Expr[[]int64] { return ckom.Param(ckom.Array(ckom.Int64()), values) }
		text := func(values ...string) ckom.Expr[[]string] { return ckom.Param(ckom.Array(ckom.String()), values) }
		a, b := ints(1, 2), ints(2, 3)
		all := ints(1, 2, 3)
		tags := text("vip", "pro", "vip")
		type unaligned = ckom.Pair[cktype.Option[int64], cktype.Option[string]]

		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestScalar("arrayEnumerateDense", fn.Call[[]uint32]("arrayEnumerateDense", tags), []uint32{1, 2, 1}),
			fnTestScalar("arrayEnumerateUniq", fn.Call[[]uint32]("arrayEnumerateUniq", tags), []uint32{1, 1, 2}),
			fnTestScalar("arrayShingles", fn.Call[[][]string]("arrayShingles", text("a", "b", "c"), ckom.LiteralAny(2)),
				[][]string{{"a", "b"}, {"b", "c"}}),
			fnTestScalar("arrayZipUnaligned", fn.Call[[]unaligned]("arrayZipUnaligned", a, text("a")),
				[]unaligned{{V1: cktype.Some(int64(1)), V2: cktype.Some("a")}, {V1: cktype.Some(int64(2)), V2: cktype.Null[string]()}}),
			fnTestScalar("arrayPopBack", fn.Call[[]int64]("arrayPopBack", all), []int64{1, 2}),
			fnTestScalar("arrayPopFront", fn.Call[[]int64]("arrayPopFront", all), []int64{2, 3}),
			fnTestScalar("arrayPushBack", fn.Call[[]int64]("arrayPushBack", a, ckom.Param(ckom.Int64(), 3)), []int64{1, 2, 3}),
			fnTestScalar("arrayPushFront", fn.Call[[]int64]("arrayPushFront", b, ckom.Param(ckom.Int64(), 1)), []int64{1, 2, 3}),
			fnTestScalar("arrayWithConstant", fn.Call[[]string]("arrayWithConstant", ckom.LiteralAny(3), ckom.ParamAny("vip")),
				[]string{"vip", "vip", "vip"}),
			fnTestScalar("emptyArrayDate", fn.Call[[]cktype.Date]("emptyArrayDate"), []cktype.Date{}),
			fnTestScalar("emptyArrayDateTime", fn.Call[[]time.Time]("emptyArrayDateTime"), []time.Time{}),
			fnTestScalar("emptyArrayFloat32", fn.Call[[]float32]("emptyArrayFloat32"), []float32{}),
			fnTestScalar("emptyArrayFloat64", fn.Call[[]float64]("emptyArrayFloat64"), []float64{}),
			fnTestScalar("emptyArrayInt8", fn.Call[[]int8]("emptyArrayInt8"), []int8{}),
			fnTestScalar("emptyArrayInt16", fn.Call[[]int16]("emptyArrayInt16"), []int16{}),
			fnTestScalar("emptyArrayInt32", fn.Call[[]int32]("emptyArrayInt32"), []int32{}),
			fnTestScalar("emptyArrayInt64", fn.Call[[]int64]("emptyArrayInt64"), []int64{}),
			fnTestScalar("emptyArrayUInt8", fn.Call[[]uint8]("emptyArrayUInt8"), []uint8{}),
			fnTestScalar("emptyArrayUInt16", fn.Call[[]uint16]("emptyArrayUInt16"), []uint16{}),
			fnTestScalar("emptyArrayUInt32", fn.Call[[]uint32]("emptyArrayUInt32"), []uint32{}),
			fnTestScalar("emptyArrayUInt64", fn.Call[[]uint64]("emptyArrayUInt64"), []uint64{}),
		} {
			check(t, client)
		}
		for _, test := range []struct {
			name string
			want []int64
		}{
			{"arrayUnion", []int64{1, 2, 3}},
			{"arraySymmetricDifference", []int64{1, 3}},
		} {
			t.Run(test.name, func(t *testing.T) {
				got := fnTestGet(t, client, ckom.Select().Select1(fn.Call[[]int64](test.name, a, b)))
				slices.Sort(got)
				fnTestEqual(t, got, test.want)
			})
		}
	})
}

func TestFunctionsNumericAndOrderingArrays(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ints := func(values ...int64) ckom.Expr[[]int64] { return ckom.Param(ckom.Array(ckom.Int64()), values) }
		ascending := ints(1, 2, 3)
		shuffleSeed := ckom.Param(ckom.UInt64(), 42)
		two := ckom.Param(ckom.UInt8(), 2)
		unsorted := ints(5, 1, 3, 2)
		ranked := ckom.Param(ckom.Array(ckom.Array(ckom.Int64())), [][]int64{{1, 2}})
		arrayShuffled := fn.Call[[]int64]("arrayShuffle", ints(3, 1, 2), shuffleSeed)
		sample := fn.Call[[]int64]("arrayRandomSample", ints(1, 2, 3, 4), ckom.LiteralAny(2))
		partialShuffle := fn.Call[[]int64]("arrayPartialShuffle", ints(1, 2, 3, 4), two, shuffleSeed)
		one := ckom.LiteralAny(1)
		for _, check := range []func(*testing.T, *ckom.Client){
			fnTestScalar("arrayAvg", fn.Call[float64]("arrayAvg", ascending), 2.0),
			fnTestScalar("arraySum", fn.Call[int64]("arraySum", ascending), int64(6)),
			fnTestScalar("arrayProduct", fn.Call[float64]("arrayProduct", ints(1, 2, 3, 4)), 24.0),
			fnTestScalar("arrayMax", fn.Call[int64]("arrayMax", ints(1, 9, 3)), int64(9)),
			fnTestScalar("arrayMin", fn.Call[int64]("arrayMin", ints(1, 9, 3)), int64(1)),
			fnTestScalar("arrayDotProduct", fn.Call[int64]("arrayDotProduct", ints(1, 2), ints(3, 4)), int64(11)),
			fnTestScalar("arrayReduce", fn.Call[int64]("arrayReduce", ckom.LiteralAny("sum"), ascending), int64(6)),
			fnTestScalar("arrayLevenshteinDistance", fn.Call[uint64]("arrayLevenshteinDistance",
				ckom.Param(ckom.Array(ckom.String()), []string{"a", "b"}), ckom.Param(ckom.Array(ckom.String()), []string{"a", "c"})), uint64(1)),
			fnTestScalar("arrayROCAUC", fn.Call[float64]("arrayROCAUC",
				ckom.Param(ckom.Array(ckom.Float64()), []float64{0.1, 0.9}), ints(0, 1)), 1.0),
			fnTestScalar("arrayPartialSort", fn.ArraySlice(fn.Call[[]int64]("arrayPartialSort", two, unsorted), 1, 2), []int64{1, 2}),
			fnTestScalar("arrayPartialReverseSort", fn.ArraySlice(fn.Call[[]int64]("arrayPartialReverseSort", two, unsorted), 1, 2), []int64{5, 3}),
			fnTestScalar("arrayShuffle", fn.ArraySort(arrayShuffled), []int64{1, 2, 3}),
			fnTestScalar("arrayRandomSample", fn.Length(sample), uint64(2)),
			fnTestScalar("arrayEnumerateDenseRanked", fn.Call[[][]uint32]("arrayEnumerateDenseRanked", one, ranked, ckom.LiteralAny(2)),
				[][]uint32{{1, 2}}),
			fnTestScalar("arrayEnumerateUniqRanked", fn.Call[[][]uint32]("arrayEnumerateUniqRanked", one, ranked, ckom.LiteralAny(2)),
				[][]uint32{{1, 1}}),
			fnTestScalar("arrayPartialShuffle", fn.Length(partialShuffle), uint64(4)),
			fnTestScalar("arrayRotateRight", fn.Call[[]int64]("arrayRotateRight", ascending, one), []int64{3, 1, 2}),
			fnTestScalar("arrayShiftRight", fn.Call[[]int64]("arrayShiftRight", ascending, one, ckom.Param(ckom.Int64(), 0)), []int64{0, 1, 2}),
		} {
			check(t, client)
		}
		jaccard := fn.Call[float64]("arrayJaccardIndex", ints(1, 2), ints(2, 3))
		if got := fnTestGet(t, client, ckom.Select().Select1(jaccard)); !(math.Abs(got-1.0/3) < 1e-12) {
			t.Fatalf("arrayJaccardIndex = %v, want 1/3", got)
		}
	})
}

func TestFunctionsComparisonAndExtrema(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u := usersTable
		q := ckom.From(u.Table).Where(ckom.Lte(u.ID, 3))
		vip := ckom.Eq(u.Tier, "vip")
		tier := ckom.Param(ckom.String(), "vip")
		two := ckom.Param(ckom.Int64(), 2)
		needle := ckom.Param(ckom.String(), "AL")
		type comparisonRow struct {
			ID                 int32
			Tier, Label        string
			Greatest, Least    int64
			VipFlag            uint8
			NullIfVip          cktype.Option[string]
			Position, UTF8, At uint64
		}
		got := fnTestRows(t, client, q.OrderBy(ckom.Asc(u.ID)).ScanStructs[comparisonRow](
			ckom.As(u.ID, "ID"), ckom.As(u.Tier, "Tier"),
			ckom.As(fn.Call[int64]("greatest", u.ID, two), "Greatest"),
			ckom.As(fn.Call[int64]("least", u.ID, two), "Least"),
			ckom.As(fn.If(vip, ckom.Param(ckom.UInt8(), 1), ckom.Param(ckom.UInt8(), 0)), "VipFlag"),
			ckom.As(fn.MultiIf[string](vip, ckom.ParamAny("V"), ckom.Eq(u.Tier, "standard"), ckom.ParamAny("S"), ckom.ParamAny("T")), "Label"),
			ckom.As(fn.NullIf(u.Tier, tier), "NullIfVip"),
			ckom.As(fn.Call[uint64]("positionCaseInsensitive", u.Name, needle), "Position"),
			ckom.As(fn.Call[uint64]("positionCaseInsensitiveUTF8", u.Name, needle), "UTF8"),
			ckom.As(fn.Call[uint64]("positionCaseInsensitive", u.Name, needle, ckom.Param(ckom.UInt64(), 2)), "At"),
		))
		fnTestEqual(t, got, []comparisonRow{
			{ID: 1, Tier: "vip", Greatest: 2, Least: 1, VipFlag: 1, Label: "V", NullIfVip: cktype.Null[string](), Position: 1, UTF8: 1},
			{ID: 2, Tier: "trial", Greatest: 2, Least: 2, Label: "T", NullIfVip: cktype.Some("trial")},
			{ID: 3, Tier: "trial", Greatest: 3, Least: 2, Label: "T", NullIfVip: cktype.Some("trial")},
		})
		fnTestOne(t, client, q.Select2(fn.ArgMax(u.Name, u.ID), fn.ArgMin(u.Name, u.ID)),
			ckom.Row2[string, string]{V1: "charlie", V2: "alice"})
	})
}

func TestFunctionsArithmetic(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u := usersTable
		q := ckom.From(u.Table)
		two := ckom.LiteralAny(2)
		zero := ckom.LiteralAny(0)
		negated := fn.Call[int64]("negate", u.ID)
		t.Run("projected", func(t *testing.T) {
			type arithmeticRow struct {
				ID                                                     int32
				Plus, Minus, Times, IntDiv, Mod, Neg, DivZero, ModZero int64
				Half                                                   float64
				Abs                                                    uint64
			}
			got := fnTestRows(t, client, q.Where(ckom.Lte(u.ID, 3)).OrderBy(ckom.Asc(u.ID)).ScanStructs[arithmeticRow](
				ckom.As(u.ID, "ID"),
				ckom.As(fn.Call[int64]("plus", u.ID, ckom.LiteralAny(10)), "Plus"),
				ckom.As(fn.Call[int64]("minus", u.ID, ckom.LiteralAny(1)), "Minus"),
				ckom.As(fn.Call[int64]("multiply", u.ID, ckom.LiteralAny(3)), "Times"),
				ckom.As(fn.Call[float64]("divide", u.ID, two), "Half"),
				ckom.As(fn.Call[int64]("intDiv", u.ID, two), "IntDiv"),
				ckom.As(fn.Call[int64]("modulo", u.ID, two), "Mod"),
				ckom.As(negated, "Neg"),
				ckom.As(fn.Call[uint64]("abs", negated), "Abs"),
				ckom.As(fn.Call[int64]("intDivOrZero", u.ID, zero), "DivZero"),
				ckom.As(fn.Call[int64]("moduloOrZero", u.ID, zero), "ModZero"),
			))
			fnTestEqual(t, got, []arithmeticRow{
				{ID: 1, Plus: 11, Minus: 0, Times: 3, Half: 0.5, IntDiv: 0, Mod: 1, Neg: -1, Abs: 1},
				{ID: 2, Plus: 12, Minus: 1, Times: 6, Half: 1, IntDiv: 1, Mod: 0, Neg: -2, Abs: 2},
				{ID: 3, Plus: 13, Minus: 2, Times: 9, Half: 1.5, IntDiv: 1, Mod: 1, Neg: -3, Abs: 3},
			})
		})

		t.Run("timestamp_bucket", func(t *testing.T) {
			const anchor = 1767225600
			bucket := func(timestamp ckom.AnyExpr) ckom.Expr[int64] {
				seconds := ckom.LiteralAny(60)
				base := ckom.LiteralAny(anchor)
				offset := fn.Call[int64]("minus", timestamp, base)
				divided := fn.Call[int64]("intDiv", offset, seconds)
				return fn.Call[int64]("plus", fn.Call[int64]("multiply", divided, seconds), base)
			}
			unix := fn.ToUnixTimestamp(u.CreatedAt, "UTC")
			got := fnTestRows(t, client, q.Where(ckom.Lte(u.ID, 5)).OrderBy(ckom.Asc(u.ID)).
				Select3(u.ID, bucket(unix), bucket(fn.Call[int64]("toInt64", unix))))
			fnTestEqual(t, len(got), 5)
			for i, row := range got {
				fnTestEqual(t, row, ckom.Row3[int32, int64, int64]{V1: int32(i + 1), V2: anchor, V3: anchor})
			}
		})

		t.Run("query_clauses", func(t *testing.T) {
			even := fn.Call[int64]("modulo", u.ID, two)
			fnTestEqual(t, fnTestRows(t, client, q.Where(ckom.Eq(even, 0), ckom.Lte(u.ID, 6)).
				OrderBy(ckom.Asc(u.ID)).Select1(u.ID)), []int32{2, 4, 6})
			fnTestEqual(t, fnTestRows(t, client, q.Where(ckom.Lte(u.ID, 3)).
				OrderBy(ckom.Desc(negated)).Select1(u.ID)), []int32{1, 2, 3})

			bucket := fn.Call[int64]("intDiv", u.ID, two)
			got := fnTestRows(t, client, q.Where(ckom.Lte(u.ID, 6)).GroupBy(bucket).OrderBy(ckom.Asc(bucket)).
				Select2(ckom.As(bucket, "bucket"), fn.Count()))
			fnTestEqual(t, got, []ckom.Row2[int64, uint64]{{V1: 0, V2: 1}, {V1: 1, V2: 2}, {V1: 2, V2: 2}, {V1: 3, V2: 1}})
		})
	})
}

func TestFunctionsNumbers(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		source := ckom.NewTableFn("numbers", ckom.LiteralAny(5)).As("n")
		number := ckom.DerivedColByName(source, "number", ckom.UInt64())
		got := fnTestRows(t, client, ckom.FromTableFn(source).OrderBy(ckom.Asc(number)).Select1(number))
		fnTestEqual(t, got, []uint64{0, 1, 2, 3, 4})
	})
}
