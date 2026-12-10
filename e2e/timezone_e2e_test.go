//go:build e2e

package e2e_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestTimezoneDateTime64(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "tz_datetime64")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		utc := addColumn(b, "utc_at", ckom.DateTime64(3, "UTC"))
		shanghai := addColumn(b, "shanghai_at", ckom.DateTime64(3, "Asia/Shanghai"))
		newYork := addColumn(b, "ny_at", ckom.DateTime64(3, "America/New_York"))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		cases := []struct{ instant, display string }{
			{"2025-06-15T12:34:56.789Z", "2025-06-15 08:34:56.789"},
			{"2025-03-09T06:30:00.000Z", "2025-03-09 01:30:00.000"},
			{"2025-03-09T07:30:00.000Z", "2025-03-09 03:30:00.000"},
			{"2025-11-02T05:30:00.000Z", "2025-11-02 01:30:00.000"},
			{"2025-11-02T06:30:00.000Z", "2025-11-02 01:30:00.000"},
			{"1969-12-31T23:59:59.999Z", "1969-12-31 18:59:59.999"},
		}
		var input []map[string]any
		for i, tc := range cases {
			at := cktype.MustParseDateTime64(tc.instant, 3).Time()
			input = append(input, map[string]any{"id": uint32(i + 1), "utc_at": at, "shanghai_at": at, "ny_at": at})
		}
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, input, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		q := ckom.From(table).OrderBy(ckom.Asc(id))
		instants, err := q.Select4(id, utc, shanghai, newYork).All(ctx, client)
		sddlOK(t, err)
		if len(instants) != len(cases) {
			t.Fatalf("read %d instants, want %d", len(instants), len(cases))
		}
		for i, tc := range cases {
			row := instants[i]
			want := cktype.MustParseDateTime64(tc.instant, 3)
			if row.V1 != uint32(i+1) {
				t.Fatalf("instant row id = %d, want %d", row.V1, i+1)
			}
			for _, got := range []cktype.DateTime64{row.V2, row.V3, row.V4} {
				if got.Precision() != 3 || !got.Time().Equal(want.Time()) {
					t.Errorf("instant row %d = %v at precision %d, want %v at precision 3", i+1, got, got.Precision(), want)
				}
			}
			var utcMS, shanghaiMS, nyMS int64
			var utcDisplay, shanghaiDisplay, nyDisplay string
			query := cksql.Build(`SELECT toUnixTimestamp64Milli(utc_at), toUnixTimestamp64Milli(shanghai_at),
				toUnixTimestamp64Milli(ny_at), toString(utc_at), toString(shanghai_at), toString(ny_at)
				FROM `, ref, " WHERE ", ckom.Eq(id, uint32(i+1)))
			sddlOK(t, scanOne(ctx, client, query, &utcMS, &shanghaiMS, &nyMS, &utcDisplay, &shanghaiDisplay, &nyDisplay))
			if utcMS != want.Ticks() || shanghaiMS != want.Ticks() || nyMS != want.Ticks() || nyDisplay != tc.display {
				t.Errorf("row %d ticks = [%d %d %d], New York display = %q; want %d and %q", i+1, utcMS, shanghaiMS, nyMS, nyDisplay, want.Ticks(), tc.display)
			}
			if i == 0 && (utcDisplay != "2025-06-15 12:34:56.789" || shanghaiDisplay != "2025-06-15 20:34:56.789") {
				t.Errorf("UTC and Shanghai displays = %q and %q", utcDisplay, shanghaiDisplay)
			}
		}
	})
}

func TestTimezoneCalendarDates(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "tz_dates")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		d := addColumn(b, "d", ckom.Date())
		d32 := addColumn(b, "d32", ckom.Date32())
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		shanghai, err := time.LoadLocation("Asia/Shanghai")
		sddlOK(t, err)
		modern := time.Date(2026, 6, 15, 22, 0, 0, 0, time.UTC).In(shanghai)
		preEpoch := time.Date(1969, 12, 31, 23, 30, 0, 0, time.UTC).In(shanghai)
		date, err := cktype.DateFromTime(modern.UTC())
		sddlOK(t, err)
		modern32, err := cktype.Date32FromTime(modern.UTC())
		sddlOK(t, err)
		earlier32, err := cktype.Date32FromTime(preEpoch.UTC())
		sddlOK(t, err)
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, []map[string]any{
			{"id": 1, "d": date, "d32": modern32},
			{"id": 2, "d": cktype.MustParseDate("1970-01-01"), "d32": earlier32},
			{"id": 3, "d": "2024-01-02", "d32": "2024-01-02"},
		}, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, d, d32).All(ctx, client)
		sddlOK(t, err)
		want := []ckom.Row3[uint32, cktype.Date, cktype.Date32]{
			{V1: 1, V2: cktype.MustParseDate("2026-06-15"), V3: cktype.MustParseDate32("2026-06-15")},
			{V1: 2, V2: cktype.MustParseDate("1970-01-01"), V3: cktype.MustParseDate32("1969-12-31")},
			{V1: 3, V2: cktype.MustParseDate("2024-01-02"), V3: cktype.MustParseDate32("2024-01-02")},
		}
		if !slices.Equal(rows, want) {
			t.Fatalf("Date and Date32 = %+v, want %+v", rows, want)
		}
	})
}

func TestTimezoneClockDurations(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "tz_clock")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		clock := addColumn(b, "clock", ckom.Time())
		t3 := addColumn(b, "t3", ckom.Time64(3))
		t6 := addColumn(b, "t6", ckom.Time64(6))
		t9 := addColumn(b, "t9", ckom.Time64(9))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		instant := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
		widenedTime, err := ckom.DataTypeFromInfo[any](clock.TypeInfo())
		sddlOK(t, err)
		widenedTime64, err := ckom.DataTypeFromInfo[any](t3.TypeInfo())
		sddlOK(t, err)
		for _, col := range []ckom.WritableCol[any]{ckom.Column("clock", widenedTime), ckom.Column("t3", widenedTime64)} {
			err := ckom.Insert(table).Values(ckom.Value(id, 99), ckom.Value(col, any(instant))).Exec(ctx, client)
			got, ok := errors.AsType[*ckom.Error](err)
			if !ok || got.Kind != ckom.ErrorKindClientValidation || got.ExecutionState != ckom.ExecutionStateNotSent {
				t.Fatalf("insert time.Time into %s = %v, want pre-send validation", col.TypeInfo(), err)
			}
		}

		want := [][4]string{
			{"12:34:56", "12:34:56.789", "12:34:56.789012", "12:34:56.789012345"},
			{"-01:30:00", "-01:30:00.500", "-01:30:00.500000", "-01:30:00.500000000"},
			{"999:59:59", "999:59:59.999", "999:59:59.999999", "999:59:59.999999999"},
		}
		var input []map[string]any
		for i, row := range want {
			input = append(input, map[string]any{
				"id": uint32(i + 1), "clock": cktype.MustParseTime(row[0]), "t3": cktype.MustParseTime64(row[1], 3),
				"t6": cktype.MustParseTime64(row[2], 6), "t9": cktype.MustParseTime64(row[3], 9),
			})
		}
		sddlOK(t, ckom.InsertJSONEachRow(ctx, client, table, input, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select5(id, clock, t3, t6, t9).All(ctx, client)
		sddlOK(t, err)
		if len(rows) != len(want) {
			t.Fatalf("clock rows = %+v, want %d rows", rows, len(want))
		}
		for i, row := range rows {
			got := [4]string{row.V2.String(), row.V3.String(), row.V4.String(), row.V5.String()}
			if row.V1 != uint32(i+1) || got != want[i] ||
				row.V3.Precision() != 3 || row.V4.Precision() != 6 || row.V5.Precision() != 9 {
				t.Fatalf("clock row %d = %v, want %v", row.V1, got, want[i])
			}
		}

		if protocol == ckom.ProtocolHTTP {
			var wire string
			query := cksql.Build("SELECT t6 FROM ", ref, " WHERE id = 1")
			sddlOK(t, scanOne(ctx, client, query, &wire))
			expected := want[0][2]
			if !e2eCapabilities.BareTime64JSON {
				expected += "Z"
			}
			if wire != expected {
				t.Fatalf("Time64 JSON = %q, want %q", wire, expected)
			}
		}
	})
}

func TestTimezoneInstantParameters(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "tz_params")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		shanghai := ckom.DateTime64(3, "Asia/Shanghai")
		at := addColumn(b, "shanghai_at", shanghai)
		plain := addColumn(b, "plain_at", ckom.DateTime())
		history := addColumn(b, "history", ckom.Array(shanghai))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		moment := cktype.MustParseDateTime64("2026-06-15T00:00:00.123Z", 3)
		session := ckom.WithExecSettings(ckom.Settings{"session_timezone": "Asia/Shanghai"})
		writeSession := ckom.WithExecSettings(ckom.Settings{"session_timezone": "Asia/Shanghai", "async_insert": 0})
		sddlOK(t, ckom.Insert(table).Values(ckom.Value(id, 1), ckom.Value(at, moment),
			ckom.Value(plain, moment.Time()), ckom.Value(history, []cktype.DateTime64{moment})).Exec(ctx, client, writeSession))
		var atMS, historyMS int64
		var plainS uint32
		stored := cksql.Build("SELECT toUnixTimestamp64Milli(shanghai_at), toUnixTimestamp(plain_at), toUnixTimestamp64Milli(history[1]) FROM ", ref)
		sddlOK(t, scanOne(ctx, client, stored, &atMS, &plainS, &historyMS))
		if atMS != moment.Ticks() || int64(plainS) != moment.Time().Unix() || historyMS != moment.Ticks() {
			t.Fatalf("stored ticks = (%d, %d, %d), want (%d, %d, %d)",
				atMS, plainS, historyMS, moment.Ticks(), moment.Time().Unix(), moment.Ticks())
		}
		got, err := ckom.From(table).Where(ckom.Eq(at, moment), ckom.Eq(plain, moment.Time().Truncate(time.Second))).
			Select1(id).One(ctx, client, session)
		if err != nil || got != 1 {
			t.Fatalf("session-timezone comparison = %d (error: %v)", got, err)
		}

		utcParam := cksql.Param(shanghai, moment)
		arrayParam := cksql.Param(ckom.Array(shanghai), []cktype.DateTime64{moment})
		query := cksql.Build("SELECT toUnixTimestamp64Milli(", utcParam, "), toUnixTimestamp64Milli(", arrayParam, "[1])")
		rows, err := client.RawQueryFragment(ctx, query, session)
		sddlOK(t, err)
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("missing parameter row: %v", rows.Err())
		}
		sddlOK(t, rows.ScanRow(&atMS, &historyMS))
		if rows.Next() || atMS != moment.Ticks() || historyMS != moment.Ticks() {
			t.Fatalf("bound scalar and array ticks = %d, %d, want one row of %d", atMS, historyMS, moment.Ticks())
		}
		sddlOK(t, rows.Err())
	})
}

func TestTimezoneDateTimeMembership(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "tz_datetime_in")
		client = client.WithSettings(ckom.Settings{"allow_suspicious_low_cardinality_types": 1})
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		shanghai := ckom.DateTime("Asia/Shanghai")
		ts := addColumn(b, "ts", shanghai)
		nullable := addColumn(b, "tsn", ckom.Nullable(ckom.DateTime()))
		lc := addColumn(b, "lc", ckom.LowCardinality(ckom.DateTime()))
		smax := addColumn(b, "smax", ckom.SimpleAggregateFunction("max", shanghai))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		whole := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
		fraction := whole.Add(1999 * time.Millisecond)
		insert := ckom.Insert(table)
		for i, at := range []time.Time{whole, fraction} {
			insert = insert.Values(ckom.Value(id, uint32(i+1)), ckom.Value(ts, at), ckom.Value(nullable, cktype.Some(at)),
				ckom.Value(lc, at), ckom.Value(smax, at))
		}
		sddlOK(t, insert.Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		query := ckom.From(table).OrderBy(ckom.Asc(id))
		rows, err := query.Select5(id, ts, nullable, lc, smax).All(ctx, client)
		sddlOK(t, err)
		if len(rows) != 2 {
			t.Fatalf("datetime rows = %+v, want two", rows)
		}
		for i, row := range rows {
			want := whole.Add(time.Duration(i) * time.Second)
			n, present := row.V3.Get()
			if row.V1 != uint32(i+1) || !present || !n.Equal(want) || !row.V2.Equal(want) || !row.V4.Equal(want) || !row.V5.Equal(want) {
				t.Errorf("datetime row %d = %+v, want instant %v in all columns", i+1, row, want)
			}
		}

		for _, tc := range []struct {
			name string
			pred ckom.BoolExpr
			want uint32
		}{
			{"DateTime", ckom.In(ts, []time.Time{whole}), 1},
			{"Nullable", ckom.In(nullable, []cktype.Option[time.Time]{cktype.Some(whole)}), 1},
			{"LowCardinality", ckom.In(lc, []time.Time{whole}), 1},
			{"SimpleAggregateFunction", ckom.In(smax, []time.Time{whole}), 1},
			{"NOT IN", ckom.NotIn(ts, []time.Time{whole}), 2},
			{"equality", ckom.Eq(lc, whole), 1},
			{"fractional lower bound", ckom.Gte(ts, whole.Add(500*time.Millisecond)), 2},
		} {
			got, err := query.Where(tc.pred).Select1(id).One(ctx, client)
			if err != nil || got != tc.want {
				t.Errorf("%s matched %d, want %d (error: %v)", tc.name, got, tc.want, err)
			}
		}
		matched, err := query.Where(ckom.In(ts, []time.Time{fraction})).Select1(id).All(ctx, client)
		if e2eCapabilities.DateTimeINAllowsSubsecond {
			if err != nil || len(matched) != 0 {
				t.Fatalf("DateTime IN DateTime64 got (%v, %v), want ([], nil)", matched, err)
			}
		} else {
			sddlServerError(t, err, "TYPE_MISMATCH", 53)
		}
	})
}

func TestTimezoneMapKeys(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		precise := ckom.Map(ckom.DateTime64(3, "Asia/Shanghai"), ckom.String())
		whole := ckom.Map(ckom.DateTime("Asia/Shanghai"), ckom.String())
		at := cktype.MustParseDateTime64("2026-06-15T00:00:00.123Z", 3)
		preciseKey := cksql.Param(precise, []cktype.MapEntry[cktype.DateTime64, string]{{Key: at, Value: "x"}})
		wholeKey := cksql.Param(whole, []cktype.MapEntry[time.Time, string]{{Key: at.Time().Truncate(time.Second), Value: "x"}})
		query := cksql.Build(
			"SELECT map(toDateTime64('2026-06-15 08:00:00.123', 3, 'Asia/Shanghai'), 'x') = ", preciseKey,
			", map(toDateTime('2026-06-15 08:00:00', 'Asia/Shanghai'), 'x') = ", wholeKey,
		)
		var preciseHit, wholeHit uint8
		if err := scanOne(t.Context(), client, query, &preciseHit, &wholeHit); err != nil || preciseHit != 1 || wholeHit != 1 {
			t.Fatalf("datetime map comparisons = (%d, %d), want (1, 1) (error: %v)", preciseHit, wholeHit, err)
		}
	})
}
