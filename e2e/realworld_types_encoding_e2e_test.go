//go:build e2e

package e2e_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func rwTypesDatabase(t *testing.T, slug string) string {
	t.Helper()
	admin := newAdminClient(t, ckom.ProtocolHTTP)
	name := uniqueTempName("ckom_rw_" + slug)
	ident := cksql.Identifier(name)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", ident, " SYNC")); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	sddlOK(t, admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", ident)))
	return name
}

func rwTypesClient(t *testing.T, protocol ckom.Protocol, database string) *ckom.Client {
	t.Helper()
	return openClient(t, baseConfig(protocol, database), func(cfg *ckom.Config) {
		cfg.Settings["async_insert"] = 0
	})
}

type rwTypesMode struct {
	name     string
	protocol ckom.Protocol
	format   string
}

var rwTypesModes = [...]rwTypesMode{
	{"http_json", ckom.ProtocolHTTP, "JSON"},
	{"http_native", ckom.ProtocolHTTP, "Native"},
	{"native_tcp", ckom.ProtocolNative, "Native"},
}

func rwTypesForEachMode(t *testing.T, slug string, run func(*testing.T, *ckom.Client, rwTypesMode)) {
	t.Helper()
	for _, mode := range rwTypesModes {
		t.Run(mode.name, func(t *testing.T) {
			db := rwTypesDatabase(t, slug)
			run(t, rwTypesClient(t, mode.protocol, db), mode)
		})
	}
}

func rwTypesRejected(t *testing.T, err error, input string) {
	t.Helper()
	got, ok := errors.AsType[*ckom.Error](err)
	if !ok || got.Kind != ckom.ErrorKindClientValidation || got.ExecutionState != ckom.ExecutionStateNotSent {
		t.Fatalf("%s: want pre-send validation error, got %v", input, err)
	}
}

func TestRealWorld01_LowCardinalityNullableNullVsEmpty(t *testing.T) {
	db := rwTypesDatabase(t, "lc_nullable")
	ctx := t.Context()
	httpClient := rwTypesClient(t, ckom.ProtocolHTTP, db)
	nativeClient := rwTypesClient(t, ckom.ProtocolNative, db)

	b := ckom.NewTableBuilder("labels", ckom.NewMemory())
	id := addColumn(b, "id", ckom.UInt32())
	label := addColumn(b, "label", ckom.LowCardinality(ckom.Nullable(ckom.String())))
	table := b.Build()
	sddlOK(t, httpClient.CreateTable(ctx, table))

	pair := []cktype.Option[string]{cktype.Null[string](), cktype.Some("")}
	sddlOK(t, ckom.Insert(table).
		Values(ckom.Value(id, 1), ckom.Value(label, pair[0])).
		Values(ckom.Value(id, 2), ckom.Value(label, pair[1])).Exec(ctx, httpClient))

	batch, err := ckom.Batch(ctx, httpClient, table, id, label)
	sddlOK(t, err)
	defer batch.Abort(ctx)
	for i, value := range pair {
		sddlOK(t, batch.AppendRow(uint32(3+i), value))
	}
	sddlOK(t, batch.Send(ctx))

	typed, err := ckom.NewTypedBatch(ctx, nativeClient, table, id, label)
	sddlOK(t, err)
	defer typed.Abort(ctx)
	ids, err := ckom.BindBatchColumn(typed, id)
	sddlOK(t, err)
	labels, err := ckom.BindBatchColumn(typed, label)
	sddlOK(t, err)
	sddlOK(t, ids.AppendSlice([]uint32{5, 6}))
	sddlOK(t, labels.AppendSlice(pair))
	sddlOK(t, typed.Send(ctx))

	sqlDB := sqlcp_openDB(t, httpClient)
	for i, value := range []sql.NullString{{}, {Valid: true}} {
		_, err := sqlDB.ExecContext(ctx, "INSERT INTO labels (id, label) SELECT ?, CAST(? AS Nullable(String))", uint32(7+i), value)
		sddlOK(t, err)
	}

	for _, mode := range rwTypesModes {
		t.Run(mode.name, func(t *testing.T) {
			client := httpClient
			if mode.protocol == ckom.ProtocolNative {
				client = nativeClient
			}
			rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select2(id, label).
				All(t.Context(), client, ckom.WithExecFormat(mode.format))
			sddlOK(t, err)
			if len(rows) != 8 {
				t.Fatalf("read %d rows, want 8", len(rows))
			}
			for i, row := range rows {
				if row.V1 != uint32(i+1) || row.V2 != pair[i%2] {
					t.Errorf("row %d = %+v, want id=%d label=%v", i, row, i+1, pair[i%2])
				}
			}

			sqlDB, err := sqlcompat.OpenDB(client, sqlcompat.WithExecOptions(ckom.WithExecFormat(mode.format)))
			sddlOK(t, err)
			defer sqlDB.Close()
			sqlRows, err := sqlDB.QueryContext(t.Context(), "SELECT id, label FROM labels ORDER BY id")
			sddlOK(t, err)
			defer sqlRows.Close()
			for i := range 8 {
				if !sqlRows.Next() {
					t.Fatalf("missing sqlcompat row %d: %v", i+1, sqlRows.Err())
				}
				var gotID int64
				var got sql.NullString
				sddlOK(t, sqlRows.Scan(&gotID, &got))
				if gotID != int64(i+1) || got != (sql.NullString{Valid: i%2 == 1}) {
					t.Errorf("sqlcompat row %d = (%d, %+v)", i+1, gotID, got)
				}
			}
			if sqlRows.Next() {
				t.Error("unexpected extra sqlcompat row")
			}
			sddlOK(t, sqlRows.Err())
		})
	}
}

func TestRealWorld02_LowCardinalityMultiBlockDictionaryReset(t *testing.T) {
	db := rwTypesDatabase(t, "lc_blocks")
	client := rwTypesClient(t, ckom.ProtocolNative, db)
	ctx := t.Context()
	b := ckom.NewTableBuilder("dictionary_keys", ckom.NewMergeTree())
	id := addColumn(b, "id", ckom.UInt32())
	key := addColumn(b, "key", ckom.LowCardinality(ckom.String()))
	table := b.Build(ckom.TableOptions{
		OrderBy:  []ckom.AnyExpr{id},
		Settings: []ckom.Setting{ckom.SettingKV("index_granularity", 256)},
	})
	sddlOK(t, client.CreateTable(ctx, table))

	batch, err := ckom.Batch(ctx, client, table, id, key)
	sddlOK(t, err)
	defer batch.Abort(ctx)

	const distinct = 8_501
	want := make([]string, distinct, distinct+6)
	for i := range want {
		want[i] = "key-" + strconv.Itoa(i)
		sddlOK(t, batch.AppendRow(uint32(i), want[i]))
	}
	sddlOK(t, batch.Flush(ctx))

	rwTypesRejected(t, batch.AppendRow(uint32(distinct), []int{1, 2}), "LowCardinality(String) with a slice of ints")
	if batch.Rows() != 0 {
		t.Fatalf("invalid append left %d buffered rows", batch.Rows())
	}
	tail := []string{"", "日本語", "🌊", want[0], want[distinct-1], ""}
	for i, value := range tail {
		sddlOK(t, batch.AppendRow(uint32(distinct+i), []byte(value)))
	}
	sddlOK(t, batch.Send(ctx))
	want = append(want, tail...)

	blockSize := ckom.TypedFuncExpr[uint64]("blockSize", ckom.UInt64().TypeInfo())
	rows, err := ckom.From(table).Select3(id, key, blockSize).All(ctx, client,
		ckom.WithExecSettings(ckom.Settings{"max_block_size": 1024, "max_threads": 1, "low_cardinality_allow_in_native_format": 1}))
	sddlOK(t, err)
	if len(rows) != len(want) {
		t.Fatalf("read %d rows, want %d", len(rows), len(want))
	}
	seen := make([]bool, len(want))
	for _, row := range rows {
		if int(row.V1) >= len(want) || seen[row.V1] {
			t.Fatalf("unexpected or duplicate id %d", row.V1)
		}
		seen[row.V1] = true
		if row.V2 != want[row.V1] {
			t.Errorf("key %d = %q, want %q", row.V1, row.V2, want[row.V1])
		}
		if row.V3 == 0 || row.V3 >= uint64(len(want)) {
			t.Fatalf("blockSize() = %d with %d total rows, want multiple blocks", row.V3, len(want))
		}
	}
}

func TestRealWorld03_FixedStringPaddingBinaryAndBounds(t *testing.T) {
	rwTypesForEachMode(t, "fixed", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("fixed_values", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		value := addColumn(b, "value", ckom.FixedString(16))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		samples := []string{"", "abc", "a\x00b", "\x00\x01é\t\n\r\x7f'\\012345",
			"\x00\xff\xfe\x80\x040123456789!"}
		insert := ckom.Insert(table)
		for i, sample := range samples {
			insert = insert.Values(ckom.Value(id, uint8(i+1)), ckom.Value(value, sample))
		}
		sddlOK(t, insert.Exec(ctx, client))
		rwTypesRejected(t, ckom.Insert(table).Values(
			ckom.Value(id, 99), ckom.Value(value, strings.Repeat("é", 8)+"!")).Exec(ctx, client), "17-byte FixedString")

		q := ckom.From(table).OrderBy(ckom.Asc(id))
		asHex := ckom.TypedFuncExpr[string]("hex", ckom.String().TypeInfo(), value)
		hexRows, err := q.Select2(id, asHex).All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		if len(hexRows) != len(samples) {
			t.Fatalf("read %d rows, want %d", len(hexRows), len(samples))
		}
		for i, row := range hexRows {
			want := samples[i] + strings.Repeat("\x00", 16-len(samples[i]))
			if row.V1 != uint8(i+1) || row.V2 != strings.ToUpper(hex.EncodeToString([]byte(want))) {
				t.Errorf("row %d hex = %+v, want bytes %x", i+1, row, want)
			}
		}
		// FORMAT JSON validates UTF-8. The hex projection above covers invalid UTF-8 bytes on that wire.
		if mode.format == "JSON" {
			samples = samples[:len(samples)-1]
			q = q.Where(ckom.Lte(id, uint8(len(samples))))
		}
		values, err := q.Select1(value).All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		if len(values) != len(samples) {
			t.Fatalf("read %d FixedString values, want %d", len(values), len(samples))
		}
		for i, got := range values {
			want := samples[i] + strings.Repeat("\x00", 16-len(samples[i]))
			if got != want {
				t.Errorf("FixedString row %d = %x, want %x", i+1, got, want)
			}
		}
	})
}

func TestRealWorld04_UUIDByteOrderParity(t *testing.T) {
	db := rwTypesDatabase(t, "uuid")
	httpClient := rwTypesClient(t, ckom.ProtocolHTTP, db)
	ctx := t.Context()
	b := ckom.NewTableBuilder("uuid_values", ckom.NewMemory())
	id := addColumn(b, "id", ckom.UInt8())
	value := addColumn(b, "value", ckom.UUID())
	optional := addColumn(b, "optional", ckom.Nullable(ckom.UUID()))
	table := b.Build()
	sddlOK(t, httpClient.CreateTable(ctx, table))

	const fixture = "00112233-4455-4677-8899-aabbccddeeff"
	wantFixed := cktype.MustParseUUID(fixture)
	wantBytes := [16]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x46, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	sddlOK(t, httpClient.ExecFragment(ctx, cksql.Build("INSERT INTO ", table, " SELECT 1, toUUID(", cksql.Param(ckom.String(), fixture), "), NULL")))
	sddlOK(t, httpClient.ExecFragment(ctx, cksql.Build("INSERT INTO ", table, " SELECT 2, generateUUIDv4(), generateUUIDv4()")))
	sddlOK(t, ckom.Insert(table).Values(ckom.Value(id, 3), ckom.Value(value, wantFixed),
		ckom.Value(optional, cktype.Some(wantFixed))).Exec(ctx, httpClient))

	asText := func(x ckom.AnyExpr) ckom.Expr[string] {
		return ckom.TypedFuncExpr[string]("toString", ckom.String().TypeInfo(), x)
	}
	optionalText := ckom.TypedFuncExpr[cktype.Option[string]]("toString", ckom.Nullable(ckom.String()).TypeInfo(), optional)
	q := ckom.From(table).OrderBy(ckom.Asc(id))
	texts, err := q.Select3(id, asText(value), optionalText).All(ctx, httpClient)
	sddlOK(t, err)
	if len(texts) != 3 || texts[0].V2 != fixture || !texts[0].V3.IsNull() ||
		texts[2].V2 != fixture || texts[2].V3 != cktype.Some(fixture) {
		t.Fatalf("server UUID text = %+v", texts)
	}
	generatedOptional, present := texts[1].V3.Get()
	if !present {
		t.Fatal("generated Nullable(UUID) was NULL")
	}
	generated := cktype.MustParseUUID(texts[1].V2)
	generatedNullable := cktype.MustParseUUID(generatedOptional)
	for _, value := range []cktype.UUID{generated, generatedNullable} {
		bytes := value.Bytes()
		if bytes[6]>>4 != 4 || bytes[8]>>6 != 2 {
			t.Errorf("server-generated UUID %s lacks the version 4 or RFC variant bits", value)
		}
	}
	wantUUID := []cktype.UUID{wantFixed, generated, wantFixed}
	wantNullable := []cktype.Option[cktype.UUID]{cktype.Null[cktype.UUID](),
		cktype.Some(generatedNullable), cktype.Some(wantFixed)}

	for _, mode := range rwTypesModes {
		t.Run(mode.name, func(t *testing.T) {
			client := rwTypesClient(t, mode.protocol, db)
			rows, err := q.Select3(id, value, optional).All(t.Context(), client, ckom.WithExecFormat(mode.format))
			sddlOK(t, err)
			if len(rows) != len(texts) {
				t.Fatalf("read %d UUID rows, want %d", len(rows), len(texts))
			}
			for i, row := range rows {
				if row.V1 != uint8(i+1) || row.V2.Bytes() != wantUUID[i].Bytes() ||
					row.V2.String() != texts[i].V2 || row.V3 != wantNullable[i] {
					t.Errorf("UUID row %d = %+v, want %s and %v", i+1, row, wantUUID[i], wantNullable[i])
				}
				if actual, ok := row.V3.Get(); ok && texts[i].V3 != cktype.Some(actual.String()) {
					t.Errorf("nullable UUID row %d = %s, server text = %v", i+1, actual, texts[i].V3)
				}
			}
			if rows[0].V2.Bytes() != wantBytes || rows[2].V2.Bytes() != wantBytes {
				t.Errorf("fixed UUID bytes = %x and %x, want %x", rows[0].V2.Bytes(), rows[2].V2.Bytes(), wantBytes)
			}
		})
	}
}

func TestRealWorld05_DateAndDate32ParamAndBounds(t *testing.T) {
	rwTypesForEachMode(t, "dates", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("calendar", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		day := addColumn(b, "day", ckom.Nullable(ckom.Date()))
		day32 := addColumn(b, "day32", ckom.Date32())
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		dates := []string{"1900-01-01", "1969-12-31", "1970-01-01", "2106-02-07", "2149-06-06", "2299-12-31"}
		wantDays := make([]cktype.Option[cktype.Date], len(dates))
		insert := ckom.Insert(table)
		for i, date := range dates {
			wantDays[i] = cktype.Null[cktype.Date]()
			if date >= "1970-01-01" && date <= "2149-06-06" {
				wantDays[i] = cktype.Some(cktype.MustParseDate(date))
			} else if _, err := cktype.ParseDate(date); err == nil {
				t.Errorf("Date accepted out-of-range %s", date)
			}
			insert = insert.Values(ckom.Value(id, uint8(i+1)), ckom.Value(day, wantDays[i]),
				ckom.Value(day32, cktype.MustParseDate32(date)))
		}
		sddlOK(t, insert.Exec(ctx, client))
		for _, date := range []string{"1899-12-31", "2300-01-01"} {
			if _, err := cktype.ParseDate32(date); err == nil {
				t.Errorf("portable Date32 accepted out-of-range %s", date)
			}
		}
		for i, date := range dates {
			param := cktype.MustParseDate32(date)
			rows, err := client.QueryRaw(ctx, "SELECT id, day, day32, {p:Date32} AS bound FROM calendar WHERE day32 = {p:Date32}",
				ckom.WithTypedExecParam("p", ckom.Date32().TypeInfo(), param), ckom.WithExecFormat(mode.format))
			sddlOK(t, err)
			if !rows.Next() {
				rows.Close()
				t.Fatalf("no row for Date32 parameter %s: %v", date, rows.Err())
			}
			var gotID uint8
			var gotDay cktype.Option[cktype.Date]
			var stored, bound cktype.Date32
			err = rows.ScanRow(&gotID, &gotDay, &stored, &bound)
			extra := rows.Next()
			sddlOK(t, rows.Close())
			sddlOK(t, err)
			sddlOK(t, rows.Err())
			if extra || gotID != uint8(i+1) || gotDay != wantDays[i] ||
				stored != param || bound != param || stored.String() != date || bound.String() != date {
				t.Errorf("Date32 parameter %s = (%d, %v, %s, %s), extra row=%t", date, gotID, gotDay, stored, bound, extra)
			}
		}
	})
}

func TestRealWorld06_DateTime64PrecisionAndTimezoneDST(t *testing.T) {
	rwTypesForEachMode(t, "dst", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		const zone = "America/New_York"
		b := ckom.NewTableBuilder("instants", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		columns := [...]ckom.WritableCol[cktype.DateTime64]{
			addColumn(b, "p0", ckom.DateTime64(0, zone)),
			addColumn(b, "p3", ckom.DateTime64(3, zone)),
			addColumn(b, "p6", ckom.DateTime64(6, zone)),
			addColumn(b, "p9", ckom.DateTime64(9, zone)),
		}
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		cases := []struct{ utc, local string }{
			{"2025-03-09T06:59:59.123456789Z", "2025-03-09 01:59:59.123456789"},
			{"2025-03-09T07:00:00.123456789Z", "2025-03-09 03:00:00.123456789"},
			{"2025-11-02T05:30:00.123456789Z", "2025-11-02 01:30:00.123456789"},
			{"2025-11-02T06:30:00.123456789Z", "2025-11-02 01:30:00.123456789"},
			{"1969-12-31T23:59:59.876543211Z", "1969-12-31 18:59:59.876543211"},
		}
		precisions := [...]uint8{0, 3, 6, 9}
		units := [...]time.Duration{time.Second, time.Millisecond, time.Microsecond, time.Nanosecond}
		instants := make([]time.Time, len(cases))
		insert := ckom.Insert(table)
		for i, tc := range cases {
			at, err := time.Parse(time.RFC3339Nano, tc.utc)
			sddlOK(t, err)
			instants[i] = at
			row := []ckom.Assignment{ckom.Value(id, uint8(i+1))}
			for j, col := range columns {
				value, err := cktype.NewDateTime64(at, precisions[j])
				sddlOK(t, err)
				row = append(row, ckom.Value(col, value))
			}
			insert = insert.Values(row...)
		}
		sddlOK(t, insert.Exec(ctx, client))

		query := ckom.From(table).OrderBy(ckom.Asc(id))
		rows, err := query.Select5(id, columns[0], columns[1], columns[2], columns[3]).
			All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		if len(rows) != len(cases) {
			t.Fatalf("read %d instants, want %d", len(rows), len(cases))
		}
		for i, row := range rows {
			if row.V1 != uint8(i+1) {
				t.Errorf("row %d id = %d", i+1, row.V1)
			}
			for j, got := range [...]cktype.DateTime64{row.V2, row.V3, row.V4, row.V5} {
				want := instants[i].Truncate(units[j])
				if got.Precision() != precisions[j] || !got.Time().Equal(want) {
					t.Errorf("row %d precision %d = %s (%d ticks), want %s", i+1, precisions[j], got, got.Ticks(), want)
				}
			}
			var displayed string
			sddlOK(t, scanOne(ctx, client, cksql.Build("SELECT toString(p9) FROM ", table, " WHERE ", ckom.Eq(id, uint8(i+1))), &displayed))
			if displayed != cases[i].local {
				t.Errorf("row %d New York time = %q, want %q", i+1, displayed, cases[i].local)
			}
		}
	})
}

func TestRealWorld07_ExtremeDecimalsAndWideInts(t *testing.T) {
	rwTypesForEachMode(t, "wide_numbers", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("exact_numbers", ckom.NewMemory())
		decimals := [...]ckom.WritableCol[cktype.Decimal]{
			addColumn(b, "d9", ckom.Decimal(9, 4)),
			addColumn(b, "d18", ckom.Decimal(18, 6)),
			addColumn(b, "d38", ckom.Decimal(38, 12)),
			addColumn(b, "d76", ckom.Decimal(76, 18)),
		}
		s128 := addColumn(b, "signed128", ckom.Int128())
		u128 := addColumn(b, "unsigned128", ckom.UInt128())
		s256 := addColumn(b, "signed256", ckom.Int256())
		u256 := addColumn(b, "unsigned256", ckom.UInt256())
		u64 := addColumn(b, "unsigned64", ckom.UInt64())
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		const (
			min128 = "-170141183460469231731687303715884105728"
			max128 = "340282366920938463463374607431768211455"
			min256 = "-57896044618658097711785492504343953926634992332820282019728792003956564819968"
			max256 = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
		)
		want := [...]string{"-99999.9990", "999999999999.123450",
			"-" + strings.Repeat("9", 26) + ".987654321230",
			strings.Repeat("9", 58) + ".123456789012345670"}
		minInt128, maxUInt128 := cktype.MustParseInt128(min128), cktype.MustParseUInt128(max128)
		minInt256, maxUInt256 := cktype.MustParseInt256(min256), cktype.MustParseUInt256(max256)
		assignments := []ckom.Assignment{ckom.Value(s128, minInt128), ckom.Value(u128, maxUInt128),
			ckom.Value(s256, minInt256), ckom.Value(u256, maxUInt256), ckom.Value(u64, math.MaxUint64)}
		for i, col := range decimals {
			assignments = append(assignments, ckom.Value(col, cktype.MustParseDecimal(want[i])))
		}
		sddlOK(t, ckom.Insert(table).Values(assignments...).Exec(ctx, client))

		q := ckom.From(table)
		format := ckom.WithExecFormat(mode.format)
		numbers, err := q.Select5(s128, u128, s256, u256, u64).One(ctx, client, format)
		sddlOK(t, err)
		if numbers.V1 != minInt128 || numbers.V2 != maxUInt128 || numbers.V3 != minInt256 ||
			numbers.V4 != maxUInt256 || numbers.V5 != math.MaxUint64 {
			t.Errorf("wide integers = %+v", numbers)
		}
		ints := [...]string{numbers.V1.String(), numbers.V2.String(), numbers.V3.String(),
			numbers.V4.String(), strconv.FormatUint(numbers.V5, 10)}
		if expected := [...]string{min128, max128, min256, max256, "18446744073709551615"}; ints != expected {
			t.Errorf("wide integer texts = %v, want %v", ints, expected)
		}
		row, err := q.Select4(decimals[0], decimals[1], decimals[2], decimals[3]).One(ctx, client, format)
		sddlOK(t, err)
		scales := [...]int32{4, 6, 12, 18}
		for i, got := range [...]cktype.Decimal{row.V1, row.V2, row.V3, row.V4} {
			if got.String() != want[i] || got.Scale() != scales[i] {
				t.Errorf("%s = %s at scale %d, want %s at scale %d", decimals[i].Name(), got, got.Scale(), want[i], scales[i])
			}
		}
	})
}

func TestRealWorld08_EnumNegativeSparseAndSpecialLabels(t *testing.T) {
	rwTypesForEachMode(t, "enums", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		enum8 := []ckom.EnumMember{
			{Label: "can't start", Value: -128},
			{Label: "retry, later = maybe?", Value: -7},
			{Label: `ok ("now")`, Value: 127},
		}
		enum16 := []ckom.EnumMember{
			{Label: `worker\queue's oldest`, Value: -32768},
			{Label: "hold [warm]; ⏸", Value: -500},
			{Label: "released: ready!", Value: 32767},
		}
		b := ckom.NewTableBuilder("enum_values", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		state := addColumn(b, "state", ckom.Enum8(enum8...))
		stage := addColumn(b, "stage", ckom.Enum16(enum16...))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		insert := ckom.Insert(table)
		for i := range enum8 {
			insert = insert.Values(ckom.Value(id, uint8(i+1)), ckom.Value(state, enum8[i].Label), ckom.Value(stage, enum16[i].Label))
		}
		sddlOK(t, insert.Exec(ctx, client))
		base := ckom.Insert(table)
		rwTypesRejected(t, base.Values(ckom.Value(id, 98), ckom.Value(state, "unknown"),
			ckom.Value(stage, enum16[0].Label)).Exec(ctx, client), "unknown Enum8 label")
		rwTypesRejected(t, base.Values(ckom.Value(id, 99), ckom.Value(state, enum8[0].Label),
			ckom.Value(stage, "unknown")).Exec(ctx, client), "unknown Enum16 label")

		stateCode := cksql.Expr(cksql.Format("CAST(? AS Int8)", state), ckom.Int8())
		stageCode := cksql.Expr(cksql.Format("CAST(? AS Int16)", stage), ckom.Int16())
		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select5(id, state, stage, stateCode, stageCode).
			All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		if len(rows) != len(enum8) {
			t.Fatalf("read %d enum rows, want %d", len(rows), len(enum8))
		}
		for i, row := range rows {
			if row.V1 != uint8(i+1) || row.V2 != enum8[i].Label || row.V3 != enum16[i].Label ||
				int(row.V4) != enum8[i].Value || int(row.V5) != enum16[i].Value {
				t.Errorf("enum row %d = %+v, want %+v and %+v", i+1, row, enum8[i], enum16[i])
			}
		}
	})
}

func TestRealWorld09_DeepNestedArraysMapsTuples(t *testing.T) {
	rwTypesForEachMode(t, "nested", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("nested_values", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		matrix := addColumn(b, "matrix", ckom.Array(ckom.Array(ckom.Nullable(ckom.String()))))
		tuple := ckom.Tuple2(ckom.Int64(), ckom.Nullable(ckom.Decimal(18, 4)))
		groups := addColumn(b, "groups", ckom.Map(ckom.LowCardinality(ckom.String()), ckom.Array(tuple)))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		type amount = ckom.Pair[int64, cktype.Option[cktype.Decimal]]
		type group = cktype.MapEntry[string, []amount]
		cases := []struct {
			matrix [][]cktype.Option[string]
			groups []group
		}{
			{[][]cktype.Option[string]{}, []group{}},
			{
				[][]cktype.Option[string]{{}, {cktype.Null[string](), cktype.Some(""), cktype.Some("雪🌨")}, {}},
				[]group{
					{Key: "empty"},
					{Key: "雪🌨", Value: []amount{
						{V1: math.MinInt64, V2: cktype.Null[cktype.Decimal]()},
						{V1: 9_007_199_254_740_993, V2: cktype.Some(cktype.MustParseDecimal("-12345678901234.5000"))},
						{V1: 0, V2: cktype.Some(cktype.MustParseDecimal("0.0000"))},
					}},
					{Key: "", Value: []amount{}},
				},
			},
			{[][]cktype.Option[string]{{cktype.Null[string]()}}, []group{{Key: "", Value: []amount{{V1: -1, V2: cktype.Null[cktype.Decimal]()}}}}},
		}
		insert := ckom.Insert(table)
		for i, tc := range cases {
			insert = insert.Values(ckom.Value(id, uint8(i+1)), ckom.Value(matrix, tc.matrix), ckom.Value(groups, tc.groups))
		}
		sddlOK(t, insert.Exec(ctx, client))
		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, matrix, groups).All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		if len(rows) != len(cases) {
			t.Fatalf("read %d nested rows, want %d", len(rows), len(cases))
		}
		sameAmount := func(a, b amount) bool {
			if a.V1 != b.V1 || a.V2.State() != b.V2.State() {
				return false
			}
			if d, ok := a.V2.Get(); ok {
				want, _ := b.V2.Get()
				return d.Scale() == want.Scale() && d.Equal(want)
			}
			return a.V2.IsNull()
		}
		for i, row := range rows {
			want := cases[i]
			if row.V1 != uint8(i+1) || !slices.EqualFunc(row.V2, want.matrix, slices.Equal[[]cktype.Option[string]]) {
				t.Errorf("row %d matrix = %v, want %v", i+1, row.V2, want.matrix)
			}
			if !slices.EqualFunc(row.V3, want.groups, func(a, b group) bool {
				return a.Key == b.Key && slices.EqualFunc(a.Value, b.Value, sameAmount)
			}) {
				t.Errorf("row %d groups = %v, want %v", i+1, row.V3, want.groups)
			}
		}
	})
}

func TestRealWorld10_SemiStructuredJSONDynamicVariantDrift(t *testing.T) {
	rwTypesForEachMode(t, "drift", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("events", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		doc := addColumn(b, "doc", ckom.JSON(ckom.JSONHintPath("event_id", ckom.UInt64())))
		dynamic := addColumn(b, "dyn", ckom.Dynamic())
		variant := addColumn(b, "choice", ckom.Variant(ckom.String(), ckom.Int64(), ckom.Array(ckom.String())))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		cases := []struct {
			document, eventID, tag string
			payload                any
		}{
			{`{"event_id":18446744073709551615,"value":"online","nested":{"label":"雪"}}`, "18446744073709551615", "String", "online"},
			{`{"event_id":9007199254740993,"value":-9007199254740993}`, "9007199254740993", "Int64", int64(-9_007_199_254_740_993)},
			{`{"event_id":3,"value":["","🌊"]}`, "3", "Array(String)", []string{"", "🌊"}},
			{`{"event_id":4,"value":null}`, "4", "", nil},
			{`{"event_id":5}`, "5", "", nil},
		}
		batch, err := ckom.Batch(ctx, client, table, id, doc, dynamic, variant)
		sddlOK(t, err)
		defer batch.Abort(ctx)
		for i, tc := range cases {
			dyn, choice := cktype.NullDynamic(), cktype.NullVariant()
			if tc.payload != nil {
				dyn, err = cktype.NewDynamic(tc.tag, tc.payload)
				sddlOK(t, err)
				choice, err = cktype.NewVariant(tc.tag, tc.payload)
				sddlOK(t, err)
			}
			sddlOK(t, batch.AppendRow(uint8(i+1), cktype.MustParseJSONDoc([]byte(tc.document)), dyn, choice))
		}
		sddlOK(t, batch.Send(ctx))

		opts := []ckom.ExecOption{ckom.WithExecFormat(mode.format)}
		const flattened = "output_format_native_use_flattened_dynamic_and_json_serialization"
		if _, ok := e2eCapabilities.DefaultSettings[flattened]; ok && mode.format == "Native" {
			opts = append(opts, ckom.WithExecSettings(ckom.Settings{flattened: 1}))
		}
		rows, err := client.QueryRaw(ctx, `SELECT id, doc, dynamicType(dyn) AS dyn_type, toString(variantType(choice)) AS choice_type,
			dyn, choice FROM events ORDER BY id`, opts...)
		sddlOK(t, err)
		defer rows.Close()
		for i, tc := range cases {
			if !rows.Next() {
				t.Fatalf("missing event %d: %v", i+1, rows.Err())
			}
			var gotID uint8
			var document cktype.JSONDoc
			var dynType, choiceType string
			var gotDyn, gotChoice any
			if mode.format == "Native" {
				var dyn cktype.Dynamic
				var choice cktype.Variant
				sddlOK(t, rows.ScanRow(&gotID, &document, &dynType, &choiceType, &dyn, &choice))
				if dyn.Type() != tc.tag || choice.Type() != tc.tag {
					t.Errorf("row %d Native tags = (%q, %q), want %q", i+1, dyn.Type(), choice.Type(), tc.tag)
				}
				gotDyn, gotChoice = dyn.Value(), choice.Value()
			} else {
				// ClickHouse FORMAT JSON emits plain values. Its accompanying type functions supply the tags.
				destType := reflect.TypeFor[any]()
				if tc.payload != nil {
					destType = reflect.TypeOf(tc.payload)
				}
				dyn, choice := reflect.New(destType), reflect.New(destType)
				sddlOK(t, rows.ScanRow(&gotID, &document, &dynType, &choiceType, dyn.Interface(), choice.Interface()))
				gotDyn, gotChoice = dyn.Elem().Interface(), choice.Elem().Interface()
			}
			if gotID != uint8(i+1) {
				t.Errorf("event row %d has id %d", i+1, gotID)
			}
			wantTag := tc.tag
			if wantTag == "" {
				wantTag = "None"
			}
			if dynType != wantTag || choiceType != wantTag {
				t.Errorf("row %d server tags = (%q, %q), want %q", i+1, dynType, choiceType, wantTag)
			}
			wantJSON, err := json.Marshal(tc.payload)
			sddlOK(t, err)
			for j, value := range []any{gotDyn, gotChoice} {
				gotJSON, err := json.Marshal(value)
				sddlOK(t, err)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("row %d %s payload = %s, want %s", i+1, []string{"Dynamic", "Variant"}[j], gotJSON, wantJSON)
				}
			}
			srJSONNumberPath(t, document, tc.eventID, "event_id")
			path, found, err := document.Path("value")
			sddlOK(t, err)
			switch tc.payload.(type) {
			case nil:
				if found {
					t.Errorf("row %d JSON null or missing value path survived as %s", i+1, path)
				}
			case int64:
				srJSONNumberPath(t, document, string(wantJSON), "value")
			default:
				if found {
					sddlOK(t, path.Canonicalize())
				}
				if !found || string(path) != string(wantJSON) {
					t.Errorf("row %d JSON value = %s (found=%t), want %s", i+1, path, found, wantJSON)
				}
			}
			nested, found, err := document.Path("nested", "label")
			sddlOK(t, err)
			if found != (i == 0) || (found && string(nested) != `"雪"`) {
				t.Errorf("row %d nested label = %s (found=%t)", i+1, nested, found)
			}
		}
		if rows.Next() {
			t.Error("unexpected extra semi-structured row")
		}
		sddlOK(t, rows.Err())
	})
}

func TestRealWorld11_IEEE754FloatSpecialsBFloat16AndIPs(t *testing.T) {
	rwTypesForEachMode(t, "float_ip", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("samples", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		f32 := addColumn(b, "f32", ckom.Float32())
		f64 := addColumn(b, "f64", ckom.Float64())
		bf := addColumn(b, "bf", ckom.BFloat16())
		ip4 := addColumn(b, "ip4", ckom.IPv4())
		ip6 := addColumn(b, "ip6", ckom.IPv6())
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		cases := []struct {
			value float64
			bits  uint16
			ip4   netip.Addr
			ip6   netip.Addr
		}{
			{math.Copysign(0, -1), 0x3f81, netip.IPv4Unspecified(), netip.IPv6Unspecified()},
			{0, 0xbf81, netip.MustParseAddr("192.0.2.8"), netip.MustParseAddr("::ffff:192.0.2.8")},
			{math.Inf(1), 0x3fe0, netip.MustParseAddr("255.255.255.255"), netip.MustParseAddr("2001:db8::1")},
			{math.Inf(-1), 0x0000, netip.IPv4Unspecified(), netip.MustParseAddr("::ffff:0.0.0.0")},
			{math.NaN(), 0x4000, netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("::1")},
			{math.Copysign(math.NaN(), -1), 0xc000, netip.IPv4Unspecified(), netip.IPv6Unspecified()},
		}
		batch, err := ckom.Batch(ctx, client, table, id, f32, f64, bf, ip4, ip6)
		sddlOK(t, err)
		defer batch.Abort(ctx)
		for i, tc := range cases {
			sddlOK(t, batch.AppendRow(uint8(i+1), float32(tc.value), tc.value, cktype.BFloat16FromBits(tc.bits), tc.ip4, tc.ip6))
		}
		sddlOK(t, batch.Send(ctx))

		rows, err := client.QueryRaw(ctx, "SELECT id, f32, f64, bf, ip4, ip6 FROM samples ORDER BY id",
			ckom.WithExecFormat(mode.format), ckom.WithExecSettings(ckom.Settings{"output_format_json_quote_denormals": 1}))
		sddlOK(t, err)
		defer rows.Close()
		sameFloat := func(got, want float64) bool {
			if math.IsNaN(want) {
				return math.IsNaN(got)
			}
			return got == want && math.Signbit(got) == math.Signbit(want)
		}
		for i, tc := range cases {
			if !rows.Next() {
				t.Fatalf("missing sample %d: %v", i+1, rows.Err())
			}
			var rowID uint8
			var got32 float32
			var got64 float64
			var gotBF cktype.BFloat16
			var gotIP4, gotIP6 netip.Addr
			if err := rows.ScanRow(&rowID, &got32, &got64, &gotBF, &gotIP4, &gotIP6); err != nil {
				t.Errorf("sample %d (%v): %v", i+1, tc.value, err)
				continue
			}
			if rowID != uint8(i+1) || !sameFloat(float64(got32), tc.value) || !sameFloat(got64, tc.value) ||
				gotBF.Bits() != tc.bits || gotIP4 != tc.ip4 || gotIP6 != tc.ip6 {
				t.Errorf("sample %d = id %d, float bits %08x/%016x, BFloat16 %04x, IPs %s/%s. Want float %v, BFloat16 %04x, IPs %s/%s",
					i+1, rowID, math.Float32bits(got32), math.Float64bits(got64), gotBF.Bits(), gotIP4, gotIP6, tc.value, tc.bits, tc.ip4, tc.ip6)
			}
		}
		if rows.Next() {
			t.Error("unexpected extra float/IP sample")
		}
		sddlOK(t, rows.Err())
	})
}

func TestRealWorld12_ColumnDefaultMaterializedAliasEphemeralNull(t *testing.T) {
	rwTypesForEachMode(t, "defaults", func(t *testing.T, client *ckom.Client, mode rwTypesMode) {
		ctx := t.Context()
		b := ckom.NewTableBuilder("default_values", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt8())
		note := ckom.AddColumn(b, ckom.Column("note", ckom.Nullable(ckom.String())).Default(cktype.Some("automatic")))
		scratch := ckom.AddColumn(b, ckom.Column("scratch", ckom.String()).Ephemeral(ckom.Literal(ckom.String(), "fallback")))
		material := ckom.AddColumn(b, ckom.Column("stored", ckom.String()).Materialized(
			fn.Concat(fn.Coalesce[string](note, ckom.Literal(ckom.String(), "<null>")), ckom.Literal(ckom.String(), "/"), scratch.Ref())))
		alias := ckom.AddColumn(b, ckom.Column("display", ckom.String()).Alias(fn.Upper(material)))
		table := b.Build()
		sddlOK(t, client.CreateTable(ctx, table))

		sddlOK(t, ckom.Insert(table).Columns(id, note, scratch).
			Values(ckom.Value(id, 1), ckom.Value(note, cktype.Null[string]()), ckom.EphemeralValue(scratch, "explicit")).
			Values(ckom.Value(id, 2), ckom.DefaultValue(note, cktype.None[cktype.Option[string]]()),
				ckom.EphemeralDefaultValue(scratch, cktype.None[string]())).
			Values(ckom.Value(id, 3), ckom.Value(note, cktype.Some("")), ckom.EphemeralValue(scratch, "")).
			Values(ckom.Value(id, 4), ckom.Value(note, cktype.Some("manual"))).
			Exec(ctx, client))

		got, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select4(id, note, material, alias).
			All(ctx, client, ckom.WithExecFormat(mode.format))
		sddlOK(t, err)
		want := []ckom.Row4[uint8, cktype.Option[string], string, string]{
			{V1: 1, V2: cktype.Null[string](), V3: "<null>/explicit", V4: "<NULL>/EXPLICIT"},
			{V1: 2, V2: cktype.Some("automatic"), V3: "automatic/fallback", V4: "AUTOMATIC/FALLBACK"},
			{V1: 3, V2: cktype.Some(""), V3: "/", V4: "/"},
			{V1: 4, V2: cktype.Some("manual"), V3: "manual/fallback", V4: "MANUAL/FALLBACK"},
		}
		if !slices.Equal(got, want) {
			t.Errorf("mixed default rows = %+v, want %+v", got, want)
		}

		rows, err := client.QueryRaw(ctx, "SELECT * FROM default_values LIMIT 1", ckom.WithExecFormat(mode.format),
			ckom.WithExecSettings(ckom.Settings{"asterisk_include_materialized_columns": 1, "asterisk_include_alias_columns": 1}))
		sddlOK(t, err)
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("missing wildcard row: %v", rows.Err())
		}
		var names []string
		for _, col := range rows.Columns() {
			names = append(names, col.Name)
		}
		if !slices.Equal(names, []string{"id", "note", "stored", "display"}) {
			t.Errorf("wildcard columns = %v, want [id note stored display]", names)
		}
		if rows.Next() {
			t.Error("unexpected extra wildcard row")
		}
		sddlOK(t, rows.Err())
	})
}
