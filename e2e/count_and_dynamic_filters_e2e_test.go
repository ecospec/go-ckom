//go:build e2e

package e2e_test

import (
	"context"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestCountAndDynamicFilters(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		u, p, w, r := usersTable, petsTable, webEventsTable, rewardEventsTable
		users := ckom.From(u.Table)
		checkCount := func(t *testing.T, runner ckom.Runner, query ckom.QueryRows[uint64], want uint64) {
			t.Helper()
			count, err := query.One(t.Context(), runner)
			if err != nil || count != want {
				t.Fatalf("count = %d, want %d (error: %v)", count, want, err)
			}
		}

		t.Run("table", func(t *testing.T) {
			checkCount(t, client, users.CountRows(), 5000)
			checkCount(t, client, users.Where(ckom.Gt(u.ID, 10), ckom.Lte(u.ID, 20)).CountRows(), 10)

			// Go counts already retain all UInt64 bits. Exercise the text representation too.
			countText := ckom.As(ckom.TypedFuncExpr[string]("toString", ckom.String().TypeInfo(), fn.Count()), "total")
			text, err := users.Select1(countText).One(t.Context(), client)
			if err != nil || text != "5000" {
				t.Fatalf("count text = %q, want 5000 (error: %v)", text, err)
			}
		})

		t.Run("derived_table_and_cte", func(t *testing.T) {
			grouped := ckom.From(w.Table).Select(w.UserID).GroupBy(w.UserID).
				OrderBy(ckom.Asc(w.UserID)).Limit(25).Offset(10)
			checkCount(t, client, ckom.FromSubquery(grouped, "grouped_users").CountRows(), 25)
			vip := ckom.NewCTE("vip_users", users.Select(u.ID).Where(ckom.Eq(u.Tier, "vip")).
				OrderBy(ckom.Asc(u.ID)).Limit(20))
			checkCount(t, client, ckom.FromCTE(vip).CountRows(), 20)
		})

		t.Run("scalar_count", func(t *testing.T) {
			ownedPets := ckom.From(p.Table).Select(fn.Count()).Where(ckom.EqExpr(p.OwnerID, u.ID))
			count := ckom.SubqueryExpr[uint64](ownedPets, ckom.UInt64().TypeInfo())
			text := ckom.TypedFuncExpr[string]("toString", ckom.String().TypeInfo(), count)
			rows, err := users.Where(ckom.Lte(u.ID, 3)).OrderBy(ckom.Asc(u.ID)).
				Select3(u.ID, ckom.As(count, "pet_count"), ckom.As(text, "safe_pet_count")).All(t.Context(), client)
			want := []ckom.Row3[int32, uint64, string]{
				{V1: 1, V2: 2, V3: "2"}, {V1: 2, V2: 2, V3: "2"}, {V1: 3, V2: 2, V3: "2"},
			}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("scalar pet counts = %+v, want %+v (error: %v)", rows, want, err)
			}
		})

		t.Run("dynamic_filters", func(t *testing.T) {
			ordered := users.OrderBy(ckom.Asc(u.ID))
			var tier *string
			rows, err := ordered.Where(ckom.And(ckom.Gt(u.ID, 2), ckom.Lte(u.ID, 5), ckom.EqOpt(u.Tier, tier))).
				Select2(u.ID, u.Tier).All(t.Context(), client)
			want := []ckom.Row2[int32, string]{{V1: 3, V2: "trial"}, {V1: 4, V2: "standard"}, {V1: 5, V2: "trial"}}
			if err != nil || !slices.Equal(rows, want) {
				t.Fatalf("optional filter rows = %+v, want %+v (error: %v)", rows, want, err)
			}

			var predicates []ckom.BoolExpr
			ids, err := ordered.Where(predicates...).Limit(2).Select1(u.ID).All(t.Context(), client)
			if err != nil || !slices.Equal(ids, []int32{1, 2}) {
				t.Fatalf("unfiltered IDs = %v, want [1 2] (error: %v)", ids, err)
			}

			ownedPets := ckom.From(p.Table).Select(p.OwnerID).Where(ckom.EqExpr(p.OwnerID, u.ID)).Limit(1)
			predicates = append(predicates, ckom.Or(ckom.Eq(u.ID, 1), ckom.Eq(u.ID, 4001)), ckom.Exists(ownedPets))
			ids, err = ordered.Where(predicates...).Select1(u.ID).All(t.Context(), client)
			if err != nil || !slices.Equal(ids, []int32{1}) {
				t.Fatalf("composed filter IDs = %v, want [1] (error: %v)", ids, err)
			}
		})

		_, err := ckom.RunInSession(t.Context(), client, func(_ context.Context, session *ckom.Session) (struct{}, error) {
			createTemporary := func(t *testing.T, table ckom.AnyTable) {
				t.Helper()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					if err := session.DropTable(ctx, table, ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
						t.Error(err)
					}
				})
				if err := session.CreateTemporaryTable(t.Context(), table); err != nil {
					t.Fatal(err)
				}
			}
			write := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
			t.Run("temporary_table_and_final_counts", func(t *testing.T) {
				builder := ckom.NewTableBuilder(uniqueTempName("cdf_count_scope"), ckom.NewMemory())
				id := addColumn(builder, "user_id", ckom.Int32())
				scope := builder.Build(ckom.TableOptions{})
				createTemporary(t, scope)
				values := []map[string]any{{"user_id": int32(1)}, {"user_id": int32(2)}, {"user_id": int32(3)}}
				if err := ckom.InsertJSONEachRow(t.Context(), session, scope, values, write); err != nil {
					t.Fatal(err)
				}
				scoped := ckom.From(scope)
				filtered := scoped.Select(id).Where(ckom.Gt(id, 1))
				rewards := ckom.Final(ckom.From(r.Table)).Select(r.UserID).Where(ckom.Eq(r.IsDeleted, 0)).Limit(10)
				checkCount(t, session, scoped.CountRows(), 3)
				checkCount(t, session, ckom.FromSubquery(filtered, "scoped_temp_users").CountRows(), 2)
				checkCount(t, session, ckom.FromSubquery(rewards, "active_rewards").CountRows(), 10)
			})

			for _, tc := range []struct {
				name      string
				aggregate bool
				values    []map[string]any
			}{
				{"aliased_final_lambda", false, []map[string]any{
					{"user_id": "user_1", "start_id_list": []int64{1}, "end_id_list": []int64{5000}},
				}},
				{"aliased_final_aggregate_iterator", true, []map[string]any{
					{"user_id": "user_1", "start_id_list": []int64{1}, "end_id_list": []int64{10_001}},
					{"user_id": "user_2", "start_id_list": []int64{2}, "end_id_list": []int64{10_002}},
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					builder := ckom.NewTableBuilder(uniqueTempName("cdf_final_scope"), ckom.NewMemory())
					scopeUser := addColumn(builder, "user_id", ckom.String())
					starts := addColumn(builder, "start_id_list", ckom.Array(ckom.Int64()))
					ends := addColumn(builder, "end_id_list", ckom.Array(ckom.Int64()))
					scope := builder.Build(ckom.TableOptions{})
					createTemporary(t, scope)
					if err := ckom.InsertJSONEachRow(t.Context(), session, scope, tc.values, write); err != nil {
						t.Fatal(err)
					}

					rewards := r.Table.As("reward_events_final")
					id, userID := ckom.ColFrom(rewards, r.ID), ckom.ColFrom(rewards, r.UserID)
					deleted, points := ckom.ColFrom(rewards, r.IsDeleted), ckom.ColFrom(rewards, r.RewardPoints)
					inRange := cksql.Bool(cksql.Format(
						"arrayExists((start_id, end_id) -> ? >= start_id AND ? <= end_id, ?, ?)",
						id, id, starts, ends))
					query := ckom.Final(ckom.From(rewards)).InnerJoin(scope, ckom.EqExpr(userID, scopeUser)).
						Where(ckom.EqExpr(deleted, ckom.Literal(ckom.UInt8(), 0)), inRange)
					if !tc.aggregate {
						rows, err := query.OrderBy(ckom.Asc(id)).Limit(1).Select2(id, userID).All(t.Context(), session)
						want := []ckom.Row2[int32, string]{{V1: 1, V2: "user_1"}}
						if err != nil || !slices.Equal(rows, want) {
							t.Fatalf("aliased FINAL rows = %+v, want %+v (error: %v)", rows, want, err)
						}
						return
					}

					count := fn.Count()
					aggregate := query.GroupBy(userID).Having(ckom.GtExpr(count, ckom.Literal(ckom.UInt64(), 0))).
						OrderBy(ckom.Asc(userID)).Select(userID, ckom.As(count, "reward_count"),
						ckom.As(fn.SumDecimal(points), "total_reward_points"))
					compiled, err := aggregate.ToSQL()
					if err != nil {
						t.Fatal(err)
					}
					var options []ckom.ExecOption
					if protocol == ckom.ProtocolHTTP {
						options = append(options, ckom.WithExecFormat("JSONEachRow"))
					}
					rows, err := session.QueryRaw(t.Context(), compiled.Statement, options...)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					decimalText := regexp.MustCompile(`^-?\d+(?:\.\d+)?$`)
					var ids []string
					for rows.Next() {
						var user string
						var count uint64
						var total cktype.Decimal
						if err := rows.ScanRow(&user, &count, &total); err != nil {
							t.Fatal(err)
						}
						if count == 0 || !decimalText.MatchString(total.String()) {
							t.Errorf("user %q aggregate has count %d, decimal %q", user, count, total.String())
						}
						ids = append(ids, user)
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					if err := rows.Close(); err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(ids, []string{"user_1", "user_2"}) {
						t.Fatalf("aggregate user IDs = %v, want [user_1 user_2]", ids)
					}
					if err := session.Exec(t.Context(), "SELECT 1"); err != nil {
						t.Fatalf("query after closing iterator: %v", err)
					}
				})
			}
			return struct{}{}, nil
		}, ckom.WithSessionCleanupTimeout(15*time.Second))
		if err != nil {
			t.Fatal(err)
		}
	})
}
