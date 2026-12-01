//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestOperators(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		u, p, w := usersTable, petsTable, webEventsTable
		users := ckom.From(u.Table)
		ordered := users.OrderBy(ckom.Asc(u.ID))
		checkIDs := func(t *testing.T, query ckom.QueryRows[int32], want ...int32) {
			t.Helper()
			got, err := query.All(t.Context(), client)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("IDs = %v, want %v (error: %v)", got, want, err)
			}
		}

		t.Run("comparisons and booleans", func(t *testing.T) {
			for _, test := range []struct {
				name string
				pred ckom.BoolExpr
				dir  ckom.Order
				want int32
			}{
				{"eq", ckom.Eq(u.ID, 1), ckom.Asc(u.ID), 1},
				{"ne", ckom.Neq(u.ID, 1), ckom.Asc(u.ID), 2},
				{"gt", ckom.Gt(u.ID, 3), ckom.Asc(u.ID), 4},
				{"gte", ckom.Gte(u.ID, 3), ckom.Asc(u.ID), 3},
				{"lt", ckom.Lt(u.ID, 3), ckom.Desc(u.ID), 2},
				{"lte", ckom.Lte(u.ID, 3), ckom.Desc(u.ID), 3},
			} {
				t.Run(test.name, func(t *testing.T) {
					query := users.Where(test.pred).OrderBy(test.dir).Limit(1)
					checkIDs(t, query.Select1(ckom.As(u.ID, "total")), test.want)
				})
			}

			pred := ckom.And(
				ckom.Between(u.ID, 1, 6),
				ckom.Or(ckom.Eq(u.Tier, "vip"), ckom.Eq(u.Tier, "trial")),
				ckom.Not(ckom.Eq(u.Name, "user_4")),
			)
			checkIDs(t, ordered.Where(pred).Select1(u.ID), 1, 2, 3, 5, 6)
		})

		t.Run("membership and existence", func(t *testing.T) {
			owners := ckom.From(p.Table).Select(ckom.As(p.OwnerID, "owner_id"))
			petOwners := ckom.AsSubquery(owners.Where(ckom.Lte(p.OwnerID, 3)), "pet_owners")
			checkIDs(t, ordered.Where(ckom.InSubquery(u.ID, petOwners)).Select1(u.ID), 1, 2, 3)
			checkIDs(t, ordered.Where(ckom.NotIn(u.ID, []int32{1, 2, 3})).Limit(3).Select1(u.ID), 4, 5, 6)
			checkIDs(t, ordered.Where(ckom.And(ckom.Lte(u.ID, 3),
				ckom.Exists(owners.Where(ckom.Eq(p.OwnerID, 1)).Limit(1)))).Select1(u.ID), 1, 2, 3)
			checkIDs(t, ordered.Where(ckom.And(ckom.Gt(u.ID, 4000),
				ckom.NotExists(owners.Where(ckom.Eq(p.OwnerID, -1)).Limit(1)))).Limit(3).Select1(u.ID), 4001, 4002, 4003)
		})

		t.Run("null predicates and preflight rejection", func(t *testing.T) {
			pred := ckom.And(ckom.IsNull(ckom.NullLiteral[string]()), ckom.IsNotNull(u.Name))
			checkIDs(t, ordered.Where(pred).Limit(1).Select1(u.ID), 1)

			// Retain the SQL String type while allowing the invalid values through Go's type checker.
			tier := ckom.RawExpr[any](ckom.ExprFragment(u.Tier))
			for _, test := range []struct {
				name string
				pred ckom.BoolExpr
				want string
			}{
				{"eq bare nil", ckom.Eq(tier, nil), "comparison with NULL"},
				{"in containing nil", ckom.In(tier, []any{"vip", nil}), "does not accept NULL"},
				{"like missing pattern", ckom.LikeExpr(u.Tier, nil), "missing expression"},
			} {
				t.Run(test.name, func(t *testing.T) {
					_, err := users.Where(test.pred).Select1(u.ID).All(t.Context(), client)
					got, ok := ckom.AsClickHouseError(err)
					if !ok || got.Kind != ckom.ErrorKindClientValidation ||
						got.ExecutionState != ckom.ExecutionStateNotSent || !strings.Contains(got.Error(), test.want) {
						t.Fatalf("error = %v, want client validation before send containing %q", err, test.want)
					}
				})
			}
		})

		t.Run("array membership", func(t *testing.T) {
			for _, test := range []struct {
				name string
				pred ckom.BoolExpr
				want []uint64
			}{
				{"has", ckom.Has(w.Tags, "tag_0"), []uint64{1, 11, 21}},
				{"hasAll", ckom.HasAll(w.Tags, []string{"tag_0", "segment_0"}), []uint64{1, 11, 21}},
				{"hasAny", ckom.HasAny(w.Tags, []string{"tag_1", "segment_0"}), []uint64{1, 2, 6, 11, 12}},
				{"hasSubstr", ckom.HasSubstr(w.Tags, []string{"tag_0", "segment_0"}), []uint64{1, 11, 21}},
			} {
				t.Run(test.name, func(t *testing.T) {
					got, err := ckom.From(w.Table).Where(test.pred).OrderBy(ckom.Asc(w.EventID)).
						Limit(uint64(len(test.want))).Select1(w.EventID).All(t.Context(), client)
					if err != nil || !slices.Equal(got, test.want) {
						t.Fatalf("event IDs = %v, want %v (error: %v)", got, test.want, err)
					}
				})
			}
		})

		t.Run("date arrays and explicit booleans", func(t *testing.T) {
			opDateArrayPredicates(t, client)
		})

		t.Run("ordered expression", func(t *testing.T) {
			even := cksql.Bool(cksql.Format("(? % 2) = ?", w.EventID, uint64(0)))
			got, err := ckom.From(w.Table).Where(even).
				OrderBy(ckom.Asc(w.Country), ckom.Desc(w.EventID)).Limit(4).
				Select2(w.EventID, w.Country).All(t.Context(), client)
			want := []ckom.Row2[uint64, string]{
				{V1: 100000, V2: "GB"},
				{V1: 99996, V2: "GB"},
				{V1: 99992, V2: "GB"},
				{V1: 99988, V2: "GB"},
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("ordered events = %+v, want %+v (error: %v)", got, want, err)
			}
		})
	})
}

func opDateArrayPredicates(t *testing.T, client *ckom.Client) {
	t.Helper()
	b := ckom.NewTableBuilder(uniqueTempName("array_predicate_scope"), ckom.NewMemory())
	id := addColumn(b, "id", ckom.Int32())
	active := addColumn(b, "active", ckom.Bool())
	businessDays := addColumn(b, "business_days", ckom.Array(ckom.Date()))
	localDays := addColumn(b, "local_days", ckom.Array(ckom.Date32()))
	table := b.Build(ckom.TableOptions{})
	ddl, err := ckom.CompileCreateTemporaryTable(table)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ckom.RunInSession(t.Context(), client, func(_ context.Context, session *ckom.Session) (struct{}, error) {
		// This subtest's cleanup runs while the temporary table's session is still open.
		t.Run("temporary table", func(t *testing.T) {
			ctx := t.Context()
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := session.DropTable(cleanupCtx, table, ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
					t.Errorf("drop %s: %v", table.Name(), err)
				}
			})
			if err := session.Exec(ctx, ddl.Statement); err != nil {
				t.Fatal(err)
			}
			rows := []map[string]any{
				{"id": int32(1), "active": false, "business_days": []cktype.Date{cktype.MustParseDate("2026-06-15")}, "local_days": []cktype.Date32{cktype.MustParseDate32("2026-06-16")}},
				{"id": int32(2), "active": true, "business_days": []cktype.Date{cktype.MustParseDate("2026-06-20")}, "local_days": []cktype.Date32{cktype.MustParseDate32("2026-06-21")}},
			}
			if err := ckom.InsertJSONEachRow(ctx, session, table, rows, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				t.Fatal(err)
			}
			day, err := cktype.DateFromTime(time.Date(2026, time.June, 15, 23, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			local, err := cktype.Date32FromTime(time.Date(2026, time.June, 16, 1, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			midnight, err := cktype.DateFromTime(time.Date(2026, time.June, 15, 0, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}

			base := ckom.From(table).OrderBy(ckom.Asc(id))
			for _, test := range []struct {
				name  string
				query ckom.Query[ckom.Memory]
				want  int32
			}{
				{"dates", base.Where(ckom.Has(businessDays, day), ckom.HasAny(localDays, []cktype.Date32{local}),
					ckom.HasAll(businessDays, []cktype.Date{midnight})), 1},
				{"false", base.Where(ckom.Eq(active, false)), 1},
				{"true", base.Where(active), 2},
			} {
				got, err := test.query.Select1(id).All(ctx, session)
				if err != nil || !slices.Equal(got, []int32{test.want}) {
					t.Errorf("%s IDs = %v, want [%d] (error: %v)", test.name, got, test.want, err)
				}
			}
		})
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
