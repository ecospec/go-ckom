//go:build e2e

package e2e_test

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestQueryParamsEdgeCases(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u := usersTable
		t.Run("complex_parameters", func(t *testing.T) {
			instant := time.Date(2026, time.April, 24, 1, 2, 3, 456_000_000, time.UTC)
			ts, err := cktype.NewDateTime64(instant, 3)
			if err != nil {
				t.Fatal(err)
			}
			const literal = "quote ' slash \\ line\u2028paragraph\u2029done"
			items := []cktype.Option[string]{cktype.Some("vip"), cktype.Null[string](), cktype.Some("trial")}
			scores := map[string]uint8{"gold": 1, "silver": 2}
			rows, err := client.QueryRaw(t.Context(), `
				SELECT {literal:String} AS literal, {items:Array(Nullable(String))} AS items,
				       {scores:Map(String, UInt8)} AS scores,
				       toUnixTimestamp64Milli({ts:DateTime64(3, 'UTC')}) AS ts_ms,
				       isNaN({nan_value:Float64}) AS is_nan,
				       isInfinite({inf_value:Float64}) AS is_inf`,
				ckom.WithTypedExecParam("literal", ckom.String().TypeInfo(), literal),
				ckom.WithTypedExecParam("items", ckom.Array(ckom.Nullable(ckom.String())).TypeInfo(), items),
				ckom.WithTypedExecParam("scores", ckom.Map(ckom.String(), ckom.UInt8()).TypeInfo(), cktype.MapToEntries(scores)),
				ckom.WithTypedExecParam("ts", ckom.DateTime64(3, "UTC").TypeInfo(), ts),
				ckom.WithTypedExecParam("nan_value", ckom.Float64().TypeInfo(), math.NaN()),
				ckom.WithTypedExecParam("inf_value", ckom.Float64().TypeInfo(), math.Inf(1)))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("missing complex parameter row (error: %v)", rows.Err())
			}
			var gotLiteral string
			var gotItems []cktype.Option[string]
			var gotScores map[string]uint8
			var millis int64
			var nan, inf uint8
			if err := rows.ScanRow(&gotLiteral, &gotItems, &gotScores, &millis, &nan, &inf); err != nil {
				t.Fatal(err)
			}
			if gotLiteral != literal || !slices.Equal(gotItems, items) || !maps.Equal(gotScores, scores) ||
				!time.UnixMilli(millis).Equal(instant) || nan != 1 || inf != 1 {
				t.Fatalf("complex parameters = %q, %+v, %v, %d, NaN=%d, Inf=%d", gotLiteral, gotItems, gotScores, millis, nan, inf)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("expected exactly one complex parameter row (error: %v)", rows.Err())
			}
		})

		t.Run("identifier_parameters", func(t *testing.T) {
			rows, err := client.QueryRaw(t.Context(), `
				SELECT {selected_column:Identifier} AS value FROM {target_table:Identifier}
				WHERE {id_column:Identifier} = {user_id:Int32}`,
				ckom.WithExecParams(map[string]any{
					"selected_column": "name", "target_table": "users", "id_column": "id", "user_id": int32(1),
				}))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("missing Identifier parameter row (error: %v)", rows.Err())
			}
			var value string
			if err := rows.ScanRow(&value); err != nil || value != "alice" {
				t.Fatalf("Identifier parameter value = %q, want alice (error: %v)", value, err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("expected exactly one Identifier parameter row (error: %v)", rows.Err())
			}
		})

		t.Run("identifier_rejection", func(t *testing.T) {
			rows, err := client.QueryRaw(t.Context(), "SELECT count() AS total FROM {target_table:Identifier}",
				ckom.WithExecParams(map[string]any{"target_table": "users; DROP TABLE users; --"}))
			if err == nil {
				defer rows.Close()
				for rows.Next() {
				}
				err = rows.Err()
			}
			chErr, ok := ckom.AsClickHouseError(err)
			if !ok || chErr.Kind != ckom.ErrorKindRequestFailed || chErr.ExecutionState != ckom.ExecutionStateRejected || chErr.ClickHouseCode == 0 {
				t.Errorf("expected ClickHouse to reject the bound Identifier, got %v", err)
			}
			assertProtectedCanary(t, client)
		})

		t.Run("tuple_equality_and_membership", func(t *testing.T) {
			tuple := fn.Tuple2(u.ID, u.Name)
			pairs := []ckom.Pair[int32, string]{{V1: 1, V2: "alice"}, {V1: 2, V2: "bob"}}
			want := []ckom.Row2[int32, string]{{V1: 1, V2: "alice"}, {V1: 2, V2: "bob"}}
			base := ckom.From(u.Table).OrderBy(ckom.Asc(u.ID))
			hits, err := base.Where(ckom.In(tuple, pairs)).Select2(u.ID, u.Name).All(t.Context(), client)
			if err != nil || !slices.Equal(hits, want) {
				t.Fatalf("tuple IN rows = %+v, want %+v (error: %v)", hits, want, err)
			}
			misses, err := base.Where(ckom.NotIn(tuple, pairs)).CountRows().One(t.Context(), client)
			if expected := uint64(datasetCounts.Users - len(pairs)); err != nil || misses != expected {
				t.Fatalf("tuple NOT IN count = %d, want %d (error: %v)", misses, expected, err)
			}
			equal, err := base.Where(ckom.Eq(tuple, pairs[0])).Select2(u.ID, u.Name).All(t.Context(), client)
			if err != nil || !slices.Equal(equal, want[:1]) {
				t.Fatalf("tuple equality rows = %+v, want %+v (error: %v)", equal, want[:1], err)
			}
		})

		t.Run("over_one_thousand_values", func(t *testing.T) {
			ids := make([]int32, 2_000)
			for i := range ids {
				ids[i] = int32(i + 1)
			}
			for _, tc := range []struct {
				name string
				pred ckom.BoolExpr
				want int
			}{
				{"in", ckom.In(u.ID, ids), len(ids)},
				{"not_in", ckom.NotIn(u.ID, ids), datasetCounts.Users - len(ids)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					count, err := ckom.From(u.Table).Where(tc.pred).CountRows().One(t.Context(), client)
					if err != nil || count != uint64(tc.want) {
						t.Fatalf("membership count = %d, want %d (error: %v)", count, tc.want, err)
					}
				})
			}
		})

		t.Run("simple_aggregate_membership", func(t *testing.T) {
			a := schemaAggregatesTable
			rows, err := ckom.From(a.Table).Where(ckom.In(a.SimpleSumValue, []int64{11, 20})).
				Select2(a.ID, a.SimpleSumValue).All(t.Context(), client)
			want := []ckom.Row2[uint32, int64]{{V1: 1, V2: 11}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("simple aggregate rows = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("oversized_form_fields", func(t *testing.T) {
			matched := []string{"1", "2", "42"}
			longStrings, uuidStrings := slices.Clone(matched), slices.Clone(matched)
			padding := strings.Repeat("x", 197)
			for i := range 700 {
				longStrings = append(longStrings, fmt.Sprintf("%03d%s", i, padding))
			}
			for i := range 5_000 {
				uuidStrings = append(uuidStrings, fmt.Sprintf("00000000-0000-4000-8000-%012x", i))
			}
			idText := cksql.Expr(cksql.Format("toString(?)", u.ID), ckom.String())
			for _, tc := range []struct {
				name string
				pred ckom.BoolExpr
				want int
			}{
				{"long_strings_in", ckom.In(idText, longStrings), len(matched)},
				{"uuid_strings_in", ckom.In(idText, uuidStrings), len(matched)},
				{"uuid_strings_not_in", ckom.NotIn(idText, uuidStrings), datasetCounts.Users - len(matched)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					count, err := ckom.From(u.Table).Where(tc.pred).CountRows().One(t.Context(), client)
					if err != nil || count != uint64(tc.want) {
						t.Fatalf("oversized membership count = %d, want %d (error: %v)", count, tc.want, err)
					}
				})
			}
		})
	})
}
