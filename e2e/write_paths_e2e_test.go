//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestWritePathsBuilderBatchAndJSON(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		b := ckom.NewTableBuilder(uniqueTempName("wp_audit_events"), ckom.NewMergeTree())
		id := addColumn(b, "id", ckom.UInt64())
		label := ckom.AddColumn(b, ckom.Column("event_name", ckom.String()).Key("eventName"))
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := client.DropTable(ctx, table, ckom.DropOptions{IfExists: true}); err != nil {
				t.Error(err)
			}
		})
		must(client.CreateTable(ctx, table))
		writer := client.WithSettings(ckom.Settings{"async_insert": 0})
		must(ckom.Insert(table).Values(ckom.Value(id, 1), ckom.Value(label, "implicit columns")).Exec(ctx, writer))
		must(ckom.Insert(table).Columns(label, id).
			Values(ckom.Value(id, 2), ckom.Value(label, "explicit columns")).Exec(ctx, writer))

		batch, err := ckom.Batch(ctx, writer, table, id, label)
		must(err)
		defer batch.Abort(context.Background())
		must(batch.AppendRow(uint64(3), "append row"))
		must(batch.Flush(ctx))
		must(ckom.AppendColumn(batch, id, []uint64{4}))
		must(ckom.AppendColumn(batch, label, []string{"append column"}))
		must(batch.Send(ctx))

		typed, err := ckom.NewTypedBatch(ctx, writer, table, label, id)
		must(err)
		defer typed.Abort(context.Background())
		ids, err := ckom.BindBatchColumn(typed, id)
		must(err)
		labels, err := ckom.BindBatchColumn(typed, label)
		must(err)
		point := typed.Checkpoint()
		must(ids.Append(999_999))
		must(typed.Rollback(point))
		point = typed.Checkpoint()
		must(ids.Append(5))
		must(labels.Append("typed batch"))
		must(typed.CommitRow(point))
		if got := typed.Rows(); got != 1 {
			t.Fatalf("typed batch rows = %d, want 1", got)
		}
		must(typed.Send(ctx))

		must(ckom.InsertJSONEachRow(ctx, writer, table, []map[string]any{
			{"id": uint64(6), "eventName": "JSON logical key"},
			{"id": uint64(7), "event_name": "JSON physical name", "extra": "skip"},
		}, ckom.WithExecSettings(ckom.Settings{"input_format_skip_unknown_fields": 1})))

		const streamed = 4_177
		must(ckom.InsertJSONEachRowSeq(ctx, writer, table, func(yield func(map[string]any) bool) {
			for i := range streamed {
				if !yield(map[string]any{"id": uint64(i + 8), "eventName": fmt.Sprintf("scope-%d", i)}) {
					return
				}
			}
		}))

		missing := ckom.TableRef{Name: uniqueTempName("wp_empty_target")}
		must(ckom.InsertJSONEachRow(ctx, writer, missing, nil))
		must(ckom.InsertJSONEachRowSeq(ctx, writer, missing, func(func(map[string]any) bool) {}))
		empty, err := ckom.Batch(ctx, writer, table, id, label)
		must(err)
		must(empty.Send(ctx))

		invalid := ckom.InsertJSONEachRow(ctx, writer, table, []map[string]any{
			{"id": 999_999, "eventName": "logical", "event_name": "physical"},
		})
		e, ok := errors.AsType[*ckom.Error](invalid)
		if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent {
			t.Fatalf("duplicate logical/physical names yielded %v", invalid)
		}

		asyncID := uint64(streamed + 8)
		must(ckom.InsertJSONEachRow(ctx, writer, table,
			[]map[string]any{{"id": asyncID, "eventName": "async acknowledged"}},
			ckom.WithExecSettings(ckom.Settings{"async_insert": 1, "wait_for_async_insert": 1, "async_insert_busy_timeout_ms": 50})))

		rows, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select2(id, label).All(ctx, client)
		must(err)
		wantLabels := []string{"implicit columns", "explicit columns", "append row", "append column",
			"typed batch", "JSON logical key", "JSON physical name"}
		if len(rows) != int(asyncID) {
			t.Fatalf("read %d rows, want %d", len(rows), asyncID)
		}
		for i, row := range rows {
			var want string
			switch {
			case i < len(wantLabels):
				want = wantLabels[i]
			case i == len(rows)-1:
				want = "async acknowledged"
			default:
				want = fmt.Sprintf("scope-%d", i-len(wantLabels))
			}
			if row.V1 != uint64(i+1) || row.V2 != want {
				t.Fatalf("row %d = %+v, want id=%d event_name=%q", i, row, i+1, want)
			}
		}
	})
}

func TestWritePathsDefaultsNestedAndExactNumbers(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("wp_exact"), ckom.Memory{})
		id := addColumn(b, "id", ckom.UInt32())
		note := ckom.AddColumn(b, ckom.Column("note", ckom.String()).Default("auto"))
		nullable := addColumn(b, "nullable_note", ckom.Nullable(ckom.String()))
		signed := addColumn(b, "signed_value", ckom.Int64())
		unsigned := addColumn(b, "unsigned_value", ckom.UInt64())
		prices := addColumn(b, "prices", ckom.Array(ckom.Decimal(18, 2)))
		totals := addColumn(b, "totals", ckom.Map(ckom.String(), ckom.UInt64()))
		pair := addColumn(b, "pair", ckom.Tuple2(ckom.Int64(), ckom.String()))
		items := addColumn(b, "items", ckom.Nested(ckom.Field("name", ckom.String()), ckom.Field("quantity", ckom.UInt32())))
		table := b.Build()

		_, err := ckom.RunInSession(t.Context(), client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
			t.Run("round_trip", func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := session.DropTableRef(ctx, table.Ref(), ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
						t.Error(err)
					}
				})
				must(session.CreateTemporaryTable(ctx, table))
				amount := cktype.MustParseDecimal("-3.50")
				nested := []map[string]any{{"name": "a", "quantity": uint32(2)}, {"name": "b", "quantity": uint32(3)}}
				row := func(rowID uint32, s int64, u uint64) []ckom.Assignment {
					return []ckom.Assignment{
						ckom.Value(id, rowID), ckom.Value(signed, s), ckom.Value(unsigned, u),
						ckom.Value(prices, []cktype.Decimal{amount, cktype.MustParseDecimal("100.00")}),
						ckom.Value(totals, []cktype.MapEntry[string, uint64]{{Key: "all", Value: u}}),
						ckom.Value(pair, ckom.Pair[int64, string]{V1: s, V2: "exact"}),
						ckom.Value(items, nested),
					}
				}
				must(ckom.Insert(table).Columns(id, note, nullable, signed, unsigned, prices, totals, pair, items).
					Values(append(row(1, math.MinInt64, math.MaxUint64), ckom.Value(nullable, cktype.Null[string]()))...).
					Values(append(row(2, math.MaxInt64, math.MaxUint64-1), ckom.Value(note, "manual"),
						ckom.Value(nullable, cktype.Some("present")))...).Exec(ctx, session))

				jsonRow := func(rowID uint32, s int64, u uint64) map[string]any {
					return map[string]any{
						"id": rowID, "nullable_note": nil, "signed_value": s, "unsigned_value": u,
						"prices": []cktype.Decimal{amount, cktype.MustParseDecimal("100.00")}, "totals": map[string]uint64{"all": u},
						"pair": []any{s, "exact"}, "items": nested,
					}
				}
				must(ckom.InsertJSONEachRow(ctx, session, table, []map[string]any{jsonRow(3, math.MinInt64, math.MaxUint64)}))
				must(ckom.InsertJSONEachRowSeq(ctx, session, table, slices.Values([]map[string]any{jsonRow(4, math.MaxInt64, math.MaxUint64-1)})))

				err := ckom.Insert(table).Values(ckom.Value(id, 5),
					ckom.Value(items, []map[string]any{{"name": "missing quantity"}})).Exec(ctx, session)
				e, ok := errors.AsType[*ckom.Error](err)
				if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
					!strings.Contains(e.Message, "quantity") {
					t.Fatalf("malformed Nested input = %v", err)
				}
				query := cksql.Build(`SELECT id, note, nullable_note, signed_value, unsigned_value, prices,
					totals['all'], pair.1, pair.2, `, cksql.Raw("`items.name`, `items.quantity` FROM "), table, cksql.Raw(" ORDER BY id SETTINGS output_format_json_quote_64bit_integers = 0"))
				rows, err := session.RawQueryFragment(ctx, query)
				must(err)
				defer rows.Close()
				for i := range 4 {
					var gotID uint32
					var gotNote, pairLabel string
					var gotNullable cktype.Option[string]
					var gotSigned, pairValue int64
					var gotUnsigned, total uint64
					var gotPrices []cktype.Decimal
					var names []string
					var quantities []uint32
					if !rows.Next() {
						t.Fatalf("missing row %d: %v", i+1, rows.Err())
					}
					must(rows.ScanRow(&gotID, &gotNote, &gotNullable, &gotSigned, &gotUnsigned,
						&gotPrices, &total, &pairValue, &pairLabel, &names, &quantities))
					wantSigned, wantUnsigned := int64(math.MinInt64), uint64(math.MaxUint64)
					if i%2 != 0 {
						wantSigned, wantUnsigned = math.MaxInt64, math.MaxUint64-1
					}
					wantNote, wantNullable := "auto", cktype.Null[string]()
					if i == 1 {
						wantNote, wantNullable = "manual", cktype.Some("present")
					}
					if gotID != uint32(i+1) || gotNote != wantNote || gotNullable != wantNullable ||
						gotSigned != wantSigned || gotUnsigned != wantUnsigned || pairValue != wantSigned ||
						pairLabel != "exact" || total != wantUnsigned || !slices.Equal(names, []string{"a", "b"}) ||
						!slices.Equal(quantities, []uint32{2, 3}) ||
						!slices.EqualFunc(gotPrices, []cktype.Decimal{amount, cktype.MustParseDecimal("100.00")}, cktype.Decimal.Equal) {
						t.Fatalf("row %d decoded incorrectly: id=%d note=%q nullable=%v signed=%d unsigned=%d prices=%v map=%d tuple=(%d,%q) nested=(%v,%v)",
							i+1, gotID, gotNote, gotNullable, gotSigned, gotUnsigned, gotPrices, total, pairValue, pairLabel, names, quantities)
					}
				}
				if rows.Next() || rows.Err() != nil {
					t.Fatalf("unexpected row tail: %v", rows.Err())
				}
			})
			return struct{}{}, nil
		}, ckom.WithSessionSettings(ckom.Settings{"async_insert": 0, "input_format_defaults_for_omitted_fields": 1}),
			ckom.WithSessionCleanupTimeout(10*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	})
}
