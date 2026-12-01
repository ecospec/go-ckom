//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func ive_temp(t *testing.T, client *ckom.Client, table interface {
	ckom.AnyTable
	Ref() ckom.TableRef
}, run func(*testing.T, *ckom.Session)) {
	t.Helper()
	_, err := ckom.RunInSession(t.Context(), client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, table); err != nil {
			return struct{}{}, err
		}
		t.Run("temporary_table", func(t *testing.T) {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := session.DropTableRef(ctx, table.Ref(), ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
					t.Error(err)
				}
			})
			run(t, session)
		})
		return struct{}{}, nil
	}, ckom.WithSessionSettings(ckom.Settings{"async_insert": 0}), ckom.WithSessionCleanupTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
}

func TestInsertValuesEncodingTemporal(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("ive_temporal"), ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt8())
		instant := addColumn(b, "instant", ckom.DateTime("Asia/Shanghai"))
		precision := addColumn(b, "precise", ckom.DateTime64(6, "America/New_York"))
		day := addColumn(b, "day", ckom.Date())
		oldDay := addColumn(b, "old_day", ckom.Date32())
		clock := addColumn(b, "clock", ckom.Time())
		elapsed := addColumn(b, "elapsed", ckom.Time64(6))
		table := b.Build()

		ive_temp(t, client, table, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			source := time.Date(2026, 6, 15, 8, 0, 0, 123_456_000, time.FixedZone("UTC+8", 8*60*60))
			ticks, err := cktype.NewDateTime64(source, 6, cktype.WithExactSubseconds())
			if err != nil {
				t.Fatal(err)
			}
			date := cktype.MustParseDate("2026-06-15")
			date32 := cktype.MustParseDate32("1955-01-01")
			duration := cktype.MustParseTime("-01:02:03")
			fractional := cktype.MustParseTime64("25:02:03.123456", 6)

			wallType, err := ckom.DataTypeFromInfo[string](precision.TypeInfo())
			if err != nil {
				t.Fatal(err)
			}
			epochType, err := ckom.DataTypeFromInfo[int64](instant.TypeInfo())
			if err != nil {
				t.Fatal(err)
			}
			wall := ckom.Column(precision.Name(), wallType)
			epoch := ckom.Column(instant.Name(), epochType)
			negative := cktype.MustParseDateTime64("1969-12-31T23:59:59.500001Z", 6)
			input := ckom.Insert(table).Columns(id, instant, precision, day, oldDay, clock, elapsed).
				Values(ckom.Value(id, 1), ckom.Value(instant, source), ckom.Value(precision, ticks),
					ckom.Value(day, date), ckom.Value(oldDay, date32), ckom.Value(clock, duration), ckom.Value(elapsed, fractional)).
				Values(ckom.Value(id, 2), ckom.Value(epoch, source.Unix()), ckom.Value(wall, "2026-06-14 20:00:00.123456"),
					ckom.Value(day, date), ckom.Value(oldDay, date32), ckom.Value(clock, duration), ckom.Value(elapsed, fractional)).
				Values(ckom.Value(id, 3), ckom.Value(instant, source), ckom.Value(precision, negative),
					ckom.Value(day, date), ckom.Value(oldDay, date32), ckom.Value(clock, duration), ckom.Value(elapsed, fractional))
			if err := input.Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			wrongClockType, err := ckom.DataTypeFromInfo[time.Time](elapsed.TypeInfo())
			if err != nil {
				t.Fatal(err)
			}
			wrongClock := ckom.Column(elapsed.Name(), wrongClockType)
			err = ckom.Insert(table).Values(ckom.Value(id, 4), ckom.Value(wrongClock, source)).Exec(ctx, session)
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
				t.Fatalf("an instant passed as Time64 must fail preflight: %v", err)
			}
			query := cksql.Build("SELECT id, instant, precise, day, old_day, clock, elapsed FROM ", table, " ORDER BY id")
			rows, err := session.RawQueryFragment(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for i, want := range []cktype.DateTime64{ticks, ticks, negative} {
				var id uint8
				var instant time.Time
				var precise cktype.DateTime64
				var day cktype.Date
				var oldDay cktype.Date32
				var clock cktype.Time
				var elapsed cktype.Time64
				if !rows.Next() {
					t.Fatalf("missing temporal row %d: %v", i+1, rows.Err())
				}
				if err := rows.ScanRow(&id, &instant, &precise, &day, &oldDay, &clock, &elapsed); err != nil {
					t.Fatal(err)
				}
				if id != uint8(i+1) || !instant.Equal(source.Truncate(time.Second)) ||
					!precise.Time().Equal(want.Time()) || precise.Precision() != 6 ||
					day != date || oldDay != date32 || clock != duration || elapsed != fractional {
					t.Fatalf("temporal row %d = (%s, %s, %s, %s, %s, %s)", id, instant, precise, day, oldDay, clock, elapsed)
				}
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected temporal result tail: %v", rows.Err())
			}
		})
	})
}

func TestInsertValuesEncodingNumericAndStringBytes(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("ive_numeric"), ckom.Memory{})
		s128 := addColumn(b, "signed_128", ckom.Int128())
		u128 := addColumn(b, "unsigned_128", ckom.UInt128())
		s256 := addColumn(b, "signed_256", ckom.Int256())
		u256 := addColumn(b, "unsigned_256", ckom.UInt256())
		float32Col := addColumn(b, "f32", ckom.Float32())
		float64Col := addColumn(b, "f64", ckom.Float64())
		bfloat := addColumn(b, "bf", ckom.BFloat16())
		text := addColumn(b, "body", ckom.String())
		fixed := addColumn(b, "fixed", ckom.FixedString(6))
		amount := addColumn(b, "amount", ckom.Decimal(4, 2))
		table := b.Build()

		ive_temp(t, client, table, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			min128 := cktype.MustParseInt128("-170141183460469231731687303715884105728")
			max128 := cktype.MustParseUInt128("340282366920938463463374607431768211455")
			min256 := cktype.MustParseInt256("-57896044618658097711785492504343953926634992332820282019728792003956564819968")
			max256 := cktype.MustParseUInt256("115792089237316195423570985008687907853269984665640564039457584007913129639935")
			bf := cktype.BFloat16FromFloat32(1.75)
			sample := "'\\\t\n\r\x00\b\f\v中文😀 DEFAULT NULL {orm_param1:String}"
			wantFixed := "a\x00b\x00\x00\x00"
			f32, f64 := float32(-math.MaxFloat32), math.MaxFloat64
			decimal := cktype.MustParseDecimal("-99.99")
			err := ckom.Insert(table).Values(ckom.Value(s128, min128), ckom.Value(u128, max128),
				ckom.Value(s256, min256), ckom.Value(u256, max256), ckom.Value(float32Col, f32), ckom.Value(float64Col, f64),
				ckom.Value(bfloat, bf), ckom.Value(text, sample), ckom.Value(fixed, "a\x00b"), ckom.Value(amount, decimal)).Exec(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			for _, bad := range []ckom.Assignment{
				ckom.Value(fixed, "longer than six bytes"),
				ckom.Value(amount, cktype.MustParseDecimal("100.00")),
			} {
				err := ckom.Insert(table).Values(bad).Exec(ctx, session)
				e, ok := errors.AsType[*ckom.Error](err)
				if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
					t.Fatalf("unsupported value was not rejected before send: %v", err)
				}
			}
			query := ckom.From(table)
			numbers, err := query.Select4(s128, u128, s256, u256).One(ctx, session)
			if err != nil || numbers.V1 != min128 || numbers.V2 != max128 || numbers.V3 != min256 || numbers.V4 != max256 {
				t.Fatalf("wide integer bounds = %+v (error: %v)", numbers, err)
			}
			floats, err := query.Select3(float32Col, float64Col, bfloat).One(ctx, session)
			if err != nil || floats.V1 != f32 || floats.V2 != f64 || floats.V3 != bf {
				t.Fatalf("finite floats = %+v, want (%v, %v, %v) (error: %v)", floats, f32, f64, bf, err)
			}
			bytes, err := query.Select3(text, fixed, amount).One(ctx, session)
			if err != nil || bytes.V1 != sample || bytes.V2 != wantFixed || !bytes.V3.Equal(decimal) {
				t.Fatalf("string, FixedString, Decimal = (%q, %q, %s) (error: %v)", bytes.V1, bytes.V2, bytes.V3, err)
			}
		})
	})
}

func TestInsertValuesEncodingContainersAndDynamicTypes(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("ive_containers"), ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt8())
		nums := addColumn(b, "nums", ckom.Array(ckom.Nullable(ckom.Int32())))
		pair := addColumn(b, "pair", ckom.Tuple2(ckom.String(), ckom.Int32()))
		labels := addColumn(b, "labels", ckom.Map(ckom.String(), ckom.String()))
		grid := addColumn(b, "grid", ckom.Array(ckom.Array(ckom.String())))
		lines := addColumn(b, "lines", ckom.Nested(ckom.Field("sku", ckom.String()), ckom.Field("qty", ckom.UInt32())))
		doc := addColumn(b, "doc", ckom.JSON(ckom.JSONHintPath("n", ckom.UInt64()), ckom.JSONHintPath("s", ckom.String())))
		dynamic := addColumn(b, "dyn", ckom.Dynamic())
		variant := addColumn(b, "v", ckom.Variant(ckom.String(), ckom.UInt64()))
		table := b.Build()

		ive_temp(t, client, table, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			numbers := []cktype.Option[int32]{cktype.Some[int32](1), cktype.Null[int32](), cktype.Some[int32](-2)}
			tuple := ckom.Pair[string, int32]{V1: "ab", V2: 3}
			mapping := []cktype.MapEntry[string, string]{{Key: "a", Value: "b"}, {Key: "c", Value: "d"}}
			matrix := [][]string{{"x"}, {}}
			nested := []map[string]any{{"sku": "a", "qty": uint32(1)}, {"sku": "b", "qty": uint32(2)}}
			document := cktype.MustParseJSONDoc([]byte(`{"n":9007199254740993,"s":"payload"}`))
			input := ckom.Insert(table)
			for i, test := range []struct {
				dynamicType, variantType   string
				dynamicValue, variantValue any
			}{
				{"String", "String", "abc", "7"},
				{"Int64", "UInt64", int64(-42), uint64(7)},
				{"Float64", "String", 1.5, "seven"},
			} {
				dyn, err := cktype.NewDynamic(test.dynamicType, test.dynamicValue)
				if err != nil {
					t.Fatal(err)
				}
				v, err := cktype.NewVariant(test.variantType, test.variantValue)
				if err != nil {
					t.Fatal(err)
				}
				input = input.Values(ckom.Value(id, uint8(i+1)), ckom.Value(nums, numbers), ckom.Value(pair, tuple),
					ckom.Value(labels, mapping), ckom.Value(grid, matrix), ckom.Value(lines, nested), ckom.Value(doc, document),
					ckom.Value(dynamic, dyn), ckom.Value(variant, v))
			}
			if err := input.Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			query := ckom.From(table).Where(ckom.Eq(id, 1))
			got, err := query.Select4(nums, pair, labels, grid).One(ctx, session)
			if err != nil || !slices.Equal(got.V1, numbers) || got.V2 != tuple ||
				!slices.Equal(got.V3, mapping) || !slices.EqualFunc(got.V4, matrix, slices.Equal[[]string]) {
				t.Fatalf("compound values = %+v (error: %v)", got, err)
			}
			var sku []string
			var qty []uint32
			nestedSQL := cksql.Build("SELECT ", cksql.Raw("`lines.sku`, `lines.qty` FROM "), table, " WHERE id = 1")
			rows, err := session.RawQueryFragment(ctx, nestedSQL)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("no Nested row: %v", rows.Err())
			}
			if err := rows.ScanRow(&sku, &qty); err != nil || !slices.Equal(sku, []string{"a", "b"}) || !slices.Equal(qty, []uint32{1, 2}) {
				t.Fatalf("Nested arrays = (%v, %v) (error: %v)", sku, qty, err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected Nested result tail: %v", rows.Err())
			}

			const expectedNumber uint64 = 9_007_199_254_740_993
			querySQL := cksql.Build(`SELECT id, doc.n, doc.s, dynamicType(dyn), toString(dyn),
				variantType(v), toString(v) FROM `, table, " ORDER BY id")
			advanced, err := session.RawQueryFragment(ctx, querySQL)
			if err != nil {
				t.Fatal(err)
			}
			defer advanced.Close()
			for i, want := range [][4]string{{"String", "abc", "String", "7"}, {"Int64", "-42", "UInt64", "7"}, {"Float64", "1.5", "String", "seven"}} {
				var id uint8
				var n uint64
				var s string
				var values [4]string
				if !advanced.Next() {
					t.Fatalf("missing advanced row %d: %v", i+1, advanced.Err())
				}
				if err := advanced.ScanRow(&id, &n, &s, &values[0], &values[1], &values[2], &values[3]); err != nil ||
					id != uint8(i+1) || n != expectedNumber || s != "payload" || values != want {
					t.Fatalf("advanced row = (%d, %d, %q, %v), want row %d and %v (error: %v)", id, n, s, values, i+1, want, err)
				}
			}
			if advanced.Next() || advanced.Err() != nil {
				t.Fatalf("unexpected advanced result tail: %v", advanced.Err())
			}
		})
	})
}

func TestInsertValuesEncodingScaleAndMixedDefaults(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("ive_scale"), ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt32())
		note := ckom.AddColumn(b, ckom.Column("note", ckom.String()).Default("automatic"))
		body := ckom.AddColumn(b, ckom.Column("body", ckom.String()).Default(""))
		table := b.Build()

		ive_temp(t, client, table, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			const n = 2_000
			input := ckom.Insert(table).Columns(id, note, body)
			for i := range n {
				row := []ckom.Assignment{ckom.Value(id, uint32(i+1))}
				if i%2 != 0 {
					row = append(row, ckom.DefaultValue(note, cktype.Some("manual")))
				}
				input = input.Values(row...)
			}
			if err := input.Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			long := strings.Repeat("long Å\x00", 25_000)
			if err := ckom.Insert(table).Values(ckom.Value(id, n+1), ckom.Value(body, long)).Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, note, body).All(ctx, session)
			if err != nil || len(rows) != n+1 {
				t.Fatalf("read %d rows, want %d (error: %v)", len(rows), n+1, err)
			}
			for i, row := range rows {
				want := ckom.Row3[uint32, string, string]{V1: uint32(i + 1), V2: "automatic"}
				if i%2 != 0 {
					want.V2 = "manual"
				}
				if i == n {
					want.V3 = long
				}
				if row != want {
					t.Fatalf("row %d = id %d, note %q, body length %d", i+1, row.V1, row.V2, len(row.V3))
				}
			}
		})
	})
}
